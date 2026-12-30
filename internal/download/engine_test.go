package download

import (
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"log/slog"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"vodka/internal/fakeprovider"
	"vodka/internal/httpcli"
	"vodka/internal/redact"
	"vodka/internal/store"
)

type downloadFixture struct {
	engine *Engine
	db     *store.DB
	dir    string
	jobID  int64
	fake   *fakeprovider.DownloadServer
	server *httptest.Server
}

func newDownloadFixture(t *testing.T, conf fakeprovider.DownloadConfig, body ...[]byte) *downloadFixture {
	t.Helper()
	fake := fakeprovider.NewDownloadServer()
	if len(body) > 0 {
		fake.SetBody(body[0])
	}
	fake.Configure(conf)
	server := httptest.NewServer(fake.Handler())
	t.Cleanup(server.Close)
	db, err := store.Open(filepath.Join(t.TempDir(), "data"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	result, err := db.Exec(`INSERT INTO sources (name,kind,playlist_url) VALUES ('fake','m3u_url','http://fake.example/list.m3u')`)
	if err != nil {
		t.Fatal(err)
	}
	sourceID, _ := result.LastInsertId()
	streamURL := server.URL + "/movie/tester/s3cret/1001.mkv"
	_, err = db.Exec(`INSERT INTO items (id,source_id,kind,external_key,title,search_title,sort_title,extension,stream_url)
		VALUES (1,?,'movie','1001.mkv','Movie','movie','movie','mkv',?)`, sourceID, streamURL)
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
	return &downloadFixture{engine: engine, db: db, dir: engine.dir, jobID: jobID, fake: fake, server: server}
}

func (f *downloadFixture) start(t *testing.T) {
	t.Helper()
	if err := f.engine.Start(); err != nil {
		t.Fatal(err)
	}
}

func (f *downloadFixture) wait(t *testing.T) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := f.engine.WaitIdle(ctx); err != nil {
		t.Fatal(err)
	}
	var state, relative string
	if err := f.db.QueryRow(`SELECT state,relative_path FROM jobs WHERE id=?`, f.jobID).Scan(&state, &relative); err != nil {
		t.Fatal(err)
	}
	if state != "completed" {
		var jobError string
		_ = f.db.QueryRow(`SELECT COALESCE(error,'') FROM jobs WHERE id=?`, f.jobID).Scan(&jobError)
		t.Fatalf("job state = %s, error = %s", state, jobError)
	}
	return relative
}

func TestBasicDownloadCompletesWithHash(t *testing.T) {
	body := []byte("a small fake video stream with enough bytes to download")
	fixture := newDownloadFixture(t, fakeprovider.DownloadConfig{}, body)
	fixture.start(t)
	relative := fixture.wait(t)
	data, err := os.ReadFile(filepath.Join(fixture.dir, filepath.FromSlash(relative)))
	if err != nil {
		t.Fatal(err)
	}
	if got := fmt.Sprintf("%x", sha256.Sum256(data)); got != fixture.fake.SHA256() {
		t.Fatalf("download hash mismatch: got %s, want %s", got, fixture.fake.SHA256())
	}
}
