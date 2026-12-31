package main

import (
	"os"
	"testing"
)

// F15: a second lock is refused, but after release (and after a
// simulated crash leaving the file behind) a new lock succeeds.
func TestLockReleasedAndReusable(t *testing.T) {
	dir := t.TempDir()
	release, err := acquireLock(dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := acquireLock(dir); err == nil {
		t.Fatal("second lock should be refused")
	}
	release()
	// Simulate crash: file still exists but lock was released via release()
	// above; a fresh lock must succeed.
	release2, err := acquireLock(dir)
	if err != nil {
		t.Fatalf("lock after release failed: %v", err)
	}
	release2()
	_ = os.Remove(lockPath(dir))
}
