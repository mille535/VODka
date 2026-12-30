package download

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"vodka/internal/fakeprovider"
	"vodka/internal/httpcli"
	"vodka/internal/redact"
	"vodka/internal/store"
)

type multiFixture struct {
	engine *Engine
	db     *store.DB
	fake   *fakeprovider.DownloadServer
}

func newConcurrencyFixture(t *testing.T, globalMax, maxParallel, providerMax, fakeLimit, count int) *multiFixture {
	t.Helper()
	fake := fakeprovider.NewDownloadServer()
	fake.SetBody(bytes.Repeat([]byte("limit"), 10000))
	fake.Configure(fakeprovider.DownloadConfig{Limit: fakeLimit, ChunkSize: 1024, ChunkDelay: 5 * time.Millisecond})
	server := httptest.NewServer(fake.Handler())
	t.Cleanup(server.Close)
	db, err := store.Open(filepath.Join(t.TempDir(), "data"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	result, err := db.Exec(`INSERT INTO sources (name,kind,playlist_url,max_parallel,provider_max_connections)
		VALUES ('fake','m3u_url','http://fake.example/list.m3u',?,?)`, maxParallel, providerMax)
	if err != nil {
		t.Fatal(err)
	}
	sourceID, _ := result.LastInsertId()
	engine, err := New(Options{DB: db, DownloadDir: filepath.Join(t.TempDir(), "downloads"),
		Redactor: redact.New(), Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
		GlobalMax: globalMax, RetryDelays: []time.Duration{},
		HTTP: httpcli.Options{NoData: 100 * time.Millisecond}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_ = engine.Close(ctx)
	})
	for i := 1; i <= count; i++ {
		key := strconv.Itoa(i)
		title := "Movie " + key
		streamURL := server.URL + "/movie/tester/s3cret/" + key + ".mkv"
		_, err := db.Exec(`INSERT INTO items (id,source_id,kind,external_key,title,search_title,sort_title,extension,stream_url)
			VALUES (?,?, 'movie',?,?,?,?, 'mkv',?)`, i, sourceID, key, title, title, title, streamURL)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := engine.QueueItem(context.Background(), int64(i), false); err != nil {
			t.Fatal(err)
		}
	}
	return &multiFixture{engine: engine, db: db, fake: fake}
}

func (f *multiFixture) wait(t *testing.T) {
	t.Helper()
	if err := f.engine.Start(); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := f.engine.WaitIdle(ctx); err != nil {
		t.Fatal(err)
	}
}

func TestProviderConnectionLimitIsRespected(t *testing.T) {
	fixture := newConcurrencyFixture(t, 3, 2, 1, 1, 4)
	fixture.wait(t)
	var completed int
	if err := fixture.db.QueryRow(`SELECT COUNT(*) FROM jobs WHERE state='completed'`).Scan(&completed); err != nil {
		t.Fatal(err)
	}
	if completed != 4 {
		t.Errorf("completed jobs = %d, want 4", completed)
	}
	if got := fixture.fake.PeakConnections(); got > 1 {
		t.Errorf("provider saw %d simultaneous connections, limit 1", got)
	}
	if got := fixture.fake.Requests(); got != 4 {
		t.Errorf("requests = %d, want one per item with no limit rejections", got)
	}
}

func TestGlobalLimitIsRespected(t *testing.T) {
	fixture := newConcurrencyFixture(t, 1, 3, 0, 10, 4)
	fixture.wait(t)
	if got := fixture.fake.PeakConnections(); got > 1 {
		t.Errorf("provider saw %d connections, global limit 1", got)
	}
	if got := fixture.fake.Requests(); got != 4 {
		t.Errorf("requests = %d, want 4", got)
	}
}
