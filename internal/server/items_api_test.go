package server_test

// M4 API tests: the library table endpoints (search, filter, sort,
// page), categories, on-demand episodes, the poster proxy and the
// read-only job list.

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"vodka/internal/fakeprovider"
	"vodka/internal/library"
)

// seed inserts rows directly so every field is known.
func seed(t *testing.T, e *apiEnv, stmt string, args ...any) {
	t.Helper()
	unlock := e.db.WriteLock()
	defer unlock()
	if _, err := e.db.Exec(stmt, args...); err != nil {
		t.Fatal(err)
	}
}

func seedItem(t *testing.T, e *apiEnv, id int64, sourceID int64, kind, key, title string, extra map[string]any) {
	t.Helper()
	seed(t, e, `INSERT INTO items (id, source_id, kind, external_key, title, search_title, sort_title, available)
		VALUES (?,?,?,?,?,?,?,1)`, id, sourceID, kind, key, title,
		strings.ToLower(title), strings.ToLower(title))
	for k, v := range extra {
		seed(t, e, "UPDATE items SET "+k+"=? WHERE id=?", v, id)
	}
}

func get(t *testing.T, e *apiEnv, path string) (int, map[string]any, string) {
	t.Helper()
	req, _ := http.NewRequest("GET", e.http.URL+path, nil)
	req.Header.Set("X-VODka", "1")
	resp, err := e.http.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var buf bytes.Buffer
	buf.ReadFrom(resp.Body)
	var out map[string]any
	json.Unmarshal(buf.Bytes(), &out) // errors are ignored: bodies may be binary
	return resp.StatusCode, out, buf.String()
}

func TestItemsAPIQueryAndShape(t *testing.T) {
	e := newAPI(t)
	seed(t, e, `INSERT INTO sources (id, name, kind, max_parallel) VALUES (1, 'S', 'xtream', 1)`)
	seed(t, e, `INSERT INTO categories (id, source_id, kind, external_id, name) VALUES (5, 1, 'movie', 'c5', 'Films')`)
	seedItem(t, e, 10, 1, "movie", "k1", "Alpha Film", map[string]any{
		"year": 2001, "rating": 7.5, "added_at": 1600000000, "extension": "mkv",
		"category_id": 5, "poster_url": "http://fake.example/p.jpg",
		"stream_url": "http://secret.example/movie/u/p/1.mkv",
	})
	seedItem(t, e, 11, 1, "movie", "k2", "Beta Film", map[string]any{"year": 2020})

	status, body, raw := get(t, e, "/api/items?kind=movie")
	if status != 200 {
		t.Fatalf("status %d: %s", status, raw)
	}
	if body["total"].(float64) != 2 {
		t.Errorf("total = %v", body["total"])
	}
	if body["page_size"].(float64) != 100 {
		t.Errorf("page_size = %v", body["page_size"])
	}
	// No stream URL, poster URL or external key in the response.
	for _, forbidden := range []string{"stream_url", "poster_url", "external_key", "secret.example", "fake.example/p.jpg"} {
		if strings.Contains(raw, forbidden) {
			t.Errorf("response leaks %q: %s", forbidden, raw)
		}
	}
	items := body["items"].([]any)
	first := items[0].(map[string]any)
	if first["poster"] != true {
		t.Errorf("poster flag = %v", first["poster"])
	}
	if first["year"] != float64(2001) || first["rating"] != 7.5 {
		t.Errorf("item = %v", first)
	}
	if _, ok := first["added_at"]; !ok {
		t.Errorf("added_at missing: %v", first)
	}

	// Search and filter through the URL.
	status, body, _ = get(t, e, "/api/items?kind=movie&q=alpha")
	if status != 200 || body["total"].(float64) != 1 {
		t.Errorf("search: %d %v", status, body)
	}
	status, body, _ = get(t, e, "/api/items?kind=movie&yfrom=2010")
	if status != 200 || body["total"].(float64) != 1 {
		t.Errorf("year filter: %d %v", status, body)
	}
	status, body, _ = get(t, e, "/api/items?kind=movie&cat=5")
	if status != 200 || body["total"].(float64) != 1 {
		t.Errorf("category filter: %d %v", status, body)
	}
	status, body, _ = get(t, e, "/api/items?kind=movie&src=1&status=any&sort=year&order=desc")
	if status != 200 {
		t.Errorf("combined: %d", status)
	}
	items = body["items"].([]any)
	if items[0].(map[string]any)["id"] != float64(11) {
		t.Errorf("year desc should put 2020 first: %v", items[0])
	}

	// ids=1 mode returns only the matching IDs.
	status, body, _ = get(t, e, "/api/items?kind=movie&ids=1&q=beta")
	if status != 200 {
		t.Fatalf("ids mode: %d", status)
	}
	ids := body["ids"].([]any)
	if len(ids) != 1 || ids[0].(float64) != 11 {
		t.Errorf("ids = %v", body["ids"])
	}
	if _, ok := body["items"]; ok {
		t.Error("ids mode returned items too")
	}
}

func TestItemsAPIValidation(t *testing.T) {
	e := newAPI(t)
	bad := []string{
		"kind=bogus",
		"sort=bogus",
		"order=bogus",
		"rmin=11",
		"rmin=-1",
		"rmin=abc",
		"added=15",
		"added=abc",
		"yfrom=abc",
		"page=-1",
		"page=abc",
		"src=abc",
		"src=0",
		"cat=abc",
		"ext=toolongext",
		"status=bogus",
	}
	for _, q := range bad {
		// kind is optional (it defaults to movie), so the bad
		// parameter is the whole query string.
		status, _, raw := get(t, e, "/api/items?"+q)
		if status != 400 {
			t.Errorf("%s: status %d, want 400: %s", q, status, raw)
		}
		if !strings.Contains(raw, `"error"`) {
			t.Errorf("%s: no error envelope: %s", q, raw)
		}
	}
	// Valid edge values are accepted.
	for _, q := range []string{"kind=movie&rmin=0", "kind=movie&rmin=10", "kind=movie&added=any", "kind=movie&status=any", "kind=movie&page=1", "kind=movie&ext=mkv,mp4"} {
		if status, _, raw := get(t, e, "/api/items?"+q); status != 200 {
			t.Errorf("%s: status %d: %s", q, status, raw)
		}
	}
	// Missing kind defaults to movie.
	if status, _, _ := get(t, e, "/api/items"); status != 200 {
		t.Errorf("no params: status %d", status)
	}
}

func TestItemsAPITitleWithScriptTagIsEscaped(t *testing.T) {
	e := newAPI(t)
	seed(t, e, `INSERT INTO sources (id, name, kind, max_parallel) VALUES (1, 'S', 'xtream', 1)`)
	seedItem(t, e, 10, 1, "movie", "k1", `<script>alert("xss")</script> Movie`, nil)

	status, _, raw := get(t, e, "/api/items?kind=movie")
	if status != 200 {
		t.Fatalf("status %d", status)
	}
	if strings.Contains(raw, "<script") {
		t.Errorf("raw <script> in the response: %s", raw)
	}
	// encoding/json HTML-escapes < as \u003c.
	if !strings.Contains(raw, `\u003cscript`) {
		t.Errorf("expected a \\u003c escape in the response: %s", raw)
	}
	// The title itself survives, escaped.
	if !strings.Contains(raw, `alert(\"xss\")`) {
		t.Errorf("title lost: %s", raw)
	}
}

func TestCategoriesAPI(t *testing.T) {
	e := newAPI(t)
	seed(t, e, `INSERT INTO sources (id, name, kind, max_parallel) VALUES (1, 'S', 'xtream', 1)`)
	seed(t, e, `INSERT INTO categories (id, source_id, kind, external_id, name) VALUES
		(5, 1, 'movie', 'c5', 'Films'), (6, 1, 'series', 'c6', 'Shows')`)
	seedItem(t, e, 10, 1, "movie", "k1", "Film A", map[string]any{"category_id": 5})
	seedItem(t, e, 11, 1, "movie", "k2", "Film B", map[string]any{"category_id": 5})
	seedItem(t, e, 12, 1, "series", "s1", "Show A", map[string]any{"category_id": 6})
	// An unavailable item does not count.
	seed(t, e, `UPDATE items SET available=0 WHERE id=11`)

	status, body, raw := get(t, e, "/api/categories")
	if status != 200 {
		t.Fatalf("status %d: %s", status, raw)
	}
	cats := body["categories"].([]any)
	if len(cats) != 2 {
		t.Fatalf("categories = %v", cats)
	}
	byName := map[string]map[string]any{}
	for _, c := range cats {
		m := c.(map[string]any)
		byName[m["name"].(string)] = m
	}
	if byName["Films"]["count"].(float64) != 1 {
		t.Errorf("Films count = %v, want 1", byName["Films"]["count"])
	}
	if byName["Shows"]["count"].(float64) != 1 {
		t.Errorf("Shows count = %v, want 1", byName["Shows"]["count"])
	}
	// kind filter.
	status, body, _ = get(t, e, "/api/categories?kind=movie")
	if status != 200 {
		t.Fatalf("kind filter: %d", status)
	}
	if len(body["categories"].([]any)) != 1 {
		t.Errorf("kind filter returned %v", body["categories"])
	}
	// Invalid kind: 400.
	if status, _, _ := get(t, e, "/api/categories?kind=bogus"); status != 400 {
		t.Errorf("invalid kind: status %d", status)
	}
}

func TestEpisodesAPIXtreamCacheAndReload(t *testing.T) {
	e := newAPI(t)
	src, _, err := e.lib.AddSource(context.Background(), library.SourceInput{
		Name: "Panel", Kind: "xtream", BaseURL: e.panelURL,
		Username: e.fp.Username, Password: e.fp.Password,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := e.lib.Refresh(context.Background(), src.ID); err != nil {
		t.Fatal(err)
	}
	var seriesID int64
	if err := e.db.QueryRow(`SELECT id FROM items WHERE kind='series' ORDER BY id LIMIT 1`).Scan(&seriesID); err != nil {
		t.Fatal(err)
	}

	// First call loads from the panel and stores the episodes.
	status, body, raw := get(t, e, fmt.Sprintf("/api/items/%d/episodes", seriesID))
	if status != 200 {
		t.Fatalf("episodes: status %d: %s", status, raw)
	}
	if body["cached"] != false {
		t.Errorf("first call should not be cached: %v", body["cached"])
	}
	eps := body["episodes"].([]any)
	if len(eps) != 3 {
		t.Fatalf("episodes = %d, want 3: %v", len(eps), eps)
	}
	if e.fp.ActionCalls("get_series_info") != 1 {
		t.Errorf("panel calls = %d, want 1", e.fp.ActionCalls("get_series_info"))
	}
	// Episodes are items now, with a parent.
	var episodes, withParent int
	e.db.QueryRow(`SELECT COUNT(*) FROM items WHERE kind='episode'`).Scan(&episodes)
	e.db.QueryRow(`SELECT COUNT(*) FROM items WHERE kind='episode' AND parent_id=?`, seriesID).Scan(&withParent)
	if episodes != 3 || withParent != 3 {
		t.Errorf("stored episodes = %d (%d with parent), want 3", episodes, withParent)
	}

	// Second call: served from the cache, no panel request.
	status, body, _ = get(t, e, fmt.Sprintf("/api/items/%d/episodes", seriesID))
	if status != 200 || body["cached"] != true {
		t.Errorf("cached call: %d %v", status, body)
	}
	if e.fp.ActionCalls("get_series_info") != 1 {
		t.Errorf("cached call hit the panel: %d calls", e.fp.ActionCalls("get_series_info"))
	}

	// reload=1 fetches again.
	status, body, _ = get(t, e, fmt.Sprintf("/api/items/%d/episodes?reload=1", seriesID))
	if status != 200 || body["cached"] != false {
		t.Errorf("reload: %d %v", status, body)
	}
	if e.fp.ActionCalls("get_series_info") != 2 {
		t.Errorf("reload did not hit the panel: %d calls", e.fp.ActionCalls("get_series_info"))
	}
	// The episodes were upserted, not duplicated.
	e.db.QueryRow(`SELECT COUNT(*) FROM items WHERE kind='episode'`).Scan(&episodes)
	if episodes != 3 {
		t.Errorf("reload duplicated episodes: %d", episodes)
	}

	// A movie is not a series.
	var movieID int64
	e.db.QueryRow(`SELECT id FROM items WHERE kind='movie' ORDER BY id LIMIT 1`).Scan(&movieID)
	if status, body, _ := get(t, e, fmt.Sprintf("/api/items/%d/episodes", movieID)); status != 409 {
		t.Errorf("movie episodes: status %d (%v)", status, body)
	}
	// Unknown item: 404.
	if status, _, _ := get(t, e, "/api/items/999999/episodes"); status != 404 {
		t.Errorf("unknown item: status %d", status)
	}
}

func TestEpisodesAPIM3UServedFromLibrary(t *testing.T) {
	e := newAPI(t)
	m3u := httptest.NewServer(e.fp.PlaylistHandler(fakeprovider.M3UOptions{
		Movies: 2, Episodes: 4,
	}))
	t.Cleanup(m3u.Close)
	src, _, err := e.lib.AddSource(context.Background(), library.SourceInput{
		Name: "Playlist", Kind: "m3u_url", PlaylistURL: m3u.URL,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := e.lib.Refresh(context.Background(), src.ID); err != nil {
		t.Fatal(err)
	}
	var seriesID int64
	if err := e.db.QueryRow(`SELECT id FROM items WHERE kind='series' ORDER BY id LIMIT 1`).Scan(&seriesID); err != nil {
		t.Fatal(err)
	}
	callsBefore := e.fp.ActionCalls("get_series_info")
	status, body, raw := get(t, e, fmt.Sprintf("/api/items/%d/episodes", seriesID))
	if status != 200 {
		t.Fatalf("episodes: %d %s", status, raw)
	}
	if body["cached"] != true {
		t.Errorf("M3U episodes should come from the library, cached=true: %v", body["cached"])
	}
	if len(body["episodes"].([]any)) != 4 {
		t.Errorf("episodes = %v", body["episodes"])
	}
	if e.fp.ActionCalls("get_series_info") != callsBefore {
		t.Error("M3U episodes called the panel")
	}
}

// jpegBytes is a minimal byte sequence that passes the magic sniff.
var jpegBytes = append([]byte{0xFF, 0xD8, 0xFF, 0xE0}, bytes.Repeat([]byte("x"), 100)...)

func TestPosterAPI(t *testing.T) {
	e := newAPI(t)
	seed(t, e, `INSERT INTO sources (id, name, kind, max_parallel) VALUES (1, 'S', 'xtream', 1)`)

	// A poster host that serves what each test needs.
	var mode string
	posterHost := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch mode {
		case "html":
			w.Header().Set("Content-Type", "text/html")
			w.Write([]byte("<html>error page</html>"))
		case "big":
			w.Header().Set("Content-Type", "image/jpeg")
			w.Write(bytes.Repeat([]byte("x"), (5<<20)+10))
		case "lied":
			// Claims JPEG but sends HTML.
			w.Header().Set("Content-Type", "image/jpeg")
			w.Write([]byte("<html>not an image</html>"))
		default:
			w.Header().Set("Content-Type", "image/jpeg")
			w.Write(jpegBytes)
		}
	}))
	t.Cleanup(posterHost.Close)

	seedItem(t, e, 10, 1, "movie", "k1", "With Poster", map[string]any{"poster_url": posterHost.URL + "/p.jpg"})
	seedItem(t, e, 11, 1, "movie", "k2", "No Poster", nil)
	seedItem(t, e, 12, 1, "movie", "k3", "Bad Scheme", map[string]any{"poster_url": "ftp://example.com/p.jpg"})

	// The happy path: the image bytes come back through the server.
	status, _, raw := get(t, e, "/api/items/10/poster")
	if status != 200 {
		t.Fatalf("poster: status %d: %s", status, raw)
	}
	if !strings.HasPrefix(raw, string(jpegBytes[:3])) {
		t.Errorf("poster bytes wrong: %q", raw[:min(8, len(raw))])
	}

	// No poster: 404 with a clear code.
	if status, body, _ := get(t, e, "/api/items/11/poster"); status != 404 {
		t.Errorf("no poster: status %d", status)
	} else if errObj, _ := body["error"].(map[string]any); errObj == nil || errObj["code"] != "no_poster" {
		t.Errorf("no poster error = %v", body["error"])
	}

	// A non-http scheme is refused without any request.
	if status, _, _ := get(t, e, "/api/items/12/poster"); status != 400 {
		t.Errorf("bad scheme: status %d", status)
	}

	// An HTML page with a JPEG content type is refused by the magic sniff.
	mode = "lied"
	if status, _, _ := get(t, e, "/api/items/10/poster"); status != 502 {
		t.Errorf("lied content type: status %d, want 502", status)
	}

	// text/html is refused outright.
	mode = "html"
	if status, _, _ := get(t, e, "/api/items/10/poster"); status != 502 {
		t.Errorf("html content type: status %d, want 502", status)
	}

	// More than 5 MB is refused.
	mode = "big"
	if status, _, _ := get(t, e, "/api/items/10/poster"); status != 502 {
		t.Errorf("oversized poster: status %d, want 502", status)
	}

	// Unknown item: 404.
	if status, _, _ := get(t, e, "/api/items/999999/poster"); status != 404 {
		t.Errorf("unknown item poster: status %d", status)
	}
}

func TestJobsAPIReadOnly(t *testing.T) {
	e := newAPI(t)
	seed(t, e, `INSERT INTO sources (id, name, kind, max_parallel) VALUES (1, 'S', 'xtream', 1)`)
	seedItem(t, e, 10, 1, "movie", "k1", "Film", nil)
	seed(t, e, `INSERT INTO jobs (id, item_id, source_id, title, state, position, relative_path, bytes_done, bytes_total, created_at)
		VALUES (1, 10, 1, 'Film', 'queued', 1, 'Movies/Film.mkv', 0, 123, 1)`)
	seed(t, e, `INSERT INTO jobs (id, item_id, source_id, title, state, position, relative_path, bytes_done, created_at, finished_at)
		VALUES (2, NULL, 1, 'Old', 'completed', 2, 'Movies/Old.mkv', 50, 1, 2)`)

	status, body, raw := get(t, e, "/api/jobs")
	if status != 200 {
		t.Fatalf("jobs: %d %s", status, raw)
	}
	jobs := body["jobs"].([]any)
	if len(jobs) != 2 {
		t.Fatalf("jobs = %v", jobs)
	}
	// The queued job comes first.
	first := jobs[0].(map[string]any)
	if first["state"] != "queued" || first["bytes_total"].(float64) != 123 {
		t.Errorf("first job = %v", first)
	}
	second := jobs[1].(map[string]any)
	if second["state"] != "completed" {
		t.Errorf("second job = %v", second)
	}
	if _, ok := second["bytes_total"]; ok {
		t.Error("completed job without a total must not have bytes_total")
	}
	if _, ok := first["stream_url"]; ok {
		t.Error("job response must not contain a stream URL")
	}
}
