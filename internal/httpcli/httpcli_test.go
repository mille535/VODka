package httpcli_test

// Tests for the provider HTTP client policy (code review items 4, 6,
// 21): redirects must not carry the Referer (it would contain the
// credentials), long redirect chains are refused, a silent server is
// cut off with a clear error, header timeouts work and oversized
// responses are rejected.

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"vodka/internal/httpcli"
)

// Item 4: a redirect to another host must not receive the Referer,
// which Go fills with the original URL (credentials and all).
func TestRedirectStripsReferer(t *testing.T) {
	var gotReferer string
	var seen atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen.Add(1)
		gotReferer = r.Header.Get("Referer")
		w.Write([]byte("ok"))
	}))
	defer target.Close()

	start := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL+"/x", http.StatusFound)
	}))
	defer start.Close()

	c := httpcli.New(httpcli.Options{})
	req, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, start.URL+"/get.php?username=alice&password=hunter2", nil)
	resp, err := c.Do(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if seen.Load() != 1 {
		t.Fatalf("target saw %d requests, want 1", seen.Load())
	}
	if gotReferer != "" {
		t.Errorf("redirect target received Referer %q, want none", gotReferer)
	}
}

func TestTooManyRedirectsRefused(t *testing.T) {
	// A chain of 15 self-redirects; the client must stop at 10.
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		http.Redirect(w, r, "/loop", http.StatusFound)
	}))
	defer srv.Close()

	c := httpcli.New(httpcli.Options{})
	req, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, srv.URL+"/loop", nil)
	resp, err := c.Do(context.Background(), req)
	if err == nil {
		resp.Body.Close()
		t.Fatal("expected the redirect chain to be refused")
	}
	if n := hits.Load(); n > 11 {
		t.Errorf("redirect chain ran %d times, want at most 11", n)
	}
}

// Item 6: a server that sends headers and then nothing must be
// aborted with a clear error, not a hung request.
func TestNoDataTimeout(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		// Never send body data; exit when the client goes away so
		// srv.Close does not hang.
		<-r.Context().Done()
	}))
	defer srv.Close()

	c := httpcli.New(httpcli.Options{NoData: 100 * time.Millisecond})
	req, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, srv.URL+"/playlist.m3u", nil)
	resp, err := c.Do(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	buf := make([]byte, 16)
	_, err = resp.Body.Read(buf)
	if !errors.Is(err, httpcli.ErrNoData) {
		t.Fatalf("read error = %v, want ErrNoData", err)
	}
}

// A server that keeps sending data must not be cut off.
func TestDataKeepsConnectionAlive(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		for i := 0; i < 5; i++ {
			w.Write([]byte("data"))
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
			time.Sleep(30 * time.Millisecond)
		}
	}))
	defer srv.Close()

	c := httpcli.New(httpcli.Options{NoData: 500 * time.Millisecond})
	req, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, srv.URL+"/playlist.m3u", nil)
	resp, err := c.Do(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	all, err := readAll(resp.Body)
	if err != nil {
		t.Fatalf("reading a live stream failed: %v", err)
	}
	if len(all) != 20 {
		t.Errorf("body length = %d, want 20", len(all))
	}
}

// Item 6: the response size cap must stop an endless body.
func TestMaxBytes(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		chunk := strings.Repeat("x", 1024)
		for i := 0; i < 100; i++ { // 100 KB, limit is 10 KB
			w.Write([]byte(chunk))
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
		}
	}))
	defer srv.Close()

	c := httpcli.New(httpcli.Options{MaxBytes: 10 * 1024})
	req, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, srv.URL+"/playlist.m3u", nil)
	resp, err := c.Do(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	_, err = readAll(resp.Body)
	if err == nil {
		t.Fatal("expected the size limit to be hit")
	}
	if !strings.Contains(err.Error(), "size limit") {
		t.Errorf("error = %v, want a clear size-limit message", err)
	}
}

// Item 21: a server that delays the response headers must be cut off
// by the header timeout instead of hanging.
func TestHeaderTimeout(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-r.Context().Done() // hold until the client gives up
	}))
	defer srv.Close()

	c := httpcli.New(httpcli.Options{Headers: 100 * time.Millisecond})
	req, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, srv.URL+"/player_api.php", nil)
	_, err := c.Do(context.Background(), req)
	if err == nil {
		t.Fatal("expected a header timeout")
	}
	if !strings.Contains(err.Error(), "timeout") && !strings.Contains(err.Error(), "deadline") {
		t.Errorf("error = %v, want a timeout", err)
	}
}

func readAll(r io.Reader) ([]byte, error) {
	return io.ReadAll(r)
}
