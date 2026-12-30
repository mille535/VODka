package server_test

import (
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"vodka"
	"vodka/internal/config"
	"vodka/internal/server"
)

// M1 check: starting on 0.0.0.0 without a password is refused.
func TestRefuseNonLoopbackWithoutPassword(t *testing.T) {
	log := slog.Default()
	_, err := server.New(&config.Config{Listen: "0.0.0.0:8787"}, log, nil, nil, nil)
	if err == nil {
		t.Fatal("expected refusal to listen on 0.0.0.0 without a password")
	}

	_, err = server.New(&config.Config{Listen: "192.168.1.10:8787"}, log, nil, nil, nil)
	if err == nil {
		t.Fatal("expected refusal to listen on a LAN address without a password")
	}
}

func TestLoopbackAllowedWithoutPassword(t *testing.T) {
	log := slog.Default()
	for _, addr := range []string{"127.0.0.1:8787", "[::1]:8787", "localhost:8787"} {
		if _, err := server.New(&config.Config{Listen: addr}, log, nil, nil, nil); err != nil {
			t.Errorf("expected %s to be allowed: %v", addr, err)
		}
	}
}

func TestNonLoopbackAllowedWithPassword(t *testing.T) {
	log := slog.Default()
	if _, err := server.New(&config.Config{Listen: "0.0.0.0:8787", Password: "hunter2"}, log, nil, nil, nil); err != nil {
		t.Errorf("expected non-loopback with password to be allowed: %v", err)
	}
}

func TestInvalidListenAddress(t *testing.T) {
	if _, err := server.New(&config.Config{Listen: "not-an-address"}, slog.Default(), nil, nil, nil); err == nil {
		t.Fatal("expected error for invalid listen address")
	}
}

// The M4 interface must be reachable at "/": index.html at the root,
// the modules beside it, and the CSP header (spec sections 3 and 10).
func TestInterfaceServedOverHTTP(t *testing.T) {
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	srv, err := server.New(&config.Config{Listen: "127.0.0.1:0"}, log, vodka.WebFS, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	resp, err := http.Get(ts.URL + "/")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("GET /: status %d", resp.StatusCode)
	}
	if csp := resp.Header.Get("Content-Security-Policy"); !strings.Contains(csp, "default-src 'self'") {
		t.Errorf("CSP header = %q", csp)
	}
	buf := new(strings.Builder)
	io.Copy(buf, resp.Body)
	if !strings.Contains(buf.String(), "<title>VODka</title>") {
		t.Errorf("GET / did not return the interface: %s", buf.String())
	}

	for _, path := range []string{"/app.js", "/messages.js", "/urlstate.js", "/selection.js", "/style.css"} {
		resp, err := http.Get(ts.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != 200 {
			t.Errorf("GET %s: status %d", path, resp.StatusCode)
		}
	}
}
