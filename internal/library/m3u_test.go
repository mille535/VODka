package library_test

// Tests for M3U sources (milestone M3): import through the same
// one-transaction refresh path as Xtream, grouping of episodes into
// series, the failed/empty refresh guarantees, the Xtream suggestion
// for get.php playlist URLs, and the heap limit of a 100 MB import.

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"vodka/internal/fakeprovider"
	"vodka/internal/library"
	"vodka/internal/redact"
	"vodka/internal/store"
)

func discardLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func isErrEmptyRefresh(err error) bool {
	return errors.Is(err, library.ErrEmptyRefresh)
}

type m3uEnv struct {
	lib      *library.Library
	db       *store.DB
	red      *redact.Redactor
	fp       *fakeprovider.Server
	panel    string // the fake Xtream panel
	playlist *mutablePlaylist
}

// mutablePlaylist serves a playlist body that a test can swap between
// refreshes.
type mutablePlaylist struct {
	body string
	srv  *httptest.Server
}

func setupM3U(t *testing.T) *m3uEnv {
	t.Helper()
	db, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	red := redact.New()
	log := discardLogger()
	lib := library.New(db, red, log)
	fp := fakeprovider.New()
	panel := httptest.NewServer(fp.Handler())
	t.Cleanup(panel.Close)
	pl := &mutablePlaylist{}
	pl.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/x-mpegurl")
		fmt.Fprint(w, pl.body)
	}))
	t.Cleanup(pl.srv.Close)
	return &m3uEnv{lib: lib, db: db, red: red, fp: fp, panel: panel.URL, playlist: pl}
}

func (e *m3uEnv) addPlaylist(t *testing.T) int64 {
	t.Helper()
	src, _, err := e.lib.AddSource(context.Background(), library.SourceInput{
		Name: "Playlist", Kind: "m3u_url", PlaylistURL: e.playlist.srv.URL,
	})
	if err != nil {
		t.Fatal(err)
	}
	return src.ID
}

func (e *m3uEnv) refresh(t *testing.T, id int64) error {
	t.Helper()
	return e.lib.Refresh(context.Background(), id)
}

// count returns COUNT(*) of items matching the kind filter.
func (e *m3uEnv) count(t *testing.T, where string, args ...any) int {
	t.Helper()
	var n int
	q := "SELECT COUNT(*) FROM items WHERE " + where
	if err := e.db.QueryRow(q, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestM3URefreshImports(t *testing.T) {
	e := setupM3U(t)
	e.playlist.body = `#EXTM3U
#EXTINF:-1 tvg-name="Movie One (2020)" tvg-logo="http://p/1.jpg" group-title="Movies",Movie One (2020)
http://stream.example/movie/u/p/1001.mkv
#EXTINF:-1 group-title="Movies",Movie Two
http://stream.example/movie/u/p/1002.mp4
#EXTINF:-1 group-title="Shows",Fake Show S01E01 Pilot
http://stream.example/series/u/p/2001.mp4
#EXTINF:-1 group-title="Shows",fake  show S01E02 Second
http://stream.example/series/u/p/2002.mp4
#EXTINF:-1 group-title="Shows",Fake Show S01E03 - Third
http://stream.example/series/u/p/2003.mp4
#EXTINF:-1,Live Channel
http://stream.example/live/u/p/9001.ts
#EXTINF:-1,Odd File
http://stream.example/download/u/p/7001.xyz
`
	id := e.addPlaylist(t)
	if err := e.refresh(t, id); err != nil {
		t.Fatal(err)
	}

	// 2 movies + 1 series + 3 episodes; live and unrecognized are
	// counted and skipped, never stored.
	if got := e.count(t, "kind='movie'"); got != 2 {
		t.Errorf("movies = %d, want 2", got)
	}
	if got := e.count(t, "kind='series'"); got != 1 {
		t.Errorf("series = %d, want 1", got)
	}
	if got := e.count(t, "kind='episode'"); got != 3 {
		t.Errorf("episodes = %d, want 3", got)
	}
	if got := e.count(t, "available=0"); got != 0 {
		t.Errorf("unavailable items = %d, want 0", got)
	}

	// The three episodes group into one series despite different
	// spelling and spacing of the show name.
	var seriesID int64
	var seriesKey, seriesTitle string
	err := e.db.QueryRow(`SELECT id, external_key, title FROM items WHERE kind='series'`).
		Scan(&seriesID, &seriesKey, &seriesTitle)
	if err != nil {
		t.Fatal(err)
	}
	if seriesKey != "fake show" {
		t.Errorf("series key = %q, want the normalized show name", seriesKey)
	}
	if seriesTitle != "Fake Show" {
		t.Errorf("series title = %q, want the first-seen spelling", seriesTitle)
	}

	rows, err := e.db.Query(`SELECT external_key, title, season, episode, parent_id,
		COALESCE(extension,''), COALESCE(stream_url,''), search_title, sort_title
		FROM items WHERE kind='episode' ORDER BY external_key`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	want := []struct {
		key, title, search string
		season, ep         int
		ext, url           string
	}{
		{"2001.mp4", "Pilot", "pilot", 1, 1, "mp4", "http://stream.example/series/u/p/2001.mp4"},
		{"2002.mp4", "Second", "second", 1, 2, "mp4", "http://stream.example/series/u/p/2002.mp4"},
		{"2003.mp4", "Third", "third", 1, 3, "mp4", "http://stream.example/series/u/p/2003.mp4"},
	}
	i := 0
	for rows.Next() {
		var key, title, search, ext, url string
		var season, ep int
		var parent int64
		if err := rows.Scan(&key, &title, &season, &ep, &parent, &ext, &url, &search, new(string)); err != nil {
			t.Fatal(err)
		}
		if i >= len(want) {
			t.Fatalf("more episodes than expected")
		}
		w := want[i]
		if key != w.key || title != w.title || season != w.season || ep != w.ep ||
			ext != w.ext || url != w.url || search != w.search {
			t.Errorf("episode %d: got (%q %q %d/%d %q %q %q), want (%q %q %d/%d %q %q %q)",
				i, key, title, season, ep, ext, url, search, w.key, w.title, w.season, w.ep, w.ext, w.url, w.search)
		}
		if parent != seriesID {
			t.Errorf("episode %q parent = %d, want the series id %d", key, parent, seriesID)
		}
		i++
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if i != 3 {
		t.Errorf("episodes read = %d, want 3", i)
	}

	// The movie keeps its stream URL and has a normalized title.
	var title, search string
	var year int
	err = e.db.QueryRow(`SELECT title, search_title, year, COALESCE(stream_url,'')
		FROM items WHERE external_key='1001.mkv' AND kind='movie'`).
		Scan(&title, &search, &year, new(string))
	if err != nil {
		t.Fatal(err)
	}
	if title != "Movie One" || year != 2020 || search != "movie one" {
		t.Errorf("movie: title=%q search=%q year=%d", title, search, year)
	}

	// Categories: the group name is the external ID; movies and
	// episodes get their own kind.
	var movieCat, seriesCat string
	err = e.db.QueryRow(`SELECT c.name FROM items i JOIN categories c ON c.id=i.category_id
		WHERE i.external_key='1001.mkv' AND i.kind='movie'`).Scan(&movieCat)
	if err != nil || movieCat != "Movies" {
		t.Errorf("movie category = %q (err %v), want Movies", movieCat, err)
	}
	err = e.db.QueryRow(`SELECT c.name FROM items i JOIN categories c ON c.id=i.category_id
		WHERE i.external_key='2001.mp4' AND i.kind='episode'`).Scan(&seriesCat)
	if err != nil || seriesCat != "Shows" {
		t.Errorf("episode category = %q (err %v), want Shows", seriesCat, err)
	}

	var refreshed int64
	var lastErr string
	e.db.QueryRow(`SELECT COALESCE(last_refresh_at,0), COALESCE(last_error,'') FROM sources WHERE id=?`, id).
		Scan(&refreshed, &lastErr)
	if refreshed == 0 || lastErr != "" {
		t.Errorf("last_refresh_at=%d last_error=%q", refreshed, lastErr)
	}
}

func TestM3URefreshUpdatesInPlaceKeepingIDs(t *testing.T) {
	e := setupM3U(t)
	e.playlist.body = `#EXTM3U
#EXTINF:-1 group-title="Movies",Movie One
http://stream.example/movie/u/p/1001.mkv
#EXTINF:-1 group-title="Movies",Movie Two
http://stream.example/movie/u/p/1002.mp4
#EXTINF:-1 group-title="Shows",Fake Show S01E01 Pilot
http://stream.example/series/u/p/2001.mp4
`
	id := e.addPlaylist(t)
	if err := e.refresh(t, id); err != nil {
		t.Fatal(err)
	}
	ids := map[string]int64{}
	rows, err := e.db.Query(`SELECT external_key, id FROM items`)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var key string
		var itemID int64
		if err := rows.Scan(&key, &itemID); err != nil {
			t.Fatal(err)
		}
		ids[key] = itemID
	}
	rows.Close()

	// Movie One is renamed, Movie Two and the episode disappear.
	e.playlist.body = `#EXTM3U
#EXTINF:-1 group-title="Movies",Movie One Renamed
http://stream.example/movie/u/p/1001.mkv
`
	if err := e.refresh(t, id); err != nil {
		t.Fatal(err)
	}
	for key, oldID := range ids {
		var newID int64
		var avail int
		err := e.db.QueryRow(`SELECT id, available FROM items WHERE external_key=?`, key).
			Scan(&newID, &avail)
		if err != nil {
			t.Fatalf("item %q vanished: %v", key, err)
		}
		if newID != oldID {
			t.Errorf("item %q changed ID from %d to %d", key, oldID, newID)
		}
		wantAvail := 0
		if key == "1001.mkv" {
			wantAvail = 1
		}
		if avail != wantAvail {
			t.Errorf("item %q available = %d, want %d", key, avail, wantAvail)
		}
	}
	var title string
	e.db.QueryRow(`SELECT title FROM items WHERE external_key='1001.mkv'`).Scan(&title)
	if title != "Movie One Renamed" {
		t.Errorf("title = %q, want the new name", title)
	}
}

func TestM3UFailedRefreshKeepsLibrary(t *testing.T) {
	e := setupM3U(t)
	e.playlist.body = "#EXTM3U\n#EXTINF:-1 group-title=\"M\",Movie\nhttp://s/movie/u/p/1.mkv\n"
	id := e.addPlaylist(t)
	if err := e.refresh(t, id); err != nil {
		t.Fatal(err)
	}
	before := e.count(t, "1=1")

	// The playlist host now fails.
	e.playlist.srv.Close()
	if _, err := e.db.Exec(`UPDATE sources SET playlist_url=? WHERE id=?`,
		"http://127.0.0.1:1/p.m3u", id); err != nil {
		t.Fatal(err)
	}

	if err := e.refresh(t, id); err == nil {
		t.Fatal("expected refresh to fail")
	}
	if got := e.count(t, "1=1"); got != before {
		t.Errorf("items changed: %d, want %d", got, before)
	}
	if got := e.count(t, "available=0"); got != 0 {
		t.Errorf("items marked unavailable: %d, want 0", got)
	}
	var lastErr string
	e.db.QueryRow("SELECT COALESCE(last_error,'') FROM sources WHERE id=?", id).Scan(&lastErr)
	if lastErr == "" {
		t.Error("last_error not stored")
	}
}

func TestM3UEmptyRefreshKeepsLibrary(t *testing.T) {
	e := setupM3U(t)
	e.playlist.body = "#EXTM3U\n#EXTINF:-1 group-title=\"M\",Movie\nhttp://s/movie/u/p/1.mkv\n"
	id := e.addPlaylist(t)
	if err := e.refresh(t, id); err != nil {
		t.Fatal(err)
	}
	// Only live entries left: zero items although items existed.
	e.playlist.body = "#EXTM3U\n#EXTINF:-1,Live\nhttp://s/live/u/p/1.ts\n"
	err := e.refresh(t, id)
	if err == nil {
		t.Fatal("expected ErrEmptyRefresh")
	}
	if !isErrEmptyRefresh(err) {
		t.Errorf("err = %v, want ErrEmptyRefresh", err)
	}
	if got := e.count(t, "available=1"); got != 1 {
		t.Errorf("available = %d, want the old library kept (1)", got)
	}

	// An empty playlist on a fresh source is not an error.
	e.playlist.body = "#EXTM3U\n#EXTINF:-1,Live\nhttp://s/live/u/p/2.ts\n"
	id2 := e.addPlaylist(t)
	if err := e.refresh(t, id2); err != nil {
		t.Fatalf("empty refresh of a new source: %v", err)
	}
}

func TestM3UAddSourceValidation(t *testing.T) {
	e := setupM3U(t)
	// Missing playlist URL.
	if _, _, err := e.lib.AddSource(context.Background(), library.SourceInput{
		Name: "X", Kind: "m3u_url",
	}); err == nil {
		t.Error("expected refusal without a playlist URL")
	}
	// Wrong scheme.
	if _, _, err := e.lib.AddSource(context.Background(), library.SourceInput{
		Name: "X", Kind: "m3u_url", PlaylistURL: "ftp://host/p.m3u",
	}); err == nil {
		t.Error("expected refusal of a non-http playlist URL")
	}
	// The playlist URL is registered with the redactor.
	plURL := e.playlist.srv.URL + "/p.m3u"
	src, _, err := e.lib.AddSource(context.Background(), library.SourceInput{
		Name: "X", Kind: "m3u_url", PlaylistURL: plURL,
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := e.red.Replace("see " + plURL); got == "see "+plURL {
		t.Errorf("playlist URL not redacted: %q", got)
	}
	if src.PlaylistURL == "" {
		t.Error("playlist URL not stored")
	}
}

func TestXtreamSuggestionFromGetPHP(t *testing.T) {
	e := setupM3U(t)
	// A get.php playlist URL whose credentials work: suggest Xtream.
	getPHP := fmt.Sprintf("%s/get.php?username=%s&password=%s",
		e.panel, e.fp.Username, e.fp.Password)
	res, err := e.lib.TestSource(context.Background(), library.SourceInput{
		Kind: "m3u_url", PlaylistURL: getPHP,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !res.SuggestXtream {
		t.Error("SuggestXtream = false, want true")
	}
	if res.SuggestedBaseURL != e.panel {
		t.Errorf("suggested base = %q, want %q", res.SuggestedBaseURL, e.panel)
	}
	if res.Account.MaxConnections != 3 {
		t.Errorf("max_connections = %d, want 3", res.Account.MaxConnections)
	}

	// Wrong credentials in the get.php URL: a clear error, and the
	// playlist is not secretly added.
	badPHP := fmt.Sprintf("%s/get.php?username=%s&password=nope", e.panel, e.fp.Username)
	if _, err := e.lib.TestSource(context.Background(), library.SourceInput{
		Kind: "m3u_url", PlaylistURL: badPHP,
	}); err == nil {
		t.Error("expected an error for bad get.php credentials")
	}

	// A plain playlist URL: no suggestion, no error.
	res, err = e.lib.TestSource(context.Background(), library.SourceInput{
		Kind: "m3u_url", PlaylistURL: e.playlist.srv.URL + "/p.m3u",
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.SuggestXtream {
		t.Error("SuggestXtream = true for a plain playlist")
	}
}

func TestM3U100MBPlaylistImportsWithSmallHeap(t *testing.T) {
	// Generate a playlist of at least 100 MB on disk (streamed, so
	// the test itself does not hold it in memory) and import it.
	dir := t.TempDir()
	path := filepath.Join(dir, "big.m3u")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	w := &countingWriter{w: f}
	target := int64(100) << 20 // 100 MB
	entries := 0
	wantMovies := 0
	wantEpisodes := 0
	idOffset := 0
	for w.n < target {
		n, err := fakeprovider.WriteM3U(w, fakeprovider.M3UOptions{
			Movies: 50000, Episodes: 900, Live: 500, Unrecognized: 500,
			TitlePad: 400, IDOffset: idOffset,
		})
		if err != nil {
			t.Fatal(err)
		}
		entries += n
		wantMovies += 50000
		wantEpisodes += 900
		idOffset += 100000
	}
	f.Close()
	t.Logf("playlist: %d bytes, %d entries", w.n, entries)
	if w.n < target {
		t.Fatalf("playlist too small: %d", w.n)
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.ServeFile(w, r, path)
	}))
	t.Cleanup(srv.Close)

	e := setupM3U(t)
	src, _, err := e.lib.AddSource(context.Background(), library.SourceInput{
		Name: "Big", Kind: "m3u_url", PlaylistURL: srv.URL,
	})
	if err != nil {
		t.Fatal(err)
	}

	// Sample the Go heap while the refresh runs.
	var maxHeap uint64
	stop := make(chan struct{})
	sampled := make(chan struct{})
	go func() {
		defer close(sampled)
		var ms runtime.MemStats
		for {
			select {
			case <-stop:
				return
			default:
			}
			runtime.ReadMemStats(&ms)
			if ms.HeapAlloc > maxHeap {
				maxHeap = ms.HeapAlloc
			}
			time.Sleep(5 * time.Millisecond)
		}
	}()

	start := time.Now()
	err = e.lib.Refresh(context.Background(), src.ID)
	elapsed := time.Since(start)
	close(stop)
	<-sampled
	if err != nil {
		t.Fatal(err)
	}

	const limit = 150 << 20 // 150 MB
	if maxHeap >= limit {
		t.Errorf("peak heap during import = %.1f MB, want < %.0f MB",
			float64(maxHeap)/(1<<20), float64(limit)/(1<<20))
	}
	t.Logf("peak heap %.1f MB, import took %s", float64(maxHeap)/(1<<20), elapsed.Round(time.Millisecond))

	// Everything stored, nothing skipped by accident.
	movies := e.count(t, "kind='movie'")
	episodes := e.count(t, "kind='episode'")
	series := e.count(t, "kind='series'")
	if movies != wantMovies {
		t.Errorf("movies = %d, want %d", movies, wantMovies)
	}
	if episodes != wantEpisodes {
		t.Errorf("episodes = %d, want %d", episodes, wantEpisodes)
	}
	if series != 1 {
		t.Errorf("series = %d, want 1", series)
	}
	if got := e.count(t, "available=0"); got != 0 {
		t.Errorf("unavailable = %d, want 0", got)
	}
}

type countingWriter struct {
	w io.Writer
	n int64
}

func (c *countingWriter) Write(p []byte) (int, error) {
	n, err := c.w.Write(p)
	c.n += int64(n)
	return n, err
}
