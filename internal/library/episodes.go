package library

// On-demand episode loading for Xtream series (spec section 4.1):
// get_series_info is called only when the user opens a series or
// queues one; the result is cached for 24 hours with a manual reload.
// M3U series already carry their episodes from the refresh.

import (
	"context"
	"errors"
	"fmt"

	"vodka/internal/provider/xtream"
)

// episodeCacheTTL is the 24-hour cache for loaded episodes.
const episodeCacheTTL = 24 * 3600

// ErrInvalidKind reports an unusable item or category kind.
var ErrInvalidKind = errors.New("invalid kind")

// ErrNotSeries reports an episodes request for an item that is not a
// series.
var ErrNotSeries = errors.New("item is not a series")

// EpisodeRow is one episode of a series.
type EpisodeRow struct {
	ID        int64
	Title     string
	Season    int
	HasSeason bool
	Episode   int
	Extension string
}

// EpisodesResult is what GET /api/items/{id}/episodes returns.
type EpisodesResult struct {
	Series   ItemRow
	Plot     string
	Cached   bool // served from the 24-hour cache or from the M3U refresh
	Skipped  int  // malformed entries the panel sent (spec section 4.1)
	Episodes []EpisodeRow
}

// Episodes returns the episodes of one series. Xtream series are
// loaded from the panel when the cache is older than 24 hours or when
// reload is set; the episodes are stored as items so they keep their
// IDs and can be queued. M3U episodes come from the library.
func (l *Library) Episodes(ctx context.Context, itemID int64, reload bool) (*EpisodesResult, error) {
	series, err := l.GetItem(itemID)
	if err != nil {
		return nil, err
	}
	if series.Kind != "series" {
		return nil, ErrNotSeries
	}
	src, err := l.GetSource(series.SourceID)
	if err != nil {
		return nil, err
	}
	// F30: register this source's secrets before any panel error can leak them.
	l.registerSourceSecrets(src.Username, src.Password, src.PlaylistURL)

	fresh := series.LoadedAt > 0 &&
		series.LoadedAt >= nowUnix().Unix()-episodeCacheTTL

	switch src.Kind {
	case "m3u_url", "m3u_file":
		// Episodes arrived with the playlist refresh.
		return l.episodesResult(series, "", true, 0)
	case "xtream":
		if !reload && fresh {
			return l.episodesResult(series, "", true, 0)
		}
		client, err := xtream.NewClientWithOptions(src.BaseURL, src.Username, src.Password, src.UserAgent, l.apiOpts)
		if err != nil {
			return nil, err
		}
		info, err := client.SeriesInfo(ctx, series.ExternalKey)
		if err != nil {
			return nil, l.refreshFailed(series.SourceID, err)
		}
		if err := l.storeEpisodes(src.ID, itemID, info); err != nil {
			return nil, err
		}
		return l.episodesResult(series, info.Plot, false, info.Skipped)
	default:
		return nil, fmt.Errorf("unsupported source kind %q", src.Kind)
	}
}

// storeEpisodes upserts the episodes of one series in one
// transaction and marks the series' episodes as loaded now.
func (l *Library) storeEpisodes(sourceID, seriesID int64, info *xtream.SeriesInfo) error {
	unlock := l.db.WriteLock()
	defer unlock()
	tx, err := l.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, ep := range info.Episodes {
		if ep.ID == "" {
			continue // nothing to key on across loads
		}
		title := ep.Title
		if title == "" {
			title = fmt.Sprintf("Episode %d", ep.EpisodeNum)
		}
		season, episode := any(nil), any(nil)
		if ep.Season > 0 {
			season = ep.Season
		}
		if ep.EpisodeNum > 0 {
			episode = ep.EpisodeNum
		}
		ext := any(nil)
		if ep.Extension != "" {
			ext = ep.Extension
		}
		if _, err := tx.Exec(`INSERT INTO items
			(source_id, kind, external_key, parent_id, title,
			 search_title, sort_title, season, episode, extension, country, available)
			VALUES (?, 'episode', ?, ?, ?, ?, ?, ?, ?, ?, ?, 1)
			ON CONFLICT (source_id, kind, external_key) DO UPDATE SET
				parent_id=excluded.parent_id, title=excluded.title,
				search_title=excluded.search_title, sort_title=excluded.sort_title,
				season=excluded.season, episode=excluded.episode,
				extension=excluded.extension, country=excluded.country, available=1`,
			sourceID, ep.ID, seriesID, title,
			normalizeSearch(title), normalizeSort(title),
			season, episode, ext, countryFromTitle(title)); err != nil {
			return err
		}
	}
	// The load just happened; the cache clock starts now, even when
	// the panel returned nothing.
	if _, err := tx.Exec(`UPDATE items SET episodes_loaded_at=? WHERE id=?`,
		nowUnix().Unix(), seriesID); err != nil {
		return err
	}
	return tx.Commit()
}

// episodesResult reads the stored episodes of a series and builds the
// response.
func (l *Library) episodesResult(series ItemRow, plot string, cached bool, skipped int) (*EpisodesResult, error) {
	rows, err := l.db.Query(`SELECT id, title, season, episode,
		COALESCE(extension,'')
		FROM items
		WHERE parent_id=? AND kind='episode'
		ORDER BY season IS NULL, season, episode, id`, series.ID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	res := &EpisodesResult{Series: series, Plot: plot, Cached: cached, Skipped: skipped}
	for rows.Next() {
		var (
			e       EpisodeRow
			season  *int
			episode *int
		)
		if err := rows.Scan(&e.ID, &e.Title, &season, &episode, &e.Extension); err != nil {
			return nil, err
		}
		e.HasSeason = season != nil
		if season != nil {
			e.Season = *season
		}
		if episode != nil {
			e.Episode = *episode
		}
		res.Episodes = append(res.Episodes, e)
	}
	return res, rows.Err()
}
