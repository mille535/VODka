package server_test

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"vodka/internal/config"
	"vodka/internal/download"
	"vodka/internal/redact"
	"vodka/internal/server"
)

func newQueueEnv(t *testing.T) *apiEnv {
	t.Helper()
	env := newAPI(t)
	// A source and three movies, inserted directly.
	res, err := env.db.Exec(`INSERT INTO sources (name,kind) VALUES ('fake','m3u_url')`)
	if err != nil {
		t.Fatal(err)
	}
	srcID, _ := res.LastInsertId()
	for i := int64(1); i <= 3; i++ {
		if _, err := env.db.Exec(`INSERT INTO items (id,source_id,kind,external_key,title,search_title,sort_title,extension)
			VALUES (?,?,'movie',?,?,'x','x','mkv')`, i, srcID, i, "Movie "+string(rune('A'+i-1))); err != nil {
			t.Fatal(err)
		}
	}
	engine, err := download.New(download.Options{
		DB: env.db, DownloadDir: filepath.Join(t.TempDir(), "dl"),
		Redactor: redact.New(), Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
		RetryDelays: []time.Duration{},
	})
	if err != nil {
		t.Fatal(err)
	}
	// SetEngine on the already-built server: recreate it so the handler
	// is wired, then attach the engine.
	srv, err := server.New(&config.Config{Listen: "127.0.0.1:0"}, slog.New(slog.NewTextHandler(io.Discard, nil)), nil, env.lib, redact.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_ = engine.Close(ctx)
	})
	srv.SetEngine(engine)
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	env.http = ts
	return env
}

func TestQueueJobsAndActions(t *testing.T) {
	env := newQueueEnv(t)
	status, body := env.do(t, "POST", "/api/jobs", map[string]any{"item_ids": []int64{1, 2}})
	if status != 200 {
		t.Fatalf("queue status = %d body = %v", status, body)
	}
	if body["queued"] != float64(2) {
		t.Fatalf("queued = %v, want 2", body["queued"])
	}
	// Duplicate is reported, not an error.
	status, body = env.do(t, "POST", "/api/jobs", map[string]any{"item_ids": []int64{1}})
	if status != 200 || body["queued"] != float64(0) || len(body["already_queued"].([]any)) != 1 {
		t.Fatalf("duplicate queue: status=%d body=%v", status, body)
	}
	// Filter with a wrong expected count conflicts.
	status, body = env.do(t, "POST", "/api/jobs", map[string]any{
		"filter": map[string]any{"kind": "movie"}, "expected_count": 2})
	if status != 409 {
		t.Fatalf("filter conflict status = %d body = %v", status, body)
	}
	// Pause, resume and move the first job.
	jobIDs := body // unused; re-read jobs
	_ = jobIDs
	status, body = env.do(t, "GET", "/api/jobs", nil)
	if status != 200 {
		t.Fatal(status)
	}
	jobs := body["jobs"].([]any)
	jobID := int64(jobs[0].(map[string]any)["id"].(float64))
	status, body = env.do(t, "POST", "/api/jobs/actions", map[string]any{"action": "pause", "job_ids": []int64{jobID}})
	if status != 200 || body["results"].([]any)[0].(map[string]any)["ok"] != true {
		t.Fatalf("pause: %d %v", status, body)
	}
	status, body = env.do(t, "POST", "/api/jobs/actions", map[string]any{"action": "resume", "job_ids": []int64{jobID}})
	if status != 200 {
		t.Fatalf("resume: %d %v", status, body)
	}
	status, body = env.do(t, "POST", "/api/jobs/actions", map[string]any{"action": "move_top", "job_ids": []int64{jobID}})
	if status != 200 {
		t.Fatalf("move_top: %d %v", status, body)
	}
	// Cancel removes a queued job at once; re-queue it, then remove.
	env.do(t, "POST", "/api/jobs/actions", map[string]any{"action": "cancel", "job_ids": []int64{jobID}})
	status, body = env.do(t, "POST", "/api/jobs", map[string]any{"item_ids": []int64{1}})
	if status != 200 || body["queued"] != float64(1) {
		t.Fatalf("re-queue after cancel: %d %v", status, body)
	}
	jobID = int64(body["job_ids"].([]any)[0].(float64))
	status, body = env.do(t, "POST", "/api/jobs/actions", map[string]any{"action": "remove", "job_ids": []int64{jobID}})
	if status != 200 || body["results"].([]any)[0].(map[string]any)["ok"] != true {
		t.Fatalf("remove: %d %v", status, body)
	}
	status, body = env.do(t, "GET", "/api/jobs", nil)
	if len(body["jobs"].([]any)) != 1 {
		t.Fatalf("jobs after remove = %v, want 1", body["jobs"])
	}
	_ = context.Background
}

func TestSettingsAndPreview(t *testing.T) {
	env := newAPI(t)
	status, body := env.do(t, "GET", "/api/settings", nil)
	if status != 200 || body["settings"].(map[string]any)["playful_messages"] != "true" {
		t.Fatalf("settings: %d %v", status, body)
	}
	status, body = env.do(t, "PATCH", "/api/settings", map[string]any{"playful_messages": "false"})
	if status != 200 || body["settings"].(map[string]any)["playful_messages"] != "false" {
		t.Fatalf("patch playful: %d %v", status, body)
	}
	status, body = env.do(t, "PATCH", "/api/settings", map[string]any{"movie_template": "Films/{title}.{ext}"})
	if status != 200 {
		t.Fatalf("patch template: %d %v", status, body)
	}
	if _, err := env.lib.GetSettings(); err != nil {
		t.Fatal(err)
	}
	status, body = env.do(t, "PATCH", "/api/settings", map[string]any{"movie_template": "bad/../x"})
	if status != 400 {
		t.Fatalf("bad template status = %d, want 400", status)
	}
	status, body = env.do(t, "POST", "/api/settings/preview", map[string]any{"kind": "movie", "template": "Films/{title} ({year}).{ext}"})
	if status != 200 || body["path"] != "Films/Example Film (2021).mkv" {
		t.Fatalf("preview: %d %v", status, body)
	}
}

func TestEventsInitialSnapshot(t *testing.T) {
	env := newQueueEnv(t)
	req, err := http.NewRequest("GET", env.http.URL+"/api/events", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	// The first frame is the jobs snapshot.
	buf := make([]byte, 4096)
	n, _ := resp.Body.Read(buf)
	if string(buf[:n]) == "" || !strings.Contains(string(buf[:n]), "event: jobs") {
		t.Fatalf("events first frame = %q", string(buf[:n]))
	}
}

var _ = json.Marshal
var _ = strings.Contains
