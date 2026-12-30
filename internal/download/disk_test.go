package download

import (
	"bytes"
	"strings"
	"testing"

	"vodka/internal/fakeprovider"
)

func TestDiskFullPausesQueueAndResumeAllRecovers(t *testing.T) {
	body := bytes.Repeat([]byte("disk"), 100)
	fixture := newDownloadFixture(t, fakeprovider.DownloadConfig{}, body)
	fixture.engine.freeSpace = func(string) (uint64, error) { return 0, nil }
	fixture.start(t)
	fixture.requireState(t, "paused")
	var message string
	if err := fixture.db.QueryRow(`SELECT COALESCE(error,'') FROM jobs WHERE id=?`, fixture.jobID).Scan(&message); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(message, "not enough disk space") {
		t.Errorf("disk error = %q", message)
	}
	if got := fixture.fake.Requests(); got != 0 {
		t.Errorf("provider requests = %d, want none while disk is full", got)
	}
	fixture.engine.freeSpace = func(string) (uint64, error) { return 1 << 40, nil }
	if err := fixture.engine.ResumeAll(); err != nil {
		t.Fatal(err)
	}
	fixture.requireHash(t)
}
