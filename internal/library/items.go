package library

// Server-side item queries for the library table (spec section 5).
// Every filter, sort and page runs in SQL; the browser never receives
// the full library. Items with no value sort last in both directions
// and the item ID breaks ties, so paging is stable.

import (
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

// PageSize is the number of rows per page (spec section 5).
const PageSize = 100

// ItemQuery describes one search, filter, sort and page request.
// Zero values mean "no filter"; the API layer validates the raw
// parameters and fills this in.
type ItemQuery struct {
	Kind               string // movie, series or episode
	Search             string // every word must match (AND)
	SourceIDs          []int64
	CategoryIDs        []int64
	YearFrom           int
	YearTo             int
	RatingMin          float64
	HasRatingMin       bool // rating_min was given (0 is a value)
	AddedDays          int  // 7, 30 or 90; 0 means any time
	Extensions         []string
	Countries          []string // uppercase two-letter codes, e.g. US, DE
	Status             string   // "", not_downloaded, queued, downloaded, failed
	IncludeUnavailable bool
	Sort               string // title, added, year or rating (default title)
	Desc               bool
	Page               int // 1-based (default 1)
}

// ItemRow is one library item as the interface sees it. Stream URLs
// and external keys are deliberately absent: the interface must never
// learn provider URLs (spec sections 8 and 9).
type ItemRow struct {
	ID         int64
	SourceID   int64
	Kind       string
	ParentID   int64 // 0 = none
	CategoryID int64 // 0 = none
	Title      string
	Year       int
	HasYear    bool
	Rating     float64
	HasRating  bool
	AddedAt    int64
	HasAdded   bool
	Season     int
	HasSeason  bool
	Episode    int
	HasEpisode bool
	Extension  string
	Country    string
	HasPoster  bool
	Available  bool
	LoadedAt   int64 // episodes_loaded_at
	// ExternalKey is filled by GetItem only; QueryItems never
	// exposes it. It is needed internally to build provider requests
	// and must never be serialized (spec sections 8 and 9).
	ExternalKey string
}

// sortColumns maps the sort names to their SQL column.
var sortColumns = map[string]string{
	"title":  "items.sort_title",
	"added":  "items.added_at",
	"year":   "items.year",
	"rating": "items.rating",
}

// statusJobs lists the job states behind a status filter value.
var statusJobs = map[string][]string{
	"queued":         {"queued", "downloading", "paused"},
	"downloaded":     {"completed"},
	"failed":         {"failed"},
	"not_downloaded": {"queued", "downloading", "paused", "completed", "failed"},
}

// ErrItemNotFound is returned for unknown item IDs.
var ErrItemNotFound = errors.New("item not found")

// buildWhere assembles the shared WHERE clause. The caller appends
// ORDER BY, LIMIT and OFFSET for the row query; the count query uses
// only the WHERE part.
func (q ItemQuery) buildWhere() (string, []any) {
	var conds []string
	var args []any
	conds = append(conds, "items.kind=?")
	args = append(args, q.Kind)
	if !q.IncludeUnavailable {
		conds = append(conds, "items.available=1")
	}
	// Search: every word must be contained in search_title. The
	// column is normalized (lowercase, accents folded) at refresh
	// time, so the words are normalized the same way (spec section
	// 5). LIKE metacharacters are escaped.
	for _, word := range strings.Fields(q.Search) {
		w := normalizeSearch(word)
		if w == "" {
			continue
		}
		conds = append(conds, `items.search_title LIKE ? ESCAPE '\'`)
		args = append(args, "%"+likeEscape(w)+"%")
	}
	if len(q.SourceIDs) > 0 {
		conds = append(conds, "items.source_id IN ("+placeholders(len(q.SourceIDs))+")")
		for _, id := range q.SourceIDs {
			args = append(args, id)
		}
	}
	if len(q.CategoryIDs) > 0 {
		conds = append(conds, "items.category_id IN ("+placeholders(len(q.CategoryIDs))+")")
		for _, id := range q.CategoryIDs {
			args = append(args, id)
		}
	}
	if q.YearFrom > 0 {
		conds = append(conds, "items.year>=?")
		args = append(args, q.YearFrom)
	}
	if q.YearTo > 0 {
		conds = append(conds, "items.year<=?")
		args = append(args, q.YearTo)
	}
	if q.HasRatingMin {
		conds = append(conds, "items.rating>=?")
		args = append(args, q.RatingMin)
	}
	if q.AddedDays > 0 {
		conds = append(conds, "items.added_at>=?")
		args = append(args, time.Now().Unix()-int64(q.AddedDays)*86400)
	}
	if len(q.Countries) > 0 {
		conds = append(conds, "items.country IN ("+placeholders(len(q.Countries))+")")
		for _, c := range q.Countries {
			args = append(args, strings.ToUpper(c))
		}
	}
	if len(q.Extensions) > 0 {
		conds = append(conds, "items.extension IN ("+placeholders(len(q.Extensions))+")")
		for _, e := range q.Extensions {
			args = append(args, strings.ToLower(e))
		}
	}
	if q.Status == "downloaded" {
		conds = append(conds, "items.downloaded_at IS NOT NULL")
	} else if q.Status == "not_downloaded" {
		conds = append(conds, "items.downloaded_at IS NULL")
		conds = append(conds, "NOT EXISTS (SELECT 1 FROM jobs j WHERE j.item_id=items.id AND j.state IN ('queued','downloading','paused','failed'))")
	} else if states, ok := statusJobs[q.Status]; ok {
		verb := "EXISTS"
		if q.Status == "not_downloaded" {
			verb = "NOT EXISTS"
		}
		conds = append(conds, fmt.Sprintf("%s (SELECT 1 FROM jobs j WHERE j.item_id=items.id AND j.state IN (%s))",
			verb, placeholders(len(states))))
		for _, s := range states {
			args = append(args, s)
		}
	}
	return strings.Join(conds, " AND "), args
}

// QueryItems returns one page of items and the total number of
// matches. The sort column and the item ID (ascending, always) make
// the order total, so paging never repeats or drops a row.
func (l *Library) QueryItems(q ItemQuery) ([]ItemRow, int, error) {
	if q.Kind == "" {
		return nil, 0, errors.New("item query needs a kind")
	}
	sortCol, ok := sortColumns[q.Sort]
	if !ok {
		sortCol = sortColumns["title"]
	}
	dir := "ASC"
	if q.Desc {
		dir = "DESC"
	}
	if q.Page < 1 {
		q.Page = 1
	}

	where, args := q.buildWhere()

	var total int
	countSQL := "SELECT COUNT(*) FROM items WHERE " + where
	if err := l.db.QueryRow(countSQL, args...).Scan(&total); err != nil {
		return nil, 0, err
	}

	// Items with no value go last in both directions: the null flag
	// sorts before the value in every direction. The ID breaks ties.
	// sort_title is NOT NULL, so it needs no null flag and can use
	// its index directly.
	orderSQL := fmt.Sprintf("ORDER BY (%s IS NULL), %s %s, items.id ASC", sortCol, sortCol, dir)
	if sortCol == "items.sort_title" {
		orderSQL = fmt.Sprintf("ORDER BY %s %s, items.id ASC", sortCol, dir)
	}
	limit := PageSize
	offset := (q.Page - 1) * PageSize
	rows, err := l.db.Query(`SELECT items.id, items.source_id, items.kind,
		COALESCE(items.parent_id,0), COALESCE(items.category_id,0), items.title,
		items.year, items.rating, items.added_at, items.season, items.episode,
		items.extension, items.poster_url, items.available,
		COALESCE(items.episodes_loaded_at,0), COALESCE(items.country,'')
		FROM items WHERE `+where+" "+orderSQL+` LIMIT ? OFFSET ?`,
		append(append([]any{}, args...), limit, offset)...)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	var out []ItemRow
	for rows.Next() {
		var (
			r       ItemRow
			year    *int
			rating  *float64
			added   *int64
			season  *int
			episode *int
			ext     *string
			poster  *string
			avail   int
		)
		if err := rows.Scan(&r.ID, &r.SourceID, &r.Kind, &r.ParentID, &r.CategoryID,
			&r.Title, &year, &rating, &added, &season, &episode, &ext, &poster, &avail, &r.LoadedAt, &r.Country); err != nil {
			return nil, 0, err
		}
		r.HasYear, r.Year = year != nil, intOr(year)
		r.HasRating, r.Rating = rating != nil, floatOr(rating)
		r.HasAdded, r.AddedAt = added != nil, int64Or(added)
		r.HasSeason, r.Season = season != nil, intOr(season)
		r.HasEpisode, r.Episode = episode != nil, intOr(episode)
		r.Extension = strOr(ext)
		r.HasPoster = poster != nil && *poster != ""
		r.Available = avail == 1
		out = append(out, r)
	}
	return out, total, rows.Err()
}

// ItemIDs returns the IDs of every item matching the query (the
// "select all N matching" flow, spec section 5). Paging does not
// apply.
func (l *Library) ItemIDs(q ItemQuery) ([]int64, int, error) {
	if q.Kind == "" {
		return nil, 0, errors.New("item query needs a kind")
	}
	where, args := q.buildWhere()
	var total int
	if err := l.db.QueryRow("SELECT COUNT(*) FROM items WHERE "+where, args...).Scan(&total); err != nil {
		return nil, 0, err
	}
	rows, err := l.db.Query("SELECT items.id FROM items WHERE "+where+" ORDER BY items.id", args...)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	var out []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, 0, err
		}
		out = append(out, id)
	}
	return out, total, rows.Err()
}

// GetItem returns one item row by ID, including its external key
// (needed internally to build provider requests; never serialized).
func (l *Library) GetItem(id int64) (ItemRow, error) {
	var (
		r       ItemRow
		year    *int
		rating  *float64
		added   *int64
		season  *int
		episode *int
		ext     *string
		poster  *string
		avail   int
	)
	err := l.db.QueryRow(`SELECT id, source_id, kind,
		COALESCE(parent_id,0), COALESCE(category_id,0), title,
		year, rating, added_at, season, episode,
		extension, poster_url, available, COALESCE(episodes_loaded_at,0), external_key, COALESCE(country,'')
		FROM items WHERE id=?`, id).
		Scan(&r.ID, &r.SourceID, &r.Kind, &r.ParentID, &r.CategoryID, &r.Title,
			&year, &rating, &added, &season, &episode, &ext, &poster, &avail, &r.LoadedAt, &r.ExternalKey, &r.Country)
	if errors.Is(err, sql.ErrNoRows) {
		return ItemRow{}, ErrItemNotFound
	}
	if err != nil {
		return ItemRow{}, err
	}
	r.HasYear, r.Year = year != nil, intOr(year)
	r.HasRating, r.Rating = rating != nil, floatOr(rating)
	r.HasAdded, r.AddedAt = added != nil, int64Or(added)
	r.HasSeason, r.Season = season != nil, intOr(season)
	r.HasEpisode, r.Episode = episode != nil, intOr(episode)
	r.Extension = strOr(ext)
	r.HasPoster = poster != nil && *poster != ""
	r.Available = avail == 1
	return r, nil
}

// likeEscape escapes the LIKE metacharacters for use with
// ESCAPE '\'.
func likeEscape(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		switch r {
		case '\\', '%', '_':
			b.WriteByte('\\')
		}
		b.WriteRune(r)
	}
	return b.String()
}

func placeholders(n int) string {
	return strings.TrimSuffix(strings.Repeat("?,", n), ",")
}

func intOr(p *int) int {
	if p == nil {
		return 0
	}
	return *p
}

func floatOr(p *float64) float64 {
	if p == nil {
		return 0
	}
	return *p
}

func int64Or(p *int64) int64 {
	if p == nil {
		return 0
	}
	return *p
}

func strOr(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}
