package fakeprovider

import (
	"crypto/sha256"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

// RangeMode controls how DownloadServer handles Range requests.
type RangeMode int

const (
	RangeSupport RangeMode = iota
	RangeIgnore
	RangeAlways416
)

// DownloadConfig is the section 11 download-failure switchboard. It is
// copied for each request, so tests can change it while a download is running.
type DownloadConfig struct {
	RangeMode    RangeMode
	Range416Once bool
	Limit        int // maximum simultaneous connections; zero means unlimited
	// DropAfter sends only this many bytes and then aborts the connection.
	// DropOnce limits the abort to the first request; false aborts every one.
	DropAfter int
	DropOnce  bool
	// Stall holds response headers until the channel is closed or the request
	// is cancelled. StallAfterHeaders holds the body instead.
	Stall             chan struct{}
	StallAfterHeaders bool
	HTML              bool
	HLS               bool
	ContentType       string
	// Status and StatusSequence inject HTTP failures. A sequence is consumed
	// in request order; after it is exhausted normal video is served.
	Status          int
	StatusSequence  []int
	RetryAfter      string
	NoContentLength bool
	OneTimeRedirect bool // the redirect target works only once
	// ChunkSize and ChunkDelay make a stream arrive slowly for interruption
	// and concurrency tests. Zero chunk size means one write.
	ChunkSize  int
	ChunkDelay time.Duration
	// BadContentRangeOnce makes the first ranged response claim the wrong
	// start, exercising the required restart-from-zero path.
	BadContentRangeOnce bool
}

// DownloadServer is an in-memory M3U/Xtream video host. It generates its own
// deterministic bytes and never needs a real provider or video file.
type DownloadServer struct {
	mu sync.Mutex

	body     []byte
	conf     DownloadConfig
	conns    int
	peak     int
	reqs     int
	onceUsed bool
}

// NewDownloadServer returns a host with a 256 KiB deterministic stream.
func NewDownloadServer() *DownloadServer {
	s := &DownloadServer{body: make([]byte, 256*1024)}
	for i := range s.body {
		s.body[i] = byte((i*31 + i/251) % 251)
	}
	return s
}

// SetBody replaces the generated stream. The bytes are copied.
func (s *DownloadServer) SetBody(body []byte) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.body = append(s.body[:0], body...)
}

// Body returns a copy of the stream, useful for SHA-256 assertions.
func (s *DownloadServer) Body() []byte {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]byte(nil), s.body...)
}

// SHA256 returns the hash of the generated stream.
func (s *DownloadServer) SHA256() string {
	return fmt.Sprintf("%x", sha256.Sum256(s.Body()))
}

// Configure replaces the download switches.
func (s *DownloadServer) Configure(conf DownloadConfig) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.conf = conf
}

// Requests returns the total number of requests received.
func (s *DownloadServer) Requests() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.reqs
}

// Connections returns the number of requests currently being served.
func (s *DownloadServer) Connections() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.conns
}

// PeakConnections returns the high-water mark of simultaneous requests.
func (s *DownloadServer) PeakConnections() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.peak
}

// SetLimit sets the maximum simultaneous connections. Zero means unlimited.
func (s *DownloadServer) SetLimit(limit int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.conf.Limit = limit
}

// Handler returns the video host handler. Any movie/series path is accepted;
// credentials in the fake path are intentionally fixed test data.
func (s *DownloadServer) Handler() http.Handler {
	return http.HandlerFunc(s.serve)
}

func (s *DownloadServer) serve(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	if s.conf.Limit > 0 && s.conns >= s.conf.Limit {
		s.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusServiceUnavailable)
		fmt.Fprint(w, `{"error":"connection limit reached"}`)
		return
	}
	s.conns++
	if s.conns > s.peak {
		s.peak = s.conns
	}
	s.reqs++
	requestNumber := s.reqs
	conf := s.conf
	body := append([]byte(nil), s.body...)
	if conf.OneTimeRedirect && !strings.HasPrefix(r.URL.Path, "/once/") {
		s.mu.Unlock()
		http.Redirect(w, r, "/once"+r.URL.Path, http.StatusFound)
		return
	}
	if conf.OneTimeRedirect && strings.HasPrefix(r.URL.Path, "/once/") {
		if s.onceUsed {
			s.mu.Unlock()
			http.NotFound(w, r)
			return
		}
		s.onceUsed = true
	}
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		s.conns--
		s.mu.Unlock()
	}()

	if conf.Stall != nil && !conf.StallAfterHeaders {
		select {
		case <-conf.Stall:
		case <-r.Context().Done():
			return
		}
	}

	status := http.StatusOK
	if conf.Status != 0 {
		status = conf.Status
	}
	if len(conf.StatusSequence) > 0 && requestNumber-1 < len(conf.StatusSequence) {
		status = conf.StatusSequence[requestNumber-1]
	}
	if status != http.StatusOK && status != http.StatusPartialContent {
		w.Header().Set("Content-Type", "text/plain")
		if conf.RetryAfter != "" {
			w.Header().Set("Retry-After", conf.RetryAfter)
		}
		w.WriteHeader(status)
		fmt.Fprintf(w, "fake download status %d", status)
		return
	}

	if conf.HTML {
		body = []byte("<!doctype html><html><body>provider error</body></html>")
		if conf.ContentType == "" {
			conf.ContentType = "application/octet-stream"
		}
		status = http.StatusOK
	}
	if conf.HLS {
		body = []byte("#EXTM3U\n#EXT-X-VERSION:3\n")
		if conf.ContentType == "" {
			conf.ContentType = "application/vnd.apple.mpegurl"
		}
		status = http.StatusOK
	}

	if conf.RangeMode == RangeAlways416 || (conf.Range416Once && requestNumber == 1) {
		w.Header().Set("Content-Range", fmt.Sprintf("bytes */%d", len(body)))
		w.Header().Set("Content-Length", "0")
		w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
		return
	}

	if status == http.StatusOK && conf.RangeMode != RangeIgnore {
		if value := r.Header.Get("Range"); strings.HasPrefix(value, "bytes=") {
			if n, err := parseRange(value); err == nil && n >= 0 {
				if n >= int64(len(body)) {
					w.Header().Set("Content-Range", fmt.Sprintf("bytes */%d", len(body)))
					w.Header().Set("Content-Length", "0")
					w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
					return
				}
				status = http.StatusPartialContent
				w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", n, len(body)-1, len(body)))
				if conf.BadContentRangeOnce && requestNumber == 1 {
					w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", n+1, len(body)-1, len(body)))
				}
				body = body[n:]
			}
		}
	}

	if conf.ContentType != "" {
		w.Header().Set("Content-Type", conf.ContentType)
	} else {
		w.Header().Set("Content-Type", "video/x-matroska")
	}
	w.Header().Set("Accept-Ranges", "bytes")
	w.Header().Set("ETag", `"fake-v1"`)
	w.Header().Set("Last-Modified", "Wed, 21 Oct 2015 07:28:00 GMT")
	if !conf.NoContentLength {
		w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	}
	w.WriteHeader(status)
	if conf.NoContentLength {
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
	}
	if conf.StallAfterHeaders {
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		if conf.Stall != nil {
			select {
			case <-conf.Stall:
			case <-r.Context().Done():
			}
		} else {
			<-r.Context().Done()
		}
		return
	}
	n := len(body)
	if conf.DropAfter > 0 && n > conf.DropAfter && (!conf.DropOnce || requestNumber == 1) {
		n = conf.DropAfter
	}
	chunkSize := conf.ChunkSize
	if chunkSize <= 0 || chunkSize > n {
		chunkSize = n
	}
	for sent := 0; sent < n; {
		end := sent + chunkSize
		if end > n {
			end = n
		}
		if end > sent {
			_, _ = w.Write(body[sent:end])
		}
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		sent = end
		if conf.ChunkDelay > 0 && sent < n {
			timer := time.NewTimer(conf.ChunkDelay)
			select {
			case <-timer.C:
			case <-r.Context().Done():
				if !timer.Stop() {
					select {
					case <-timer.C:
					default:
					}
				}
				return
			}
		}
	}
	if n < len(body) {
		// ErrAbortHandler closes the connection without a server log stack;
		// the client consequently sees an unexpected EOF, just like a drop.
		panic(http.ErrAbortHandler)
	}
}

func parseRange(value string) (int64, error) {
	value = strings.TrimPrefix(value, "bytes=")
	value = strings.TrimSuffix(value, "-")
	if value == "" || strings.Contains(value, ",") {
		return 0, fmt.Errorf("unsupported range")
	}
	return strconv.ParseInt(value, 10, 64)
}
