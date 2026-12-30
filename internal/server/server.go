// Package server runs the local HTTP server: API, SSE and the embedded
// interface, plus access control.
package server

import (
	"context"
	"fmt"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"time"

	"vodka/internal/config"
	"vodka/internal/library"
	"vodka/internal/redact"
)

// Server wraps an *http.Server with configuration.
type Server struct {
	cfg     *config.Config
	log     *slog.Logger
	httpSrv *http.Server
}

// New builds the server. ui serves the embedded interface files. lib
// and red may be nil (the API routes are then not registered), which
// is only useful in tests of the startup behaviour.
func New(cfg *config.Config, log *slog.Logger, ui fs.FS, lib *library.Library, red *redact.Redactor) (*Server, error) {
	if err := ValidateListen(cfg.Listen, cfg.Password); err != nil {
		return nil, err
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"status":"ok"}`)
	})
	if lib != nil {
		if red == nil {
			red = redact.New()
		}
		a := &api{lib: lib, red: red, log: log}
		a.register(mux)
	}
	if ui != nil {
		fileServer := http.FileServerFS(ui)
		mux.Handle("/", fileServer)
	}
	handler := withCSP(mux)
	return &Server{
		cfg: cfg,
		log: log,
		httpSrv: &http.Server{
			Addr:              cfg.Listen,
			Handler:           handler,
			ReadHeaderTimeout: 10 * time.Second,
		},
	}, nil
}

// ValidateListen refuses non-loopback listen addresses unless an access
// password is set. (The login flow itself arrives with a later milestone.)
func ValidateListen(listen, password string) error {
	host, _, err := net.SplitHostPort(listen)
	if err != nil {
		return fmt.Errorf("invalid listen address %q: %w", listen, err)
	}
	if password != "" || isLoopback(host) {
		return nil
	}
	return fmt.Errorf("refusing to listen on %s: a non-loopback address requires an access password (set VODKA_PASSWORD or VODKA_PASSWORD_FILE)", listen)
}

func isLoopback(host string) bool {
	host = strings.Trim(host, "[]")
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// Handler exposes the HTTP handler for tests.
func (s *Server) Handler() http.Handler { return s.httpSrv.Handler }

// ListenAndServe starts the server and blocks.
func (s *Server) ListenAndServe() error { return s.httpSrv.ListenAndServe() }

// Shutdown stops the server gracefully.
func (s *Server) Shutdown(ctx context.Context) error { return s.httpSrv.Shutdown(ctx) }

// withCSP sends a Content-Security-Policy that allows only the
// application's own files.
func withCSP(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Security-Policy", "default-src 'self'; script-src 'self'; style-src 'self'; img-src 'self'; connect-src 'self'")
		next.ServeHTTP(w, r)
	})
}
