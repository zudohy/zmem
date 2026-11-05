package cli

import (
	"errors"
	"fmt"
	"os"
	"sync"
)

// ErrDaemonLockBusy reports that another process currently owns the daemon
// lock. Callers treat it as an attach opportunity, never as a hard failure.
var ErrDaemonLockBusy = errors.New("daemon lock is held by another process")

// DaemonLockBusyError carries the contended lock path while still matching
// ErrDaemonLockBusy through errors.Is.
type DaemonLockBusyError struct {
	Path string
}

func (e *DaemonLockBusyError) Error() string {
	return fmt.Sprintf("daemon lock %s is held by another process", e.Path)
}

func (e *DaemonLockBusyError) Unwrap() error { return ErrDaemonLockBusy }

// errLockBusy is the platform layer's "would block" signal. Each build file
// also provides lockFile and unlockFile for its OS primitive.
var errLockBusy = errors.New("lock is busy")

// daemonLock owns an open lock file whose OS-level lock is held until Close.
// Closing is idempotent so deferred cleanup can safely run after an explicit
// release.
type daemonLock struct {
	mu   sync.Mutex
	file *os.File
}

// acquireDaemonLock opens path without truncating it and takes a non-blocking
// exclusive OS lock. A leftover file from a dead process is harmless: the OS
// released that lock when the process exited, so this call succeeds. A live
// holder produces a *DaemonLockBusyError.
func acquireDaemonLock(path string) (*daemonLock, error) {
	file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open daemon lock %s: %w", path, err)
	}
	if err := lockFile(file); err != nil {
		_ = file.Close()
		if errors.Is(err, errLockBusy) {
			return nil, &DaemonLockBusyError{Path: path}
		}
		return nil, fmt.Errorf("lock daemon lock %s: %w", path, err)
	}
	return &daemonLock{file: file}, nil
}

// Close releases the OS lock and closes the file. It is safe to call twice and
// never deletes the lock file.
func (l *daemonLock) Close() error {
	if l == nil {
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.file == nil {
		return nil
	}
	file := l.file
	l.file = nil
	unlockErr := unlockFile(file)
	closeErr := file.Close()
	if unlockErr != nil {
		return unlockErr
	}
	return closeErr
}
