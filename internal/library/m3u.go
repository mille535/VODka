package library

// M3U refreshing (spec sections 4.2 and 4.3). The playlist is
// streamed to a temp file first — a transaction held for the whole
// download would lock every other writer (code review item 1) — and
// then imported line by line in one transaction. The playlist is
// never held in memory as a whole, so playlists of 100 MB and more
// import with a small heap.

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"vodka/internal/httpcli"
	"vodka/internal/provider/m3u"
	"vodka/internal/store"
)

// CleanupRefreshTemp removes leftover temporary playlist files in
// dataDir from crashed runs. They contain stream URLs with
// credentials, so they must not survive a crash (code review item 1).
func CleanupRefreshTemp(dataDir string) {
	matches, err := filepath.Glob(filepath.Join(dataDir, "vodka-refresh-*.tmp"))
	if err != nil {
		return
	}
	for _, m := range matches {
		os.Remove(m)
	}
}

// refreshM3U fetches the source's playlist and writes movies,
// episodes and their series in one transaction. Live and unrecognized
// entries are counted and skipped. On any failure the old library is
// kept and the error is stored redacted on the source.
func (l *Library) refreshM3U(ctx context.Context, src Source) error {
	// Download outside any transaction, into a temp file in the data
	// folder (it contains stream URLs with credentials, so it must not
	// go to the system temp folder).
	tmpPath, err := l.downloadPlaylist(ctx, src)
	if err != nil {
		// Unwrap *url.Error: the wrapper carries the request URL with
		// the credentials (code review item 2).
		return l.refreshFailed(src.ID, unwrapURLError(err))
	}
	defer os.Remove(tmpPath)

	f, err := os.Open(tmpPath)
	if err != nil {
		return l.refreshFailed(src.ID, err)
	}
	defer f.Close()

	// An error page, an empty body or a JSON failure document is not a
	// playlist (code review item 10). #EXTM3U alone is not required:
	// some playlists have no header, and a playlist of only live
	// entries still contains #EXTINF lines.
	if !m3u.LooksLikePlaylist(f) {
		return l.refreshFailed(src.ID, errors.New("playlist response is not an M3U playlist (no #EXTM3U or #EXTINF found)"))
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return l.refreshFailed(src.ID, err)
	}

	w := &m3uWriter{
		db:     l.db,
		ctx:    ctx,
		source: src.ID,
		cats:   map[string]int64{},
		series: map[string]int64{},
	}
	if err := w.begin(); err != nil {
		return l.refreshFailed(src.ID, err)
	}

	parser := m3u.New(f)
	for {
		entry, err := parser.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			w.abort()
			return l.refreshFailed(src.ID, err)
		}
		if err := w.add(entry); err != nil {
			w.abort()
			return l.refreshFailed(src.ID, err)
		}
	}

	// The counts of spec section 4.2: what the refresh imported and
	// what it skipped. Shown by the interface after a refresh.
	w.stats = map[string]any{
		"movies":               parser.Stats.Movies,
		"episodes":             parser.Stats.Episodes,
		"live_skipped":         parser.Stats.LiveSkipped,
		"unrecognized_skipped": parser.Stats.UnrecognizedSkipped,
		"overlong_lines":       parser.Stats.OverlongLines,
		"invalid_urls":         parser.Stats.InvalidURLs,
		"stray_urls":           parser.Stats.StrayURLs,
	}

	stored, seriesRows, err := w.finish()
	if err != nil {
		return l.refreshFailed(src.ID, err)
	}
	l.log.Info("refresh finished", "source_id", src.ID,
		"movies", parser.Stats.Movies, "episodes", parser.Stats.Episodes,
		"live_skipped", parser.Stats.LiveSkipped,
		"unrecognized_skipped", parser.Stats.UnrecognizedSkipped,
		"invalid_urls", parser.Stats.InvalidURLs,
		"stored_items", stored, "series_created", seriesRows)
	return nil
}

// downloadPlaylist streams the source's playlist into a temp file in
// the data folder and returns its path. The response is capped and
// watched for stalls (code review item 6); the playlist itself is
// never held in memory (spec section 4.2). The caller deletes the
// file.
func (l *Library) downloadPlaylist(ctx context.Context, src Source) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, src.PlaylistURL, nil)
	if err != nil {
		return "", err
	}
	if src.UserAgent != "" {
		req.Header.Set("User-Agent", src.UserAgent)
	}
	// No client-wide timeout: a large playlist must not be cut off.
	client := httpcli.New(l.m3uOpts)
	resp, err := client.Do(ctx, req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("playlist request returned HTTP %d", resp.StatusCode)
	}
	f, err := os.CreateTemp(l.db.DataDir(), "vodka-refresh-*.tmp")
	if err != nil {
		return "", fmt.Errorf("create temporary playlist file: %w", err)
	}
	if _, err := io.Copy(f, resp.Body); err != nil {
		f.Close()
		os.Remove(f.Name())
		return "", err
	}
	if err := f.Close(); err != nil {
		os.Remove(f.Name())
		return "", err
	}
	return f.Name(), nil
}

// m3uWriter writes parsed entries into one transaction. The
// application-wide write lock is held for the whole transaction, so
// other writers queue up instead of failing with "database is locked"
// (code review item 1).
type m3uWriter struct {
	db       *store.DB
	ctx      context.Context
	source   int64
	tx       *sql.Tx
	itemStmt *sql.Stmt
	catStmt  *sql.Stmt
	cats     map[string]int64 // kind+":"+group name -> category id
	series   map[string]int64 // normalized show name -> series item id
	stored   int              // movies + episodes stored
	seriesCR int              // series rows created
	stats    map[string]any   // what the parser saw; written with the refresh
	unlock   func()           // the write lock, released by finish/abort
}

// m3uItemSQL upserts one item. M3U items carry no rating and no added
// date, so those columns stay NULL; season and episode are only set
// for episodes.
const m3uItemSQL = `INSERT INTO items
	(source_id, kind, external_key, parent_id, category_id, title,
	 search_title, sort_title, year, rating, added_at, season, episode,
	 extension, poster_url, stream_url, country, available)
	VALUES (?,?,?,?,?,?,?,?,?,NULL,NULL,?,?,?,?,?, ?,1)
	ON CONFLICT (source_id, kind, external_key) DO UPDATE SET
		parent_id=excluded.parent_id, category_id=excluded.category_id,
		title=excluded.title, search_title=excluded.search_title,
		sort_title=excluded.sort_title, year=excluded.year,
		season=excluded.season, episode=excluded.episode,
		extension=excluded.extension, poster_url=excluded.poster_url,
		stream_url=excluded.stream_url, country=excluded.country, available=1`

const m3uCatSQL = `INSERT INTO categories (source_id, kind, external_id, name)
	VALUES (?,?,?,?)
	ON CONFLICT (source_id, kind, external_id) DO UPDATE SET name=excluded.name`

func (w *m3uWriter) begin() error {
	w.unlock = w.db.WriteLock()
	tx, err := w.db.BeginTx(w.ctx, nil)
	if err != nil {
		w.abort()
		return err
	}
	w.tx = tx
	// Mark everything unavailable first; the upserts below restore the
	// items the playlist still lists. Nothing is ever deleted.
	if _, err := tx.Exec(`UPDATE items SET available=0
		WHERE source_id=? AND available=1`, w.source); err != nil {
		w.abort()
		return err
	}
	if w.itemStmt, err = tx.Prepare(m3uItemSQL); err != nil {
		w.abort()
		return err
	}
	if w.catStmt, err = tx.Prepare(m3uCatSQL); err != nil {
		w.abort()
		return err
	}
	return nil
}

func (w *m3uWriter) abort() {
	if w.tx != nil {
		w.tx.Rollback()
		w.tx = nil
	}
	if w.unlock != nil {
		w.unlock()
		w.unlock = nil
	}
}

// add stores one parsed entry. Live and unrecognized entries are
// skipped (they are counted by the parser).
func (w *m3uWriter) add(e m3u.Entry) error {
	switch e.Kind {
	case m3u.KindMovie:
		catID, err := w.category("movie", e.Category)
		if err != nil {
			return err
		}
		_, err = w.itemStmt.ExecContext(w.ctx, w.source, e.Kind, e.ExternalKey,
			nil, catID, e.Title, normalizeSearch(e.Title), normalizeSort(e.Title),
			nullIfZero(e.Year), nil, nil, nullIfEmpty(e.Extension),
			nullIfEmpty(e.PosterURL), e.URL, countryFromTitle(e.Title))
		if err != nil {
			return err
		}
		w.stored++
	case m3u.KindEpisode:
		// Episodes are grouped by show name into a series item; the
		// series is upserted with the first episode that needs it.
		// The series year comes from the show name (code review
		// item 28).
		year := e.ShowYear
		if year == 0 {
			year = e.Year
		}
		seriesID, err := w.seriesID(e.NormalizedShow, e.ShowName, e.Category, year)
		if err != nil {
			return err
		}
		catID, err := w.category("series", e.Category)
		if err != nil {
			return err
		}
		_, err = w.itemStmt.ExecContext(w.ctx, w.source, e.Kind, e.ExternalKey,
			seriesID, catID, e.Title, normalizeSearch(e.Title), normalizeSort(e.Title),
			nullIfZero(e.Year), e.Season, e.Episode, nullIfEmpty(e.Extension),
			nullIfEmpty(e.PosterURL), e.URL, countryFromTitle(e.Title))
		if err != nil {
			return err
		}
		w.stored++
	}
	return nil
}

// seriesID returns the item ID of the series for a show name,
// upserting it when it is first seen.
func (w *m3uWriter) seriesID(key, name, category string, year int) (int64, error) {
	if id, ok := w.series[key]; ok {
		return id, nil
	}
	catID, err := w.category("series", category)
	if err != nil {
		return 0, err
	}
	if _, err := w.itemStmt.ExecContext(w.ctx, w.source, "series", key,
		nil, catID, name, normalizeSearch(name), normalizeSort(name),
		nullIfZero(year), nil, nil, nil, nil, nil, ""); err != nil {
		return 0, err
	}
	var id int64
	if err := w.tx.QueryRowContext(w.ctx, `SELECT id FROM items
		WHERE source_id=? AND kind='series' AND external_key=?`,
		w.source, key).Scan(&id); err != nil {
		return 0, err
	}
	w.series[key] = id
	w.seriesCR++
	return id, nil
}

// category upserts a category and returns its ID. M3U playlists carry
// no category IDs, so the group name is the external ID.
func (w *m3uWriter) category(kind, name string) (any, error) {
	if name == "" {
		return nil, nil
	}
	cacheKey := kind + ":" + name
	if id, ok := w.cats[cacheKey]; ok {
		return id, nil
	}
	if _, err := w.catStmt.ExecContext(w.ctx, w.source, kind, name, name); err != nil {
		return nil, err
	}
	var id int64
	if err := w.tx.QueryRowContext(w.ctx, `SELECT id FROM categories
		WHERE source_id=? AND kind=? AND external_id=?`,
		w.source, kind, name).Scan(&id); err != nil {
		return nil, err
	}
	w.cats[cacheKey] = id
	return id, nil
}

// finish commits the transaction and records the refresh inside it:
// a completed refresh can never be reported as failed (code review
// item 16). When the playlist yielded no items although the library
// had items, the transaction is rolled back and ErrEmptyRefresh is
// returned, so the old library is kept (spec section 4.3).
func (w *m3uWriter) finish() (int, int, error) {
	if w.stored == 0 {
		var prior int
		if err := w.tx.QueryRow(`SELECT COUNT(*) FROM items
			WHERE source_id=?`, w.source).Scan(&prior); err != nil {
			w.abort()
			return 0, 0, err
		}
		if prior > 0 {
			w.abort()
			return 0, 0, fmt.Errorf("%w (%d items present)", ErrEmptyRefresh, prior)
		}
	}
	if _, err := w.tx.Exec(`UPDATE sources SET last_refresh_at=?, last_error=NULL, last_refresh_stats=? WHERE id=?`,
		time.Now().Unix(), string(w.statsJSON()), w.source); err != nil {
		w.abort()
		return 0, 0, err
	}
	if err := w.tx.Commit(); err != nil {
		w.abort()
		return 0, 0, err
	}
	w.tx = nil
	unlock := w.unlock
	w.unlock = nil
	unlock()
	return w.stored, w.seriesCR, nil
}

// statsJSON serializes what the parser saw. A writer without stats
// (none in production) records an empty object.
func (w *m3uWriter) statsJSON() []byte {
	if w.stats == nil {
		return []byte("{}")
	}
	b, err := json.Marshal(w.stats)
	if err != nil {
		return []byte("{}")
	}
	return b
}

func nullIfZero(v int) any {
	if v == 0 {
		return nil
	}
	return v
}

func nullIfEmpty(s string) any {
	if s == "" {
		return nil
	}
	return s
}
