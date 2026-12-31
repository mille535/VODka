//go:build !windows

package main

import (
	"fmt"
	"os"
	"syscall"
)

// acquireLock uses flock: the OS releases it when the process ends,
// so a crash leaves the file but not a stale lock (F15).
func acquireLock(dataDir string) (func(), error) {
	f, err := os.OpenFile(lockPath(dataDir), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("create lock file: %w", err)
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		return nil, fmt.Errorf("another vodka instance is already using the data folder %s", dataDir)
	}
	return func() { _ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN); f.Close() }, nil
}
