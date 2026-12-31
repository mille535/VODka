// Package httpcli builds the HTTP clients used for provider requests
// (refresh fetches and, from M5, downloads). It applies the timeout
// policy of spec section 6.3 without a client-wide Timeout, which
// would cut off large responses:
//
//   - a connect timeout (default 15 s),
//   - a response-header timeout (default 30 s),
//   - an idle timeout that aborts when no data arrives (default 60 s),
//   - an optional maximum response size (negative disables the cap for
//     downloads, whose size is not known in advance).
//
// Redirects never carry credentials to another host: the Referer
// header (which Go fills with the original URL, credentials and all)
// is removed and redirect chains stop after 10 hops.
package httpcli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// ErrNoData reports that the server stopped sending data: the idle
// timeout fired. It replaces the opaque "context canceled" that the
// underlying abort would otherwise produce.
var ErrNoData = errors.New("no data received from the server in time")

// Options configures a Client. Zero values fall back to the defaults.
type Options struct {
	Connect  time.Duration // dial timeout (default 15 s)
	Headers  time.Duration // response header timeout (default 30 s)
	NoData   time.Duration // idle timeout between body reads (default 60 s)
	MaxBytes int64         // maximum response size; 0 means the default (1 GiB), negative disables the cap
}

const (
	defaultConnect  = 15 * time.Second
	defaultHeaders  = 30 * time.Second
	defaultNoData   = 60 * time.Second
	defaultMaxBytes = 1 << 30 // 1 GiB
	maxRedirects    = 10
)

func (o Options) withDefaults() Options {
	if o.Connect <= 0 {
		o.Connect = defaultConnect
	}
	if o.Headers <= 0 {
		o.Headers = defaultHeaders
	}
	if o.NoData <= 0 {
		o.NoData = defaultNoData
	}
	if o.MaxBytes == 0 {
		o.MaxBytes = defaultMaxBytes
	}
	if o.MaxBytes < 0 {
		o.MaxBytes = 0 // downloads are not subject to the playlist/API cap
	}
	return o
}

// Client is an *http.Client wrapper with the policy above.
type Client struct {
	hc       *http.Client
	noData   time.Duration
	maxBytes int64
}

// New builds a Client.
func New(o Options) *Client {
	o = o.withDefaults()
	tr := &http.Transport{
		DialContext:           (&net.Dialer{Timeout: o.Connect}).DialContext,
		TLSHandshakeTimeout:   o.Connect,
		ResponseHeaderTimeout: o.Headers,
	}
	return &Client{
		hc: &http.Client{
			Transport: tr,
			CheckRedirect: func(req *http.Request, via []*http.Request) error {
				if len(via) >= maxRedirects {
					return fmt.Errorf("stopped after %d redirects", maxRedirects)
				}
				// The Referer would carry the original URL — including
				// Xtream credentials — to the redirect target.
				req.Header.Del("Referer")
				return nil
			},
		},
		noData:   o.NoData,
		maxBytes: o.MaxBytes,
	}
}

// Do performs req. The response body is wrapped so that an idle
// connection is aborted with ErrNoData and the response is capped at
// MaxBytes. The caller must close the body; closing it also releases
// the request context.
func (c *Client) Do(ctx context.Context, req *http.Request) (*http.Response, error) {
	ctx, cancel := context.WithCancel(ctx)
	resp, err := c.do(ctx, cancel, req)
	if err != nil {
		cancel()
	}
	return resp, err
}

func (c *Client) do(ctx context.Context, cancel context.CancelFunc, req *http.Request) (*http.Response, error) {
	req = req.WithContext(ctx)
	resp, err := c.hc.Do(req)
	if err != nil {
		return nil, sanitizeURLError(err)
	}
	var body io.ReadCloser = resp.Body
	if c.noData > 0 {
		idle := &idleBody{ReadCloser: resp.Body, cancel: cancel, timeout: c.noData, last: time.Now(), stop: make(chan struct{})}
		go idle.watch()
		body = idle
	}
	if c.maxBytes > 0 {
		body = &limitBody{Reader: body, max: c.maxBytes}
	}
	// Closing the response always releases the request context.
	resp.Body = &cancelBody{ReadCloser: body, cancel: cancel}
	return resp, nil
}

// cancelBody releases the request context when the body is closed.
type cancelBody struct {
	io.ReadCloser
	cancel context.CancelFunc
}

func (b *cancelBody) Close() error {
	err := b.ReadCloser.Close()
	b.cancel()
	return err
}

// idleBody aborts the request when no byte arrives for the idle
// timeout and turns the resulting context error into ErrNoData. A
// watchdog polls the time since the last byte; reads touch the shared
// timestamp under a mutex.
type idleBody struct {
	io.ReadCloser
	cancel  context.CancelFunc
	timeout time.Duration
	stop    chan struct{}

	mu      sync.Mutex
	last    time.Time
	reading atomic.Bool // only count idle time while a Read is blocked (F16)

	timedOut atomic.Bool
}

func (b *idleBody) Read(p []byte) (int, error) {
	b.reading.Store(true)
	b.mu.Lock()
	b.last = time.Now()
	b.mu.Unlock()
	n, err := b.ReadCloser.Read(p)
	b.reading.Store(false)
	if n > 0 {
		b.mu.Lock()
		b.last = time.Now()
		b.mu.Unlock()
	}
	if err != nil && b.timedOut.Load() && errors.Is(err, context.Canceled) {
		return n, ErrNoData
	}
	return n, err
}

func (b *idleBody) Close() error {
	b.mu.Lock()
	select {
	case <-b.stop:
	default:
		close(b.stop)
	}
	b.mu.Unlock()
	return b.ReadCloser.Close()
}

func (b *idleBody) watch() {
	interval := b.timeout / 4
	if interval < 10*time.Millisecond {
		interval = 10 * time.Millisecond
	}
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-b.stop:
			return
		case <-t.C:
			if !b.reading.Load() {
				continue
			}
			b.mu.Lock()
			age := time.Since(b.last)
			b.mu.Unlock()
			if age >= b.timeout {
				b.timedOut.Store(true)
				// Abort the request: the blocked read fails with
				// context.Canceled, which Read turns into ErrNoData.
				b.cancel()
				return
			}
		}
	}
}

// limitBody fails the read once more than max bytes were received.
type limitBody struct {
	io.Reader
	n   int64
	max int64
}

func (l *limitBody) Read(p []byte) (int, error) {
	n, err := l.Reader.Read(p)
	l.n += int64(n)
	if l.n > l.max {
		return n, fmt.Errorf("response exceeds the %d byte size limit", l.max)
	}
	return n, err
}

func (l *limitBody) Close() error {
	if c, ok := l.Reader.(io.Closer); ok {
		return c.Close()
	}
	return nil
}

// sanitizeURLError rewrites the address inside a *url.Error to
// scheme://host/[redacted], dropping user info, path and query (F30/F33).
// The error type and wrapped error are preserved for errors.Is/As.
func sanitizeURLError(err error) error {
	var ue *url.Error
	if !errors.As(err, &ue) {
		return err
	}
	scheme, host := "", ""
	if u, perr := url.Parse(ue.URL); perr == nil {
		scheme, host = u.Scheme, u.Host
	}
	newURL := ue.URL
	if scheme != "" && host != "" {
		newURL = scheme + "://" + host + "/[redacted]"
	}
	// Inner errors may embed the full URL (e.g. failed Location parse).
	inner := ue.Err
	if inner != nil {
		if cleaned := redactURLInText(inner.Error()); cleaned != inner.Error() {
			inner = errors.New(cleaned)
		}
	}
	return &url.Error{Op: ue.Op, URL: newURL, Err: inner}
}

// redactURLInText replaces any http(s) URL found in text with scheme://host/[redacted].
func redactURLInText(text string) string {
	var out strings.Builder
	for i := 0; i < len(text); {
		idx := strings.Index(text[i:], "http://")
		j := strings.Index(text[i:], "https://")
		if j >= 0 && (idx < 0 || j < idx) {
			idx = j
		}
		if idx < 0 {
			out.WriteString(text[i:])
			break
		}
		out.WriteString(text[i : i+idx])
		rest := text[i+idx:]
		end := strings.IndexAny(rest, " \"' ]>\n\t")
		if end < 0 {
			end = len(rest)
		}
		if u, err := url.Parse(rest[:end]); err == nil && u.Host != "" {
			out.WriteString(u.Scheme + "://" + u.Host + "/[redacted]")
		} else {
			out.WriteString(rest[:end])
		}
		i += idx + end
	}
	return out.String()
}
