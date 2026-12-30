// Package library manages sources and refreshes them into the store.
// A refresh writes in one transaction; if it fails or returns zero
// items when items existed before, the old library is kept (spec
// section 4.3).
package library

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"strings"
	"sync"
	"time"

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
)

// Library is the source and refresh service.
type Library struct {
	db  *store.DB
	red *redact.Redactor
	log *slog.Logger

	mu         sync.Mutex
	refreshing map[int64]bool
}

// New builds a Library.
func New(db *store.DB, red *redact.Redactor, log *slog.Logger) *Library {
	return &Library{db: db, red: red, log: log, refreshing: map[int64]bool{}}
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
		COALESCE(last_refresh_at,0), COALESCE(last_error,'')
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
			&s.ProviderMaxConnections, &s.ExpiresAt, &s.LastRefreshAt, &s.LastError); err != nil {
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
		COALESCE(last_refresh_at,0), COALESCE(last_error,'')
		FROM sources WHERE id=?`, id).
		Scan(&s.ID, &s.Name, &s.Kind, &s.BaseURL, &s.Username, &s.Password,
			&s.PlaylistURL, &s.UserAgent, &s.MaxParallel, &s.ProviderMaxConnections,
			&s.ExpiresAt, &s.LastRefreshAt, &s.LastError)
	if errors.Is(err, sql.ErrNoRows) {
		return Source{}, ErrSourceNotFound
	}
	return s, err
}

// IsRefreshing reports whether a refresh is running for the source.
func (l *Library) IsRefreshing(id int64) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.refreshing[id]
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
		info, err := l.testXtream(ctx, in.BaseURL, in.Username, in.Password, in.UserAgent)
		if err != nil {
			return Source{}, AccountInfo{}, err
		}
		res, err := l.db.Exec(`INSERT INTO sources
			(name, kind, base_url, username, password, user_agent, max_parallel,
			 provider_max_connections, expires_at)
			VALUES (?,?,?,?,?,?,1,?,?)`,
			strings.TrimSpace(in.Name), in.Kind, in.BaseURL, in.Username, in.Password,
			in.UserAgent, info.MaxConnections, zeroNil(info.ExpiresAt))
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
		res, err := l.db.Exec(`INSERT INTO sources
			(name, kind, playlist_url, user_agent, max_parallel)
			VALUES (?,?,?,?,1)`,
			strings.TrimSpace(in.Name), in.Kind, playlist, in.UserAgent)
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

// validatePlaylistURL checks that a playlist URL is usable.
func validatePlaylistURL(raw string) error {
	if strings.TrimSpace(raw) == "" {
		return errors.New("playlist_url is required for M3U sources")
	}
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return fmt.Errorf("invalid playlist URL: %w", err)
	}
	switch u.Scheme {
	case "http", "https":
	default:
		return fmt.Errorf("invalid playlist URL %q: scheme must be http or https", raw)
	}
	if u.Host == "" {
		return fmt.Errorf("invalid playlist URL %q: no host", raw)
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

// TestSource checks a source without saving anything. Xtream sources
// are authenticated against the panel; M3U playlist URLs that look
// like get.php are tested the same way and reported as a suggestion.
func (l *Library) TestSource(ctx context.Context, in SourceInput) (TestResult, error) {
	if in.Kind != "" && in.Kind != "xtream" && in.Kind != "m3u_url" && in.Kind != "m3u_file" {
		return TestResult{}, fmt.Errorf("unsupported source kind %q", in.Kind)
	}
	if in.PlaylistURL != "" || in.Kind == "m3u_url" || in.Kind == "m3u_file" {
		base, user, pass, ok := m3u.GetPhPCredentials(in.PlaylistURL)
		if !ok {
			// A plain playlist URL: nothing to suggest. The playlist
			// itself is first fetched on refresh.
			return TestResult{}, nil
		}
		acct, err := l.testXtream(ctx, base, user, pass, in.UserAgent)
		if err != nil {
			return TestResult{}, err
		}
		return TestResult{Account: acct, SuggestXtream: true, SuggestedBaseURL: base}, nil
	}
	acct, err := l.testXtream(ctx, in.BaseURL, in.Username, in.Password, in.UserAgent)
	return TestResult{Account: acct}, err
}

func (l *Library) testXtream(ctx context.Context, baseURL, username, password, userAgent string) (AccountInfo, error) {
	client, err := xtream.NewClient(baseURL, username, password, userAgent)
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
}

// UpdateSource edits a source. When credentials change they are
// re-verified against the panel first; on failure nothing is stored.
func (l *Library) UpdateSource(ctx context.Context, id int64, in UpdateInput) (Source, error) {
	src, err := l.GetSource(id)
	if err != nil {
		return Source{}, err
	}
	name, baseURL, username := src.Name, src.BaseURL, src.Username
	password, userAgent := src.Password, src.UserAgent
	credentialsChanged := false
	if in.Name != nil && strings.TrimSpace(*in.Name) != "" {
		name = strings.TrimSpace(*in.Name)
	}
	if in.BaseURL != nil && *in.BaseURL != "" {
		baseURL = *in.BaseURL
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
	if credentialsChanged && src.Kind == "xtream" {
		if _, err := l.testXtream(ctx, baseURL, username, password, userAgent); err != nil {
			return Source{}, err
		}
		l.red.AddSecret(username)
		l.red.AddSecret(password)
	}
	maxParallel := src.MaxParallel
	if in.MaxParallel != nil && *in.MaxParallel >= 1 {
		maxParallel = *in.MaxParallel
		if src.ProviderMaxConnections > 0 && maxParallel > src.ProviderMaxConnections {
			maxParallel = src.ProviderMaxConnections
		}
	}
	if _, err := l.db.Exec(`UPDATE sources SET name=?, base_url=?, username=?,
		password=?, user_agent=?, max_parallel=? WHERE id=?`,
		name, baseURL, username, password, userAgent, maxParallel, id); err != nil {
		return Source{}, fmt.Errorf("update source: %w", err)
	}
	return l.GetSource(id)
}

// DeleteSource cancels the source's unfinished jobs and removes it.
// Confirmation is a user-interface responsibility (see PROGRESS.md).
func (l *Library) DeleteSource(id int64) error {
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
	if _, err := tx.Exec(`DELETE FROM sources WHERE id=?`, id); err != nil {
		return err
	}
	return tx.Commit()
}

// BeginRefresh marks a source as refreshing. It returns
// ErrRefreshInProgress when a refresh is already running and
// ErrSourceNotFound for unknown IDs. Call Refresh to do the work; it
// always clears the marker.
func (l *Library) BeginRefresh(id int64) error {
	if _, err := l.GetSource(id); err != nil {
		return err
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.refreshing[id] {
		return ErrRefreshInProgress
	}
	l.refreshing[id] = true
	return nil
}

// Refresh runs the refresh for a source synchronously and clears the
// BeginRefresh marker. It is safe to call from a goroutine.
func (l *Library) Refresh(ctx context.Context, id int64) error {
	defer func() {
		l.mu.Lock()
		delete(l.refreshing, id)
		l.mu.Unlock()
	}()
	src, err := l.GetSource(id)
	if err != nil {
		return err
	}
	// After a restart the redactor is empty; make sure this source's
	// credentials are known before any error can be stored or logged.
	l.red.AddSecret(src.Username)
	l.red.AddSecret(src.Password)
	l.red.AddSecret(src.PlaylistURL)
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
	client, err := xtream.NewClient(src.BaseURL, src.Username, src.Password, src.UserAgent)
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

	if err := l.writeXtreamRefresh(ctx, src.ID, movieCats, seriesCats, items); err != nil {
		return l.refreshFailed(src.ID, err)
	}

	if _, err := l.db.Exec(`UPDATE sources SET last_refresh_at=?, last_error=NULL WHERE id=?`,
		time.Now().Unix(), src.ID); err != nil {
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
func (l *Library) writeXtreamRefresh(ctx context.Context, sourceID int64, movieCats, seriesCats []xtream.Category, items []provider.Item) error {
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
			 year, rating, added_at, category_id, extension, poster_url, stream_url, available)
			VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,1)
			ON CONFLICT (source_id, kind, external_key) DO UPDATE SET
				title=excluded.title, search_title=excluded.search_title,
				sort_title=excluded.sort_title, year=excluded.year,
				rating=excluded.rating, added_at=excluded.added_at,
				category_id=excluded.category_id, extension=excluded.extension,
				poster_url=excluded.poster_url, stream_url=excluded.stream_url,
				available=1`,
			sourceID, kind, item.ExternalKey, item.Title,
			normalizeSearch(item.Title), normalizeSort(item.Title),
			year, rating, addedAt, catID, item.Extension, item.PosterURL, streamURL); err != nil {
			return err
		}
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
	if _, werr := l.db.Exec(`UPDATE sources SET last_error=? WHERE id=?`, msg, id); werr != nil {
		l.log.Error("store refresh error", "source_id", id, "error", werr)
	}
	l.log.Warn("refresh failed", "source_id", id, "error", msg)
}
