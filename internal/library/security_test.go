package library_test

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"log/slog"
	"vodka/internal/fakeprovider"
	"vodka/internal/library"
	"vodka/internal/redact"
	"vodka/internal/store"
)

// F29: moving a source to a new address without the password must be
// refused before any request, and the source must be unchanged.
func TestF29AddressChangeRequiresPassword(t *testing.T) {
	e := setupM3U(t)
	panelA := fakeprovider.New()
	srvA := httptest.NewServer(panelA.Handler())
	t.Cleanup(srvA.Close)
	var reqsB atomic.Int32
	panelB := fakeprovider.New()
	handlerB := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reqsB.Add(1)
		panelB.Handler().ServeHTTP(w, r)
	})
	srvB := httptest.NewServer(handlerB)
	t.Cleanup(srvB.Close)
	src, _, err := e.lib.AddSource(context.Background(), library.SourceInput{
		Name: "A", Kind: "xtream", BaseURL: srvA.URL,
		Username: panelA.Username, Password: panelA.Password,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.lib.UpdateSource(context.Background(), src.ID, library.UpdateInput{BaseURL: &srvB.URL}); err == nil {
		t.Fatal("address change without password accepted")
	}
	if reqsB.Load() != 0 {
		t.Fatalf("panel B received %d requests", reqsB.Load())
	}
	after, _ := e.lib.GetSource(src.ID)
	if after.BaseURL != src.BaseURL {
		t.Fatalf("source changed: %q -> %q", src.BaseURL, after.BaseURL)
	}
	// With the password it works.
	if _, err := e.lib.UpdateSource(context.Background(), src.ID, library.UpdateInput{
		BaseURL: &srvB.URL, Password: &panelB.Password,
	}); err != nil {
		t.Fatalf("address change with password failed: %v", err)
	}
}

// F30: after a restart, opening a series with a dead panel must not
// leak credentials into the stored error, the return value or the log.
func TestF30EpisodesAfterRestartNoLeak(t *testing.T) {
	db, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	const user, pass = "alice", "sup3rsecret"
	if _, err := db.Exec(`INSERT INTO sources (id, name, kind, base_url, username, password, max_parallel)
		VALUES (1, 'Dead', 'xtream', 'http://127.0.0.1:1', ?, ?, 1)`, user, pass); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO items (id, source_id, kind, external_key, title, search_title, sort_title, available)
		VALUES (1, 1, 'series', '42', 'Show', 'show', 'show', 1)`); err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	log := slog.New(redact.New().Handler(slog.NewTextHandler(&buf, nil)))
	lib := library.New(db, redact.New(), log)
	_, err = lib.Episodes(context.Background(), 1, false)
	if err == nil {
		t.Fatal("expected episodes error")
	}
	var lastErr string
	db.QueryRow(`SELECT COALESCE(last_error,'') FROM sources WHERE id=1`).Scan(&lastErr)
	for _, secret := range []string{user, pass} {
		if strings.Contains(lastErr, secret) || strings.Contains(err.Error(), secret) || strings.Contains(buf.String(), secret) {
			t.Fatalf("leak of %q: last_error=%q err=%v log=%s", secret, lastErr, err, buf.String())
		}
	}
}

// F30: New() cleans stored errors written before restart.
func TestF30NewCleansStoredErrors(t *testing.T) {
	db, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	const pass = "hunter2"
	if _, err := db.Exec(`INSERT INTO sources (id, name, kind, base_url, username, password, max_parallel, last_error)
		VALUES (1, 'S', 'xtream', 'http://127.0.0.1:1', 'alice', ?, 1, 'Get http://127.0.0.1:1/player_api.php?username=alice&password=`+pass+`')`, pass); err != nil {
		t.Fatal(err)
	}
	library.New(db, redact.New(), slog.New(slog.NewTextHandler(ioDiscard{}, nil)))
	var lastErr string
	db.QueryRow(`SELECT last_error FROM sources WHERE id=1`).Scan(&lastErr)
	if strings.Contains(lastErr, pass) {
		t.Fatalf("stored error not cleaned: %q", lastErr)
	}
}

type ioDiscard struct{}

func (ioDiscard) Write(p []byte) (int, error) { return len(p), nil }
