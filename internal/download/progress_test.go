package download

import (
	"testing"
	"time"

	"vodka/internal/fakeprovider"
)

func TestProgressThrottleAndUnknownTotal(t *testing.T) {
	fixture := newDownloadFixture(t, fakeprovider.DownloadConfig{}, []byte("x"))
	clock := &testClock{now: time.Unix(1000, 0)}
	fixture.engine.now = clock.Now
	var events []Progress
	fixture.engine.progress = func(p Progress) { events = append(events, p) }
	meter := newTransferMeter(fixture.engine, candidate{id: fixture.jobID}, 0, 0, false, "", "")
	clock.Advance(500 * time.Millisecond)
	meter.update(10, false)
	if len(events) != 0 {
		t.Fatalf("progress sent before one second: %d events", len(events))
	}
	clock.Advance(600 * time.Millisecond)
	meter.update(10, false)
	if len(events) != 1 {
		t.Fatalf("progress events = %d, want 1", len(events))
	}
	if events[0].HasTotal || events[0].Remaining != -1 {
		t.Errorf("unknown total produced percentage/ETA metadata: %+v", events[0])
	}
	clock.Advance(500 * time.Millisecond)
	meter.update(20, false)
	if len(events) != 1 {
		t.Errorf("progress was not throttled: %d events", len(events))
	}
}
