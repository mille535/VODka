//go:build !windows

package download

import (
	"errors"
	"syscall"
)

// systemFreeSpace uses the standard library's statfs on Linux and the other
// non-Windows targets supported by the application.
func isDiskErrno(err error) bool {
	return errors.Is(err, syscall.ENOSPC) || errors.Is(err, syscall.EDQUOT)
}

func systemFreeSpace(path string) (uint64, error) {
	var stat syscall.Statfs_t
	if err := syscall.Statfs(path, &stat); err != nil {
		return 0, err
	}
	return uint64(stat.Bavail) * uint64(stat.Bsize), nil
}
