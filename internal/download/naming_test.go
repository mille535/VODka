package download

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"vodka/internal/fakeprovider"
	"vodka/internal/naming"
)

func TestExistingFinalFileIsNeverOverwritten(t *testing.T) {
	body := bytes.Repeat([]byte("new download"), 100)
	fixture := newDownloadFixture(t, fakeprovider.DownloadConfig{}, body)
	relative, err := naming.MoviePath(naming.Item{ID: 1, Title: "Movie", Extension: "mkv"})
	if err != nil {
		t.Fatal(err)
	}
	final := filepath.Join(fixture.dir, filepath.FromSlash(relative))
	if err := os.MkdirAll(filepath.Dir(final), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(final, []byte("original"), 0o600); err != nil {
		t.Fatal(err)
	}
	fixture.start(t)
	gotRelative := fixture.requireHash(t)
	if gotRelative == relative || !strings.Contains(gotRelative, " (2).") {
		t.Errorf("final path = %q, want a (2) suffix", gotRelative)
	}
	originalData, err := os.ReadFile(final)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(originalData, []byte("original")) {
		t.Fatalf("existing file was overwritten: %q", originalData)
	}
}
