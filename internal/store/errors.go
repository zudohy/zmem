package store

import (
	"errors"
	"fmt"
	"strings"
)

// Sentinel errors. Callers match them with errors.Is; the typed errors below
// add the database path, the integrity detail, and the raw backup location.
var (
	// ErrEmptyDatabasePath reports a missing database path.
	ErrEmptyDatabasePath = errors.New("store: database path is empty")
	// ErrSchemaTooNew reports an on-disk schema newer than this binary.
	ErrSchemaTooNew = errors.New("store: database schema is newer than this binary")
	// ErrIntegrityCheck reports a failed PRAGMA integrity_check.
	ErrIntegrityCheck = errors.New("store: database integrity check failed")
	// ErrCorruptDatabase reports an unreadable database; the raw files were
	// copied aside before Migrate refused to continue.
	ErrCorruptDatabase = errors.New("store: database is corrupt or unreadable")
	// ErrDatabaseBusy reports lock contention with another SQLite connection
	// (SQLITE_BUSY or SQLITE_LOCKED). The operation is safe to retry once the
	// other writer releases the database.
	ErrDatabaseBusy = errors.New("store: database is busy")
)

// sqliteBusy is the low byte of SQLite's primary result code for lock
// contention: SQLITE_BUSY (5) and SQLITE_LOCKED (6). Extended result codes keep
// the primary code in the low byte.
const (
	sqliteBusy   = 5
	sqliteLocked = 6
)

// BusyError carries the SQLite result code (zero when only the message was
// available) and preserves both ErrDatabaseBusy and the driver error.
type BusyError struct {
	Code int
	Err  error
}

// Error implements error.
func (e *BusyError) Error() string {
	if e == nil {
		return ErrDatabaseBusy.Error()
	}
	if e.Code != 0 {
		return fmt.Sprintf("%s (sqlite code %d): %v", ErrDatabaseBusy, e.Code, e.Err)
	}
	return fmt.Sprintf("%s: %v", ErrDatabaseBusy, e.Err)
}

// Unwrap exposes the sentinel and the driver cause to errors.Is.
func (e *BusyError) Unwrap() []error {
	if e == nil || e.Err == nil {
		return []error{ErrDatabaseBusy}
	}
	return []error{ErrDatabaseBusy, e.Err}
}

// isBusyError reports whether err is SQLite lock contention. The driver's
// *sqlite.Error implements Code; the message check covers wrapped errors whose
// code was lost on the way up.
func isBusyError(err error) bool {
	if err == nil {
		return false
	}
	var coded interface{ Code() int }
	if errors.As(err, &coded) {
		switch coded.Code() & 0xff {
		case sqliteBusy, sqliteLocked:
			return true
		}
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "database is locked") ||
		strings.Contains(msg, "database table is locked") ||
		strings.Contains(msg, "database schema is locked") ||
		strings.Contains(msg, "sqlite_busy") ||
		strings.Contains(msg, "sqlite_locked")
}

// wrapBusyError converts lock contention into a *BusyError and leaves every
// other error untouched.
func wrapBusyError(err error) error {
	if !isBusyError(err) {
		return err
	}
	var coded interface{ Code() int }
	code := 0
	if errors.As(err, &coded) {
		code = coded.Code()
	}
	return &BusyError{Code: code, Err: err}
}

// IntegrityError carries the path and detail of a failed integrity check. Err
// holds the driver error when the failure was not a plain non-"ok" result.
type IntegrityError struct {
	Path   string
	Detail string
	Err    error
}

// Error implements error.
func (e *IntegrityError) Error() string {
	if e == nil {
		return ErrIntegrityCheck.Error()
	}
	if e.Detail == "" && e.Err == nil {
		return ErrIntegrityCheck.Error() + ": " + e.Path
	}
	detail := e.Detail
	if detail == "" && e.Err != nil {
		detail = e.Err.Error()
	}
	return ErrIntegrityCheck.Error() + ": " + e.Path + ": " + detail
}

// Unwrap exposes the sentinel and the driver cause to errors.Is.
func (e *IntegrityError) Unwrap() []error {
	if e == nil || e.Err == nil {
		return []error{ErrIntegrityCheck}
	}
	return []error{ErrIntegrityCheck, e.Err}
}

// CorruptDatabaseError reports that the database failed its pre-migration
// integrity check. BackupDir holds a consistent copy of memory.db plus its
// -wal and -shm sidecars when those files existed.
type CorruptDatabaseError struct {
	Path      string
	BackupDir string
	Detail    string
	Err       error
}

// Error implements error.
func (e *CorruptDatabaseError) Error() string {
	if e == nil {
		return ErrCorruptDatabase.Error()
	}
	detail := e.Detail
	if detail == "" && e.Err != nil {
		detail = e.Err.Error()
	}
	if detail == "" {
		detail = "unknown integrity failure"
	}
	return ErrCorruptDatabase.Error() + ": " + e.Path + ": " + detail + " (raw backup: " + e.BackupDir + ")"
}

// Unwrap exposes the sentinel and the underlying cause to errors.Is.
func (e *CorruptDatabaseError) Unwrap() []error {
	if e == nil || e.Err == nil {
		return []error{ErrCorruptDatabase}
	}
	return []error{ErrCorruptDatabase, e.Err}
}
