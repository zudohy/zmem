package store

import (
	"context"
	"database/sql"
	"fmt"
	"sync"
)

// writeMu serializes write transactions across every Store in this process.
// SQLite is still the authority across processes, but an in-process mutex keeps
// our own goroutines from burning busy_timeout against each other and makes the
// NextSeq prediction race-free. It is package-level, not per Store, so two
// Store values opened on the same file still serialize. v1 runs one database
// per process, so a single mutex is enough; a per-path registry can replace it
// if that changes.
var writeMu sync.Mutex

// WithWriteTx runs fn inside a BEGIN IMMEDIATE transaction while holding the
// process-wide write lock. Immediate locking (from _txlock in the DSN) reserves
// the writer slot before fn runs, so a read-then-write callback cannot lose an
// upgrade race. The transaction commits when fn returns nil and rolls back on
// any error, including a panic-safe deferred rollback.
//
// All store writes must go through this method; there is no second writer path.
func (s *Store) WithWriteTx(ctx context.Context, fn func(*sql.Tx) error) error {
	if s == nil || s.db == nil {
		return fmt.Errorf("store: store is not open")
	}
	if fn == nil {
		return fmt.Errorf("store: WithWriteTx callback is nil")
	}
	if ctx == nil {
		ctx = context.Background()
	}

	writeMu.Lock()
	defer writeMu.Unlock()

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return wrapBusyError(fmt.Errorf("store: begin write transaction: %w", err))
	}
	defer func() { _ = tx.Rollback() }()

	if err := fn(tx); err != nil {
		return wrapBusyError(err)
	}
	if err := tx.Commit(); err != nil {
		return wrapBusyError(fmt.Errorf("store: commit write transaction: %w", err))
	}
	return nil
}

// NextSeq returns COALESCE(MAX(seq), 0) + 1 for memory_events using the
// caller's transaction, never a second one. Callers must already hold the write
// transaction (WithWriteTx); a prediction is only valid when no other writer can
// insert before the row lands.
func NextSeq(ctx context.Context, tx *sql.Tx) (int64, error) {
	if tx == nil {
		return 0, fmt.Errorf("store: NextSeq requires an open transaction")
	}
	if ctx == nil {
		ctx = context.Background()
	}

	var seq int64
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(seq), 0) + 1 FROM memory_events`).Scan(&seq); err != nil {
		return 0, wrapBusyError(fmt.Errorf("store: next memory_events sequence: %w", err))
	}
	return seq, nil
}
