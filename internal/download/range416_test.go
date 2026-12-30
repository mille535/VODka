package download

import (
	"bytes"
	"testing"

	"vodka/internal/fakeprovider"
)

func Test416WithPartialPartRestartsFromZero(t *testing.T) {
	body := bytes.Repeat([]byte("416-recovery"), 100)
	fixture := newDownloadFixture(t, fakeprovider.DownloadConfig{Range416Once: true}, body)
	seedPart(t, fixture, body[:20])
	fixture.start(t)
	fixture.requireHash(t)
	if got := fixture.fake.Requests(); got < 2 {
		t.Fatalf("requests = %d, want a restart request", got)
	}
}
