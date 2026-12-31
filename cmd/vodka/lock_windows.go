//go:build windows

package main

import (
	"fmt"
	"syscall"
	"unsafe"
)

// acquireLock opens the lock file with share mode 0 via CreateFile;
// the OS releases the share when the process ends (F15).
func acquireLock(dataDir string) (func(), error) {
	const (
		genericRead   = 0x80000000
		openAlways    = 4
		normal        = 0
		invalidHandle = ^uintptr(0)
	)
	path, err := syscall.UTF16PtrFromString(lockPath(dataDir))
	if err != nil {
		return nil, fmt.Errorf("lock path: %w", err)
	}
	h, err := syscall.CreateFile(path, genericRead, 0, nil, openAlways, normal, 0)
	if err != nil {
		return nil, fmt.Errorf("another vodka instance is already using the data folder %s", dataDir)
	}
	_ = unsafe.Pointer(&h)
	return func() { syscall.CloseHandle(h) }, nil
}
