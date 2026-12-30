package library_test

// Tests for source management and refreshing into the store. The
// important guarantees (spec section 4.3): a refresh writes in one
// transaction, existing items keep their IDs, disappeared items are
// marked unavailable, and a failed or empty refresh leaves the old
// library unchanged.

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http/httptest"
	"strings"
	"testing"

	"vodka/internal/fakeprovider"
	"vodka/internal/library"
	"vodka/internal/provider/xtream"
	"vodka/internal/redact"
	"vodka/internal/store"
)

type env struct {
	lib *library.Library
	db  *store.DB
	fp  *fakeprovider.Server
	red *redact.Redactor
	url string
}

func setup(t *testing.T) *env {
	t.Helper()
	db, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	red := redact.New()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	lib := library.New(db, red, log)
	fp := fakeprovider.New()
	ts := httptest.NewServer(fp.Handler())
	t.Cleanup(ts.Close)
	return &env{lib: lib, db: db, fp: fp, red: red, url: ts.URL}
}

func (e *env) addSource(t *testing.T) int64 {
	t.Helper()
	src, _, err := e.lib.AddSource(context.Background(), library.SourceInput{
		Name:     "Main",
		Kind:     "xtream",
		BaseURL:  e.url,
		Username: e.fp.Username,
		Password: e.fp.Password,
	})
	if err != nil {
		t.Fatal(err)
	}
	return src.ID
}

func (e *env) refresh(t *testing.T, id int64) error {
	t.Helper()
	return e.lib.Refresh(context.Background(), id)
}

func (e *env) itemStats(t *testing.T) (total, available int, ids map[string]int64) {
	t.Helper()
	ids = map[string]int64{}
	rows, err := e.db.Query(`SELECT id, external_key, available FROM items ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		var key string
		var avail int
		if err := rows.Scan(&id, &key, &avail); err != nil {
			t.Fatal(err)
		}
		total++
		if avail == 1 {
			available++
		}
		ids[key] = id
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return
}

func TestAddSourceValidatesAgainstPanel(t *testing.T) {
	e := setup(t)

	// Wrong password: nothing is stored.
	_, _, err := e.lib.AddSource(context.Background(), library.SourceInput{
		Name: "Bad", Kind: "xtream", BaseURL: e.url,
		Username: e.fp.Username, Password: "wrong",
	})
	if !errors.Is(err, xtream.ErrNotAuthenticated) {
		t.Fatalf("wrong password: err = %v", err)
	}
	var count int
	e.db.QueryRow("SELECT COUNT(*) FROM sources").Scan(&count)
	if count != 0 {
		t.Errorf("sources stored = %d, want 0", count)
	}

	// Unknown kind is refused.
	if _, _, err := e.lib.AddSource(context.Background(), library.SourceInput{
		Name: "M3U", Kind: "m3u_url", BaseURL: e.url,
	}); err == nil {
		t.Error("expected refusal of unsupported kind")
	}

	// Good credentials: stored, secrets registered with the redactor.
	id := e.addSource(t)
	if id < 1 {
		t.Fatalf("source id = %d", id)
	}
	if got := e.red.Replace("password is " + e.fp.Password); !strings.Contains(got, "[redacted]") {
		t.Errorf("redactor does not know the password: %q", got)
	}
}

func TestRefreshImportsLibrary(t *testing.T) {
	e := setup(t)
	id := e.addSource(t)
	if err := e.refresh(t, id); err != nil {
		t.Fatal(err)
	}

	total, available, ids := e.itemStats(t)
	if total != 5 || available != 5 {
		t.Errorf("items = %d (available %d), want 5/5", total, available)
	}
	for _, key := range []string{"101", "102", "103", "201", "202"} {
		if _, ok := ids[key]; !ok {
			t.Errorf("item %s missing", key)
		}
	}

	// Fields land in the right columns.
	var title, search, sort, ext string
	var year int
	var rating float64
	var added int64
	var kind string
	err := e.db.QueryRow(`SELECT kind, title, search_title, sort_title, year, rating, added_at,
		COALESCE(extension,'') FROM items WHERE external_key='101' AND kind='movie'`).
		Scan(&kind, &title, &search, &sort, &year, &rating, &added, &ext)
	if err != nil {
		t.Fatal(err)
	}
	if kind != "movie" || title != "Movie 1" || search != "movie 1" || sort != "movie 1" {
		t.Errorf("movie 101: kind=%q title=%q search=%q sort=%q", kind, title, search, sort)
	}
	if year != 2019 || rating != 5 || added != 1600000000 || ext != "mkv" {
		t.Errorf("movie 101: year=%d rating=%v added=%d ext=%q", year, rating, added, ext)
	}

	// Categories are linked.
	var catName string
	err = e.db.QueryRow(`SELECT c.name FROM items i JOIN categories c ON c.id=i.category_id
		WHERE i.external_key='101' AND i.kind='movie'`).Scan(&catName)
	if err != nil || catName != "Movies" {
		t.Errorf("category of 101 = %q (err %v), want Movies", catName, err)
	}
	var catCount int
	e.db.QueryRow("SELECT COUNT(*) FROM categories").Scan(&catCount)
	if catCount != 3 {
		t.Errorf("categories = %d, want 3", catCount)
	}

	// last_refresh_at is set, last_error cleared.
	var refreshed int64
	var lastErr string
	e.db.QueryRow(`SELECT COALESCE(last_refresh_at,0), COALESCE(last_error,'') FROM sources WHERE id=?`, id).
		Scan(&refreshed, &lastErr)
	if refreshed == 0 || lastErr != "" {
		t.Errorf("last_refresh_at=%d last_error=%q", refreshed, lastErr)
	}
}

func TestRefreshUpdatesInPlaceKeepingIDs(t *testing.T) {
	e := setup(t)
	id := e.addSource(t)
	if err := e.refresh(t, id); err != nil {
		t.Fatal(err)
	}
	_, _, before := e.itemStats(t)

	// Same items, one renamed.
	e.fp.Override("get_vod_streams", []byte(`[
		{"stream_id":101,"name":"Movie One Renamed","category_id":1,"rating":9,"added":1600000000,"container_extension":"mkv"},
		{"stream_id":102,"name":"Movie 2","category_id":2,"rating":6,"added":1600086400,"container_extension":"mkv"},
		{"stream_id":103,"name":"Movie 3","category_id":1,"rating":7,"added":1600172800,"container_extension":"mkv"}
	]`))
	if err := e.refresh(t, id); err != nil {
		t.Fatal(err)
	}
	total, available, after := e.itemStats(t)
	if total != 5 || available != 5 {
		t.Errorf("items = %d (available %d), want 5/5", total, available)
	}
	for key, oldID := range before {
		if after[key] != oldID {
			t.Errorf("item %s changed ID from %d to %d", key, oldID, after[key])
		}
	}
	var title string
	e.db.QueryRow(`SELECT title FROM items WHERE external_key='101' AND kind='movie'`).Scan(&title)
	if title != "Movie One Renamed" {
		t.Errorf("title = %q, want the new name", title)
	}
}

func TestMissingItemsMarkedUnavailableNotDeleted(t *testing.T) {
	e := setup(t)
	id := e.addSource(t)
	if err := e.refresh(t, id); err != nil {
		t.Fatal(err)
	}

	// The provider now lists only one movie and one series.
	e.fp.Override("get_vod_streams", []byte(`[
		{"stream_id":102,"name":"Movie 2","category_id":2,"rating":6,"added":1600086400,"container_extension":"mkv"}
	]`))
	e.fp.Override("get_series", []byte(`[
		{"series_id":202,"name":"Series 2","category_id":10,"rating":8,"added":1600086400,"episode_num":3}
	]`))
	if err := e.refresh(t, id); err != nil {
		t.Fatal(err)
	}

	total, available, ids := e.itemStats(t)
	if total != 5 {
		t.Errorf("total items = %d, want 5 (nothing is deleted)", total)
	}
	if available != 2 {
		t.Errorf("available = %d, want 2", available)
	}
	for key, itemID := range ids {
		var avail int
		e.db.QueryRow("SELECT available FROM items WHERE id=?", itemID).Scan(&avail)
		want := 0
		if key == "102" || key == "202" {
			want = 1
		}
		if avail != want {
			t.Errorf("item %s available = %d, want %d", key, avail, want)
		}
	}
}

func TestFailedRefreshKeepsLibrary(t *testing.T) {
	e := setup(t)
	id := e.addSource(t)
	if err := e.refresh(t, id); err != nil {
		t.Fatal(err)
	}

	e.fp.FailAction("get_vod_streams", 503)
	err := e.refresh(t, id)
	if err == nil {
		t.Fatal("expected refresh to fail")
	}
	total, available, _ := e.itemStats(t)
	if total != 5 || available != 5 {
		t.Errorf("items = %d (available %d), want 5/5 unchanged", total, available)
	}

	var lastErr string
	e.db.QueryRow("SELECT COALESCE(last_error,'') FROM sources WHERE id=?", id).Scan(&lastErr)
	if lastErr == "" {
		t.Error("last_error not stored")
	}
	if strings.Contains(lastErr, e.fp.Password) {
		t.Errorf("stored error leaks the password: %q", lastErr)
	}
}

func TestFailedRefreshRedactsCredentialsFromURLErrors(t *testing.T) {
	e := setup(t)
	// A source whose panel is unreachable: Go's HTTP errors include the
	// URL, and the URL contains the credentials.
	const secret = "sup3rs3cret"
	if _, err := e.db.Exec(`INSERT INTO sources (name, kind, base_url, username, password, max_parallel)
		VALUES ('Dead', 'xtream', 'http://127.0.0.1:1', 'user', ?, 1)`, secret); err != nil {
		t.Fatal(err)
	}
	err := e.refresh(t, 1)
	if err == nil {
		t.Fatal("expected refresh to fail")
	}
	// The error returned to the caller may still carry the URL; the API
	// layer redacts it on the way out. The stored error must not leak.
	var lastErr string
	e.db.QueryRow("SELECT COALESCE(last_error,'') FROM sources WHERE id=1").Scan(&lastErr)
	if !strings.Contains(lastErr, "[redacted]") {
		t.Errorf("stored error not redacted: %q", lastErr)
	}
	if strings.Contains(lastErr, secret) {
		t.Errorf("stored error leaks the password: %q", lastErr)
	}
}

func TestEmptyRefreshKeepsLibrary(t *testing.T) {
	e := setup(t)
	id := e.addSource(t)
	if err := e.refresh(t, id); err != nil {
		t.Fatal(err)
	}

	e.fp.Override("get_vod_streams", []byte(`[]`))
	e.fp.Override("get_series", []byte(`[]`))
	err := e.refresh(t, id)
	if !errors.Is(err, library.ErrEmptyRefresh) {
		t.Fatalf("err = %v, want ErrEmptyRefresh", err)
	}
	total, available, _ := e.itemStats(t)
	if total != 5 || available != 5 {
		t.Errorf("items = %d (available %d), want 5/5 unchanged", total, available)
	}
}

func TestEmptyRefreshOnNewSourceIsNotAnError(t *testing.T) {
	e := setup(t)
	id := e.addSource(t)
	e.fp.Override("get_vod_streams", []byte(`[]`))
	e.fp.Override("get_series", []byte(`[]`))
	if err := e.refresh(t, id); err != nil {
		t.Fatalf("empty refresh of a new source: %v", err)
	}
}

func TestRefreshGuard(t *testing.T) {
	e := setup(t)
	id := e.addSource(t)
	if err := e.lib.BeginRefresh(id); err != nil {
		t.Fatal(err)
	}
	if err := e.lib.BeginRefresh(id); !errors.Is(err, library.ErrRefreshInProgress) {
		t.Errorf("second BeginRefresh: err = %v, want ErrRefreshInProgress", err)
	}
	if e.lib.IsRefreshing(id) != true {
		t.Error("IsRefreshing = false during refresh")
	}
	if err := e.lib.Refresh(context.Background(), id); err != nil {
		t.Fatal(err)
	}
	if e.lib.IsRefreshing(id) {
		t.Error("IsRefreshing still true after Refresh")
	}
	if err := e.lib.BeginRefresh(9999); !errors.Is(err, library.ErrSourceNotFound) {
		t.Errorf("unknown source: err = %v", err)
	}
}

func TestUpdateSource(t *testing.T) {
	e := setup(t)
	id := e.addSource(t)

	// Wrong new password is refused and nothing changes.
	bad := "nope"
	if _, err := e.lib.UpdateSource(context.Background(), id, library.UpdateInput{Password: &bad}); err == nil {
		t.Error("expected refusal when re-authentication fails")
	}
	src, _ := e.lib.GetSource(id)
	if src.Password != e.fp.Password {
		t.Error("password changed despite failed re-authentication")
	}

	// Name change works.
	name := "Renamed"
	src, err := e.lib.UpdateSource(context.Background(), id, library.UpdateInput{Name: &name})
	if err != nil {
		t.Fatal(err)
	}
	if src.Name != "Renamed" {
		t.Errorf("name = %q", src.Name)
	}

	// max_parallel is clamped to the provider's limit.
	five := 5
	src, err = e.lib.UpdateSource(context.Background(), id, library.UpdateInput{MaxParallel: &five})
	if err != nil {
		t.Fatal(err)
	}
	if src.MaxParallel != 3 {
		t.Errorf("max_parallel = %d, want clamp to 3", src.MaxParallel)
	}
}

func TestDeleteSourceCancelsUnfinishedJobs(t *testing.T) {
	e := setup(t)
	id := e.addSource(t)
	if err := e.refresh(t, id); err != nil {
		t.Fatal(err)
	}
	var itemID int64
	e.db.QueryRow(`SELECT id FROM items WHERE external_key='101' AND kind='movie'`).Scan(&itemID)
	res, err := e.db.Exec(`INSERT INTO jobs (item_id, source_id, title, state, position, relative_path, created_at)
		VALUES (?, ?, 'Movie 1', 'queued', 0, 'Movies/Movie 1 (2019)/Movie 1 (2019).mkv', 0)`, itemID, id)
	if err != nil {
		t.Fatal(err)
	}
	// The job ID is queried after deletion because deleting the source
	// cascades to the items and sets jobs.item_id/source_id to NULL
	// (schema: ON DELETE SET NULL).
	jobID, _ := res.LastInsertId()

	if err := e.lib.DeleteSource(id); err != nil {
		t.Fatal(err)
	}
	var state string
	e.db.QueryRow("SELECT state FROM jobs WHERE id=?", jobID).Scan(&state)
	if state != "cancelled" {
		t.Errorf("job state = %q, want cancelled", state)
	}
	var count int
	e.db.QueryRow("SELECT COUNT(*) FROM sources WHERE id=?", id).Scan(&count)
	if count != 0 {
		t.Error("source still present")
	}
	e.db.QueryRow("SELECT COUNT(*) FROM items WHERE source_id=?", id).Scan(&count)
	if count != 0 {
		t.Error("items not cascade-deleted")
	}
}
