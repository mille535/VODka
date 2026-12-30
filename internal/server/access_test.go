package server_test

// Tests for the M1-M3 code review fixes in the HTTP layer: Host and
// Origin checks (item 17), 404 for unknown sources (item 32) and the
// JSON body size limit (item 33).

import (
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"vodka/internal/config"
	"vodka/internal/server"
)

// newAccessServer builds a server handler with the given allowed
// hosts and returns an httptest server whose Host header is the
// loopback address.
func newAccessServer(t *testing.T, allowed []string) *httptest.Server {
	t.Helper()
	cfg := &config.Config{Listen: "127.0.0.1:0", AllowedHosts: allowed}
	srv, err := server.New(cfg, slog.Default(), nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	return ts
}

func getWithHost(t *testing.T, url, host string) *http.Response {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, url+"/healthz", nil)
	if err != nil {
		t.Fatal(err)
	}
	if host != "" {
		req.Host = host
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	return resp
}

// Item 17: a foreign Host header is refused (DNS rebinding), while
// localhost, IP literals and the allowed list pass. Host comparison
// ignores the port: the API tests run on random ports.
func TestHostHeaderCheck(t *testing.T) {
	ts := newAccessServer(t, []string{"tv.example", "TV.Other"})

	if resp := getWithHost(t, ts.URL, "127.0.0.1:9999"); resp.StatusCode != http.StatusOK {
		t.Errorf("IP host: status %d, want 200", resp.StatusCode)
	}
	if resp := getWithHost(t, ts.URL, "localhost:1234"); resp.StatusCode != http.StatusOK {
		t.Errorf("localhost host: status %d, want 200", resp.StatusCode)
	}
	if resp := getWithHost(t, ts.URL, "tv.example"); resp.StatusCode != http.StatusOK {
		t.Errorf("allowed host: status %d, want 200", resp.StatusCode)
	}
	if resp := getWithHost(t, ts.URL, "tv.other:8080"); resp.StatusCode != http.StatusOK {
		t.Errorf("allowed host with port: status %d, want 200", resp.StatusCode)
	}
	if resp := getWithHost(t, ts.URL, "evil.example"); resp.StatusCode != http.StatusForbidden {
		t.Errorf("foreign host: status %d, want 403", resp.StatusCode)
	}
	if resp := getWithHost(t, ts.URL, ""); resp.StatusCode != http.StatusOK {
		t.Errorf("default host: status %d, want 200", resp.StatusCode)
	}
}

// Item 17: state-changing requests with a foreign Origin are refused;
// a matching Origin or no Origin at all passes the check.
func TestOriginCheck(t *testing.T) {
	e := newAPI(t)

	post := func(origin string) int {
		body := `{"name":"x","kind":"xtream","base_url":"http://127.0.0.1:1","username":"u","password":"p"}`
		req, err := http.NewRequest(http.MethodPost, e.http.URL+"/api/sources", strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/json")
		if origin != "" {
			req.Header.Set("Origin", origin)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}

	// No Origin (a script, not a browser page): passes the check. The
	// request then fails on the dead panel with a 400, not a 403.
	if code := post(""); code == http.StatusForbidden {
		t.Error("request without Origin was refused by the Origin check")
	}
	// A foreign Origin: refused before the handler runs.
	if code := post("http://evil.example"); code != http.StatusForbidden {
		t.Errorf("foreign Origin: status %d, want 403", code)
	}
	// The server's own address: allowed.
	host := strings.TrimPrefix(e.http.URL, "http://")
	if code := post("http://" + host); code == http.StatusForbidden {
		t.Errorf("same-origin: status %d, want not 403", code)
	}
	// A listed host: allowed.
	e2 := newAPIWithHosts(t, []string{"tv.example"})
	req, _ := http.NewRequest(http.MethodPost, e2.http.URL+"/api/sources",
		strings.NewReader(`{"name":"x","kind":"xtream","base_url":"http://127.0.0.1:1","username":"u","password":"p"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", "http://tv.example")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode == http.StatusForbidden {
		t.Error("listed Origin was refused")
	}
}

// newAPIWithHosts is newAPI with a configured allowed-hosts list.
func newAPIWithHosts(t *testing.T, allowed []string) *apiEnv {
	t.Helper()
	env := newAPI(t)
	// Rebuild the server with allowed hosts; the database and the fake
	// panel stay the same.
	srv, err := server.New(&config.Config{Listen: "127.0.0.1:0", AllowedHosts: allowed},
		slog.Default(), nil, env.lib, nil)
	if err != nil {
		t.Fatal(err)
	}
	srvTs := httptest.NewServer(srv.Handler())
	t.Cleanup(srvTs.Close)
	env.http = srvTs
	return env
}

// Item 32: deleting an unknown source is a 404.
func TestDeleteUnknownSourceIs404(t *testing.T) {
	e := newAPI(t)
	if status, _ := e.do(t, "DELETE", "/api/sources/9999", nil); status != http.StatusNotFound {
		t.Errorf("delete unknown source: status %d, want 404", status)
	}
}

// Item 33: an oversized JSON body is refused.
func TestOversizedBodyRefused(t *testing.T) {
	e := newAPI(t)
	big := `{"name":"` + strings.Repeat("x", 2<<20) + `"}`
	req, err := http.NewRequest(http.MethodPost, e.http.URL+"/api/sources", strings.NewReader(big))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("oversized body: status %d, want 400", resp.StatusCode)
	}
}
