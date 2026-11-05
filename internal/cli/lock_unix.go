//go:build !windows

package cli

import (
	"errors"
	"os"
	"syscall"
)

// lockFile takes a non-blocking exclusive flock on the open file description.
// The kernel drops it when the descriptor closes or the process dies, so a
// stale file on disk never blocks a new daemon.
func lockFile(file *os.File) error {
	err := syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
	if err == nil {
		return nil
	}
	if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN) {
		return errLockBusy
	}
	return err
}

// unlockFile releases the flock taken by lockFile.
func unlockFile(file *os.File) error {
	return syscall.Flock(int(file.Fd()), syscall.LOCK_UN)
}
