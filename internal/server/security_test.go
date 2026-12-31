package server_test

import (
	"path/filepath"
	"bytes"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"vodka/internal/config"
	"vodka/internal/library"
	"vodka/internal/redact"
	"vodka/internal/server"
	"vodka/internal/store"
)

func rawRequest(t *testing.T, e *apiEnv, method, path string, headers map[string]string, body string, contentType string) (int, string) {
	t.Helper()
	var rdr io.Reader
	if body != "" {
		rdr = strings.NewReader(body)
	}
	req, err := http.NewRequest(method, e.http.URL+path, rdr)
	if err != nil {
		t.Fatal(err)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

// F31: foreign origins must be refused; own origin and listed hosts work.
func TestF31OriginCheck(t *testing.T) {
	e := newAPI(t)
	for _, origin := range []string{"http://203.0.113.5", "http://localhost:3000", "http://127.0.0.1:1", "http://[::1]:3000", "null"} {
		status, _ := rawRequest(t, e, "POST", "/api/jobs/actions", map[string]string{"Origin": origin}, `{"action":"cancel","all":true}`, "application/json")
		if status != http.StatusForbidden {
			t.Errorf("origin %s: status %d, want 403", origin, status)
		}
	}
	// Own origin (Host header) is not 403.
	status, _ := rawRequest(t, e, "POST", "/api/jobs/actions", map[string]string{"Origin": e.http.URL}, `{"action":"cancel","all":true}`, "application/json")
	if status == http.StatusForbidden {
		t.Errorf("own origin refused: %d", status)
	}
	// text/plain body is refused with 415.
	status, _ = rawRequest(t, e, "POST", "/api/jobs/actions", map[string]string{"Origin": e.http.URL}, `{"action":"cancel"}`, "text/plain")
	if status != http.StatusUnsupportedMediaType {
		t.Errorf("text/plain: status %d, want 415", status)
	}
}

// F32: download_dir refused on non-loopback; templates without .{ext} refused.
func TestF32DownloadDirAndTemplates(t *testing.T) {
	e := newAPI(t)
	// Loopback: absolute works, relative refused.
	status, body := e.do(t, "PATCH", "/api/settings", map[string]any{"download_dir": "relative/path"})
	if status != 400 {
		t.Errorf("relative download_dir: %d %v", status, body)
	}
	status, _ = e.do(t, "PATCH", "/api/settings", map[string]any{"download_dir": filepath.Join(t.TempDir(), "dl")})
	if status != 200 {
		t.Errorf("absolute download_dir on loopback: %d", status)
	}
	for _, tmpl := range []string{"x.desktop", "authorized_keys2", "{title}"} {
		status, _ = e.do(t, "PATCH", "/api/settings", map[string]any{"movie_template": tmpl})
		if status != 400 {
			t.Errorf("template %q: status %d, want 400", tmpl, status)
		}
	}
	// Non-loopback with password: download_dir refused.
	db, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	lib := library.New(db, redact.New(), slog.New(slog.NewTextHandler(io.Discard, nil)))
	srv, err := server.New(&config.Config{Listen: "0.0.0.0:0", Password: "pw"}, slog.New(slog.NewTextHandler(io.Discard, nil)), nil, lib, redact.New())
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	req, _ := http.NewRequest("PATCH", ts.URL+"/api/settings", bytes.NewReader([]byte(`{"download_dir":"` + filepath.Join(t.TempDir(), "dl") + `"}`)))
	req.Header.Set("Content-Type", "application/json")
	resp, _ := http.DefaultClient.Do(req)
	if resp.StatusCode != 400 {
		t.Errorf("download_dir on 0.0.0.0: status %d, want 400", resp.StatusCode)
	}
}

// F34: cross-site fetch and missing X-VODka header refused on episodes.
func TestF34EpisodesGate(t *testing.T) {
	e := newAPI(t)
	seed(t, e, `INSERT INTO sources (id, name, kind, max_parallel) VALUES (1, 'S', 'xtream', 1)`)
	seedItem(t, e, 10, 1, "series", "k1", "Show", nil)
	status, _ := rawRequest(t, e, "GET", "/api/items/10/episodes", map[string]string{"Sec-Fetch-Site": "cross-site", "X-VODka": "1"}, "", "")
	if status != 403 {
		t.Errorf("cross-site episodes: %d, want 403", status)
	}
	status, _ = rawRequest(t, e, "GET", "/api/items/10/episodes", nil, "", "")
	if status != 403 {
		t.Errorf("no X-VODka header: %d, want 403", status)
	}
}

// F37: CSP frame-ancestors and nosniff everywhere.
func TestF37SecurityHeaders(t *testing.T) {
	e := newAPI(t)
	for _, path := range []string{"/", "/api/jobs", "/api/nonexistent"} {
		resp, err := http.Get(e.http.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		csp := resp.Header.Get("Content-Security-Policy")
		if !strings.Contains(csp, "frame-ancestors 'none'") {
			t.Errorf("%s: CSP %q missing frame-ancestors", path, csp)
		}
		if resp.Header.Get("X-Content-Type-Options") != "nosniff" {
			t.Errorf("%s: missing nosniff", path)
		}
		resp.Body.Close()
	}
}

// F38: poster at a closed port returns 502 without host/port.
func TestF38PosterErrorHidesAddress(t *testing.T) {
	e := newAPI(t)
	seed(t, e, `INSERT INTO sources (id, name, kind, max_parallel) VALUES (1, 'S', 'xtream', 1)`)
	seedItem(t, e, 10, 1, "movie", "k1", "X", map[string]any{"poster_url": "http://127.0.0.1:1/p.jpg"})
	status, _, raw := get(t, e, "/api/items/10/poster")
	if status != 502 {
		t.Fatalf("poster status %d, want 502", status)
	}
	if strings.Contains(raw, "127.0.0.1") || strings.Contains(raw, ":1") {
		t.Fatalf("poster error leaks address: %s", raw)
	}
}
