package download

import (
	"bytes"
	"sync"
	"testing"
	"time"

	"vodka/internal/fakeprovider"
)

type testClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *testClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *testClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

func TestRetryAfterControlsNextAttempt(t *testing.T) {
	body := bytes.Repeat([]byte("retry"), 100)
	fixture := newDownloadFixture(t, fakeprovider.DownloadConfig{
		StatusSequence: []int{429, 200}, RetryAfter: "60",
	}, body)
	clock := &testClock{now: time.Unix(1000, 0)}
	fixture.engine.now = clock.Now
	fixture.engine.delays = []time.Duration{time.Hour}
	fixture.start(t)

	deadline := time.Now().Add(5 * time.Second)
	for {
		var state string
		var nextAt int64
		if err := fixture.db.QueryRow(`SELECT state,COALESCE(next_attempt_at,0) FROM jobs WHERE id=?`, fixture.jobID).
			Scan(&state, &nextAt); err != nil {
			t.Fatal(err)
		}
		if state == "queued" && fixture.fake.Requests() == 1 {
			if want := clock.Now().Add(60 * time.Second).Unix(); nextAt != want {
				t.Fatalf("next_attempt_at = %d, want Retry-After value %d", nextAt, want)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for the first retry")
		}
		time.Sleep(10 * time.Millisecond)
	}
	clock.Advance(61 * time.Second)
	fixture.engine.Wake()
	fixture.requireHash(t)
}
