package download

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"vodka/internal/naming"
)

// transferResult is the outcome of one HTTP attempt. retryAfter is -1 when
// the response did not provide a usable Retry-After value.
type transferResult struct {
	err          error
	permanent    bool
	diskFull     bool
	retryAfter   time.Duration
	transferred  int64
	bytesDone    int64
	finalPath    string
	bytesTotal   int64
	hasTotal     bool
	sizeVerified bool
	etag         string
	lastModified string
}

func temporaryResult(err error, done, transferred int64) transferResult {
	return transferResult{err: err, retryAfter: -1, transferred: transferred, bytesDone: done}
}

func permanentResult(err error, done int64) transferResult {
	return transferResult{err: err, permanent: true, retryAfter: -1, bytesDone: done}
}

// transfer performs one queue attempt. A bad range response can cause an
// immediate restart from zero within this attempt; network failures are left
// for the persistent retry scheduler.
func (e *Engine) transfer(ctx context.Context, c candidate) transferResult {
	if err := e.ensureDiskSpace(&c); err != nil {
		if errors.Is(err, ErrDiskFull) {
			return transferResult{err: err, diskFull: true, retryAfter: -1}
		}
		return temporaryResult(err, c.bytesDone, 0)
	}
	part := naming.PartPath(c.relativePath)
	offset, err := e.partSize(part)
	if err != nil {
		return temporaryResult(err, c.bytesDone, 0)
	}
	savedTotal, savedHasTotal := c.bytesTotal, c.hasTotal
	etag, lastModified := c.etag, c.lastModified

	for restart := 0; restart < 4; restart++ {
		rawURL, err := e.downloadURL(c)
		if err != nil {
			return permanentResult(err, offset)
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
		if err != nil {
			return temporaryResult(fmt.Errorf("build download request: %w", err), offset, 0)
		}
		if c.userAgent != "" {
			req.Header.Set("User-Agent", c.userAgent)
		}
		if offset > 0 {
			req.Header.Set("Range", fmt.Sprintf("bytes=%d-", offset))
			if validator := ifRangeValue(etag, lastModified); validator != "" {
				req.Header.Set("If-Range", validator)
			}
		}
		resp, err := e.hc.Do(ctx, req)
		if err != nil {
			return temporaryResult(err, offset, 0)
		}

		if resp.StatusCode == http.StatusRequestTimeout || resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500 {
			_ = resp.Body.Close()
			result := temporaryResult(fmt.Errorf("server returned HTTP %d", resp.StatusCode), offset, 0)
			result.retryAfter = parseRetryAfter(resp.Header.Get("Retry-After"), e.now())
			return result
		}
		if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
			resp.Body.Close()
			return permanentResult(fmt.Errorf("HTTP %d: the account may be expired or too many connections are in use", resp.StatusCode), offset)
		}
		if resp.StatusCode == http.StatusNotFound {
			resp.Body.Close()
			return permanentResult(fmt.Errorf("server returned HTTP status %d", resp.StatusCode), offset)
		}
		if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusPartialContent && resp.StatusCode != http.StatusRequestedRangeNotSatisfiable {
			resp.Body.Close()
			return permanentResult(fmt.Errorf("server returned unexpected HTTP status %d", resp.StatusCode), offset)
		}

		if resp.StatusCode == http.StatusRequestedRangeNotSatisfiable {
			if total, ok := contentRangeTotal(resp.Header.Get("Content-Range")); ok {
				savedTotal, savedHasTotal = total, true
			}
			resp.Body.Close()
			if savedHasTotal && offset == savedTotal {
				return e.finalize(c, part, offset, savedTotal, true, true, etag, lastModified)
			}
			if offset == 0 {
				return temporaryResult(fmt.Errorf("server cannot satisfy a range request"), 0, 0)
			}
			if err := e.resetPart(part); err != nil {
				return temporaryResult(err, offset, 0)
			}
			offset = 0
			continue
		}

		total, hasTotal := int64(0), false
		if resp.StatusCode == http.StatusPartialContent {
			start, end, rangeTotal, ok := parseContentRange(resp.Header.Get("Content-Range"))
			validLength := resp.ContentLength < 0 || resp.ContentLength == end-start+1
			if !ok || start != offset || end < start || rangeTotal <= end ||
				(savedHasTotal && rangeTotal != savedTotal) || !validLength {
				resp.Body.Close()
				if err := e.resetPart(part); err != nil {
					return temporaryResult(err, offset, 0)
				}
				offset = 0
				continue
			}
			total, hasTotal = rangeTotal, true
		} else {
			// A 200 response to a range request means Range was ignored.
			// This response is the whole representation, so truncate and
			// use it rather than appending a duplicate file.
			if offset > 0 {
				if err := e.resetPart(part); err != nil {
					resp.Body.Close()
					return temporaryResult(err, offset, 0)
				}
				offset = 0
			}
			if resp.ContentLength >= 0 {
				total, hasTotal = resp.ContentLength, true
			}
		}

		responseETag, responseLastModified := etag, lastModified
		if resp.StatusCode == http.StatusOK {
			// A 200 is a new representation, so old validators must not be
			// carried into progress writes after an ignored Range.
			responseETag = resp.Header.Get("ETag")
			responseLastModified = resp.Header.Get("Last-Modified")
		} else {
			// A 206 may omit validators; retain the saved values in that case.
			if value := resp.Header.Get("ETag"); value != "" {
				responseETag = value
			}
			if value := resp.Header.Get("Last-Modified"); value != "" {
				responseLastModified = value
			}
		}
		e.saveMetadata(c, offset, total, hasTotal, responseETag, responseLastModified)
		return e.writeResponse(c, part, resp, offset, total, hasTotal, responseETag, responseLastModified)
	}
	return temporaryResult(fmt.Errorf("could not obtain a usable range response"), offset, 0)
}

// writeResponse validates and copies one usable response into the .part file,
// then flushes, closes and publishes it without overwriting an existing file.
func (e *Engine) writeResponse(c candidate, part string, resp *http.Response, offset, total int64, hasTotal bool, etag, lastModified string) transferResult {
	defer resp.Body.Close()
	if !videoContentType(resp.Header.Get("Content-Type")) {
		return permanentResult(fmt.Errorf("response is not video (Content-Type %q)", resp.Header.Get("Content-Type")), offset)
	}
	reader := bufio.NewReader(resp.Body)
	first, err := reader.Peek(512)
	if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, bufio.ErrBufferFull) {
		return temporaryResult(err, offset, 0)
	}
	if looksLikeHLS(first) {
		return permanentResult(errors.New("HLS streams are not supported yet"), offset)
	}
	if looksLikeHTML(first) {
		return permanentResult(errors.New("server returned an HTML error page"), offset)
	}

	if err := e.root.MkdirAll(rootPath(filepath.Dir(part)), 0o700); err != nil {
		return temporaryResult(err, offset, 0)
	}
	file, err := e.root.OpenFile(rootPath(part), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return temporaryResult(err, offset, 0)
	}
	defer func() {
		if file != nil {
			_ = file.Close()
		}
	}()
	if offset == 0 {
		if err := file.Truncate(0); err != nil {
			return temporaryResult(err, 0, 0)
		}
	}
	if _, err := file.Seek(offset, io.SeekStart); err != nil {
		return temporaryResult(err, offset, 0)
	}

	done := offset
	meter := newTransferMeter(e, c, offset, total, hasTotal, etag, lastModified)
	var transferred int64
	buffer := make([]byte, 32*1024)
	for {
		n, readErr := reader.Read(buffer)
		if n > 0 {
			written, writeErr := file.Write(buffer[:n])
			if written > 0 {
				transferred += int64(written)
				done = offset + transferred
				meter.update(done, false)
			}
			if writeErr != nil {
				return e.writeErrorResult(writeErr, transferred, done, total, hasTotal, etag, lastModified)
			}
			if written != n {
				return temporaryResult(io.ErrShortWrite, done, transferred)
			}
		}
		if readErr != nil {
			if errors.Is(readErr, io.EOF) {
				break
			}
			return e.writeErrorResult(readErr, transferred, done, total, hasTotal, etag, lastModified)
		}
	}
	if err := file.Sync(); err != nil {
		return e.writeErrorResult(err, transferred, done, total, hasTotal, etag, lastModified)
	}
	if err := file.Close(); err != nil {
		return temporaryResult(err, done, transferred)
	}
	file = nil
	meter.finish(done)
	if hasTotal && done != total {
		return temporaryResult(fmt.Errorf("final size %d does not match expected %d", done, total), done, transferred)
	}
	return e.finalize(c, part, done, total, hasTotal, hasTotal, etag, lastModified)
}

func (e *Engine) writeErrorResult(err error, transferred, done, total int64, hasTotal bool, etag, lastModified string) transferResult {
	result := temporaryResult(err, done, transferred)
	result.bytesTotal, result.hasTotal = total, hasTotal
	result.etag, result.lastModified = etag, lastModified
	if isDiskError(err) {
		result.diskFull = true
	}
	return result
}

// finalize publishes a complete part file using a hard link. Link fails if
// the destination exists, giving atomic no-overwrite behavior on Linux and
// Windows; removing the part name then completes the move.
func (e *Engine) finalize(c candidate, part string, done, total int64, hasTotal, verified bool, etag, lastModified string) transferResult {
	if hasTotal && done != total {
		return temporaryResult(fmt.Errorf("final size %d does not match expected %d", done, total), done, 0)
	}
	info, err := e.root.Stat(rootPath(part))
	if err != nil {
		return temporaryResult(err, done, 0)
	}
	if info.Size() != done {
		return temporaryResult(fmt.Errorf("part file size changed during download"), info.Size(), 0)
	}
	if err := e.root.MkdirAll(rootPath(filepath.Dir(c.relativePath)), 0o700); err != nil {
		return temporaryResult(err, done, 0)
	}
	final := c.relativePath
	for suffix := 1; ; suffix++ {
		if suffix > 1 {
			final = naming.WithSuffix(c.relativePath, suffix)
		}
		err := e.root.Link(rootPath(part), rootPath(final))
		if err == nil {
			if removeErr := e.root.Remove(rootPath(part)); removeErr != nil {
				e.log.Error("remove part after publish", "error", removeErr)
			}
			return transferResult{finalPath: final, bytesDone: done, bytesTotal: total,
				hasTotal: hasTotal, sizeVerified: verified, etag: etag, lastModified: lastModified,
				retryAfter: -1}
		}
		if _, statErr := e.root.Stat(rootPath(final)); statErr == nil {
			continue
		}
		return temporaryResult(err, done, 0)
	}
}

func (e *Engine) partSize(part string) (int64, error) {
	info, err := e.root.Stat(rootPath(part))
	if errors.Is(err, os.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	return info.Size(), nil
}

func (e *Engine) resetPart(part string) error {
	if err := e.root.MkdirAll(rootPath(filepath.Dir(part)), 0o700); err != nil {
		return err
	}
	file, err := e.root.OpenFile(rootPath(part), os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	return file.Close()
}

func (e *Engine) downloadURL(c candidate) (string, error) {
	e.red.AddSecret(c.username)
	e.red.AddSecret(c.password)
	e.red.AddSecret(c.playlistURL)
	e.red.AddSecret(c.streamURL)
	if c.sourceKind != "xtream" {
		if c.streamURL == "" {
			return "", errors.New("item has no download URL")
		}
		return c.streamURL, nil
	}
	if c.baseURL == "" || c.externalKey == "" {
		return "", errors.New("Xtream item has no source or external key")
	}
	kind := "movie"
	if c.kind == "episode" {
		kind = "series"
	}
	ext := naming.CleanExtension(c.extension)
	return strings.TrimRight(c.baseURL, "/") + "/" + kind + "/" + url.PathEscape(c.username) + "/" +
		url.PathEscape(c.password) + "/" + url.PathEscape(c.externalKey) + "." + ext, nil
}

func videoContentType(value string) bool {
	mediaType, _, err := mime.ParseMediaType(value)
	if err != nil {
		mediaType = strings.ToLower(strings.TrimSpace(strings.Split(value, ";")[0]))
	}
	mediaType = strings.ToLower(mediaType)
	return !strings.HasPrefix(mediaType, "text/") && mediaType != "application/json" && !strings.HasSuffix(mediaType, "+json")
}

func looksLikeHLS(block []byte) bool {
	trimmed := bytes.TrimSpace(block)
	trimmed = bytes.TrimPrefix(trimmed, []byte{0xef, 0xbb, 0xbf})
	trimmed = bytes.TrimSpace(trimmed)
	return bytes.HasPrefix(trimmed, []byte("#EXTM3U"))
}

func looksLikeHTML(block []byte) bool {
	trimmed := bytes.ToLower(bytes.TrimSpace(block))
	for _, prefix := range [][]byte{[]byte("<!doctype html"), []byte("<html"), []byte("<head"), []byte("<body")} {
		if bytes.HasPrefix(trimmed, prefix) {
			return true
		}
	}
	return false
}

// parseContentRange parses "bytes start-end/total".
func parseContentRange(value string) (start, end, total int64, ok bool) {
	if !strings.HasPrefix(value, "bytes ") {
		return 0, 0, 0, false
	}
	parts := strings.Split(strings.TrimPrefix(value, "bytes "), "/")
	if len(parts) != 2 {
		return 0, 0, 0, false
	}
	bounds := strings.SplitN(parts[0], "-", 2)
	if len(bounds) != 2 {
		return 0, 0, 0, false
	}
	start, err1 := strconv.ParseInt(bounds[0], 10, 64)
	end, err2 := strconv.ParseInt(bounds[1], 10, 64)
	total, err3 := strconv.ParseInt(parts[1], 10, 64)
	if err1 != nil || err2 != nil || err3 != nil {
		return 0, 0, 0, false
	}
	return start, end, total, true
}

func contentRangeTotal(value string) (int64, bool) {
	if !strings.HasPrefix(value, "bytes */") {
		return 0, false
	}
	total, err := strconv.ParseInt(strings.TrimPrefix(value, "bytes */"), 10, 64)
	return total, err == nil
}

func ifRangeValue(etag, lastModified string) string {
	etag = strings.TrimSpace(etag)
	if etag != "" && !strings.HasPrefix(etag, "W/") {
		return etag
	}
	return lastModified
}

func parseRetryAfter(value string, now time.Time) time.Duration {
	if value == "" {
		return -1
	}
	if seconds, err := strconv.ParseInt(strings.TrimSpace(value), 10, 64); err == nil && seconds >= 0 {
		return time.Duration(seconds) * time.Second
	}
	if at, err := http.ParseTime(value); err == nil {
		delay := at.Sub(now)
		if delay < 0 {
			return 0
		}
		return delay
	}
	return -1
}

func isDiskError(err error) bool {
	if errors.Is(err, ErrDiskFull) {
		return true
	}
	message := strings.ToLower(err.Error())
	return strings.Contains(message, "no space left") || strings.HasPrefix(message, "disk full")
}

// saveProgress throttling is handled by the transfer loop's callers; this
// method is the single database write path for progress and validators.
func (e *Engine) saveProgress(c candidate, done, total int64, hasTotal bool, etag, lastModified string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	unlock := e.db.WriteLock()
	_, err := e.db.Exec(`UPDATE jobs SET bytes_done=?, bytes_total=?, size_verified=?, etag=?, last_modified=? WHERE id=?`,
		done, nullInt(total, hasTotal), 0, nullString(etag), nullString(lastModified), c.id)
	unlock()
	if err != nil {
		e.log.Error("save download progress", "job_id", c.id, "error", err)
	}
}

func (e *Engine) saveMetadata(c candidate, done, total int64, hasTotal bool, etag, lastModified string) {
	e.saveProgress(c, done, total, hasTotal, etag, lastModified)
}
