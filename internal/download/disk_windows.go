//go:build windows

package download

import (
	"errors"
	"syscall"
	"unsafe"
)

func isDiskErrno(err error) bool {
	var en syscall.Errno
	if errors.As(err, &en) {
		return en == syscall.Errno(112) || en == syscall.Errno(39) // ERROR_DISK_FULL / ERROR_HANDLE_DISK_FULL
	}
	return false
}

var getDiskFreeSpaceEx = syscall.NewLazyDLL("kernel32.dll").NewProc("GetDiskFreeSpaceExW")

// systemFreeSpace calls the Windows API through the standard syscall package;
// no additional module dependency is needed for cross-compilation.
func systemFreeSpace(path string) (uint64, error) {
	pathPointer, err := syscall.UTF16PtrFromString(path)
	if err != nil {
		return 0, err
	}
	var available, total, free uint64
	result, _, callErr := getDiskFreeSpaceEx.Call(
		uintptr(unsafe.Pointer(pathPointer)),
		uintptr(unsafe.Pointer(&available)),
		uintptr(unsafe.Pointer(&total)),
		uintptr(unsafe.Pointer(&free)),
	)
	if result == 0 {
		if callErr != syscall.Errno(0) {
			return 0, callErr
		}
		return 0, syscall.EINVAL
	}
	return available, nil
}
