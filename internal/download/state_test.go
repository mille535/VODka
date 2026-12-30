package download

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"vodka/internal/fakeprovider"
	"vodka/internal/naming"
)

func TestQueueDuplicateAndDownloadAgain(t *testing.T) {
	fixture := newDownloadFixture(t, fakeprovider.DownloadConfig{}, []byte("queue"))
	if _, err := fixture.engine.QueueItem(context.Background(), 1, false); !errors.Is(err, ErrAlreadyQueued) {
		t.Fatalf("duplicate queue error = %v, want ErrAlreadyQueued", err)
	}
	fixture.start(t)
	fixture.requireHash(t)
	if _, err := fixture.engine.QueueItem(context.Background(), 1, false); !errors.Is(err, ErrAlreadyDownloaded) {
		t.Fatalf("download-again error = %v, want ErrAlreadyDownloaded", err)
	}
	if _, err := fixture.engine.QueueItem(context.Background(), 1, true); err != nil {
		t.Fatalf("explicit download again failed: %v", err)
	}
}

func TestPauseResumeCancelRetryAndClearCompleted(t *testing.T) {
	fixture := newDownloadFixture(t, fakeprovider.DownloadConfig{}, []byte("states"))
	jobID := fixture.jobID
	if err := fixture.engine.Pause(jobID); err != nil {
		t.Fatal(err)
	}
	if err := fixture.engine.ResumeItem(jobID); err != nil {
		t.Fatal(err)
	}
	if err := fixture.engine.PauseAll(); err != nil {
		t.Fatal(err)
	}
	if err := fixture.engine.ResumeAll(); err != nil {
		t.Fatal(err)
	}
	if err := fixture.engine.Cancel(jobID); err != nil {
		t.Fatal(err)
	}
	// Cancelling a queued job removes its row at once (no lingering
	// cancelled entries); re-queueing from the library replaces it.
	var remaining int
	if err := fixture.db.QueryRow(`SELECT COUNT(*) FROM jobs WHERE id=?`, jobID).Scan(&remaining); err != nil {
		t.Fatal(err)
	}
	if remaining != 0 {
		t.Errorf("cancelled job row still present (%d)", remaining)
	}
	if _, err := fixture.engine.QueueItem(context.Background(), 1, false); err != nil {
		t.Fatalf("re-queue after cancel failed: %v", err)
	}
	fixture.start(t)
	relative := fixture.requireHash(t)
	if err := fixture.engine.ClearCompleted(); err != nil {
		t.Fatal(err)
	}
	var completed int
	if err := fixture.db.QueryRow(`SELECT COUNT(*) FROM jobs WHERE state='completed'`).Scan(&completed); err != nil {
		t.Fatal(err)
	}
	if completed != 0 {
		t.Errorf("completed jobs after clear = %d", completed)
	}
	if _, err := os.Stat(filepath.Join(fixture.dir, filepath.FromSlash(relative))); err != nil {
		t.Errorf("clear completed deleted the finished file: %v", err)
	}
}

func TestStartupRecoveryQueuesInterruptedJob(t *testing.T) {
	fixture := newDownloadFixture(t, fakeprovider.DownloadConfig{}, []byte("recover"))
	if _, err := fixture.db.Exec(`UPDATE jobs SET state='downloading' WHERE id=?`, fixture.jobID); err != nil {
		t.Fatal(err)
	}
	relative, err := naming.MoviePath(naming.Item{ID: 1, Title: "Movie", Extension: "mkv"})
	if err != nil {
		t.Fatal(err)
	}
	part := filepath.Join(fixture.dir, filepath.FromSlash(naming.PartPath(relative)))
	if err := os.MkdirAll(filepath.Dir(part), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(part, []byte("recover"[:4]), 0o600); err != nil {
		t.Fatal(err)
	}
	fixture.start(t)
	fixture.requireHash(t)
}

func TestCancelledQueuedJobDeletesPart(t *testing.T) {
	fixture := newDownloadFixture(t, fakeprovider.DownloadConfig{}, []byte("states"))
	relative, err := naming.MoviePath(naming.Item{ID: 1, Title: "Movie", Extension: "mkv"})
	if err != nil {
		t.Fatal(err)
	}
	part := filepath.Join(fixture.dir, filepath.FromSlash(naming.PartPath(relative)))
	if err := os.MkdirAll(filepath.Dir(part), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(part, []byte("partial"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := fixture.engine.Cancel(fixture.jobID); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(part); !os.IsNotExist(err) {
		t.Errorf("part file still exists after cancel: %v", err)
	}
}

func TestPurgeStaleJobsAgesOutCompletedAndCancelled(t *testing.T) {
	fixture := newDownloadFixture(t, fakeprovider.DownloadConfig{}, []byte("states"))
	old := int64(3600 * 25) // older than the 24h completed retention
	if _, err := fixture.db.Exec(`UPDATE jobs SET state='completed', finished_at=? WHERE id=?`, old, fixture.jobID); err != nil {
		t.Fatal(err)
	}
	if err := fixture.engine.PurgeStaleJobs(); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := fixture.db.QueryRow(`SELECT COUNT(*) FROM jobs WHERE id=?`, fixture.jobID).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Errorf("stale completed job was not purged")
	}
}
