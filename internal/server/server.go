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
	"sync"
	"time"

	"vodka/internal/config"
	"vodka/internal/download"
	"vodka/internal/library"
	"vodka/internal/redact"
)

// Server wraps an *http.Server with configuration.
type Server struct {
	cfg     *config.Config
	log     *slog.Logger
	httpSrv *http.Server
	api     *api
}

// eventHub fans engine events out to SSE subscribers.
type eventHub struct {
	mu   sync.Mutex
	subs map[chan download.Event]struct{}
}

func newEventHub() *eventHub { return &eventHub{subs: map[chan download.Event]struct{}{}} }

func (h *eventHub) subscribe() chan download.Event {
	ch := make(chan download.Event, 16)
	h.mu.Lock()
	h.subs[ch] = struct{}{}
	h.mu.Unlock()
	return ch
}

func (h *eventHub) unsubscribe(ch chan download.Event) {
	h.mu.Lock()
	delete(h.subs, ch)
	h.mu.Unlock()
}

func (h *eventHub) broadcast(e download.Event) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for ch := range h.subs {
		select {
		case ch <- e:
		default:
			// Buffer full: drop progress first, keep state events (F25).
			if e.Kind == "progress" {
				continue
			}
			// Try evicting a stale progress event then retry once.
			select {
			case <-ch:
			default:
			}
			select {
			case ch <- e:
			default:
			}
		}
	}
}

// SetEngine wires the download engine into the API.
func (s *Server) SetEngine(e *download.Engine) {
	if s.api != nil {
		s.api.eng = e
	}
}

// EngineEventHandler returns the handler to pass to download.New.
func (s *Server) EngineEventHandler() func(download.Event) {
	if s.api != nil && s.api.hub != nil {
		return s.api.hub.broadcast
	}
	return func(download.Event) {}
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
	var a *api
	if lib != nil {
		if red == nil {
			red = redact.New()
		}
		a = &api{lib: lib, red: red, log: log, hub: newEventHub(), listen: cfg.Listen}
		a.register(mux)
	}
	if ui != nil {
		fileServer := http.FileServerFS(ui)
		mux.Handle("/", fileServer)
	}
	// Host and Origin checks stop DNS rebinding and cross-site
	// requests (spec section 10, code review item 17).
	handler := accessControl(cfg.Listen, cfg.AllowedHosts)(withCSP(mux))
	return &Server{
		api: a,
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

// accessControl returns middleware that checks the Host header against
// the listening address and the allowed hosts, and rejects
// state-changing requests with a foreign Origin (spec section 10).
// A request without an Origin header (a script or curl, not a browser
// page) is allowed: browsers always send Origin on state-changing
// cross-site requests.
func accessControl(listen string, allowedHosts []string) func(http.Handler) http.Handler {
	listenHost := ""
	if h, _, err := net.SplitHostPort(listen); err == nil {
		listenHost = strings.ToLower(strings.Trim(h, "[]"))
	}
	allowed := make(map[string]bool, len(allowedHosts))
	for _, h := range allowedHosts {
		if h = strings.ToLower(strings.TrimSpace(h)); h != "" {
			allowed[h] = true
		}
	}
	hostOK := func(hostport string) bool {
		host := hostport
		if h, _, err := net.SplitHostPort(hostport); err == nil {
			host = h
		}
		host = strings.ToLower(strings.Trim(host, "[]"))
		if host == "" {
			return false
		}
		// localhost and IP literals cannot be used for DNS rebinding.
		if strings.EqualFold(host, "localhost") || net.ParseIP(host) != nil {
			return true
		}
		return host == listenHost || allowed[host]
	}
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			deny := func(code, msg string) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusForbidden)
				fmt.Fprintf(w, `{"error":{"code":%q,"message":%q}}`, code, msg)
			}
			w.Header().Set("X-Content-Type-Options", "nosniff")
			if !hostOK(r.Host) {
				deny("forbidden_host", "the Host header is not allowed")
				return
			}
			if strings.HasPrefix(r.URL.Path, "/api") && strings.EqualFold(r.Header.Get("Sec-Fetch-Site"), "cross-site") {
				deny("forbidden_fetch_site", "cross-site API requests are not allowed")
				return
			}
			if r.Method != http.MethodGet && r.Method != http.MethodHead && r.Method != http.MethodOptions {
				if origin := r.Header.Get("Origin"); origin != "" {
					if !originOK(origin, r.Host, allowed) {
						deny("forbidden_origin", "the Origin header is not allowed")
						return
					}
				}
				if (r.ContentLength > 0 || r.ContentLength == -1) && !isJSONContentType(r.Header.Get("Content-Type")) {
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusUnsupportedMediaType)
					fmt.Fprint(w, `{"error":{"code":"unsupported_media_type","message":"Content-Type must be application/json"}}`)
					return
				}
			}
			next.ServeHTTP(w, r)
		})
	}
}

// parseOriginHost extracts the host:port of an Origin header value.
func originOK(origin, requestHost string, allowed map[string]bool) bool {
	u, err := parseOriginHost(origin)
	if err != nil {
		return false
	}
	if strings.EqualFold(u, requestHost) {
		return true
	}
	host := u
	if h, _, err := net.SplitHostPort(u); err == nil {
		host = h
	}
	host = strings.ToLower(strings.Trim(host, "[]"))
	return allowed[host] || allowed[strings.ToLower(u)]
}

func isJSONContentType(ct string) bool {
	ct = strings.TrimSpace(strings.ToLower(ct))
	if ct == "" {
		return false
	}
	if i := strings.Index(ct, ";"); i >= 0 {
		ct = strings.TrimSpace(ct[:i])
	}
	return ct == "application/json"
}

func parseOriginHost(origin string) (string, error) {
	// Origin is a scheme "://" host example: no path.
	i := strings.Index(origin, "://")
	if i < 0 {
		return "", fmt.Errorf("invalid origin %q", origin)
	}
	host := origin[i+3:]
	if j := strings.IndexAny(host, "/?#"); j >= 0 {
		host = host[:j]
	}
	if host == "" {
		return "", fmt.Errorf("invalid origin %q", origin)
	}
	return host, nil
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
		w.Header().Set("Content-Security-Policy", "default-src 'self'; script-src 'self'; style-src 'self'; img-src 'self'; connect-src 'self'; frame-ancestors 'none'; base-uri 'none'; form-action 'self'; object-src 'none'")
		next.ServeHTTP(w, r)
	})
}
