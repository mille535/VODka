package library

// The poster proxy (spec sections 5 and 10): the browser loads
// posters through the server so the provider's address is never
// exposed. Only URLs stored for an item are fetched, only over http
// or https, only JPEG, PNG or WebP images pass, and the response is
// capped at 5 MB.

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"strings"
	"time"

	"vodka/internal/httpcli"
)

// maxPosterBytes caps a proxied poster (spec section 10).
const maxPosterBytes = 5 << 20 // 5 MB

var (
	// ErrNoPoster reports an item without a poster URL.
	ErrNoPoster = errors.New("item has no poster")
	// ErrPosterBadType reports a response that is not a JPEG, PNG or
	// WebP image.
	ErrPosterBadType = errors.New("poster is not a JPEG, PNG or WebP image")
	// ErrPosterTooLarge reports a poster above the 5 MB cap.
	ErrPosterTooLarge = errors.New("poster exceeds the 5 MB size limit")
)

// posterAllowedTypes are the image types the proxy passes on.
var posterAllowedTypes = map[string]bool{
	"image/jpeg": true,
	"image/png":  true,
	"image/webp": true,
}

// Poster fetches the poster of one item. The caller must close the
// returned reader. The content type is the verified image type.
func (l *Library) Poster(ctx context.Context, itemID int64) (string, io.ReadCloser, error) {
	if _, err := l.GetItem(itemID); err != nil {
		return "", nil, err
	}
	// The poster URL is read from the database, never from the
	// request (spec section 10).
	raw := l.posterURLOf(itemID)
	if raw == "" {
		return "", nil, ErrNoPoster
	}
	u, err := url.Parse(raw)
	if err != nil {
		return "", nil, fmt.Errorf("invalid poster URL")
	}
	switch u.Scheme {
	case "http", "https":
	default:
		return "", nil, fmt.Errorf("invalid poster URL: scheme must be http or https")
	}

	// No client-wide timeout; the idle timeout guards a stalled
	// response (spec section 6.3 policy).
	client := httpcli.New(httpcli.Options{
		Connect: 15 * time.Second,
		Headers: 30 * time.Second,
		NoData:  60 * time.Second,
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return "", nil, err
	}
	resp, err := client.Do(ctx, req)
	if err != nil {
		// The error may contain the URL; callers pass it through the
		// redactor.
		return "", nil, err
	}
	if resp.StatusCode != http.StatusOK {
		resp.Body.Close()
		return "", nil, fmt.Errorf("poster request returned HTTP %d", resp.StatusCode)
	}
	ct, err := posterType(resp.Header.Get("Content-Type"))
	if err != nil || !posterAllowedTypes[ct] {
		resp.Body.Close()
		return "", nil, ErrPosterBadType
	}
	// Read at most 5 MB + 1 byte: anything above the cap is refused.
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxPosterBytes+1))
	resp.Body.Close()
	if err != nil {
		return "", nil, err
	}
	if int64(len(body)) > maxPosterBytes {
		return "", nil, ErrPosterTooLarge
	}
	if !sniffsType(body, ct) {
		return "", nil, ErrPosterBadType
	}
	return ct, io.NopCloser(bytes.NewReader(body)), nil
}

// posterURLOf returns the stored poster URL of an item.
func (l *Library) posterURLOf(itemID int64) string {
	var poster string
	l.db.QueryRow(`SELECT COALESCE(poster_url,'') FROM items WHERE id=?`, itemID).Scan(&poster)
	return poster
}

// posterType normalizes a Content-Type header to its media type.
func posterType(header string) (string, error) {
	ct, _, err := mime.ParseMediaType(header)
	if err != nil {
		return "", err
	}
	return strings.ToLower(strings.TrimSpace(ct)), nil
}

// sniffsType checks the first bytes against the claimed image type,
// so a server cannot smuggle HTML or JSON past the proxy.
func sniffsType(b []byte, ct string) bool {
	switch ct {
	case "image/jpeg":
		return len(b) >= 3 && b[0] == 0xFF && b[1] == 0xD8 && b[2] == 0xFF
	case "image/png":
		png := []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1A, '\n'}
		return len(b) >= len(png) && bytes.Equal(b[:len(png)], png)
	case "image/webp":
		return len(b) >= 12 && string(b[0:4]) == "RIFF" && string(b[8:12]) == "WEBP"
	}
	return false
}
