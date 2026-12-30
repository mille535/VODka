package server_test

// End-to-end tests of the M3U source API (milestone M3): add,
// refresh and the Xtream suggestion for get.php playlist URLs.

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"vodka/internal/fakeprovider"
)

func TestM3USourceAPILifecycle(t *testing.T) {
	e := newAPI(t)

	// An M3U host serving a generated playlist.
	fp2 := fakeprovider.New()
	m3uSrv := httptest.NewServer(fp2.PlaylistHandler(fakeprovider.M3UOptions{
		Movies: 3, Episodes: 2, Live: 1, Unrecognized: 1,
	}))
	t.Cleanup(m3uSrv.Close)

	// Add the M3U source.
	status, body := e.do(t, "POST", "/api/sources", map[string]any{
		"name": "Playlist", "kind": "m3u_url", "playlist_url": m3uSrv.URL + "/p.m3u",
	})
	if status != http.StatusCreated {
		t.Fatalf("add m3u source: status %d, body %v", status, body)
	}
	src := body["source"].(map[string]any)
	if src["kind"] != "m3u_url" {
		t.Errorf("kind = %v", src["kind"])
	}
	// The playlist URL is a credential-adjacent value: never sent back.
	for _, forbidden := range []string{"playlist_url", "stream_url", "password"} {
		if _, ok := src[forbidden]; ok {
			t.Errorf("response contains %q", forbidden)
		}
	}
	id := strconv.FormatInt(int64(src["id"].(float64)), 10)

	// Refresh and wait for it to finish.
	if status, _ := e.do(t, "POST", "/api/sources/"+id+"/refresh", nil); status != http.StatusAccepted {
		t.Fatalf("refresh: status %d", status)
	}
	deadline := time.Now().Add(10 * time.Second)
	for {
		_, body = e.do(t, "GET", "/api/sources", nil)
		if list, _ := body["sources"].([]any); len(list) == 1 {
			if s := list[0].(map[string]any); s["last_refresh_at"].(float64) > 0 {
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatal("refresh did not finish in time")
		}
		time.Sleep(10 * time.Millisecond)
	}
	var items, episodes, series int
	e.db.QueryRow("SELECT COUNT(*) FROM items WHERE kind='movie' AND available=1").Scan(&items)
	e.db.QueryRow("SELECT COUNT(*) FROM items WHERE kind='episode' AND available=1").Scan(&episodes)
	e.db.QueryRow("SELECT COUNT(*) FROM items WHERE kind='series' AND available=1").Scan(&series)
	if items != 3 || episodes != 2 || series != 1 {
		t.Errorf("items = %d movies, %d episodes, %d series; want 3/2/1", items, episodes, series)
	}

	// The list response never contains the playlist URL.
	_, body = e.do(t, "GET", "/api/sources", nil)
	raw, _ := json.Marshal(body)
	if strings.Contains(string(raw), m3uSrv.URL) {
		t.Errorf("GET /api/sources leaks the playlist URL: %s", raw)
	}
}

func TestM3UTestEndpointSuggestsXtream(t *testing.T) {
	e := newAPI(t)

	// A get.php playlist URL with working credentials: the response
	// suggests Xtream but never contains the credentials.
	getPHP := e.panelURL + "/get.php?username=" + e.fp.Username + "&password=" + e.fp.Password
	status, body := e.do(t, "POST", "/api/sources/test", map[string]any{
		"kind": "m3u_url", "playlist_url": getPHP,
	})
	if status != http.StatusOK {
		t.Fatalf("test get.php: status %d, body %v", status, body)
	}
	if body["xtream_suggestion"] != true {
		t.Errorf("xtream_suggestion = %v, want true", body["xtream_suggestion"])
	}
	if body["suggested_base_url"] != e.panelURL {
		t.Errorf("suggested_base_url = %v", body["suggested_base_url"])
	}
	if body["status"] != "Active" {
		t.Errorf("account = %v", body)
	}
	raw, _ := json.Marshal(body)
	if strings.Contains(string(raw), e.fp.Password) {
		t.Errorf("response leaks the password: %s", raw)
	}

	// A plain playlist URL: no suggestion, no error.
	status, body = e.do(t, "POST", "/api/sources/test", map[string]any{
		"kind": "m3u_url", "playlist_url": "http://example.invalid/p.m3u",
	})
	if status != http.StatusOK {
		t.Fatalf("test plain playlist: status %d, body %v", status, body)
	}
	if body["xtream_suggestion"] != false {
		t.Errorf("xtream_suggestion = %v, want false", body["xtream_suggestion"])
	}

	// Bad get.php credentials: an error envelope.
	badPHP := e.panelURL + "/get.php?username=" + e.fp.Username + "&password=wrong"
	if status, _ := e.do(t, "POST", "/api/sources/test", map[string]any{
		"kind": "m3u_url", "playlist_url": badPHP,
	}); status != http.StatusBadRequest {
		t.Errorf("bad get.php credentials: status %d, want 400", status)
	}

	// Adding an M3U source without a playlist URL is refused.
	if status, _ := e.do(t, "POST", "/api/sources", map[string]any{
		"name": "x", "kind": "m3u_url",
	}); status != http.StatusBadRequest {
		t.Errorf("add without playlist_url: status %d, want 400", status)
	}
}
