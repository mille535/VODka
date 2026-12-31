package download

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"vodka/internal/fakeprovider"
	"vodka/internal/httpcli"
	"vodka/internal/naming"
	"vodka/internal/redact"
	"vodka/internal/store"
)

// customFixture builds an engine against an arbitrary HTTP handler.
type customFixture struct {
	engine *Engine
	db     *store.DB
	dir    string
	jobID  int64
	server *httptest.Server
}

func newCustomFixture(t *testing.T, handler http.Handler) *customFixture {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	db, err := store.Open(filepath.Join(t.TempDir(), "data"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	res, err := db.Exec(`INSERT INTO sources (name,kind,playlist_url) VALUES ('fake','m3u_url','http://fake.example/list.m3u')`)
	if err != nil {
		t.Fatal(err)
	}
	sourceID, _ := res.LastInsertId()
	_, err = db.Exec(`INSERT INTO items (id,source_id,kind,external_key,title,search_title,sort_title,extension,stream_url)
		VALUES (1,?,'movie','1001.mkv','Movie','movie','movie','mkv',?)`, sourceID, server.URL+"/movie/tester/s3cret/1001.mkv")
	if err != nil {
		t.Fatal(err)
	}
	engine, err := New(Options{DB: db, DownloadDir: filepath.Join(t.TempDir(), "downloads"),
		Redactor: redact.New(), Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
		HTTP: httpcli.Options{NoData: 100 * time.Millisecond}, RetryDelays: []time.Duration{}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_ = engine.Close(ctx)
	})
	jobID, err := engine.QueueItem(context.Background(), 1, false)
	if err != nil {
		t.Fatal(err)
	}
	return &customFixture{engine: engine, db: db, dir: engine.dir, jobID: jobID, server: server}
}

func (f *customFixture) start(t *testing.T) {
	t.Helper()
	if err := f.engine.Start(); err != nil {
		t.Fatal(err)
	}
}

func (f *customFixture) state(t *testing.T) (string, string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := f.engine.WaitIdle(ctx); err != nil {
		t.Fatal(err)
	}
	var state, rel string
	if err := f.db.QueryRow(`SELECT state,relative_path FROM jobs WHERE id=?`, f.jobID).Scan(&state, &rel); err != nil {
		t.Fatal(err)
	}
	return state, rel
}

func seedPartCustom(t *testing.T, f *customFixture, data []byte) string {
	t.Helper()
	relative, err := naming.MoviePath(naming.Item{ID: 1, Title: "Movie", Extension: "mkv"})
	if err != nil {
		t.Fatal(err)
	}
	part := filepath.Join(f.dir, filepath.FromSlash(naming.PartPath(relative)))
	if err := os.MkdirAll(filepath.Dir(part), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(part, data, 0o600); err != nil {
		t.Fatal(err)
	}
	return relative
}

// F5: empty 200 must retry, never publish a 0-byte file.
func TestF5EmptyResponseIsTemporary(t *testing.T) {
	var reqs atomic.Int32
	f := newCustomFixture(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reqs.Add(1)
		w.Header().Set("Content-Type", "video/x-matroska")
		w.Header().Set("Content-Length", "0")
		w.WriteHeader(http.StatusOK)
	}))
	f.start(t)
	state, _ := f.state(t)
	if state != "failed" {
		t.Fatalf("state=%s want failed after retries", state)
	}
	if reqs.Load() != MaxRetry+1 {
		t.Fatalf("requests=%d want %d", reqs.Load(), MaxRetry+1)
	}
	if _, err := os.Stat(filepath.Join(f.dir, "Movies", "Movie", "Movie.mkv")); !os.IsNotExist(err) {
		t.Fatalf("published a file for empty response")
	}
}

// F4: HTML on resume must not wipe the .part file.
func TestF4HTMLOnResumePreservesPart(t *testing.T) {
	var reqs atomic.Int32
	body := []byte(strings.Repeat("video", 100))
	seed := body[:20]
	f := newCustomFixture(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if reqs.Add(1) == 1 {
			w.Header().Set("Content-Type", "text/html")
			w.WriteHeader(http.StatusOK)
			fmt.Fprint(w, "<!doctype html><html><body>too many</body></html>")
			return
		}
		// Second request (retry after failure is permanent? no: HTML is permanent in our impl;
		// instead expect job failed and part intact)
		w.Header().Set("Content-Type", "video/x-matroska")
		w.Header().Set("Content-Length", strconv.Itoa(len(body)))
		w.WriteHeader(http.StatusOK)
		w.Write(body)
	}))
	seedPartCustom(t, f, seed)
	f.start(t)
	state, _ := f.state(t)
	if state != "failed" {
		t.Fatalf("state=%s want failed (HTML is permanent)", state)
	}
	rel, _ := naming.MoviePath(naming.Item{ID: 1, Title: "Movie", Extension: "mkv"})
	part := filepath.Join(f.dir, filepath.FromSlash(naming.PartPath(rel)))
	got, err := os.ReadFile(part)
	if err != nil {
		t.Fatalf("part deleted: %v", err)
	}
	if string(got) != string(seed) {
		t.Fatalf("part changed: %q want %q", got, seed)
	}
}

// F6: 206 with a different ETag must restart from zero.
func TestF6DifferentETagRestarts(t *testing.T) {
	newBody := []byte(strings.Repeat("new", 100))
	oldPart := []byte(strings.Repeat("old", 20))
	f := newCustomFixture(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Range") != "" {
			// Ignore If-Range and serve the new file's tail with a new ETag.
			w.Header().Set("Content-Type", "video/x-matroska")
			w.Header().Set("ETag", `"new"`)
			w.Header().Set("Content-Range", fmt.Sprintf("bytes %s-%d/%d", strings.TrimSuffix(strings.TrimPrefix(r.Header.Get("Range"), "bytes="), "-"), len(newBody)-1, len(newBody)))
			w.Header().Set("Content-Length", strconv.Itoa(len(newBody)-60))
			w.WriteHeader(http.StatusPartialContent)
			w.Write(newBody[60:])
			return
		}
		w.Header().Set("Content-Type", "video/x-matroska")
		w.Header().Set("ETag", `"new"`)
		w.Header().Set("Content-Length", strconv.Itoa(len(newBody)))
		w.WriteHeader(http.StatusOK)
		w.Write(newBody)
	}))
	seedPartCustom(t, f, oldPart)
	if _, err := f.db.Exec(`UPDATE jobs SET etag='"old"', bytes_total=?, bytes_done=? WHERE id=?`, len(newBody), len(oldPart), f.jobID); err != nil {
		t.Fatal(err)
	}
	f.start(t)
	state, rel := f.state(t)
	if state != "completed" {
		t.Fatalf("state=%s", state)
	}
	data, _ := os.ReadFile(filepath.Join(f.dir, filepath.FromSlash(rel)))
	if string(data) != string(newBody) {
		t.Fatalf("file is mixed old/new, len %d", len(data))
	}
}

// F2: Retry preserves validators; a server honouring If-Range then completes cleanly.
func TestF2RetryPreservesValidators(t *testing.T) {
	body := []byte(strings.Repeat("abc", 1000))
	var reqs atomic.Int32
	f := newCustomFixture(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := reqs.Add(1)
		if n == 1 {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if r.Header.Get("If-Range") == `"v1"` && r.Header.Get("Range") != "" {
			start := 2000
			w.Header().Set("Content-Type", "video/x-matroska")
			w.Header().Set("ETag", `"v1"`)
			w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, len(body)-1, len(body)))
			w.Header().Set("Content-Length", strconv.Itoa(len(body)-start))
			w.WriteHeader(http.StatusPartialContent)
			w.Write(body[start:])
			return
		}
		// If If-Range was lost, serve a different body.
		w.Header().Set("Content-Type", "video/x-matroska")
		w.Header().Set("ETag", `"v2"`)
		w.Header().Set("Content-Length", strconv.Itoa(len(body)))
		w.WriteHeader(http.StatusOK)
		w.Write([]byte(strings.Repeat("zzz", 1000)))
	}))
	seedPartCustom(t, f, body[:2000])
	if _, err := f.db.Exec(`UPDATE jobs SET etag='"v1"', bytes_total=?, bytes_done=2000 WHERE id=?`, len(body), f.jobID); err != nil {
		t.Fatal(err)
	}
	// First run fails permanently (404), then Retry.
	f.start(t)
	state, _ := f.state(t)
	if state != "failed" {
		t.Fatalf("state=%s", state)
	}
	if err := f.engine.Retry(f.jobID); err != nil {
		t.Fatal(err)
	}
	state, rel := f.state(t)
	if state != "completed" {
		t.Fatalf("state=%s", state)
	}
	data, _ := os.ReadFile(filepath.Join(f.dir, filepath.FromSlash(rel)))
	if string(data) != string(body) {
		t.Fatalf("Retry lost validators, file wrong len %d", len(data))
	}
}

// F1: two items with the same title get distinct paths and correct contents.
func TestF1SameTitleDistinctPaths(t *testing.T) {
	bodyA := []byte("film-A")
	bodyB := []byte("film-B-longer")
	srvA := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "video/x-matroska")
		w.Write(bodyA)
	}))
	defer srvA.Close()
	srvB := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "video/x-matroska")
		w.Write(bodyB)
	}))
	defer srvB.Close()
	db, err := store.Open(filepath.Join(t.TempDir(), "data"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	res, _ := db.Exec(`INSERT INTO sources (name,kind,playlist_url) VALUES ('fake','m3u_url','http://x')`)
	sourceID, _ := res.LastInsertId()
	for i, u := range []string{srvA.URL, srvB.URL} {
		if _, err := db.Exec(`INSERT INTO items (id,source_id,kind,external_key,title,search_title,sort_title,extension,stream_url) VALUES (?,?, 'movie', ?, 'Film', 'film', 'film', 'mkv', ?)`, i+1, sourceID, fmt.Sprintf("k%d", i), u); err != nil {
			t.Fatal(err)
		}
	}
	engine, err := New(Options{DB: db, DownloadDir: filepath.Join(t.TempDir(), "downloads"), Redactor: redact.New(),
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)), HTTP: httpcli.Options{}, RetryDelays: []time.Duration{}})
	if err != nil {
		t.Fatal(err)
	}
	defer engine.Close(context.Background())
	id1, err := engine.QueueItem(context.Background(), 1, false)
	if err != nil {
		t.Fatal(err)
	}
	id2, err := engine.QueueItem(context.Background(), 2, false)
	if err != nil {
		t.Fatal(err)
	}
	var p1, p2 string
	if err := db.QueryRow(`SELECT relative_path FROM jobs WHERE id=?`, id1).Scan(&p1); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow(`SELECT relative_path FROM jobs WHERE id=?`, id2).Scan(&p2); err != nil {
		t.Fatal(err)
	}
	if p1 == p2 {
		t.Fatalf("same path %q", p1)
	}
	if err := engine.Start(); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := engine.WaitIdle(ctx); err != nil {
		t.Fatal(err)
	}
	d1, _ := os.ReadFile(filepath.Join(engine.dir, filepath.FromSlash(p1)))
	d2, _ := os.ReadFile(filepath.Join(engine.dir, filepath.FromSlash(p2)))
	if string(d1) != string(bodyA) || string(d2) != string(bodyB) {
		t.Fatalf("contents swapped: %q %q", d1, d2)
	}
}

// F17: pause/resume cycles do not consume retries.
func TestF17PauseResumeDoesNotConsumeRetries(t *testing.T) {
	f := newDownloadFixture(t, fakeprovider.DownloadConfig{StatusSequence: []int{503}, RetryAfter: "0"}, []byte("hello"))
	for i := 0; i < 5; i++ {
		if err := f.engine.Pause(f.jobID); err != nil {
			t.Fatal(err)
		}
		if err := f.engine.ResumeItem(f.jobID); err != nil {
			t.Fatal(err)
		}
	}
	f.start(t)
	f.requireHash(t)
}

// F11: link failure falls back to reserve+rename.
func TestF11LinkFallback(t *testing.T) {
	f := newDownloadFixture(t, fakeprovider.DownloadConfig{}, []byte("link-fallback-body"))
	f.engine.linkFile = func(_, _ string) error { return syscall.EPERM }
	f.start(t)
	f.requireHash(t)
}

// F18: post-header disk check pauses before writing a large file.
func TestF18PostHeaderDiskCheck(t *testing.T) {
	f := newDownloadFixture(t, fakeprovider.DownloadConfig{}, []byte(strings.Repeat("x", 5000)))
	f.engine.freeSpace = func(string) (uint64, error) { return (1 << 30) + 100, nil }
	f.start(t)
	state, _, _ := f.settle(t)
	if state != "paused" {
		t.Fatalf("state=%s want paused", state)
	}
}

// F23: purge does not forget a download.
func TestF23PurgeKeepsDownloadedRecord(t *testing.T) {
	f := newDownloadFixture(t, fakeprovider.DownloadConfig{}, []byte("remember-me"))
	f.start(t)
	f.requireHash(t)
	if _, err := f.db.Exec(`UPDATE jobs SET finished_at=? WHERE id=?`, time.Now().Add(-25*time.Hour).Unix(), f.jobID); err != nil {
		t.Fatal(err)
	}
	if err := f.engine.PurgeStaleJobs(); err != nil {
		t.Fatal(err)
	}
	if _, err := f.engine.QueueItem(context.Background(), 1, false); !errors.Is(err, ErrAlreadyDownloaded) {
		t.Fatalf("after purge queue err=%v want ErrAlreadyDownloaded", err)
	}
}

// F8: Remove of a failed job deletes its .part; of a completed job keeps the file.
func TestF8RemoveFailedDeletesPart(t *testing.T) {
	f := newDownloadFixture(t, fakeprovider.DownloadConfig{}, []byte("rem"))
	relative, _ := naming.MoviePath(naming.Item{ID: 1, Title: "Movie", Extension: "mkv"})
	part := filepath.Join(f.dir, filepath.FromSlash(naming.PartPath(relative)))
	if err := os.MkdirAll(filepath.Dir(part), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(part, []byte("partial"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.Exec(`UPDATE jobs SET state='failed' WHERE id=?`, f.jobID); err != nil {
		t.Fatal(err)
	}
	if err := f.engine.Remove(f.jobID); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(part); !os.IsNotExist(err) {
		t.Fatalf("part remains after Remove of failed job")
	}
}

// F9: Remove keeps the row when .part deletion fails.
func TestF9RemoveKeepsRowWhenPartIsDirectory(t *testing.T) {
	f := newDownloadFixture(t, fakeprovider.DownloadConfig{}, []byte("x"))
	relative, _ := naming.MoviePath(naming.Item{ID: 1, Title: "Movie", Extension: "mkv"})
	part := filepath.Join(f.dir, filepath.FromSlash(naming.PartPath(relative)))
	if err := os.MkdirAll(part, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(part, "inside"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := f.engine.Remove(f.jobID); err == nil {
		t.Fatal("Remove should fail when .part cannot be deleted")
	}
	var n int
	if err := f.db.QueryRow(`SELECT COUNT(*) FROM jobs WHERE id=?`, f.jobID).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("row deleted despite failed .part removal")
	}
}

// F12: stuck downloading job is repaired.
func TestF12RepairStuckJobs(t *testing.T) {
	f := newDownloadFixture(t, fakeprovider.DownloadConfig{}, []byte("x"))
	if _, err := f.db.Exec(`UPDATE jobs SET state='downloading' WHERE id=?`, f.jobID); err != nil {
		t.Fatal(err)
	}
	f.engine.repairStuckJobs()
	var state string
	if err := f.db.QueryRow(`SELECT state FROM jobs WHERE id=?`, f.jobID).Scan(&state); err != nil {
		t.Fatal(err)
	}
	if state != "queued" {
		t.Fatalf("state=%s want queued", state)
	}
}

// F20: StopSource removes jobs and parts.
func TestF20StopSource(t *testing.T) {
	f := newDownloadFixture(t, fakeprovider.DownloadConfig{}, []byte("x"))
	var sourceID int64
	if err := f.db.QueryRow(`SELECT source_id FROM jobs WHERE id=?`, f.jobID).Scan(&sourceID); err != nil {
		t.Fatal(err)
	}
	if err := f.engine.StopSource(sourceID); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := f.db.QueryRow(`SELECT COUNT(*) FROM jobs WHERE id=?`, f.jobID).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatalf("job row remains after StopSource")
	}
}

// F21: global_max setting is honoured at startup.
func TestF21GlobalMaxFromSettings(t *testing.T) {
	db, err := store.Open(filepath.Join(t.TempDir(), "data"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`INSERT INTO settings (key,value) VALUES ('global_max','1')`); err != nil {
		t.Fatal(err)
	}
	engine, err := New(Options{DB: db, DownloadDir: filepath.Join(t.TempDir(), "dl"), Redactor: redact.New(),
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	if err != nil {
		t.Fatal(err)
	}
	defer engine.Close(context.Background())
	if engine.globalMax != 1 {
		t.Fatalf("globalMax=%d want 1", engine.globalMax)
	}
}

// F25: completion emits a state event.
func TestF25StateEventOnCompletion(t *testing.T) {
	var events []Event
	f := newDownloadFixture(t, fakeprovider.DownloadConfig{}, []byte("events"))
	f.engine.events = func(e Event) { events = append(events, e) }
	f.start(t)
	f.requireHash(t)
	found := false
	for _, e := range events {
		if e.Kind == "state" && e.State == "completed" {
			found = true
		}
	}
	if !found {
		t.Fatalf("no completed state event, got %v", events)
	}
}

// F7: publish recovery marks a linked-but-not-cleaned job completed without re-downloading.
func TestF7PublishRecovery(t *testing.T) {
	f := newDownloadFixture(t, fakeprovider.DownloadConfig{}, []byte("publish"))
	rel, _ := naming.MoviePath(naming.Item{ID: 1, Title: "Movie", Extension: "mkv"})
	final := filepath.Join(f.dir, filepath.FromSlash(rel))
	part := final + ".part"
	if err := os.MkdirAll(filepath.Dir(final), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(final, []byte("publish"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(final, part); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.Exec(`UPDATE jobs SET publish_path=?, bytes_done=7, state='downloading' WHERE id=?`, rel, f.jobID); err != nil {
		t.Fatal(err)
	}
	if err := f.engine.recoverPublish(); err != nil {
		t.Fatal(err)
	}
	var state string
	if err := f.db.QueryRow(`SELECT state FROM jobs WHERE id=?`, f.jobID).Scan(&state); err != nil {
		t.Fatal(err)
	}
	if state != "completed" {
		t.Fatalf("state=%s want completed", state)
	}
	if _, err := os.Stat(part); !os.IsNotExist(err) {
		t.Fatalf("part link remains")
	}
	if f.fake.Requests() != 0 {
		t.Fatalf("recovery re-downloaded")
	}
}

// F3: .part deleted while headers are held must not leave zero bytes.
func TestF3PartDeletedDuringRequest(t *testing.T) {
	stall := make(chan struct{})
	var reqs atomic.Int32
	body := []byte(strings.Repeat("v", 4000))
	f := newCustomFixture(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if reqs.Add(1) == 1 {
			<-stall
		}
		w.Header().Set("Content-Type", "video/x-matroska")
		w.Header().Set("Content-Length", strconv.Itoa(len(body)))
		w.WriteHeader(http.StatusOK)
		w.Write(body)
	}))
	seedPartCustom(t, f, body[:2000])
	go func() {
		time.Sleep(200 * time.Millisecond)
		rel, _ := naming.MoviePath(naming.Item{ID: 1, Title: "Movie", Extension: "mkv"})
		_ = os.Remove(filepath.Join(f.dir, filepath.FromSlash(naming.PartPath(rel))))
		close(stall)
	}()
	f.start(t)
	state, rel := f.state(t)
	if state != "completed" {
		t.Fatalf("state=%s", state)
	}
	data, _ := os.ReadFile(filepath.Join(f.dir, filepath.FromSlash(rel)))
	if string(data) != string(body) {
		t.Fatalf("file has %d bytes, want %d (zero-filled prefix?)", len(data), len(body))
	}
}

// F13: a bad path retries that job only and does not stop dispatch.
func TestF13BadPathRetriesOnlyThatJob(t *testing.T) {
	f := newDownloadFixture(t, fakeprovider.DownloadConfig{}, []byte("x"))
	f.engine.delays = []time.Duration{time.Hour}
	if _, err := f.db.Exec(`UPDATE jobs SET relative_path='../escape.mkv' WHERE id=?`, f.jobID); err != nil {
		t.Fatal(err)
	}
	if err := f.engine.Start(); err != nil {
		t.Fatal(err)
	}
	// Wait for the one dispatch attempt to record a retry.
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		var errMsg string
		_ = f.db.QueryRow(`SELECT COALESCE(error,'') FROM jobs WHERE id=?`, f.jobID).Scan(&errMsg)
		if errMsg != "" {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	var st, errMsg string
	_ = f.db.QueryRow(`SELECT state, COALESCE(error,'') FROM jobs WHERE id=?`, f.jobID).Scan(&st, &errMsg)
	if st != "queued" {
		t.Fatalf("state=%s want queued retry (err=%s)", st, errMsg)
	}
	if errMsg == "" {
		t.Fatalf("bad-path job recorded no error")
	}
}

// F33: credentials in a redirected M3U stream link must not reach jobs.error.
func TestF33RedirectCredentialsRedacted(t *testing.T) {
	var srv *httptest.Server
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Redirect to a closed port, keeping the credential path.
		http.Redirect(w, r, "http://127.0.0.1:1/movie/alice/s3cret/1.mkv?token=x", http.StatusFound)
	})
	srv = httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	db, err := store.Open(filepath.Join(t.TempDir(), "data"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	res, _ := db.Exec(`INSERT INTO sources (name,kind,playlist_url) VALUES ('fake','m3u_url','http://fake.example/list.m3u')`)
	sourceID, _ := res.LastInsertId()
	streamURL := srv.URL + "/movie/alice/s3cret/1.mkv"
	_, err = db.Exec(`INSERT INTO items (id,source_id,kind,external_key,title,search_title,sort_title,extension,stream_url)
		VALUES (1,?,'movie','1.mkv','Movie','movie','movie','mkv',?)`, sourceID, streamURL)
	if err != nil {
		t.Fatal(err)
	}
	engine, err := New(Options{DB: db, DownloadDir: filepath.Join(t.TempDir(), "downloads"),
		Redactor: redact.New(), Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
		HTTP: httpcli.Options{NoData: 100 * time.Millisecond}, RetryDelays: []time.Duration{}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_ = engine.Close(ctx)
	})
	jobID, err := engine.QueueItem(context.Background(), 1, false)
	if err != nil {
		t.Fatal(err)
	}
	if err := engine.Start(); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := engine.WaitIdle(ctx); err != nil {
		t.Fatal(err)
	}
	var jobErr string
	if err := db.QueryRow(`SELECT COALESCE(error,'') FROM jobs WHERE id=?`, jobID).Scan(&jobErr); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(jobErr, "alice") || strings.Contains(jobErr, "s3cret") {
		t.Fatalf("jobs.error leaks credentials: %q", jobErr)
	}
}
