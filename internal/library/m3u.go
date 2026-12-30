package library

// M3U refreshing (spec sections 4.2 and 4.3). The playlist is
// streamed line by line and written into the store in one
// transaction; it is never held in memory as a whole, so playlists of
// 100 MB and more import with a small heap.

import (
	"context"
	"database/sql"
	"fmt"
	"io"
	"net/http"
	"time"

	"vodka/internal/provider/m3u"
	"vodka/internal/store"
)

// refreshM3U fetches the source's playlist and writes movies,
// episodes and their series in one transaction. Live and unrecognized
// entries are counted and skipped. On any failure the old library is
// kept and the error is stored redacted on the source.
func (l *Library) refreshM3U(ctx context.Context, src Source) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, src.PlaylistURL, nil)
	if err != nil {
		return l.refreshFailed(src.ID, err)
	}
	if src.UserAgent != "" {
		req.Header.Set("User-Agent", src.UserAgent)
	}
	// No client-wide timeout: a large playlist must not be cut off.
	resp, err := (&http.Client{}).Do(req)
	if err != nil {
		return l.refreshFailed(src.ID, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return l.refreshFailed(src.ID, fmt.Errorf("playlist request returned HTTP %d", resp.StatusCode))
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

	parser := m3u.New(resp.Body)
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

	stored, err := w.finish()
	if err != nil {
		return l.refreshFailed(src.ID, err)
	}
	l.log.Info("refresh finished", "source_id", src.ID,
		"movies", parser.Stats.Movies, "episodes", parser.Stats.Episodes,
		"live_skipped", parser.Stats.LiveSkipped,
		"unrecognized_skipped", parser.Stats.UnrecognizedSkipped,
		"stored", stored)
	return nil
}

// m3uWriter writes parsed entries into one transaction.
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
}

// m3uItemSQL upserts one item. M3U items carry no rating and no added
// date, so those columns stay NULL; season and episode are only set
// for episodes.
const m3uItemSQL = `INSERT INTO items
	(source_id, kind, external_key, parent_id, category_id, title,
	 search_title, sort_title, year, rating, added_at, season, episode,
	 extension, poster_url, stream_url, available)
	VALUES (?,?,?,?,?,?,?,?,?,NULL,NULL,?,?,?,?,?,1)
	ON CONFLICT (source_id, kind, external_key) DO UPDATE SET
		parent_id=excluded.parent_id, category_id=excluded.category_id,
		title=excluded.title, search_title=excluded.search_title,
		sort_title=excluded.sort_title, year=excluded.year,
		season=excluded.season, episode=excluded.episode,
		extension=excluded.extension, poster_url=excluded.poster_url,
		stream_url=excluded.stream_url, available=1`

const m3uCatSQL = `INSERT INTO categories (source_id, kind, external_id, name)
	VALUES (?,?,?,?)
	ON CONFLICT (source_id, kind, external_id) DO UPDATE SET name=excluded.name`

func (w *m3uWriter) begin() error {
	tx, err := w.db.BeginTx(w.ctx, nil)
	if err != nil {
		return err
	}
	w.tx = tx
	// Mark everything unavailable first; the upserts below restore the
	// items the playlist still lists. Nothing is ever deleted.
	if _, err := tx.Exec(`UPDATE items SET available=0
		WHERE source_id=? AND available=1`, w.source); err != nil {
		tx.Rollback()
		return err
	}
	if w.itemStmt, err = tx.Prepare(m3uItemSQL); err != nil {
		tx.Rollback()
		return err
	}
	if w.catStmt, err = tx.Prepare(m3uCatSQL); err != nil {
		tx.Rollback()
		return err
	}
	return nil
}

func (w *m3uWriter) abort() {
	if w.tx != nil {
		w.tx.Rollback()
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
			nullIfEmpty(e.PosterURL), e.URL)
		if err != nil {
			return err
		}
		w.stored++
	case m3u.KindEpisode:
		// Episodes are grouped by show name into a series item; the
		// series is upserted with the first episode that needs it.
		seriesID, err := w.seriesID(e.NormalizedShow, e.ShowName, e.Category)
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
			nullIfEmpty(e.PosterURL), e.URL)
		if err != nil {
			return err
		}
		w.stored++
	}
	return nil
}

// seriesID returns the item ID of the series for a show name,
// upserting it when it is first seen.
func (w *m3uWriter) seriesID(key, name, category string) (int64, error) {
	if id, ok := w.series[key]; ok {
		return id, nil
	}
	catID, err := w.category("series", category)
	if err != nil {
		return 0, err
	}
	if _, err := w.itemStmt.ExecContext(w.ctx, w.source, "series", key,
		nil, catID, name, normalizeSearch(name), normalizeSort(name),
		nil, nil, nil, nil, nil, nil); err != nil {
		return 0, err
	}
	var id int64
	if err := w.tx.QueryRowContext(w.ctx, `SELECT id FROM items
		WHERE source_id=? AND kind='series' AND external_key=?`,
		w.source, key).Scan(&id); err != nil {
		return 0, err
	}
	w.series[key] = id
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

// finish commits the transaction and records the refresh. When the
// playlist yielded no items although the library had items, the
// transaction is rolled back and ErrEmptyRefresh is returned, so the
// old library is kept (spec section 4.3).
func (w *m3uWriter) finish() (int, error) {
	if w.stored == 0 {
		var prior int
		if err := w.tx.QueryRow(`SELECT COUNT(*) FROM items
			WHERE source_id=?`, w.source).Scan(&prior); err != nil {
			w.abort()
			return 0, err
		}
		if prior > 0 {
			w.abort()
			return 0, fmt.Errorf("%w (%d items present)", ErrEmptyRefresh, prior)
		}
	}
	if err := w.tx.Commit(); err != nil {
		w.abort()
		return 0, err
	}
	if _, err := w.db.Exec(`UPDATE sources SET last_refresh_at=?, last_error=NULL WHERE id=?`,
		time.Now().Unix(), w.source); err != nil {
		return w.stored, err
	}
	return w.stored, nil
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
