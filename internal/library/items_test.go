package library

// Query tests for the library table (M4: "Every filter and sort has
// a query test, including empty values and stable paging"). The tests
// seed the database directly so every field of every item is known.

import (
	"io"
	"log/slog"
	"testing"
	"time"

	"vodka/internal/redact"
	"vodka/internal/store"
)

func newQueryEnv(t *testing.T) (*Library, *store.DB) {
	t.Helper()
	db, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	red := redact.New()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	l := New(db, red, log)

	unlock := db.WriteLock()
	if _, err := db.Exec(`INSERT INTO sources (id, name, kind, max_parallel) VALUES
		(1, 'One', 'xtream', 1), (2, 'Two', 'xtream', 1)`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO categories (id, source_id, kind, external_id, name) VALUES
		(1, 1, 'movie', 'c1', 'Action'), (2, 1, 'movie', 'c2', 'Comedy'),
		(3, 1, 'series', 'c3', 'Drama'), (4, 2, 'movie', 'c4', 'Other')`); err != nil {
		t.Fatal(err)
	}
	unlock()
	return l, db
}

// seedItem inserts one item with explicit fields.
func seedItem(t *testing.T, db *store.DB, id, sourceID int64, kind, key, title string,
	year int, hasYear bool, rating float64, hasRating bool, addedDaysAgo int, hasAdded bool,
	catID int64, hasCat bool, ext string, available int) {
	t.Helper()
	unlock := db.WriteLock()
	defer unlock()
	var (
		yearArg   any
		ratingArg any
		addedArg  any
		catArg    any
		extArg    any
	)
	if hasYear {
		yearArg = year
	}
	if hasRating {
		ratingArg = rating
	}
	if hasAdded {
		addedArg = time.Now().Unix() - int64(addedDaysAgo)*86400
	}
	if hasCat {
		catArg = catID
	}
	if ext != "" {
		extArg = ext
	}
	if _, err := db.Exec(`INSERT INTO items
		(id, source_id, kind, external_key, category_id, title,
		 search_title, sort_title, year, rating, added_at, extension, available)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		id, sourceID, kind, key, catArg, title,
		normalizeSearch(title), normalizeSort(title),
		yearArg, ratingArg, addedArg, extArg, available); err != nil {
		t.Fatal(err)
	}
}

func seedEpisode(t *testing.T, db *store.DB, id, parentID int64, title string) {
	t.Helper()
	unlock := db.WriteLock()
	defer unlock()
	if _, err := db.Exec(`INSERT INTO items
		(id, source_id, kind, external_key, parent_id, title, search_title, sort_title, season, episode, available)
		VALUES (?, 1, 'episode', ?, ?, ?, ?, ?, 1, ?, 1)`,
		id, title, parentID, title, normalizeSearch(title), normalizeSort(title), id); err != nil {
		t.Fatal(err)
	}
}

func seedJob(t *testing.T, db *store.DB, id, itemID int64, state string) {
	t.Helper()
	unlock := db.WriteLock()
	defer unlock()
	if _, err := db.Exec(`INSERT INTO jobs (id, item_id, source_id, title, state, position, relative_path, created_at)
		VALUES (?, ?, 1, 'j', ?, ?, 'x', 1)`, id, itemID, state, id); err != nil {
		t.Fatal(err)
	}
	if state == "completed" {
		if _, err := db.Exec(`UPDATE items SET downloaded_at=1 WHERE id=?`, itemID); err != nil {
			t.Fatal(err)
		}
	}
}

func mustQuery(t *testing.T, l *Library, q ItemQuery) ([]ItemRow, int) {
	t.Helper()
	items, total, err := l.QueryItems(q)
	if err != nil {
		t.Fatal(err)
	}
	return items, total
}

func titles(items []ItemRow) []string {
	out := make([]string, 0, len(items))
	for _, it := range items {
		out = append(out, it.Title)
	}
	return out
}

func eq(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func TestQuerySearch(t *testing.T) {
	l, db := newQueryEnv(t)
	seedItem(t, db, 1, 1, "movie", "k1", "The Quick Brown Fox", 2000, true, 0, false, 0, false, 0, false, "", 1)
	seedItem(t, db, 2, 1, "movie", "k2", "Café Déjà Vu", 2001, true, 0, false, 0, false, 0, false, "", 1)
	seedItem(t, db, 3, 1, "movie", "k3", "Unrelated Title", 2002, true, 0, false, 0, false, 0, false, "", 1)

	// Every word must match (AND), ignoring case.
	items, total := mustQuery(t, l, ItemQuery{Kind: "movie", Search: "QUICK fox"})
	if total != 1 || items[0].ID != 1 {
		t.Errorf("AND search: total %d, items %v", total, titles(items))
	}
	// One word missing: no match.
	if _, total := mustQuery(t, l, ItemQuery{Kind: "movie", Search: "quick panda"}); total != 0 {
		t.Errorf("one word missing: total %d, want 0", total)
	}
	// Accents are folded on both sides.
	if _, total := mustQuery(t, l, ItemQuery{Kind: "movie", Search: "cafe deja"}); total != 1 {
		t.Errorf("accent search: total %d, want 1", total)
	}
	if _, total := mustQuery(t, l, ItemQuery{Kind: "movie", Search: "CAFÉ"}); total != 1 {
		t.Errorf("accent search reversed: total %d, want 1", total)
	}
	// Empty search returns everything.
	if _, total := mustQuery(t, l, ItemQuery{Kind: "movie", Search: ""}); total != 3 {
		t.Errorf("empty search: total %d, want 3", total)
	}
}

func TestQuerySearchEscapesLIKE(t *testing.T) {
	l, db := newQueryEnv(t)
	seedItem(t, db, 1, 1, "movie", "k1", "100% Pure Horror", 2000, true, 0, false, 0, false, 0, false, "", 1)
	seedItem(t, db, 2, 1, "movie", "k2", "A_B Movie", 2000, true, 0, false, 0, false, 0, false, "", 1)
	seedItem(t, db, 3, 1, "movie", "k3", "Any other film", 2000, true, 0, false, 0, false, 0, false, "", 1)

	// "%" matches the literal percent sign, not every row.
	if _, total := mustQuery(t, l, ItemQuery{Kind: "movie", Search: "100%"}); total != 1 {
		t.Errorf("percent search: total %d, want 1", total)
	}
	// "_" matches the literal underscore, not any character.
	if _, total := mustQuery(t, l, ItemQuery{Kind: "movie", Search: "a_b"}); total != 1 {
		t.Errorf("underscore search: total %d, want 1", total)
	}
	// A bare wildcard must not match everything.
	if _, total := mustQuery(t, l, ItemQuery{Kind: "movie", Search: "%"}); total != 1 {
		t.Errorf("bare percent: total %d, want 1", total)
	}
}

func TestQueryFilters(t *testing.T) {
	l, db := newQueryEnv(t)
	seedItem(t, db, 1, 1, "movie", "k1", "Action Movie", 2000, true, 8.0, true, 3, true, 1, true, "mkv", 1)
	seedItem(t, db, 2, 1, "movie", "k2", "Old Comedy", 1985, true, 4.0, true, 40, true, 2, true, "mp4", 1)
	seedItem(t, db, 3, 2, "movie", "k3", "Recent Drama", 2024, true, 9.5, true, 2, true, 4, true, "avi", 1)
	seedItem(t, db, 4, 1, "movie", "k4", "No Metadata", 0, false, 0, false, 0, false, 0, false, "", 1)

	tests := []struct {
		name string
		q    ItemQuery
		want int
	}{
		{"source one", ItemQuery{Kind: "movie", SourceIDs: []int64{1}}, 3},
		{"source two", ItemQuery{Kind: "movie", SourceIDs: []int64{2}}, 1},
		{"sources one and two", ItemQuery{Kind: "movie", SourceIDs: []int64{1, 2}}, 4},
		{"category action", ItemQuery{Kind: "movie", CategoryIDs: []int64{1}}, 1},
		{"categories 1 and 2", ItemQuery{Kind: "movie", CategoryIDs: []int64{1, 2}}, 2},
		{"year from", ItemQuery{Kind: "movie", YearFrom: 2000}, 2},
		{"year to", ItemQuery{Kind: "movie", YearTo: 1999}, 1},
		{"year range", ItemQuery{Kind: "movie", YearFrom: 1990, YearTo: 2010}, 1},
		{"rating min 8", ItemQuery{Kind: "movie", HasRatingMin: true, RatingMin: 8}, 2},
		{"rating min 0 matches everything rated", ItemQuery{Kind: "movie", HasRatingMin: true, RatingMin: 0}, 3},
		{"added 7 days", ItemQuery{Kind: "movie", AddedDays: 7}, 2},
		{"added 30 days", ItemQuery{Kind: "movie", AddedDays: 30}, 2},
		{"added 90 days", ItemQuery{Kind: "movie", AddedDays: 90}, 3},
		{"extension mkv", ItemQuery{Kind: "movie", Extensions: []string{"mkv"}}, 1},
		{"extension mkv,mp4", ItemQuery{Kind: "movie", Extensions: []string{"mkv", "mp4"}}, 2},
		{"extension case-insensitive", ItemQuery{Kind: "movie", Extensions: []string{"MKV"}}, 1},
		{"kind series", ItemQuery{Kind: "series"}, 0},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, total := mustQuery(t, l, tc.q)
			if total != tc.want {
				t.Errorf("total = %d, want %d", total, tc.want)
			}
		})
	}

	// Empty values are ignored: an empty query has no filters.
	_, total := mustQuery(t, l, ItemQuery{Kind: "movie"})
	if total != 4 {
		t.Errorf("no filters: total %d, want 4", total)
	}
	// Filters combine.
	_, total = mustQuery(t, l, ItemQuery{Kind: "movie", SourceIDs: []int64{1}, YearFrom: 2000, HasRatingMin: true, RatingMin: 8})
	if total != 1 {
		t.Errorf("combined: total %d, want 1", total)
	}
}

func TestQueryStatusFilter(t *testing.T) {
	l, db := newQueryEnv(t)
	seedItem(t, db, 1, 1, "movie", "k1", "Untouched", 2000, true, 0, false, 0, false, 0, false, "", 1)
	seedItem(t, db, 2, 1, "movie", "k2", "Queued", 2000, true, 0, false, 0, false, 0, false, "", 1)
	seedItem(t, db, 3, 1, "movie", "k3", "Downloaded", 2000, true, 0, false, 0, false, 0, false, "", 1)
	seedItem(t, db, 4, 1, "movie", "k4", "Failed", 2000, true, 0, false, 0, false, 0, false, "", 1)
	seedJob(t, db, 1, 2, "queued")
	seedJob(t, db, 2, 3, "completed")
	seedJob(t, db, 3, 4, "failed")

	tests := []struct {
		status string
		want   []int64
	}{
		{"queued", []int64{2}},
		{"downloaded", []int64{3}},
		{"failed", []int64{4}},
		{"not_downloaded", []int64{1}},
		{"", []int64{3, 4, 2, 1}}, // default title sort: Downloaded, Failed, Queued, Untouched
	}
	for _, tc := range tests {
		t.Run("status "+tc.status, func(t *testing.T) {
			items, _ := mustQuery(t, l, ItemQuery{Kind: "movie", Status: tc.status})
			var ids []int64
			for _, it := range items {
				ids = append(ids, it.ID)
			}
			if !eq2(ids, tc.want) {
				t.Errorf("ids = %v, want %v", ids, tc.want)
			}
		})
	}
	// A downloading or paused job counts as queued.
	seedJob(t, db, 4, 1, "downloading")
	items, _ := mustQuery(t, l, ItemQuery{Kind: "movie", Status: "queued"})
	if len(items) != 2 {
		t.Errorf("queued with a downloading job: %d, want 2", len(items))
	}
	items, _ = mustQuery(t, l, ItemQuery{Kind: "movie", Status: "not_downloaded"})
	if len(items) != 0 {
		t.Errorf("not_downloaded with a downloading job: %d, want 0", len(items))
	}
}

func eq2(a []int64, b []int64) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func TestQuerySortAndPaging(t *testing.T) {
	l, db := newQueryEnv(t)
	// Titles with articles, missing values and equal values.
	seedItem(t, db, 1, 1, "movie", "k1", "The Matrix", 1999, true, 8.7, true, 10, true, 0, false, "", 1)
	seedItem(t, db, 2, 1, "movie", "k2", "Apple", 0, false, 0, false, 0, false, 0, false, "", 1)
	seedItem(t, db, 3, 1, "movie", "k3", "a Nightmare on Elm Street", 0, false, 9.0, true, 0, false, 0, false, "", 1)
	seedItem(t, db, 4, 1, "movie", "k4", "Zootopia", 2016, true, 0, false, 0, false, 0, false, "", 1)
	seedItem(t, db, 5, 1, "movie", "k5", "Another Equal Rating", 2016, true, 7.0, true, 0, false, 0, false, "", 1)
	seedItem(t, db, 6, 1, "movie", "k6", "Equal Rating Too", 2016, true, 7.0, true, 0, false, 0, false, "", 1)

	// Title sort: leading articles are ignored ("The Matrix" sorts
	// under M, "a Nightmare" under N), and items with no value go
	// last in both directions.
	items, total := mustQuery(t, l, ItemQuery{Kind: "movie", Sort: "title"})
	if total != 6 {
		t.Fatalf("total = %d", total)
	}
	want := []string{"Another Equal Rating", "Apple", "Equal Rating Too", "The Matrix", "a Nightmare on Elm Street", "Zootopia"}
	if !eq(titles(items), want) {
		t.Errorf("title asc = %v, want %v", titles(items), want)
	}
	items, _ = mustQuery(t, l, ItemQuery{Kind: "movie", Sort: "title", Desc: true})
	wantDesc := []string{"Zootopia", "a Nightmare on Elm Street", "The Matrix", "Equal Rating Too", "Apple", "Another Equal Rating"}
	if !eq(titles(items), wantDesc) {
		t.Errorf("title desc = %v, want %v", titles(items), wantDesc)
	}

	// Year sort with missing values: last in both directions.
	items, _ = mustQuery(t, l, ItemQuery{Kind: "movie", Sort: "year"})
	wantYears := []int{1999, 2016, 2016, 2016, 0, 0}
	var gotYears []int
	for _, it := range items {
		gotYears = append(gotYears, it.Year)
	}
	if !eqInts(gotYears, wantYears) {
		t.Errorf("year asc = %v, want %v", gotYears, wantYears)
	}
	items, _ = mustQuery(t, l, ItemQuery{Kind: "movie", Sort: "year", Desc: true})
	wantYearsDesc := []int{2016, 2016, 2016, 1999, 0, 0}
	gotYears = nil
	for _, it := range items {
		gotYears = append(gotYears, it.Year)
	}
	if !eqInts(gotYears, wantYearsDesc) {
		t.Errorf("year desc = %v, want %v", gotYears, wantYearsDesc)
	}

	// Rating sort, nulls last both ways.
	items, _ = mustQuery(t, l, ItemQuery{Kind: "movie", Sort: "rating"})
	if items[0].Rating != 7.0 || items[1].Rating != 7.0 || items[2].Rating != 8.7 || items[3].Rating != 9.0 {
		t.Errorf("rating asc order wrong: %v", ratings(items))
	}
	if items[4].HasRating || items[5].HasRating {
		t.Errorf("rated items must sort before unrated: %v", ratings(items))
	}
	items, _ = mustQuery(t, l, ItemQuery{Kind: "movie", Sort: "rating", Desc: true})
	if items[0].Rating != 9.0 || items[1].Rating != 8.7 || items[2].Rating != 7.0 {
		t.Errorf("rating desc order wrong: %v", ratings(items))
	}
	if items[4].HasRating || items[5].HasRating {
		t.Errorf("rated items must sort before unrated (desc): %v", ratings(items))
	}

	// Added sort: newest first when descending, nulls last.
	items, _ = mustQuery(t, l, ItemQuery{Kind: "movie", Sort: "added", Desc: true})
	if items[0].ID != 1 {
		t.Errorf("newest added first: got id %d", items[0].ID)
	}

	// Stable paging: pages 1..N cover every row exactly once, in
	// order, even with equal sort values (the ID breaks ties). The
	// title order above is ids 5, 2, 6, 1, 3, 4.
	wantOrder := []int64{5, 2, 6, 1, 3, 4}
	var all []int64
	for page := 1; page <= 3; page++ {
		items, _ := mustQuery(t, l, ItemQuery{Kind: "movie", Sort: "title", Page: page})
		for _, it := range items {
			all = append(all, it.ID)
		}
	}
	if !eq2(all, wantOrder) {
		t.Errorf("paged order = %v, want %v", all, wantOrder)
	}

	// Page beyond the end is empty but the total stays.
	items, total = mustQuery(t, l, ItemQuery{Kind: "movie", Sort: "title", Page: 99})
	if len(items) != 0 || total != 6 {
		t.Errorf("page 99: %d items, total %d", len(items), total)
	}
}

func ratings(items []ItemRow) []float64 {
	out := make([]float64, 0, len(items))
	for _, it := range items {
		out = append(out, it.Rating)
	}
	return out
}

func eqInts(a, b []int) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func TestQueryPagingMultiplePages(t *testing.T) {
	l, db := newQueryEnv(t)
	// 150 rows with identical sort values: the ID tie-breaker must
	// keep the order stable across the page boundary.
	for i := int64(1); i <= 150; i++ {
		seedItem(t, db, i, 1, "movie", keyOf(i), "Same Title", 0, false, 0, false, 0, false, 0, false, "", 1)
	}
	first, total := mustQuery(t, l, ItemQuery{Kind: "movie", Sort: "title", Page: 1})
	if total != 150 || len(first) != 100 {
		t.Fatalf("page 1: %d rows, total %d, want 100 of 150", len(first), total)
	}
	second, _ := mustQuery(t, l, ItemQuery{Kind: "movie", Sort: "title", Page: 2})
	if len(second) != 50 {
		t.Fatalf("page 2: %d rows, want 50", len(second))
	}
	var all []int64
	for _, it := range append(first, second...) {
		all = append(all, it.ID)
	}
	if !eq2(all, func() []int64 {
		out := make([]int64, 0, 150)
		for i := int64(1); i <= 150; i++ {
			out = append(out, i)
		}
		return out
	}()) {
		t.Error("pages do not cover every row exactly once in order")
	}
}

func TestQueryUnavailableHiddenByDefault(t *testing.T) {
	l, db := newQueryEnv(t)
	seedItem(t, db, 1, 1, "movie", "k1", "Available Film", 2000, true, 0, false, 0, false, 0, false, "", 1)
	seedItem(t, db, 2, 1, "movie", "k2", "Gone Film", 2000, true, 0, false, 0, false, 0, false, "", 0)

	items, total := mustQuery(t, l, ItemQuery{Kind: "movie"})
	if total != 1 || items[0].ID != 1 {
		t.Errorf("default: total %d, want only the available item", total)
	}
	items, total = mustQuery(t, l, ItemQuery{Kind: "movie", IncludeUnavailable: true})
	if total != 2 || len(items) != 2 {
		t.Errorf("include_unavailable: total %d, %d rows, want 2", total, len(items))
	}
	if items[1].Available {
		t.Errorf("second row should be marked unavailable")
	}
}

func TestQueryEpisodeKindAndParents(t *testing.T) {
	l, db := newQueryEnv(t)
	seedItem(t, db, 1, 1, "series", "s1", "Show One", 2010, true, 0, false, 0, false, 3, true, "", 1)
	seedEpisode(t, db, 11, 1, "Pilot")
	seedEpisode(t, db, 12, 1, "Second")

	// The series view shows series only; episodes are a separate
	// query (the episodes endpoint reads them by parent).
	if _, total := mustQuery(t, l, ItemQuery{Kind: "series"}); total != 1 {
		t.Errorf("series total = %d, want 1", total)
	}
	if _, total := mustQuery(t, l, ItemQuery{Kind: "episode"}); total != 2 {
		t.Errorf("episode total = %d, want 2", total)
	}
}

func TestItemIDs(t *testing.T) {
	l, db := newQueryEnv(t)
	for i := int64(1); i <= 5; i++ {
		seedItem(t, db, i, 1, "movie", keyOf(i), "Film Number", 2000, true, 0, false, 0, false, 0, false, "", 1)
	}
	seedItem(t, db, 6, 1, "movie", "k6", "Other", 2000, true, 0, false, 0, false, 0, false, "", 0)

	ids, total, err := l.ItemIDs(ItemQuery{Kind: "movie"})
	if err != nil {
		t.Fatal(err)
	}
	if total != 5 || len(ids) != 5 {
		t.Fatalf("total %d, ids %v", total, ids)
	}
	for i, id := range ids {
		if id != int64(i+1) {
			t.Fatalf("ids = %v, want 1..5", ids)
		}
	}
}

func keyOf(i int64) string {
	return "key" + string(rune('0'+i))
}
