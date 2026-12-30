package redact_test

import (
	"bytes"
	"errors"
	"log/slog"
	"strings"
	"testing"

	"vodka/internal/redact"
)

// M1 check: credentials in a URL error are removed from the log output.
func TestCredentialsRemovedFromLogOutput(t *testing.T) {
	var buf bytes.Buffer
	r := redact.New()
	r.AddSecret("s3cr3t-password")
	r.AddSecret("myuser")

	logger := slog.New(r.Handler(slog.NewTextHandler(&buf, nil)))

	// Simulate the kind of error Go's net/http returns, which includes
	// the full URL with credentials in the path.
	err := &fakeURLError{op: "Get", url: "http://panel.example/movie/myuser/s3cr3t-password/42.mkv"}
	logger.Error("download failed", "err", err.Error(), "source", "my home panel")

	out := buf.String()
	if strings.Contains(out, "s3cr3t-password") {
		t.Errorf("password leaked into log output: %s", out)
	}
	if strings.Contains(out, "myuser") {
		t.Errorf("username leaked into log output: %s", out)
	}
	if !strings.Contains(out, redact.Mask) {
		t.Errorf("expected redaction mask in output: %s", out)
	}
	if !strings.Contains(out, "download failed") {
		t.Errorf("expected message in output: %s", out)
	}
}

// URL-escaped forms of the secret must be removed too.
func TestURLEscapedSecretRemoved(t *testing.T) {
	r := redact.New()
	r.AddSecret("p@ss/w0rd")

	got := r.Replace(`http://host/player_api.php?username=u&password=p%40ss%2Fw0rd and raw p@ss/w0rd`)
	if strings.Contains(got, "p%40ss") || strings.Contains(got, "p@ss/w0rd") {
		t.Errorf("escaped or raw secret survived: %s", got)
	}
	if strings.Count(got, redact.Mask) != 2 {
		t.Errorf("expected two redactions, got: %s", got)
	}
}

type fakeURLError struct{ op, url string }

func (e *fakeURLError) Error() string {
	return e.op + " " + e.url + ": dial tcp: connection refused"
}

// Code review item 18: error values and attributes registered with
// log.With must be redacted too, not only string attributes.
func TestErrorValuesAndWithAttrsRedacted(t *testing.T) {
	var buf bytes.Buffer
	r := redact.New()
	r.AddSecret("hunter2")

	logger := slog.New(r.Handler(slog.NewTextHandler(&buf, nil)))

	// An error value: only strings were redacted before.
	logger.Error("request failed", "error", errors.New("get http://panel/get.php?password=hunter2: dial tcp"))
	// A value registered with With.
	logger.With("url", "http://panel/get.php?password=hunter2").Warn("checking source")

	out := buf.String()
	if strings.Contains(out, "hunter2") {
		t.Errorf("secret leaked into log output: %s", out)
	}
	if n := strings.Count(out, redact.Mask); n != 2 {
		t.Errorf("expected two redactions, got %d in: %s", n, out)
	}
}
