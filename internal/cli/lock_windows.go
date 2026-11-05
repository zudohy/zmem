//go:build windows

package cli

import (
	"errors"
	"os"
	"syscall"
	"unsafe"
)

const (
	lockFileFailImmediately = 0x00000001
	lockFileExclusiveLock   = 0x00000002
	errorLockViolation      = syscall.Errno(33)
)

var (
	kernel32DLL    = syscall.NewLazyDLL("kernel32.dll")
	procLockFileEx = kernel32DLL.NewProc("LockFileEx")
	procUnlockFile = kernel32DLL.NewProc("UnlockFileEx")
)

// lockFile takes a non-blocking exclusive byte-range lock on the whole file
// through its first byte. The lock lives on the open handle, so the OS drops it
// when the process exits even if the file itself remains.
func lockFile(file *os.File) error {
	var overlapped syscall.Overlapped
	result, _, callErr := procLockFileEx.Call(
		file.Fd(),
		uintptr(lockFileExclusiveLock|lockFileFailImmediately),
		0,
		1,
		0,
		uintptr(unsafe.Pointer(&overlapped)),
	)
	if result != 0 {
		return nil
	}
	if errors.Is(callErr, errorLockViolation) {
		return errLockBusy
	}
	if callErr == nil {
		callErr = syscall.EINVAL
	}
	return callErr
}

// unlockFile releases the range taken by lockFile.
func unlockFile(file *os.File) error {
	var overlapped syscall.Overlapped
	result, _, callErr := procUnlockFile.Call(
		file.Fd(),
		0,
		1,
		0,
		uintptr(unsafe.Pointer(&overlapped)),
	)
	if result != 0 {
		return nil
	}
	if callErr == nil {
		return syscall.EINVAL
	}
	return callErr
}
