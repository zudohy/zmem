package store

import "errors"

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
)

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
