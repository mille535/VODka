package download

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"vodka/internal/fakeprovider"
	"vodka/internal/naming"
)

func (f *downloadFixture) settle(t *testing.T) (state, relative, jobError string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := f.engine.WaitIdle(ctx); err != nil {
		t.Fatal(err)
	}
	if err := f.db.QueryRow(`SELECT state,relative_path,COALESCE(error,'') FROM jobs WHERE id=?`, f.jobID).
		Scan(&state, &relative, &jobError); err != nil {
		t.Fatal(err)
	}
	return state, relative, jobError
}

func (f *downloadFixture) requireState(t *testing.T, want string) string {
	t.Helper()
	state, relative, jobError := f.settle(t)
	if state != want {
		t.Fatalf("job state = %s, want %s (error %s)", state, want, jobError)
	}
	return relative
}

func (f *downloadFixture) requireHash(t *testing.T) string {
	t.Helper()
	relative := f.wait(t)
	data, err := os.ReadFile(filepath.Join(f.dir, filepath.FromSlash(relative)))
	if err != nil {
		t.Fatal(err)
	}
	got := fmt.Sprintf("%x", sha256.Sum256(data))
	if got != f.fake.SHA256() {
		t.Fatalf("SHA-256 = %s, want %s", got, f.fake.SHA256())
	}
	return relative
}

func seedPart(t *testing.T, f *downloadFixture, body []byte) {
	t.Helper()
	relative, err := naming.MoviePath(naming.Item{ID: 1, Title: "Movie", Extension: "mkv"})
	if err != nil {
		t.Fatal(err)
	}
	part := filepath.Join(f.dir, filepath.FromSlash(naming.PartPath(relative)))
	if err := os.MkdirAll(filepath.Dir(part), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(part, body, 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestPermanentFailuresHaveFinalState(t *testing.T) {
	body := bytes.Repeat([]byte("video"), 100)
	tests := []struct {
		name string
		conf fakeprovider.DownloadConfig
	}{
		{"401", fakeprovider.DownloadConfig{Status: 401}},
		{"403", fakeprovider.DownloadConfig{Status: 403}},
		{"404", fakeprovider.DownloadConfig{Status: 404}},
		{"HTML", fakeprovider.DownloadConfig{HTML: true}},
		{"HLS", fakeprovider.DownloadConfig{HLS: true}},
		{"text content type", fakeprovider.DownloadConfig{ContentType: "text/plain"}},
		{"JSON", fakeprovider.DownloadConfig{ContentType: "application/json"}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			fixture := newDownloadFixture(t, test.conf, body)
			fixture.start(t)
			fixture.requireState(t, "failed")
			if got := fixture.fake.Requests(); got != 1 {
				t.Errorf("requests = %d, want one permanent failure", got)
			}
		})
	}
}

func TestRetryableFailuresUseUpRetries(t *testing.T) {
	body := bytes.Repeat([]byte("video"), 100)
	tests := []struct {
		name string
		conf fakeprovider.DownloadConfig
	}{
		{"408", fakeprovider.DownloadConfig{Status: 408}},
		{"429", fakeprovider.DownloadConfig{Status: 429, RetryAfter: "0"}},
		{"503", fakeprovider.DownloadConfig{Status: 503}},
		{"dropped connection", fakeprovider.DownloadConfig{DropAfter: 10}},
		{"stall", fakeprovider.DownloadConfig{StallAfterHeaders: true, Stall: make(chan struct{})}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			fixture := newDownloadFixture(t, test.conf, body)
			fixture.start(t)
			fixture.requireState(t, "failed")
			if got := fixture.fake.Requests(); got != MaxRetry+1 {
				t.Errorf("requests = %d, want initial attempt plus %d retries", got, MaxRetry)
			}
		})
	}
}

func TestDropThenResumeCompletesIdenticalFile(t *testing.T) {
	body := bytes.Repeat([]byte("resume-me"), 20000)
	fixture := newDownloadFixture(t, fakeprovider.DownloadConfig{DropAfter: 1000, DropOnce: true}, body)
	fixture.start(t)
	fixture.requireHash(t)
	if got := fixture.fake.Requests(); got < 2 {
		t.Fatalf("requests = %d, want a retry", got)
	}
}

func TestIgnoredRangeRestartsFromZero(t *testing.T) {
	body := bytes.Repeat([]byte("video"), 100)
	fixture := newDownloadFixture(t, fakeprovider.DownloadConfig{RangeMode: fakeprovider.RangeIgnore}, body)
	seedPart(t, fixture, body[:20])
	fixture.start(t)
	fixture.requireHash(t)
}

func Test416WithCompletePartPublishesFile(t *testing.T) {
	body := bytes.Repeat([]byte("complete"), 100)
	fixture := newDownloadFixture(t, fakeprovider.DownloadConfig{RangeMode: fakeprovider.RangeAlways416}, body)
	seedPart(t, fixture, body)
	fixture.start(t)
	fixture.requireHash(t)
}

func TestUnknownLengthCompletesWithoutVerifiedSize(t *testing.T) {
	body := bytes.Repeat([]byte("chunked"), 100)
	fixture := newDownloadFixture(t, fakeprovider.DownloadConfig{NoContentLength: true}, body)
	fixture.start(t)
	fixture.requireHash(t)
	var verified int
	if err := fixture.db.QueryRow(`SELECT size_verified FROM jobs WHERE id=?`, fixture.jobID).Scan(&verified); err != nil {
		t.Fatal(err)
	}
	if verified != 0 {
		t.Errorf("size_verified = %d, want 0", verified)
	}
}

func TestOneTimeRedirectCompletes(t *testing.T) {
	body := bytes.Repeat([]byte("redirect"), 100)
	fixture := newDownloadFixture(t, fakeprovider.DownloadConfig{OneTimeRedirect: true}, body)
	fixture.start(t)
	fixture.requireHash(t)
}

func TestBadContentRangeRestartsFromZero(t *testing.T) {
	body := bytes.Repeat([]byte("range"), 100)
	fixture := newDownloadFixture(t, fakeprovider.DownloadConfig{BadContentRangeOnce: true}, body)
	seedPart(t, fixture, body[:20])
	fixture.start(t)
	fixture.requireHash(t)
}
