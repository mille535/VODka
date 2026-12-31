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
				// F6: a changed total or validators means a different file.
				if savedHasTotal && total != savedTotal || !validatorsMatch(etag, lastModified, resp.Header.Get("ETag"), resp.Header.Get("Last-Modified")) {
					resp.Body.Close()
					if err := e.resetPart(part); err != nil {
						return temporaryResult(err, offset, 0)
					}
					offset, savedTotal, savedHasTotal, etag, lastModified = 0, 0, false, "", ""
					continue
				}
				savedTotal, savedHasTotal = total, true
			}
			resp.Body.Close()
			if savedHasTotal && offset == savedTotal && offset > 0 {
				return e.finalize(c, part, offset, savedTotal, true, true, etag, lastModified)
			}
			if offset == 0 {
				return temporaryResult(fmt.Errorf("server cannot satisfy a range request"), 0, 0)
			}
			if err := e.resetPart(part); err != nil {
				return temporaryResult(err, offset, 0)
			}
			offset, savedTotal, savedHasTotal, etag, lastModified = 0, 0, false, "", ""
			continue
		}

		total, hasTotal := int64(0), false
		// Validate content before touching the .part file (F4/F5).
		reader := bufio.NewReader(resp.Body)
		if !videoContentType(resp.Header.Get("Content-Type")) {
			resp.Body.Close()
			return permanentResult(fmt.Errorf("response is not video (Content-Type %q)", resp.Header.Get("Content-Type")), offset)
		}
		first, peekErr := reader.Peek(512)
		if peekErr != nil && !errors.Is(peekErr, io.EOF) && !errors.Is(peekErr, bufio.ErrBufferFull) {
			resp.Body.Close()
			return temporaryResult(peekErr, offset, 0)
		}
		if len(first) == 0 {
			resp.Body.Close()
			return temporaryResult(errors.New("empty response body"), offset, 0)
		}
		if looksLikeHLS(first) {
			resp.Body.Close()
			return permanentResult(errors.New("HLS streams are not supported yet"), offset)
		}
		if looksLikeHTML(first) {
			resp.Body.Close()
			return permanentResult(errors.New("server returned an HTML error page"), offset)
		}
		if resp.StatusCode == http.StatusPartialContent {
			start, end, rangeTotal, ok := parseContentRange(resp.Header.Get("Content-Range"))
			validLength := resp.ContentLength < 0 || resp.ContentLength == end-start+1
			if !ok || start != offset || end < start || rangeTotal <= end ||
				(savedHasTotal && rangeTotal != savedTotal) || !validLength ||
				!validatorsMatch(etag, lastModified, resp.Header.Get("ETag"), resp.Header.Get("Last-Modified")) {
				resp.Body.Close()
				if err := e.resetPart(part); err != nil {
					return temporaryResult(err, offset, 0)
				}
				offset, savedTotal, savedHasTotal, etag, lastModified = 0, 0, false, "", ""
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
				offset, savedTotal, savedHasTotal, etag, lastModified = 0, 0, false, "", ""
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
		// Re-check disk space now the size is known (F18), including
		// other running downloads' remaining bytes.
		if hasTotal {
			var others int64
			_ = e.db.QueryRow(`SELECT COALESCE(SUM(bytes_total-bytes_done),0) FROM jobs WHERE state='downloading' AND id<>? AND bytes_total IS NOT NULL AND bytes_total>bytes_done`, c.id).Scan(&others)
			if err := e.checkFreeSpace(total - offset + others); err != nil {
				resp.Body.Close()
				return transferResult{err: err, diskFull: true, retryAfter: -1, bytesDone: offset}
			}
		}
		e.saveMetadata(c, offset, total, hasTotal, responseETag, responseLastModified)
		return e.writeResponse(c, part, resp, offset, total, hasTotal, responseETag, responseLastModified, reader)
	}
	return temporaryResult(fmt.Errorf("could not obtain a usable range response"), offset, 0)
}

// writeResponse validates and copies one usable response into the .part file,
// then flushes, closes and publishes it without overwriting an existing file.
func (e *Engine) writeResponse(c candidate, part string, resp *http.Response, offset, total int64, hasTotal bool, etag, lastModified string, reader *bufio.Reader) transferResult {
	defer resp.Body.Close()
	// Content-type / first-block checks already ran in transfer (F4/F5).

	if err := e.root.MkdirAll(rootPath(filepath.Dir(part)), 0o777); err != nil {
		return temporaryResult(err, offset, 0)
	}
	var file *os.File
	var err error
	if offset > 0 {
		// F3: open without O_CREATE and require the exact expected size.
		file, err = e.root.OpenFile(rootPath(part), os.O_RDWR, 0o666)
		if err != nil {
			_ = e.root.Remove(rootPath(part))
			return temporaryResult(fmt.Errorf("part file missing or changed before resume: %w", err), 0, 0)
		}
		info, serr := file.Stat()
		if serr != nil || info.Size() != offset {
			_ = file.Close()
			_ = e.root.Remove(rootPath(part))
			return temporaryResult(errors.New("part file size does not match resume position"), 0, 0)
		}
	} else {
		// F7: never truncate an existing .part; delete then create O_EXCL.
		_ = e.root.Remove(rootPath(part))
		file, err = e.root.OpenFile(rootPath(part), os.O_CREATE|os.O_EXCL|os.O_RDWR, 0o666)
		if err != nil {
			return temporaryResult(err, 0, 0)
		}
	}
	defer func() {
		if file != nil {
			_ = file.Close()
		}
	}()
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

// diskFullError carries the missing byte count as a typed value (F18).
type diskFullError struct{ needed int64 }

func (e diskFullError) Error() string {
	return fmt.Sprintf("%s: free up %d bytes to continue", ErrDiskFull, e.needed)
}
func (e diskFullError) Unwrap() error { return ErrDiskFull }

func (e *Engine) checkFreeSpace(remaining int64) error {
	free, err := e.freeSpace(e.dir)
	if err != nil {
		return err
	}
	if free < uint64(remaining)+diskSpaceReserve {
		return diskFullError{needed: int64(uint64(remaining)+diskSpaceReserve) - int64(free)}
	}
	return nil
}

// finalize publishes a complete part file using a hard link. Link fails if
// the destination exists, giving atomic no-overwrite behavior on Linux and
// Windows; removing the part name then completes the move. The final name
// and size are recorded in publish_path first (F7) so a crash can recover.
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
	if err := e.root.MkdirAll(rootPath(filepath.Dir(c.relativePath)), 0o777); err != nil {
		return temporaryResult(err, done, 0)
	}
	final := c.relativePath
	for suffix := 1; ; suffix++ {
		if suffix > 1 {
			final = naming.WithSuffix(c.relativePath, suffix)
		}
		if _, statErr := e.root.Stat(rootPath(final)); statErr == nil {
			continue
		}
		// Record intent before linking (F7).
		unlock := e.db.WriteLock()
		_, _ = e.db.Exec(`UPDATE jobs SET publish_path=?, bytes_done=? WHERE id=?`, final, done, c.id)
		unlock()
		linkErr := e.linkFile(rootPath(part), rootPath(final))
		if linkErr == nil {
			if removeErr := e.root.Remove(rootPath(part)); removeErr != nil {
				e.log.Error("remove part after publish", "error", removeErr)
			}
			return transferResult{finalPath: final, bytesDone: done, bytesTotal: total,
				hasTotal: hasTotal, sizeVerified: verified, etag: etag, lastModified: lastModified,
				retryAfter: -1}
		}
		// F11: fall back to reserving the name then renaming (no hard links).
		reserve, rerr := e.root.OpenFile(rootPath(final), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o666)
		if rerr != nil {
			if _, statErr := e.root.Stat(rootPath(final)); statErr == nil {
				continue
			}
			return temporaryResult(linkErr, done, 0)
		}
		_ = reserve.Close()
		if renErr := e.root.Rename(rootPath(part), rootPath(final)); renErr != nil {
			_ = e.root.Remove(rootPath(final))
			return temporaryResult(renErr, done, 0)
		}
		return transferResult{finalPath: final, bytesDone: done, bytesTotal: total,
			hasTotal: hasTotal, sizeVerified: verified, etag: etag, lastModified: lastModified,
			retryAfter: -1}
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
	if err := e.root.MkdirAll(rootPath(filepath.Dir(part)), 0o777); err != nil {
		return err
	}
	// F7: never truncate in place (could hit a hard-linked final file).
	if err := e.root.Remove(rootPath(part)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	file, err := e.root.OpenFile(rootPath(part), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o666)
	if err != nil {
		return err
	}
	return file.Close()
}

// validatorsMatch (F6): strong ETags must match; otherwise Last-Modified
// must match when both sides present.
func validatorsMatch(savedETag, savedLM, newETag, newLM string) bool {
	strong := func(s string) bool { return s != "" && !strings.HasPrefix(s, "W/") }
	if strong(savedETag) && strong(newETag) {
		return savedETag == newETag
	}
	if savedLM != "" && newLM != "" {
		return savedLM == newLM
	}
	return true
}

func (e *Engine) downloadURL(c candidate) (string, error) {
	e.red.AddSecret(c.username)
	e.red.AddSecret(c.password)
	e.red.AddSecret(c.playlistURL)
	e.red.AddSecret(c.streamURL)
	// F33: M3U stream links embed username/password in the path.
	if user, pass, ok := m3uStreamCredentials(c.streamURL); ok {
		e.red.AddSecret(user)
		e.red.AddSecret(pass)
	}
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
	if isDiskErrno(err) {
		return true
	}
	message := strings.ToLower(err.Error())
	return strings.Contains(message, "no space left") || strings.HasPrefix(message, "disk full") || strings.Contains(message, "not enough space on the disk") || strings.Contains(message, "disk quota exceeded")
}

// saveProgress throttling is handled by the transfer loop's callers; this
// method is the single database write path for progress and validators.
func (e *Engine) saveProgress(c candidate, done, total int64, hasTotal bool, etag, lastModified string) {
	// F16: take the write lock first and skip when busy; never hold e.mu.
	unlock := e.db.TryWriteLock()
	if unlock == nil {
		return
	}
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

// m3uStreamCredentials extracts username/password from a
// /movie|series/user/pass/file stream link.
func m3uStreamCredentials(raw string) (string, string, bool) {
	u, err := url.Parse(raw)
	if err != nil {
		return "", "", false
	}
	parts := strings.Split(strings.Trim(u.Path, "/"), "/")
	if len(parts) == 4 && (parts[0] == "movie" || parts[0] == "series") && parts[1] != "" && parts[2] != "" {
		return parts[1], parts[2], true
	}
	return "", "", false
}
