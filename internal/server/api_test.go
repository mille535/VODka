package server_test

// End-to-end tests of the source API (M2 check: "A source can be
// tested, added and refreshed through the API") against the fake
// provider.

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"vodka/internal/config"
	"vodka/internal/fakeprovider"
	"vodka/internal/library"
	"vodka/internal/redact"
	"vodka/internal/server"
	"vodka/internal/store"
)

type apiEnv struct {
	http     *httptest.Server
	panelURL string
	db       *store.DB
	lib      *library.Library
	fp       *fakeprovider.Server
}

func newAPI(t *testing.T) *apiEnv {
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
	panel := httptest.NewServer(fp.Handler())
	t.Cleanup(panel.Close)

	srv, err := server.New(&config.Config{Listen: "127.0.0.1:0"}, log, nil, lib, red)
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	return &apiEnv{http: ts, panelURL: panel.URL, db: db, lib: lib, fp: fp}
}

func (e *apiEnv) do(t *testing.T, method, path string, body any) (int, map[string]any) {
	t.Helper()
	var rdr io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		rdr = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, e.http.URL+path, rdr)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	var out map[string]any
	if len(data) > 0 {
		if err := json.Unmarshal(data, &out); err != nil {
			t.Fatalf("response is not JSON (%s): %v", data, err)
		}
	}
	return resp.StatusCode, out
}

// addSource posts a valid source and returns its JSON.
func (e *apiEnv) addSource(t *testing.T) map[string]any {
	t.Helper()
	status, body := e.do(t, "POST", "/api/sources", map[string]any{
		"name": "Panel", "kind": "xtream", "base_url": e.panelURL,
		"username": e.fp.Username, "password": e.fp.Password,
	})
	if status != http.StatusCreated {
		t.Fatalf("add source: status %d, body %v", status, body)
	}
	return body["source"].(map[string]any)
}

func TestSourceAPILifecycle(t *testing.T) {
	e := newAPI(t)

	// POST /api/sources/test with wrong credentials: error envelope,
	// no password in the message.
	status, body := e.do(t, "POST", "/api/sources/test", map[string]any{
		"kind": "xtream", "base_url": e.panelURL,
		"username": e.fp.Username, "password": "wrong",
	})
	if status != http.StatusBadRequest {
		t.Errorf("test with wrong credentials: status %d, want 400", status)
	}
	errObj, _ := body["error"].(map[string]any)
	if errObj == nil || errObj["code"] == nil || errObj["message"] == nil {
		t.Fatalf("expected {error:{code,message}}, got %v", body)
	}
	if strings.Contains(errObj["message"].(string), e.fp.Password) {
		t.Errorf("error message leaks the password: %v", errObj["message"])
	}

	// Valid test: account details, without saving anything.
	status, body = e.do(t, "POST", "/api/sources/test", map[string]any{
		"kind": "xtream", "base_url": e.panelURL,
		"username": e.fp.Username, "password": e.fp.Password,
	})
	if status != http.StatusOK {
		t.Fatalf("valid test: status %d, body %v", status, body)
	}
	if body["status"] != "Active" || body["max_connections"] != float64(3) {
		t.Errorf("account = %v", body)
	}
	var count int
	e.db.QueryRow("SELECT COUNT(*) FROM sources").Scan(&count)
	if count != 0 {
		t.Error("test endpoint saved a source")
	}

	// Unsupported kind.
	if status, _ := e.do(t, "POST", "/api/sources", map[string]any{
		"name": "x", "kind": "m3u_url", "base_url": e.panelURL,
	}); status != http.StatusBadRequest {
		t.Errorf("m3u kind: status %d, want 400", status)
	}

	// Add the source.
	status, body = e.do(t, "POST", "/api/sources", map[string]any{
		"name": "Panel", "kind": "xtream", "base_url": e.panelURL,
		"username": e.fp.Username, "password": e.fp.Password,
	})
	if status != http.StatusCreated {
		t.Fatalf("add: status %d, body %v", status, body)
	}
	src, _ := body["source"].(map[string]any)
	if src == nil {
		t.Fatalf("no source in response: %v", body)
	}
	if src["password_set"] != true {
		t.Errorf("password_set = %v", src["password_set"])
	}
	for _, forbidden := range []string{"password", "playlist_url", "stream_url"} {
		if _, ok := src[forbidden]; ok {
			t.Errorf("response contains %q", forbidden)
		}
	}
	id := strconv.FormatInt(int64(src["id"].(float64)), 10)

	// Refresh returns 202 and eventually fills the library.
	status, body = e.do(t, "POST", "/api/sources/"+id+"/refresh", nil)
	if status != http.StatusAccepted {
		t.Fatalf("refresh: status %d, body %v", status, body)
	}
	deadline := time.Now().Add(5 * time.Second)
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
	var items int
	e.db.QueryRow("SELECT COUNT(*) FROM items WHERE available=1").Scan(&items)
	if items != 5 {
		t.Errorf("available items = %d, want 5", items)
	}

	// The list response never contains credentials.
	_, body = e.do(t, "GET", "/api/sources", nil)
	raw, _ := json.Marshal(body)
	if strings.Contains(string(raw), e.fp.Password) {
		t.Errorf("GET /api/sources leaks the password: %s", raw)
	}

	// PATCH renames and clamps max_parallel.
	status, body = e.do(t, "PATCH", "/api/sources/"+id, map[string]any{"name": "Renamed"})
	if status != http.StatusOK {
		t.Fatalf("patch: status %d", status)
	}
	if s := body["source"].(map[string]any); s["name"] != "Renamed" {
		t.Errorf("name = %v", s["name"])
	}
	status, body = e.do(t, "PATCH", "/api/sources/"+id, map[string]any{"max_parallel": 10})
	if status != http.StatusOK {
		t.Fatalf("patch max_parallel: status %d", status)
	}
	if s := body["source"].(map[string]any); s["max_parallel"] != float64(3) {
		t.Errorf("max_parallel = %v, want clamp to 3", s["max_parallel"])
	}

	// DELETE removes the source.
	if status, _ := e.do(t, "DELETE", "/api/sources/"+id, nil); status != http.StatusOK {
		t.Errorf("delete: status %d", status)
	}
	_, body = e.do(t, "GET", "/api/sources", nil)
	if list, _ := body["sources"].([]any); len(list) != 0 {
		t.Errorf("sources after delete: %v", body)
	}
}

func TestRefreshNotFoundAndConflict(t *testing.T) {
	e := newAPI(t)

	if status, _ := e.do(t, "POST", "/api/sources/999/refresh", nil); status != http.StatusNotFound {
		t.Errorf("unknown source: status %d, want 404", status)
	}

	src := e.addSource(t)
	id := strconv.FormatInt(int64(src["id"].(float64)), 10)

	// Hold a refresh open, then ask for another.
	if err := e.lib.BeginRefresh(int64(src["id"].(float64))); err != nil {
		t.Fatal(err)
	}
	defer e.lib.Refresh(context.Background(), int64(src["id"].(float64)))

	status, body := e.do(t, "POST", "/api/sources/"+id+"/refresh", nil)
	if status != http.StatusConflict {
		t.Errorf("second refresh: status %d, want 409", status)
	}
	if errObj, _ := body["error"].(map[string]any); errObj == nil || errObj["code"] != "refresh_in_progress" {
		t.Errorf("error = %v", body["error"])
	}
}
