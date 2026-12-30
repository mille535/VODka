package download

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"vodka/internal/fakeprovider"
	"vodka/internal/naming"
	"vodka/internal/redact"
	"vodka/internal/store"
)

// TestDownloadProcessHelper is run as a separate test binary by the restart
// test. The environment guard makes it a no-op in an ordinary go test run.
func TestDownloadProcessHelper(t *testing.T) {
	if os.Getenv("VODKA_DOWNLOAD_HELPER") != "1" {
		return
	}
	db, err := store.Open(os.Getenv("VODKA_TEST_DATA_DIR"))
	if err != nil {
		helperFail(err)
	}
	engine, err := New(Options{DB: db, DownloadDir: os.Getenv("VODKA_TEST_DOWNLOAD_DIR"),
		Redactor: redact.New(), Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
		RetryDelays: []time.Duration{}})
	if err != nil {
		helperFail(err)
	}
	if err := engine.Start(); err != nil {
		helperFail(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if err := engine.WaitIdle(ctx); err != nil {
		t.Fatal(err)
	}
	var state string
	if err := db.QueryRow(`SELECT state FROM jobs WHERE item_id=1`).Scan(&state); err != nil {
		t.Fatal(err)
	}
	if state != "completed" {
		t.Fatalf("helper job state = %s", state)
	}
	os.Exit(0)
}

func helperFail(err error) {
	fmt.Fprintln(os.Stderr, err)
	os.Exit(2)
}

func TestKillMidDownloadAndRestartResumes(t *testing.T) {
	fake := fakeprovider.NewDownloadServer()
	body := bytes.Repeat([]byte("process-restart-"), 131072) // 2 MiB
	fake.SetBody(body)
	fake.Configure(fakeprovider.DownloadConfig{ChunkSize: 1024, ChunkDelay: 10 * time.Millisecond})
	var mu sync.Mutex
	var ranges []string
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if value := r.Header.Get("Range"); value != "" {
			mu.Lock()
			ranges = append(ranges, value)
			mu.Unlock()
		}
		fake.Handler().ServeHTTP(w, r)
	})
	server := httptest.NewServer(handler)
	defer server.Close()

	root := t.TempDir()
	dataDir := filepath.Join(root, "data")
	downloadDir := filepath.Join(root, "downloads")
	db, err := store.Open(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	result, err := db.Exec(`INSERT INTO sources (name,kind,playlist_url) VALUES ('fake','m3u_url','http://fake.example/list.m3u')`)
	if err != nil {
		t.Fatal(err)
	}
	sourceID, _ := result.LastInsertId()
	streamURL := server.URL + "/movie/tester/s3cret/1001.mkv"
	if _, err := db.Exec(`INSERT INTO items (id,source_id,kind,external_key,title,search_title,sort_title,extension,stream_url)
		VALUES (1,?,'movie','1001.mkv','Movie','movie','movie','mkv',?)`, sourceID, streamURL); err != nil {
		t.Fatal(err)
	}
	relative, err := naming.MoviePath(naming.Item{ID: 1, Title: "Movie", Extension: "mkv"})
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(`INSERT INTO jobs (item_id,source_id,title,state,position,relative_path,created_at)
		VALUES (1,?,'Movie','queued',1,?,?)`, sourceID, relative, time.Now().Unix())
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	environment := append(os.Environ(),
		"VODKA_DOWNLOAD_HELPER=1",
		"VODKA_TEST_DATA_DIR="+dataDir,
		"VODKA_TEST_DOWNLOAD_DIR="+downloadDir,
	)
	first := exec.Command(os.Args[0], "-test.run=^TestDownloadProcessHelper$")
	first.Env = environment
	if err := first.Start(); err != nil {
		t.Fatal(err)
	}
	part := filepath.Join(downloadDir, filepath.FromSlash(naming.PartPath(relative)))
	deadline := time.Now().Add(10 * time.Second)
	for {
		info, statErr := os.Stat(part)
		if statErr == nil && info != nil && info.Size() >= 4096 {
			break
		}
		if time.Now().After(deadline) {
			_ = first.Process.Kill()
			_ = first.Wait()
			t.Fatal("timed out waiting for a partial download")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err := first.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_ = first.Wait()
	info, err := os.Stat(part)
	if err != nil {
		t.Fatal(err)
	}
	if info.Size() == 0 || info.Size() >= int64(len(body)) {
		t.Fatalf("partial size = %d, want between zero and %d", info.Size(), len(body))
	}

	// Let the restarted process finish quickly; the first request's config
	// was copied before this change, so the interrupted request stays slow.
	fake.Configure(fakeprovider.DownloadConfig{})
	second := exec.Command(os.Args[0], "-test.run=^TestDownloadProcessHelper$")
	second.Env = environment
	if err := second.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- second.Wait() }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("restarted helper failed: %v", err)
		}
	case <-time.After(25 * time.Second):
		_ = second.Process.Kill()
		t.Fatal("restarted helper did not finish")
	}

	finalPath := filepath.Join(downloadDir, filepath.FromSlash(relative))
	data, err := os.ReadFile(finalPath)
	if err != nil {
		t.Fatal(err)
	}
	if got := fmt.Sprintf("%x", sha256.Sum256(data)); got != fake.SHA256() {
		t.Fatalf("resumed SHA-256 = %s, want %s", got, fake.SHA256())
	}
	mu.Lock()
	defer mu.Unlock()
	if len(ranges) == 0 {
		t.Error("restart did not send a Range header")
	}
}
