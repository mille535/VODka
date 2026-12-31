// Package library manages sources and refreshes them into the store.
// A refresh writes in one transaction; if it fails or returns zero
// items when items existed before, the old library is kept (spec
// section 4.3).
package library

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"strings"
	"sync"
	"time"

	"vodka/internal/httpcli"
	"vodka/internal/provider"
	"vodka/internal/provider/m3u"
	"vodka/internal/provider/xtream"
	"vodka/internal/redact"
	"vodka/internal/store"
)

var (
	// ErrRefreshInProgress reports a second refresh for a source that
	// is already refreshing.
	ErrRefreshInProgress = errors.New("a refresh is already running for this source")
	// ErrSourceNotFound is returned for unknown source IDs.
	ErrSourceNotFound = errors.New("source not found")
	// ErrEmptyRefresh reports a refresh that returned no items although
	// the library had items; the old library is kept.
	ErrEmptyRefresh = errors.New("refresh returned no items; keeping the existing library")
	// ErrSourceDeleting reports a refresh that was requested for a
	// source that is being deleted.
	ErrSourceDeleting = errors.New("the source is being deleted")
)

// Library is the source and refresh service.
type Library struct {
	db  *store.DB
	red *redact.Redactor
	log *slog.Logger

	// m3uOpts configures the playlist download; apiOpts the Xtream
	// API requests. Both default to the timeouts of spec section 6.3
	// (panels get a longer header timeout); tests shorten them
	// (SetFetchTimeouts, spec section 11).
	m3uOpts httpcli.Options
	apiOpts httpcli.Options

	// runMu guards the refresh bookkeeping. runs holds one entry per
	// running refresh so DeleteSource can cancel and await it (code
	// review item 7); deleting blocks new refreshes meanwhile.
	runMu    sync.Mutex
	runs     map[int64]*refreshRun
	deleting map[int64]bool
}

// refreshRun is one running refresh: its context is cancellable, and
// done is closed when the refresh has ended.
type refreshRun struct {
	ctx    context.Context
	cancel context.CancelFunc
	done   chan struct{}
}

// New builds a Library.
func New(db *store.DB, red *redact.Redactor, log *slog.Logger) *Library {
	l := &Library{
		db:       db,
		red:      red,
		log:      log,
		apiOpts:  xtream.DefaultTimeouts(),
		runs:     map[int64]*refreshRun{},
		deleting: map[int64]bool{},
	}
	l.backfillCountries()
	l.registerAllSources()
	return l
}

// registerSourceSecrets registers everything secret about a source
// (F30): username, password, playlist URL and get.php credentials.
func (l *Library) registerSourceSecrets(username, password, playlistURL string) {
	l.red.AddSecret(username)
	l.red.AddSecret(password)
	l.red.AddSecret(playlistURL)
	if _, user, pass, ok := m3u.GetPhPCredentials(playlistURL); ok {
		l.red.AddSecret(user)
		l.red.AddSecret(pass)
	}
}

// registerAllSources registers secrets for every stored source and
// cleans stored errors that were written before registration (F30).
func (l *Library) registerAllSources() {
	rows, err := l.db.Query(`SELECT username, password, playlist_url FROM sources`)
	if err != nil {
		return
	}
	var secrets [][3]string
	for rows.Next() {
		var u, pw, pl sql.NullString
		if rows.Scan(&u, &pw, &pl) == nil {
			secrets = append(secrets, [3]string{u.String, pw.String, pl.String})
		}
	}
	rows.Close()
	for _, sec := range secrets {
		l.registerSourceSecrets(sec[0], sec[1], sec[2])
	}
	// Clean stored errors now that secrets are known.
	clean := func(table, col string) {
		rows, err := l.db.Query(`SELECT id, ` + col + ` FROM ` + table + ` WHERE ` + col + ` IS NOT NULL AND ` + col + ` <> ''`)
		if err != nil {
			return
		}
		type row struct {
			id int64
			v  string
		}
		var list []row
		for rows.Next() {
			var r row
			if rows.Scan(&r.id, &r.v) == nil {
				list = append(list, r)
			}
		}
		rows.Close()
		unlock := l.db.WriteLock()
		defer unlock()
		for _, r := range list {
			if cleaned := l.red.Replace(r.v); cleaned != r.v {
				_, _ = l.db.Exec(`UPDATE `+table+` SET `+col+`= ? WHERE id=?`, cleaned, r.id)
			}
		}
	}
	clean("sources", "last_error")
	clean("jobs", "error")
}

// SetFetchTimeouts overrides the timeouts used for refresh fetches:
// m3u for playlist downloads, api for Xtream requests. Tests use
// short values so they never wait in real time (spec section 11).
func (l *Library) SetFetchTimeouts(m3uOpts, apiOpts httpcli.Options) {
	l.m3uOpts = m3uOpts
	l.apiOpts = apiOpts
}

// Source is one configured provider source. The Password is for internal
// use only and must never be serialized into an API response.
type Source struct {
	ID                     int64
	Name                   string
	Kind                   string
	BaseURL                string
	Username               string
	Password               string
	PlaylistURL            string // M3U sources only; never serialized
	UserAgent              string
	MaxParallel            int
	ProviderMaxConnections int
	ExpiresAt              int64 // unix seconds, 0 = unknown
	LastRefreshAt          int64
	LastError              string
	// LastRefreshStats is the JSON object the last refresh recorded:
	// what it imported and skipped (spec section 4.2 counts).
	LastRefreshStats string
}

// AccountInfo is what the panel reported when credentials were checked.
type AccountInfo struct {
	Username       string
	Status         string
	ExpiresAt      int64
	MaxConnections int
	ActiveCons     int
}

// SourceInput carries the fields used to add or edit a source.
type SourceInput struct {
	Name        string
	Kind        string
	BaseURL     string
	Username    string
	Password    string
	UserAgent   string
	PlaylistURL string // m3u_url sources
}

// ListSources returns all sources ordered by ID.
func (l *Library) ListSources() ([]Source, error) {
	rows, err := l.db.Query(`SELECT id, name, kind,
		COALESCE(base_url,''), COALESCE(username,''), COALESCE(password,''),
		COALESCE(playlist_url,''),
		COALESCE(user_agent,''), max_parallel,
		COALESCE(provider_max_connections,0), COALESCE(expires_at,0),
		COALESCE(last_refresh_at,0), COALESCE(last_error,''),
		COALESCE(last_refresh_stats,'')
		FROM sources ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Source
	for rows.Next() {
		var s Source
		if err := rows.Scan(&s.ID, &s.Name, &s.Kind, &s.BaseURL, &s.Username,
			&s.Password, &s.PlaylistURL, &s.UserAgent, &s.MaxParallel,
			&s.ProviderMaxConnections, &s.ExpiresAt, &s.LastRefreshAt, &s.LastError,
			&s.LastRefreshStats); err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

// GetSource returns one source by ID.
func (l *Library) GetSource(id int64) (Source, error) {
	var s Source
	err := l.db.QueryRow(`SELECT id, name, kind,
		COALESCE(base_url,''), COALESCE(username,''), COALESCE(password,''),
		COALESCE(playlist_url,''),
		COALESCE(user_agent,''), max_parallel,
		COALESCE(provider_max_connections,0), COALESCE(expires_at,0),
		COALESCE(last_refresh_at,0), COALESCE(last_error,''),
		COALESCE(last_refresh_stats,'')
		FROM sources WHERE id=?`, id).
		Scan(&s.ID, &s.Name, &s.Kind, &s.BaseURL, &s.Username, &s.Password,
			&s.PlaylistURL, &s.UserAgent, &s.MaxParallel, &s.ProviderMaxConnections,
			&s.ExpiresAt, &s.LastRefreshAt, &s.LastError, &s.LastRefreshStats)
	if errors.Is(err, sql.ErrNoRows) {
		return Source{}, ErrSourceNotFound
	}
	return s, err
}

// IsRefreshing reports whether a refresh is running for the source.
func (l *Library) IsRefreshing(id int64) bool {
	l.runMu.Lock()
	defer l.runMu.Unlock()
	_, ok := l.runs[id]
	return ok
}

// AddSource validates and stores a source. Xtream sources are
// verified against the panel first; M3U URL sources only need a
// usable playlist URL (the playlist itself is fetched on refresh).
// Credentials and playlist URLs are registered with the redactor.
func (l *Library) AddSource(ctx context.Context, in SourceInput) (Source, AccountInfo, error) {
	if strings.TrimSpace(in.Name) == "" {
		return Source{}, AccountInfo{}, errors.New("name must not be empty")
	}
	switch in.Kind {
	case "xtream":
		// Store the normalized form, never the raw input: a pasted
		// get.php-style link carries the credentials (code review
		// item 19).
		base, err := xtream.NormalizeBase(in.BaseURL)
		if err != nil {
			return Source{}, AccountInfo{}, err
		}
		info, err := l.testXtream(ctx, base, in.Username, in.Password, in.UserAgent)
		if err != nil {
			return Source{}, AccountInfo{}, err
		}
		unlock := l.db.WriteLock()
		res, err := l.db.Exec(`INSERT INTO sources
			(name, kind, base_url, username, password, user_agent, max_parallel,
			 provider_max_connections, expires_at)
			VALUES (?,?,?,?,?,?,1,?,?)`,
			strings.TrimSpace(in.Name), in.Kind, base, in.Username, in.Password,
			in.UserAgent, info.MaxConnections, zeroNil(info.ExpiresAt))
		unlock()
		if err != nil {
			return Source{}, AccountInfo{}, fmt.Errorf("store source: %w", err)
		}
		id, _ := res.LastInsertId()
		l.red.AddSecret(in.Username)
		l.red.AddSecret(in.Password)
		src, err := l.GetSource(id)
		return src, info, err
	case "m3u_url":
		playlist := strings.TrimSpace(in.PlaylistURL)
		if err := validatePlaylistURL(playlist); err != nil {
			return Source{}, AccountInfo{}, err
		}
		unlock := l.db.WriteLock()
		res, err := l.db.Exec(`INSERT INTO sources
			(name, kind, playlist_url, user_agent, max_parallel)
			VALUES (?,?,?,?,1)`,
			strings.TrimSpace(in.Name), in.Kind, playlist, in.UserAgent)
		unlock()
		if err != nil {
			return Source{}, AccountInfo{}, fmt.Errorf("store source: %w", err)
		}
		id, _ := res.LastInsertId()
		l.red.AddSecret(playlist)
		src, err := l.GetSource(id)
		return src, AccountInfo{}, err
	default:
		return Source{}, AccountInfo{}, fmt.Errorf("unsupported source kind %q", in.Kind)
	}
}

// validatePlaylistURL checks that a playlist URL is usable. The error
// messages never quote the raw URL: it may contain credentials (code
// review item 3).
func validatePlaylistURL(raw string) error {
	if strings.TrimSpace(raw) == "" {
		return errors.New("playlist_url is required for M3U sources")
	}
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err
		}
		return fmt.Errorf("invalid playlist_url: %w", err)
	}
	switch u.Scheme {
	case "http", "https":
	default:
		return errors.New("invalid playlist_url: scheme must be http or https")
	}
	if u.Host == "" {
		return errors.New("invalid playlist_url: no host")
	}
	return nil
}

// TestResult is what a source test reports. SuggestXtream is set when
// an M3U playlist URL turned out to be an Xtream get.php URL whose
// credentials work; the user can then add the source as Xtream
// instead, because it provides ratings, dates and series structure
// that M3U lacks (spec section 4.2).
type TestResult struct {
	Account          AccountInfo
	SuggestXtream    bool
	SuggestedBaseURL string
}

// TestSource checks a source without saving anything. The path is
// chosen by kind, not by whether a playlist URL happens to be set
// (code review item 13). Xtream sources are authenticated against the
// panel; M3U playlist URLs that look like get.php are tested the same
// way and reported as a suggestion — but only wrong credentials are
// an error: a host with get.php and no working player_api.php still
// imports fine as M3U (code review item 23).
func (l *Library) TestSource(ctx context.Context, in SourceInput) (TestResult, error) {
	kind := in.Kind
	if kind == "" {
		if strings.TrimSpace(in.PlaylistURL) != "" {
			kind = "m3u_url"
		} else {
			kind = "xtream"
		}
	}
	switch kind {
	case "xtream":
		acct, err := l.testXtream(ctx, in.BaseURL, in.Username, in.Password, in.UserAgent)
		return TestResult{Account: acct}, err
	case "m3u_url":
		playlist := strings.TrimSpace(in.PlaylistURL)
		if err := validatePlaylistURL(playlist); err != nil {
			return TestResult{}, err
		}
		base, user, pass, ok := m3u.GetPhPCredentials(playlist)
		if !ok {
			// A plain playlist URL: nothing to suggest. The playlist
			// itself is first fetched on refresh.
			return TestResult{}, nil
		}
		acct, err := l.testXtream(ctx, base, user, pass, in.UserAgent)
		if err != nil {
			if errors.Is(err, xtream.ErrNotAuthenticated) {
				return TestResult{}, err
			}
			return TestResult{}, nil
		}
		return TestResult{Account: acct, SuggestXtream: true, SuggestedBaseURL: base}, nil
	case "m3u_file":
		return TestResult{}, errors.New("uploaded playlist sources are not supported yet")
	default:
		return TestResult{}, fmt.Errorf("unsupported source kind %q", kind)
	}
}

func (l *Library) testXtream(ctx context.Context, baseURL, username, password, userAgent string) (AccountInfo, error) {
	// Register the credentials before the request: Go HTTP errors
	// contain the request URL with the password, and errors from this
	// path reach the API response and the log (code review item 3).
	l.red.AddSecret(username)
	l.red.AddSecret(password)
	client, err := xtream.NewClientWithOptions(baseURL, username, password, userAgent, l.apiOpts)
	if err != nil {
		return AccountInfo{}, err
	}
	acct, err := client.Authenticate(ctx)
	if err != nil {
		return AccountInfo{}, err
	}
	return AccountInfo{
		Username:       acct.Username,
		Status:         acct.Status,
		ExpiresAt:      addedUnix(acct.ExpDate),
		MaxConnections: acct.MaxConnections,
		ActiveCons:     acct.ActiveCons,
	}, nil
}

func addedUnix(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return t.Unix()
}

func zeroNil(v int64) any {
	if v == 0 {
		return nil
	}
	return v
}

// UpdateInput carries optional edits; nil or empty values keep the
// current setting.
type UpdateInput struct {
	Name        *string
	BaseURL     *string
	Username    *string
	Password    *string
	UserAgent   *string
	MaxParallel *int
	// PlaylistURL changes the playlist of an M3U URL source (code
	// review item 8).
	PlaylistURL *string
}

// UpdateSource edits a source. When credentials change they are
// re-verified against the panel first; on failure nothing is stored.
// The account limits and expiry reported by the panel are saved with
// the new credentials, and max_parallel is limited to them (code
// review item 22).
func (l *Library) UpdateSource(ctx context.Context, id int64, in UpdateInput) (Source, error) {
	src, err := l.GetSource(id)
	if err != nil {
		return Source{}, err
	}
	name, baseURL, username := src.Name, src.BaseURL, src.Username
	password, userAgent := src.Password, src.UserAgent
	playlistURL := src.PlaylistURL
	credentialsChanged := false
	if in.Name != nil && strings.TrimSpace(*in.Name) != "" {
		name = strings.TrimSpace(*in.Name)
	}
	if in.BaseURL != nil && *in.BaseURL != "" {
		if src.Kind == "xtream" {
			// Never store the raw input: a pasted link may carry
			// credentials (code review item 19).
			nb, err := xtream.NormalizeBase(*in.BaseURL)
			if err != nil {
				return Source{}, err
			}
			baseURL = nb
		} else {
			baseURL = *in.BaseURL
		}
		credentialsChanged = true
	}
	if in.Username != nil && *in.Username != "" {
		username = *in.Username
		credentialsChanged = true
	}
	if in.Password != nil && *in.Password != "" {
		password = *in.Password
		credentialsChanged = true
	}
	if in.UserAgent != nil {
		userAgent = *in.UserAgent
	}
	if in.PlaylistURL != nil {
		if src.Kind != "m3u_url" {
			return Source{}, errors.New("playlist_url can only be changed for M3U URL sources")
		}
		playlist := strings.TrimSpace(*in.PlaylistURL)
		if err := validatePlaylistURL(playlist); err != nil {
			return Source{}, err
		}
		playlistURL = playlist
	}
	// F29: changing scheme/host/port requires the password in the
	// same request, before any network call with saved credentials.
	if in.BaseURL != nil && src.Kind == "xtream" {
		if oldNorm, err := xtream.NormalizeBase(src.BaseURL); err == nil {
			if !sameOrigin(oldNorm, baseURL) && (in.Password == nil || *in.Password == "") {
				return Source{}, errors.New("changing the server address requires the password in the same request")
			}
		}
	}
	providerMax := src.ProviderMaxConnections
	expiresAt := src.ExpiresAt
	if credentialsChanged && src.Kind == "xtream" {
		l.registerSourceSecrets(username, password, playlistURL)
		info, err := l.testXtream(ctx, baseURL, username, password, userAgent)
		if err != nil {
			return Source{}, err
		}
		l.red.AddSecret(username)
		l.red.AddSecret(password)
		if info.MaxConnections > 0 {
			providerMax = info.MaxConnections
		}
		if info.ExpiresAt > 0 {
			expiresAt = info.ExpiresAt
		}
	}
	maxParallel := src.MaxParallel
	if in.MaxParallel != nil && *in.MaxParallel >= 1 {
		maxParallel = *in.MaxParallel
	}
	if providerMax > 0 && maxParallel > providerMax {
		maxParallel = providerMax
	}
	if in.PlaylistURL != nil {
		l.red.AddSecret(playlistURL)
	}
	unlock := l.db.WriteLock()
	if _, err := l.db.Exec(`UPDATE sources SET name=?, base_url=?, username=?,
		password=?, user_agent=?, max_parallel=?, playlist_url=?,
		provider_max_connections=?, expires_at=? WHERE id=?`,
		name, baseURL, username, password, userAgent, maxParallel,
		nullIfEmpty(playlistURL), zeroNil(int64(providerMax)), zeroNil(expiresAt), id); err != nil {
		unlock()
		return Source{}, fmt.Errorf("update source: %w", err)
	}
	unlock()
	return l.GetSource(id)
}

// DeleteSource cancels the source's unfinished jobs and removes it.
// A running refresh is cancelled and awaited first: SQLite reuses
// IDs, and the old refresh must never write into the next source
// (code review item 7). Confirmation is a user-interface
// responsibility (see PROGRESS.md).
func (l *Library) DeleteSource(id int64) error {
	l.runMu.Lock()
	l.deleting[id] = true
	run := l.runs[id]
	l.runMu.Unlock()
	if run != nil {
		run.cancel()
		<-run.done
	}
	defer func() {
		l.runMu.Lock()
		delete(l.deleting, id)
		l.runMu.Unlock()
	}()

	unlock := l.db.WriteLock()
	defer unlock()
	tx, err := l.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`UPDATE jobs SET state='cancelled', finished_at=?
		WHERE source_id=? AND state IN ('queued','downloading','paused')`,
		time.Now().Unix(), id); err != nil {
		return err
	}
	res, err := tx.Exec(`DELETE FROM sources WHERE id=?`, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrSourceNotFound
	}
	return tx.Commit()
}

// BeginRefresh marks a source as refreshing and prepares the refresh
// run. It returns ErrRefreshInProgress when a refresh is already
// running, ErrSourceDeleting while a delete is waiting for a running
// refresh, and ErrSourceNotFound for unknown IDs.
func (l *Library) BeginRefresh(id int64) error {
	if _, err := l.GetSource(id); err != nil {
		return err
	}
	l.runMu.Lock()
	defer l.runMu.Unlock()
	if l.deleting[id] {
		return ErrSourceDeleting
	}
	if _, ok := l.runs[id]; ok {
		return ErrRefreshInProgress
	}
	ctx, cancel := context.WithCancel(context.Background())
	l.runs[id] = &refreshRun{ctx: ctx, cancel: cancel, done: make(chan struct{})}
	return nil
}

// StartRefresh marks the source and runs the refresh in a goroutine
// with a cancellable context. It is the production entry point:
// DeleteSource can cancel the refresh through the run.
func (l *Library) StartRefresh(id int64) error {
	if err := l.BeginRefresh(id); err != nil {
		return err
	}
	go l.Refresh(context.Background(), id)
	return nil
}

// Refresh runs the refresh for a source synchronously and clears the
// BeginRefresh marker. When a run was prepared by BeginRefresh its
// cancellable context is used, so DeleteSource can stop it. It is safe
// to call from a goroutine.
func (l *Library) Refresh(ctx context.Context, id int64) error {
	l.runMu.Lock()
	run := l.runs[id]
	l.runMu.Unlock()
	effective := ctx
	if run != nil {
		effective = run.ctx
	}
	err := l.refresh(effective, id)
	l.runMu.Lock()
	delete(l.runs, id)
	l.runMu.Unlock()
	if run != nil {
		run.cancel()
		close(run.done)
	}
	return err
}

// refresh is the body of Refresh, kept separate so the bookkeeping
// stays in one place.
func (l *Library) refresh(ctx context.Context, id int64) error {
	src, err := l.GetSource(id)
	if err != nil {
		return err
	}
	// After a restart the redactor is empty; make sure this source's
	// credentials are known before any error can be stored or logged.
	l.registerSourceSecrets(src.Username, src.Password, src.PlaylistURL)
	switch src.Kind {
	case "xtream":
		return l.refreshXtream(ctx, src)
	case "m3u_url":
		return l.refreshM3U(ctx, src)
	default:
		err := fmt.Errorf("unsupported source kind %q", src.Kind)
		l.setRefreshError(id, err)
		return err
	}
}

// refreshXtream fetches the whole catalog and writes it in one
// transaction. On any failure the old library is kept and the error is
// stored redacted on the source.
func (l *Library) refreshXtream(ctx context.Context, src Source) error {
	client, err := xtream.NewClientWithOptions(src.BaseURL, src.Username, src.Password, src.UserAgent, l.apiOpts)
	if err != nil {
		return l.refreshFailed(src.ID, err)
	}
	// Re-check the account on every refresh: the connection limit and
	// the expiry date are updated here (code review item 22).
	acct, err := client.Authenticate(ctx)
	if err != nil {
		return l.refreshFailed(src.ID, err)
	}
	movies, skippedMovies, err := client.Movies(ctx)
	if err != nil {
		return l.refreshFailed(src.ID, err)
	}
	series, skippedSeries, err := client.SeriesList(ctx)
	if err != nil {
		return l.refreshFailed(src.ID, err)
	}
	movieCats, _, err := client.MovieCategories(ctx)
	if err != nil {
		return l.refreshFailed(src.ID, err)
	}
	seriesCats, _, err := client.SeriesCategories(ctx)
	if err != nil {
		return l.refreshFailed(src.ID, err)
	}

	items := make([]provider.Item, 0, len(movies)+len(series))
	for _, m := range movies {
		items = append(items, m.Item())
	}
	for _, s := range series {
		items = append(items, s.Item())
	}

	if len(items) == 0 {
		var prior int
		if err := l.db.QueryRow(`SELECT COUNT(*) FROM items
			WHERE source_id=? AND kind IN ('movie','series')`, src.ID).Scan(&prior); err != nil {
			return l.refreshFailed(src.ID, err)
		}
		if prior > 0 {
			return l.refreshFailed(src.ID, fmt.Errorf("%w (%d items present)", ErrEmptyRefresh, prior))
		}
	}

	if err := l.writeXtreamRefresh(ctx, src.ID, movieCats, seriesCats, items, acct, map[string]any{
		"movies":         len(movies),
		"series":         len(series),
		"skipped_movies": skippedMovies,
		"skipped_series": skippedSeries,
	}); err != nil {
		return l.refreshFailed(src.ID, err)
	}

	l.log.Info("refresh finished", "source_id", src.ID,
		"movies", len(movies), "series", len(series),
		"skipped_movies", skippedMovies, "skipped_series", skippedSeries)
	return nil
}

// writeXtreamRefresh writes categories and items in one transaction:
// existing rows are updated in place (IDs stay stable so queue entries
// remain valid), missing rows are marked unavailable, never deleted.
// The account data and the refresh record are written inside the same
// transaction: a completed refresh can never be reported as failed
// (code review items 16 and 22).
func (l *Library) writeXtreamRefresh(ctx context.Context, sourceID int64, movieCats, seriesCats []xtream.Category, items []provider.Item, acct *xtream.Account, stats map[string]any) error {
	statsJSON, err := json.Marshal(stats)
	if err != nil {
		return err
	}
	unlock := l.db.WriteLock()
	defer unlock()
	tx, err := l.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	catIDs := map[string]int64{}
	upsertCat := func(kind string, cats []xtream.Category) error {
		for _, c := range cats {
			if c.ID == "" || c.Name == "" {
				continue
			}
			if _, err := tx.Exec(`INSERT INTO categories (source_id, kind, external_id, name)
				VALUES (?,?,?,?)
				ON CONFLICT (source_id, kind, external_id) DO UPDATE SET name=excluded.name`,
				sourceID, kind, c.ID, c.Name); err != nil {
				return err
			}
			var id int64
			if err := tx.QueryRow(`SELECT id FROM categories
				WHERE source_id=? AND kind=? AND external_id=?`,
				sourceID, kind, c.ID).Scan(&id); err != nil {
				return err
			}
			catIDs[kind+":"+c.ID] = id
		}
		return nil
	}
	if err := upsertCat("movie", movieCats); err != nil {
		return err
	}
	if err := upsertCat("series", seriesCats); err != nil {
		return err
	}

	// Mark everything unavailable first; the upserts below restore the
	// items the provider still lists.
	if _, err := tx.Exec(`UPDATE items SET available=0
		WHERE source_id=? AND kind IN ('movie','series') AND available=1`, sourceID); err != nil {
		return err
	}

	for _, item := range items {
		if item.ExternalKey == "" {
			continue // nothing to key on across refreshes
		}
		kind := item.Kind
		catKey := kind + ":" + item.CategoryExternalID
		catID := any(nil)
		if id, ok := catIDs[catKey]; ok {
			catID = id
		}
		year := any(nil)
		if item.Year >= 1900 {
			year = item.Year
		}
		rating := any(nil)
		if item.HasRating {
			rating = item.Rating
		}
		addedAt := any(nil)
		if item.AddedAt > 0 {
			addedAt = item.AddedAt
		}
		streamURL := any(nil)
		if item.StreamURL != "" {
			streamURL = item.StreamURL
		}
		if _, err := tx.Exec(`INSERT INTO items
			(source_id, kind, external_key, title, search_title, sort_title,
			 year, rating, added_at, category_id, extension, poster_url, stream_url, country, available)
			VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?, ?,1)
			ON CONFLICT (source_id, kind, external_key) DO UPDATE SET
				title=excluded.title, search_title=excluded.search_title,
				sort_title=excluded.sort_title, year=excluded.year,
				rating=excluded.rating, added_at=excluded.added_at,
				category_id=excluded.category_id, extension=excluded.extension,
				poster_url=excluded.poster_url, stream_url=excluded.stream_url,
				country=excluded.country, available=1`,
			sourceID, kind, item.ExternalKey, item.Title,
			normalizeSearch(item.Title), normalizeSort(item.Title),
			year, rating, addedAt, catID, item.Extension, item.PosterURL, streamURL, countryFromTitle(item.Title)); err != nil {
			return err
		}
	}

	providerMax := any(nil)
	if acct.ProviderMaxKnown && acct.MaxConnections > 0 {
		providerMax = acct.MaxConnections
	}
	exp := any(nil)
	if !acct.ExpDate.IsZero() {
		exp = acct.ExpDate.Unix()
	}
	if _, err := tx.Exec(`UPDATE sources SET
		provider_max_connections=COALESCE(?, provider_max_connections),
		expires_at=COALESCE(?, expires_at),
		last_refresh_at=?, last_error=NULL, last_refresh_stats=? WHERE id=?`,
		providerMax, exp, time.Now().Unix(), string(statsJSON), sourceID); err != nil {
		return err
	}
	return tx.Commit()
}

// refreshFailed stores the redacted error on the source and returns it.
func (l *Library) refreshFailed(id int64, err error) error {
	l.setRefreshError(id, err)
	return err
}

func (l *Library) setRefreshError(id int64, err error) {
	msg := l.red.Replace(err.Error())
	unlock := l.db.WriteLock()
	if _, werr := l.db.Exec(`UPDATE sources SET last_error=? WHERE id=?`, msg, id); werr != nil {
		unlock()
		l.log.Error("store refresh error", "source_id", id, "error", werr)
		return
	}
	unlock()
	l.log.Warn("refresh failed", "source_id", id, "error", msg)
}

// unwrapURLError removes the *url.Error wrapper so a stored or
// returned error keeps the useful part without the request URL, which
// carries the credentials (code review item 2).
func unwrapURLError(err error) error {
	var ue *url.Error
	if errors.As(err, &ue) {
		return ue.Err
	}
	return err
}

// sameOrigin reports whether two base URLs have the same scheme and host (incl. port).
func sameOrigin(a, b string) bool {
	ua, err1 := url.Parse(a)
	ub, err2 := url.Parse(b)
	if err1 != nil || err2 != nil {
		return a == b
	}
	return strings.EqualFold(ua.Scheme, ub.Scheme) && strings.EqualFold(ua.Host, ub.Host)
}
