package library_test

// Tests for the M1-M3 code review fixes (see M1-M3-codereview.md).
// Fake credentials only.

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"vodka/internal/fakeprovider"
	"vodka/internal/httpcli"
	"vodka/internal/library"
	"vodka/internal/provider/xtream"
	"vodka/internal/redact"
	"vodka/internal/store"
)

// Code review item 7: deleting a source while a refresh runs must
// cancel the refresh and wait for it, so the old refresh can never
// write into the next source (SQLite reuses IDs).
func TestDeleteSourceDuringRefresh(t *testing.T) {
	e := setupM3U(t)

	// A playlist host that streams slowly: the refresh is still in the
	// download phase when the delete arrives.
	started := make(chan struct{})
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		w.Write([]byte("#EXTM3U\n"))
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		close(started)
		for i := 0; i < 200; i++ {
			fmt.Fprintf(w, "#EXTINF:-1 group-title=\"M\",Movie %d\nhttp://s/movie/u/p/%d.mkv\n", i, i)
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
			select {
			case <-r.Context().Done():
				return
			case <-time.After(50 * time.Millisecond):
			}
		}
	}))
	t.Cleanup(slow.Close)

	src, _, err := e.lib.AddSource(context.Background(), library.SourceInput{
		Name: "Slow", Kind: "m3u_url", PlaylistURL: slow.URL,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := e.lib.BeginRefresh(src.ID); err != nil {
		t.Fatal(err)
	}
	errCh := make(chan error, 1)
	go func() { errCh <- e.lib.Refresh(context.Background(), src.ID) }()

	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("the refresh never reached the playlist host")
	}

	// The delete must succeed even though the refresh is running.
	done := make(chan error, 1)
	go func() { done <- e.lib.DeleteSource(src.ID) }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("DeleteSource during refresh: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("DeleteSource did not finish; the running refresh was not cancelled")
	}

	if err := <-errCh; err == nil {
		t.Error("the cancelled refresh reported success")
	}
	if got := e.count(t, "1=1"); got != 0 {
		t.Errorf("deleted source left %d items behind", got)
	}

	// A new source may reuse the ID; it must not show old items.
	src2, _, err := e.lib.AddSource(context.Background(), library.SourceInput{
		Name: "Fresh", Kind: "m3u_url", PlaylistURL: e.playlist.srv.URL,
	})
	if err != nil {
		t.Fatal(err)
	}
	e.playlist.body = "#EXTM3U\n#EXTINF:-1 group-title=\"M\",New Movie\nhttp://s/movie/u/p/9001.mkv\n"
	if err := e.lib.Refresh(context.Background(), src2.ID); err != nil {
		t.Fatal(err)
	}
	if got := e.count(t, "kind='movie' AND available=1"); got != 1 {
		t.Errorf("movies of the new source = %d, want 1", got)
	}
}

// Code review item 6: a host that sends headers and then nothing must
// fail the refresh with a clear error, not hang or store "context
// canceled". The old library is kept.
func TestM3UNoDataTimeout(t *testing.T) {
	e := setupM3U(t)
	e.playlist.body = "#EXTM3U\n#EXTINF:-1 group-title=\"M\",Movie\nhttp://s/movie/u/p/1.mkv\n"
	id := e.addPlaylist(t)
	if err := e.refresh(t, id); err != nil {
		t.Fatal(err)
	}

	silent := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		<-r.Context().Done()
	}))
	t.Cleanup(silent.Close)
	if _, err := e.db.Exec(`UPDATE sources SET playlist_url=? WHERE id=?`, silent.URL+"/p.m3u", id); err != nil {
		t.Fatal(err)
	}

	// Short timeouts so the test never waits in real time.
	e.lib.SetFetchTimeouts(httpcli.Options{
		Connect: 5 * time.Second, Headers: 5 * time.Second, NoData: 150 * time.Millisecond,
	}, xtream.DefaultTimeouts())
	err := e.refresh(t, id)
	if err == nil {
		t.Fatal("expected the silent host to fail the refresh")
	}
	if !errors.Is(err, httpcli.ErrNoData) {
		t.Errorf("err = %v, want ErrNoData", err)
	}
	if got := e.count(t, "available=1"); got != 1 {
		t.Errorf("available = %d, want the old library kept (1)", got)
	}
	var lastErr string
	e.db.QueryRow("SELECT COALESCE(last_error,'') FROM sources WHERE id=?", id).Scan(&lastErr)
	if strings.Contains(lastErr, "context canceled") {
		t.Errorf("stored error is the opaque context error: %q", lastErr)
	}
}

// Code review items 2 and 36: after a restart the redactor is empty;
// a failed refresh must still not leak the playlist credentials, and
// the playlist URL is registered with the redactor at refresh.
func TestM3URefreshRegistersCredentialsAfterRestart(t *testing.T) {
	dir := t.TempDir()
	db, err := store.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	const pass = "hunter2"
	// An upper-case scheme: Go rewrites the URL, so the exact playlist
	// URL does not appear in the error and registering it alone is
	// not enough (code review item 2).
	playlistURL := "HTTP://127.0.0.1:1/get.php?username=alice&password=" + pass
	if _, err := db.Exec(`INSERT INTO sources (name, kind, playlist_url, max_parallel)
		VALUES ('P', 'm3u_url', ?, 1)`, playlistURL); err != nil {
		t.Fatal(err)
	}

	// A restart: a fresh Library with an empty redactor.
	red := redact.New()
	lib := library.New(db, red, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err := lib.Refresh(context.Background(), 1); err == nil {
		t.Fatal("expected the refresh to fail")
	}
	var lastErr string
	db.QueryRow("SELECT COALESCE(last_error,'') FROM sources WHERE id=1").Scan(&lastErr)
	if lastErr == "" {
		t.Fatal("last_error not stored")
	}
	if strings.Contains(lastErr, pass) || strings.Contains(lastErr, "alice") {
		t.Errorf("stored error leaks credentials: %q", lastErr)
	}
	// The playlist URL and its credentials are known to the redactor.
	if got := red.Replace(playlistURL); got == playlistURL {
		t.Error("playlist URL not registered at refresh")
	}
	if got := red.Replace("password is " + pass); !strings.Contains(got, redact.Mask) {
		t.Error("get.php password not registered at refresh")
	}
}

// Code review item 10: an error page, an empty body or a JSON failure
// document with status 200 must fail the refresh, not count as
// success.
func TestM3UErrorPageFailsRefresh(t *testing.T) {
	cases := []struct {
		name string
		body string
	}{
		{"html page", "<html><body>404 not found</body></html>\n"},
		{"empty body", ""},
		{"json failure", `{"user_info":{"auth":0}}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := setupM3U(t)
			e.playlist.body = "#EXTM3U\n#EXTINF:-1 group-title=\"M\",Movie\nhttp://s/movie/u/p/1.mkv\n"
			id := e.addPlaylist(t)
			if err := e.refresh(t, id); err != nil {
				t.Fatal(err)
			}
			e.playlist.body = tc.body
			err := e.refresh(t, id)
			if err == nil {
				t.Fatal("expected the refresh to fail")
			}
			if got := e.count(t, "available=1"); got != 1 {
				t.Errorf("available = %d, want the old library kept (1)", got)
			}
			var lastErr string
			e.db.QueryRow("SELECT COALESCE(last_error,'') FROM sources WHERE id=?", id).Scan(&lastErr)
			if lastErr == "" {
				t.Error("last_error not stored")
			}
		})
	}

	// A 404 response fails even when the body is a valid playlist.
	e := setupM3U(t)
	e.playlist.srv.Close()
	notFound := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		w.Write([]byte("#EXTM3U\n#EXTINF:-1 group-title=\"M\",Movie\nhttp://s/movie/u/p/1.mkv\n"))
	}))
	t.Cleanup(notFound.Close)
	id := e.addPlaylistURL(t, notFound.URL+"/p.m3u")
	if err := e.refresh(t, id); err == nil {
		t.Fatal("expected the 404 to fail the refresh")
	}
}

// Code review item 36: a download that fails partway (the connection
// drops mid-body) rolls back: the old library is kept.
func TestM3UMidDownloadFailureRollsBack(t *testing.T) {
	e := setupM3U(t)
	e.playlist.body = "#EXTM3U\n#EXTINF:-1 group-title=\"M\",Movie One\nhttp://s/movie/u/p/1.mkv\n"
	id := e.addPlaylist(t)
	if err := e.refresh(t, id); err != nil {
		t.Fatal(err)
	}

	broken := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		w.Write([]byte("#EXTM3U\n#EXTINF:-1 group-title=\"M\",Movie Two\nhttp://s/movie/u/p/2.mkv\n"))
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		panic(http.ErrAbortHandler) // drop the connection mid-body
	}))
	t.Cleanup(broken.Close)
	if _, err := e.db.Exec(`UPDATE sources SET playlist_url=? WHERE id=?`, broken.URL+"/p.m3u", id); err != nil {
		t.Fatal(err)
	}

	if err := e.refresh(t, id); err == nil {
		t.Fatal("expected the broken download to fail the refresh")
	}
	if got := e.count(t, "available=1"); got != 1 {
		t.Errorf("available = %d, want the old library kept (1)", got)
	}
	if got := e.count(t, "external_key='2.mkv'"); got != 0 {
		t.Error("the half-downloaded playlist left an item behind")
	}
}

// Code review items 13 and 23: the source test chooses its path by
// kind; only wrong get.php credentials are an error.
func TestTestSourceByKind(t *testing.T) {
	e := setupM3U(t)

	// m3u_file cannot be added, so testing it must fail (decision 18).
	if _, err := e.lib.TestSource(context.Background(), library.SourceInput{
		Kind: "m3u_file", PlaylistURL: e.playlist.srv.URL,
	}); err == nil {
		t.Error("expected m3u_file to be refused")
	}

	// An empty or invalid playlist URL is an error, not a success.
	if _, err := e.lib.TestSource(context.Background(), library.SourceInput{
		Kind: "m3u_url",
	}); err == nil {
		t.Error("expected an empty playlist URL to be refused")
	}
	if _, err := e.lib.TestSource(context.Background(), library.SourceInput{
		Kind: "m3u_url", PlaylistURL: "ftp://host/p.m3u",
	}); err == nil {
		t.Error("expected a non-http playlist URL to be refused")
	}

	// An Xtream test with wrong credentials fails even when the
	// request also carries a playlist URL.
	if _, err := e.lib.TestSource(context.Background(), library.SourceInput{
		Kind: "xtream", BaseURL: e.panel, Username: e.fp.Username, Password: "wrong",
		PlaylistURL: e.playlist.srv.URL + "/p.m3u",
	}); err == nil {
		t.Error("expected wrong xtream credentials to be refused")
	}

	// A get.php URL on a host without a working player_api.php: the
	// source still imports as M3U, so the test succeeds without a
	// suggestion.
	noAPI := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.NotFound(w, r)
	}))
	t.Cleanup(noAPI.Close)
	res, err := e.lib.TestSource(context.Background(), library.SourceInput{
		Kind:        "m3u_url",
		PlaylistURL: noAPI.URL + "/get.php?username=u&password=p",
	})
	if err != nil {
		t.Fatalf("get.php without player_api.php: %v", err)
	}
	if res.SuggestXtream {
		t.Error("SuggestXtream = true, want false")
	}

	// A valid plain playlist URL still succeeds without being fetched
	// (decision 21).
	res, err = e.lib.TestSource(context.Background(), library.SourceInput{
		Kind: "m3u_url", PlaylistURL: "http://example.invalid/p.m3u",
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.SuggestXtream {
		t.Error("SuggestXtream = true for a plain playlist")
	}
}

// Code review item 3: validation errors must not quote the raw URL,
// which may contain credentials.
func TestValidationErrorsDoNotLeakURL(t *testing.T) {
	e := setupM3U(t)
	const secret = "hunter2"
	_, _, err := e.lib.AddSource(context.Background(), library.SourceInput{
		Name: "X", Kind: "m3u_url",
		PlaylistURL: "ftp://h/get.php?username=alice&password=" + secret,
	})
	if err == nil {
		t.Fatal("expected refusal")
	}
	if strings.Contains(err.Error(), secret) || strings.Contains(err.Error(), "alice") {
		t.Errorf("error leaks the URL: %v", err)
	}
	// Xtream: a pasted get.php link as base_url is normalized, never
	// stored raw.
	src, _, err := e.lib.AddSource(context.Background(), library.SourceInput{
		Name: "Panel", Kind: "xtream",
		BaseURL:  e.panel + "/get.php?username=" + e.fp.Username + "&password=" + e.fp.Password,
		Username: e.fp.Username, Password: e.fp.Password,
	})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(src.BaseURL, "get.php") || strings.Contains(src.BaseURL, e.fp.Password) {
		t.Errorf("base_url stored raw: %q", src.BaseURL)
	}
}

// Code review item 22: the account limits and the expiry date are
// saved with the credentials and limit max_parallel.
func TestAccountLimitsFollowThePanel(t *testing.T) {
	e := setupM3U(t)

	// Panel A allows one connection.
	panelA := fakeprovider.New()
	panelA.MaxConnections = 1
	srvA := httptest.NewServer(panelA.Handler())
	t.Cleanup(srvA.Close)

	src, _, err := e.lib.AddSource(context.Background(), library.SourceInput{
		Name: "A", Kind: "xtream", BaseURL: srvA.URL,
		Username: panelA.Username, Password: panelA.Password,
	})
	if err != nil {
		t.Fatal(err)
	}
	if src.ProviderMaxConnections != 1 {
		t.Fatalf("provider_max_connections = %d, want 1", src.ProviderMaxConnections)
	}

	// PATCH to panel B, which allows three: the saved limit follows.
	panelB := fakeprovider.New()
	srvB := httptest.NewServer(panelB.Handler())
	t.Cleanup(srvB.Close)
	five := 5
	updated, err := e.lib.UpdateSource(context.Background(), src.ID, library.UpdateInput{
		BaseURL: &srvB.URL, MaxParallel: &five, Password: &panelB.Password,
	})
	if err != nil {
		t.Fatal(err)
	}
	if updated.ProviderMaxConnections != 3 {
		t.Errorf("provider_max_connections = %d, want 3 after moving to panel B", updated.ProviderMaxConnections)
	}
	if updated.MaxParallel != 3 {
		t.Errorf("max_parallel = %d, want clamp to the new limit 3", updated.MaxParallel)
	}

	// The expiry date is refreshed on every refresh.
	if err := e.lib.Refresh(context.Background(), src.ID); err != nil {
		t.Fatal(err)
	}
	updated, _ = e.lib.GetSource(src.ID)
	if updated.ExpiresAt == 0 {
		t.Error("expires_at not saved after refresh")
	}
}

// Code review item 8: PATCH playlist_url changes the playlist of an
// M3U URL source and is refused for other kinds.
func TestPatchPlaylistURL(t *testing.T) {
	e := setupM3U(t)
	id := e.addPlaylist(t)

	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("#EXTM3U\n#EXTINF:-1 group-title=\"M\",Other Movie\nhttp://s/movie/u/p/555.mkv\n"))
	}))
	t.Cleanup(other.Close)

	newURL := other.URL + "/p.m3u"
	src, err := e.lib.UpdateSource(context.Background(), id, library.UpdateInput{PlaylistURL: &newURL})
	if err != nil {
		t.Fatal(err)
	}
	if src.PlaylistURL != newURL {
		t.Fatalf("playlist_url = %q, want %q", src.PlaylistURL, newURL)
	}
	if err := e.refresh(t, id); err != nil {
		t.Fatal(err)
	}
	if got := e.count(t, "external_key='555.mkv'"); got != 1 {
		t.Error("the refresh did not use the new playlist URL")
	}

	// An invalid new URL is refused and nothing changes.
	bad := "ftp://host/p.m3u"
	if _, err := e.lib.UpdateSource(context.Background(), id, library.UpdateInput{PlaylistURL: &bad}); err == nil {
		t.Error("expected an invalid playlist URL to be refused")
	}

	// Xtream sources have no playlist URL.
	xsrc, _, err := e.lib.AddSource(context.Background(), library.SourceInput{
		Name: "Panel", Kind: "xtream", BaseURL: e.panel,
		Username: e.fp.Username, Password: e.fp.Password,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.lib.UpdateSource(context.Background(), xsrc.ID, library.UpdateInput{PlaylistURL: &newURL}); err == nil {
		t.Error("expected playlist_url on an xtream source to be refused")
	}
}

// Code review item 28: an M3U series gets the year from its show name.
func TestM3USeriesYear(t *testing.T) {
	e := setupM3U(t)
	e.playlist.body = "#EXTM3U\n" +
		"#EXTINF:-1,The Office (2005) S01E01 Pilot\nhttp://s/series/u/p/1.mp4\n"
	id := e.addPlaylist(t)
	if err := e.refresh(t, id); err != nil {
		t.Fatal(err)
	}
	var year int
	var title string
	err := e.db.QueryRow(`SELECT COALESCE(year,0), title FROM items WHERE kind='series'`).Scan(&year, &title)
	if err != nil {
		t.Fatal(err)
	}
	if year != 2005 {
		t.Errorf("series year = %d, want 2005", year)
	}
	if title != "The Office (2005)" {
		t.Errorf("series title = %q, want the year kept in it", title)
	}
}

// Code review item 32: deleting an unknown source is a 404, not a 200.
func TestDeleteUnknownSource(t *testing.T) {
	e := setupM3U(t)
	if err := e.lib.DeleteSource(9999); !errors.Is(err, library.ErrSourceNotFound) {
		t.Errorf("err = %v, want ErrSourceNotFound", err)
	}
}

// Code review item 1: a refresh downloads outside the transaction and
// writers queue up, so concurrent refreshes and API writes succeed.
// (The old "database is locked" failures were timing dependent; the
// pragma and cascade behaviour is covered deterministically in
// store_test.go.)
func TestConcurrentRefreshAndWrites(t *testing.T) {
	e := setupM3U(t)

	// Two playlists of a few thousand entries each.
	big := func(offset int) string {
		var b strings.Builder
		b.WriteString("#EXTM3U\n")
		for i := 0; i < 3000; i++ {
			fmt.Fprintf(&b, "#EXTINF:-1 group-title=\"M\",Movie %d\nhttp://s/movie/u/p/%d.mkv\n", offset+i, offset+i)
		}
		return b.String()
	}
	e.playlist.body = big(0)
	id1 := e.addPlaylist(t)

	e.playlist.body = big(100000)
	id2 := e.addPlaylist(t)

	// Refresh both sources at the same time and write from a third
	// goroutine while they run.
	wg := make(chan struct{}, 2)
	err1 := make(chan error, 1)
	err2 := make(chan error, 1)
	if err := e.lib.BeginRefresh(id1); err != nil {
		t.Fatal(err)
	}
	if err := e.lib.BeginRefresh(id2); err != nil {
		t.Fatal(err)
	}
	go func() { err1 <- e.lib.Refresh(context.Background(), id1); wg <- struct{}{} }()
	go func() { err2 <- e.lib.Refresh(context.Background(), id2); wg <- struct{}{} }()

	writeErr := make(chan error, 1)
	go func() {
		name := "concurrent"
		for i := 0; i < 20; i++ {
			if _, err := e.lib.UpdateSource(context.Background(), id1, library.UpdateInput{Name: &name}); err != nil {
				writeErr <- fmt.Errorf("update %d: %w", i, err)
				return
			}
		}
		writeErr <- nil
	}()

	if err := <-writeErr; err != nil {
		t.Fatal(err)
	}
	if err := <-err1; err != nil {
		t.Errorf("refresh 1: %v", err)
	}
	if err := <-err2; err != nil {
		t.Errorf("refresh 2: %v", err)
	}
	<-wg
	<-wg
	if got := e.count(t, "kind='movie' AND available=1"); got != 6000 {
		t.Errorf("movies = %d, want 6000", got)
	}
}

// Code review item A: three films whose URLs share a last path
// segment but live in different folders import as three rows, not
// one (the old loose key rule overwrote them).
func TestM3USameNameDifferentFolders(t *testing.T) {
	e := setupM3U(t)
	e.playlist.body = "#EXTM3U\n" +
		"#EXTINF:-1, Film One\nhttp://s/movie/u/p/1.mkv\n" +
		"#EXTINF:-1, Film Two\nhttp://s/movie/classics/1.mkv\n" +
		"#EXTINF:-1, Film Three\nhttp://s/movie/backup/1.mkv\n"
	id := e.addPlaylist(t)
	if err := e.refresh(t, id); err != nil {
		t.Fatal(err)
	}
	if got := e.count(t, "kind='movie' AND available=1"); got != 3 {
		t.Errorf("movies = %d, want 3 (same-named files must not collide)", got)
	}
	// A refresh again keeps the three rows and adds nothing.
	if err := e.refresh(t, id); err != nil {
		t.Fatal(err)
	}
	if got := e.count(t, "kind='movie' AND available=1"); got != 3 {
		t.Errorf("movies after second refresh = %d, want 3", got)
	}
}

// addPlaylistURL adds an M3U source with an explicit URL.
func (e *m3uEnv) addPlaylistURL(t *testing.T, url string) int64 {
	t.Helper()
	src, _, err := e.lib.AddSource(context.Background(), library.SourceInput{
		Name: "Playlist", Kind: "m3u_url", PlaylistURL: url,
	})
	if err != nil {
		t.Fatal(err)
	}
	return src.ID
}
