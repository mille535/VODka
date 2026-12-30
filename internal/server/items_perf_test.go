package server_test

// M4 check: "With 200,000 movies, /api/items responds in under 300 ms
// for search, filter and sort; record the measured times in
// PROGRESS.md." The items are seeded directly into the database; the
// queries then go through the full HTTP stack.

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

const perfMovies = 200000

// seedPerfLibrary inserts 200,000 movies with a spread of years,
// ratings, added dates, extensions and categories, plus some NULLs
// for every optional field.
func seedPerfLibrary(t *testing.T, e *apiEnv) {
	t.Helper()
	unlock := e.db.WriteLock()
	defer unlock()
	tx, err := e.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`INSERT INTO sources (id, name, kind, max_parallel) VALUES (1, 'Perf', 'xtream', 1)`); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 8; i++ {
		if _, err := tx.Exec(`INSERT INTO categories (id, source_id, kind, external_id, name) VALUES (?, 1, 'movie', ?, ?)`,
			100+i, fmt.Sprintf("pc%d", i), fmt.Sprintf("Category %d", i)); err != nil {
			t.Fatal(err)
		}
	}
	stmt, err := tx.Prepare(`INSERT INTO items
		(id, source_id, kind, external_key, category_id, title, search_title, sort_title,
		 year, rating, added_at, extension, available)
		VALUES (?,?, 'movie', ?, ?, ?, ?, ?, ?, ?, ?, ?, 1)`)
	if err != nil {
		t.Fatal(err)
	}
	defer stmt.Close()
	now := time.Now().Unix()
	words := []string{"Alpha", "Beta", "Gamma", "Delta"}
	exts := []string{"mkv", "mp4", "avi"}
	for i := 1; i <= perfMovies; i++ {
		title := fmt.Sprintf("Film %06d %s", i, words[i%len(words)])
		var year, rating, added, cat any
		if i%10 != 0 { // every tenth movie has no year
			year = 1980 + i%46
		}
		if i%7 != 0 { // every seventh movie has no rating
			rating = 3.0 + float64(i%70)/10.0
		}
		if i%11 != 0 { // every eleventh movie has no added date
			if i%50 == 0 {
				added = now - 3600 // a few thousand land in the last 7 days
			} else {
				added = now - int64(i%365)*86400
			}
		}
		cat = 100 + i%8
		if _, err := stmt.Exec(int64(i), 1, fmt.Sprintf("perf%d", i), cat, title,
			fmt.Sprintf("film %06d %s", i, strings.ToLower(words[i%len(words)])),
			strings.ToLower(title), year, rating, added, exts[i%3]); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
}

func TestItemsAPIPerformance200k(t *testing.T) {
	if testing.Short() {
		t.Skip("performance test")
	}
	e := newAPI(t)
	seedStart := time.Now()
	seedPerfLibrary(t, e)
	t.Logf("seeded %d movies in %v", perfMovies, time.Since(seedStart).Round(time.Millisecond))

	const runs = 3
	const limit = 300 * time.Millisecond

	queries := []struct {
		name string
		path string
	}{
		{"page 1, sort title", "/api/items?kind=movie"},
		{"page 1000, sort title", "/api/items?kind=movie&page=1000"},
		{"search alpha", "/api/items?kind=movie&q=alpha"},
		{"search alpha film (two words)", "/api/items?kind=movie&q=alpha%20film"},
		{"search film 000123", "/api/items?kind=movie&q=film%20000123"},
		{"year 2000-2010", "/api/items?kind=movie&yfrom=2000&yto=2010"},
		{"rating min 7, sort rating desc", "/api/items?kind=movie&rmin=7&sort=rating&order=desc"},
		{"added last 7 days", "/api/items?kind=movie&added=7"},
		{"status not_downloaded", "/api/items?kind=movie&status=not_downloaded"},
		{"extension mkv, sort added desc", "/api/items?kind=movie&ext=mkv&sort=added&order=desc"},
		{"category filter", "/api/items?kind=movie&cat=103"},
		{"select all matching ids", "/api/items?kind=movie&q=alpha&ids=1"},
	}

	var report []string
	for _, q := range queries {
		var times []time.Duration
		for i := 0; i < runs; i++ {
			start := time.Now()
			resp, err := e.http.Client().Get(e.http.URL + q.path)
			if err != nil {
				t.Fatal(err)
			}
			resp.Body.Close()
			if resp.StatusCode != 200 {
				t.Fatalf("%s: status %d", q.name, resp.StatusCode)
			}
			times = append(times, time.Since(start))
		}
		var max, total time.Duration
		for _, d := range times {
			max = maxDur(max, d)
			total += d
		}
		avg := total / runs
		report = append(report, fmt.Sprintf("%-36s avg %6v  max %6v", q.name, avg.Round(time.Millisecond), max.Round(time.Millisecond)))
		if max >= limit {
			t.Errorf("%s: max %v exceeds %v (runs: %v)", q.name, max, limit, times)
		}
	}
	t.Logf("measured times (%d movies):\n%s", perfMovies, strings.Join(report, "\n"))

	// Sanity: the library really holds 200,000 movies.
	var count int
	e.db.QueryRow("SELECT COUNT(*) FROM items WHERE kind='movie'").Scan(&count)
	if count != perfMovies {
		t.Fatalf("seeded %d movies, want %d", count, perfMovies)
	}
}

func maxDur(a, b time.Duration) time.Duration {
	if a > b {
		return a
	}
	return b
}
