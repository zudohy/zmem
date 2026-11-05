package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestPragmasTxSeq(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "memory.db")

	s, err := Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = s.Close() }()

	// Hold several connections at once so the pool must open distinct physical
	// connections; each one has to inherit the pragmas from the DSN.
	const connections = 4
	conns := make([]*sql.Conn, 0, connections)
	for i := 0; i < connections; i++ {
		conn, err := s.db.Conn(ctx)
		if err != nil {
			t.Fatalf("connection %d: %v", i, err)
		}
		conns = append(conns, conn)
	}
	defer func() {
		for _, conn := range conns {
			_ = conn.Close()
		}
	}()

	wantStrings := map[string]string{"journal_mode": "wal"}
	wantInts := map[string]int64{
		"foreign_keys": 1,
		"busy_timeout": 5000,
		"synchronous":  1,
		"cache_size":   -20000,
		"mmap_size":    268435456,
	}
	for i, conn := range conns {
		for pragma, want := range wantStrings {
			var got string
			if err := conn.QueryRowContext(ctx, "PRAGMA "+pragma).Scan(&got); err != nil {
				t.Fatalf("connection %d: PRAGMA %s: %v", i, pragma, err)
			}
			if !strings.EqualFold(got, want) {
				t.Errorf("connection %d: PRAGMA %s = %q, want %q", i, pragma, got, want)
			}
		}
		for pragma, want := range wantInts {
			var got int64
			if err := conn.QueryRowContext(ctx, "PRAGMA "+pragma).Scan(&got); err != nil {
				t.Fatalf("connection %d: PRAGMA %s: %v", i, pragma, err)
			}
			if got != want {
				t.Errorf("connection %d: PRAGMA %s = %d, want %d", i, pragma, got, want)
			}
		}
	}

	err = s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `INSERT INTO namespaces (id, name, created_at) VALUES ('ns-seq', 'seq', 1)`); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
INSERT INTO memory_atoms (
    id, root_id, version, namespace_id, kind, text, predicate, evidence_span,
    recorded_at, content_hash, status
) VALUES ('atom-seq', 'atom-seq', 1, 'ns-seq', 'fact', 'seq subject likes tea', 'likes', 'seq subject likes tea', 1, 'hash-seq', 'active')`); err != nil {
			return err
		}
		var previous int64
		for i := 1; i <= 5; i++ {
			seq, err := NextSeq(ctx, tx)
			if err != nil {
				return err
			}
			if seq != previous+1 {
				return fmt.Errorf("NextSeq returned %d after %d, want strictly increasing by one", seq, previous)
			}
			res, err := tx.ExecContext(ctx, `
INSERT INTO memory_events (atom_id, namespace_id, type, recorded_at)
VALUES ('atom-seq', 'ns-seq', 'created', ?)`, i)
			if err != nil {
				return err
			}
			assigned, err := res.LastInsertId()
			if err != nil {
				return err
			}
			if assigned != seq {
				return fmt.Errorf("AUTOINCREMENT assigned seq %d, NextSeq predicted %d", assigned, seq)
			}
			previous = seq
		}
		return nil
	})
	if err != nil {
		t.Fatalf("WithWriteTx sequence: %v", err)
	}

	if got := queryInt(t, s.db, `SELECT count(*) FROM memory_events`); got != 5 {
		t.Errorf("memory_events rows = %d, want 5", got)
	}

	if err := s.IntegrityCheck(ctx); err != nil {
		t.Fatalf("IntegrityCheck: %v", err)
	}

	snapshot := filepath.Join(t.TempDir(), "snapshot.db")
	if err := s.VacuumInto(ctx, snapshot); err != nil {
		t.Fatalf("VacuumInto: %v", err)
	}
	if err := s.VacuumInto(ctx, snapshot); err == nil {
		t.Error("VacuumInto overwrote an existing target, want refusal")
	}

	backup, err := sql.Open(driverName, databaseDSN(snapshot))
	if err != nil {
		t.Fatalf("open snapshot: %v", err)
	}
	defer func() { _ = backup.Close() }()
	var version int
	if err := backup.QueryRow(`PRAGMA user_version`).Scan(&version); err != nil {
		t.Fatalf("snapshot user_version: %v", err)
	}
	if version != SchemaVersion {
		t.Errorf("snapshot user_version = %d, want %d", version, SchemaVersion)
	}
	if got := queryInt(t, backup, `SELECT count(*) FROM memory_events`); got != 5 {
		t.Errorf("snapshot memory_events rows = %d, want 5", got)
	}
}

func TestConcurrentWriters(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "memory.db")

	s, err := Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = s.Close() }()

	err = s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `INSERT INTO namespaces (id, name, created_at) VALUES ('ns-c', 'concurrent', 1)`); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `
INSERT INTO memory_atoms (
    id, root_id, version, namespace_id, kind, text, predicate, evidence_span,
    recorded_at, content_hash, status
) VALUES ('atom-c', 'atom-c', 1, 'ns-c', 'fact', 'concurrent subject likes tea', 'likes', 'concurrent subject likes tea', 1, 'hash-c', 'active')`)
		return err
	})
	if err != nil {
		t.Fatalf("seed: %v", err)
	}

	const writers = 50
	var (
		wg       sync.WaitGroup
		mu       sync.Mutex
		seqs     = make(map[int64]int, writers)
		failures []error
		locked   []string
	)
	for i := 0; i < writers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			err := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
				seq, err := NextSeq(ctx, tx)
				if err != nil {
					return err
				}
				res, err := tx.ExecContext(ctx, `
INSERT INTO memory_events (atom_id, namespace_id, type, recorded_at)
VALUES ('atom-c', 'ns-c', 'created', ?)`, i)
				if err != nil {
					return err
				}
				assigned, err := res.LastInsertId()
				if err != nil {
					return err
				}
				if assigned != seq {
					return fmt.Errorf("writer %d: AUTOINCREMENT assigned %d, NextSeq predicted %d", i, assigned, seq)
				}
				mu.Lock()
				seqs[seq]++
				mu.Unlock()
				return nil
			})
			if err != nil {
				mu.Lock()
				failures = append(failures, fmt.Errorf("writer %d: %w", i, err))
				if strings.Contains(strings.ToLower(err.Error()), "database is locked") {
					locked = append(locked, err.Error())
				}
				mu.Unlock()
			}
		}(i)
	}
	wg.Wait()

	if len(locked) != 0 {
		t.Fatalf("%d writers hit \"database is locked\": %v", len(locked), locked)
	}
	if len(failures) != 0 {
		t.Fatalf("%d/%d writers failed: %v", len(failures), writers, failures)
	}
	if len(seqs) != writers {
		t.Fatalf("got %d distinct seq values from %d writers: %v", len(seqs), writers, seqs)
	}
	for seq, count := range seqs {
		if count != 1 {
			t.Errorf("seq %d appeared %d times, want exactly once", seq, count)
		}
	}

	var minSeq, maxSeq, distinct, rows int64
	if err := s.db.QueryRow(`
SELECT MIN(seq), MAX(seq), COUNT(DISTINCT seq), COUNT(*) FROM memory_events`).
		Scan(&minSeq, &maxSeq, &distinct, &rows); err != nil {
		t.Fatalf("summarize memory_events: %v", err)
	}
	if rows != writers || distinct != writers {
		t.Errorf("memory_events rows=%d distinct=%d, want %d each", rows, distinct, writers)
	}
	if minSeq != 1 || maxSeq != writers {
		t.Errorf("seq range = [%d,%d], want [1,%d] (contiguous under one write lock)", minSeq, maxSeq, writers)
	}
}

func TestWriteTxRollback(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "memory.db")

	s, err := Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = s.Close() }()

	callbackErr := errors.New("rollback on purpose")
	err = s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		if _, execErr := tx.ExecContext(ctx, `INSERT INTO namespaces (id, name, created_at) VALUES ('ns-rollback', 'rollback', 1)`); execErr != nil {
			return execErr
		}
		return callbackErr
	})
	if !errors.Is(err, callbackErr) {
		t.Fatalf("WithWriteTx error = %v, want callback error %v", err, callbackErr)
	}
	if got := queryInt(t, s.db, `SELECT count(*) FROM namespaces WHERE id = 'ns-rollback'`); got != 0 {
		t.Errorf("rolled-back namespace rows = %d, want 0", got)
	}
	if got := queryInt(t, s.db, `SELECT COALESCE(MAX(seq), 0) FROM memory_events`); got != 0 {
		t.Errorf("memory_events max seq after rollback = %d, want 0", got)
	}

	err = s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		_, execErr := tx.ExecContext(ctx, `INSERT INTO namespaces (id, name, created_at) VALUES ('ns-commit', 'commit', 1)`)
		return execErr
	})
	if err != nil {
		t.Fatalf("WithWriteTx commit: %v", err)
	}
	if got := queryInt(t, s.db, `SELECT count(*) FROM namespaces WHERE id = 'ns-commit'`); got != 1 {
		t.Errorf("committed namespace rows = %d, want 1", got)
	}
}

func TestReadDuringWrite(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "memory.db")

	s, err := Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = s.Close() }()

	// A dedicated connection opened before the writer starts proves the reader
	// path never needs a fresh connection (and therefore never contends for the
	// journal-mode setup) while a write transaction is held.
	reader, err := s.db.Conn(ctx)
	if err != nil {
		t.Fatalf("reader connection: %v", err)
	}
	defer func() { _ = reader.Close() }()

	begun := make(chan struct{})
	release := make(chan struct{})
	writeDone := make(chan error, 1)
	go func() {
		writeDone <- s.WithWriteTx(ctx, func(tx *sql.Tx) error {
			close(begun)
			<-release
			_, err := tx.ExecContext(ctx, `INSERT INTO namespaces (id, name, created_at) VALUES ('ns-w', 'during write', 1)`)
			return err
		})
	}()

	select {
	case <-begun:
	case <-time.After(5 * time.Second):
		t.Fatal("write transaction did not begin")
	}

	var count int
	if err := reader.QueryRowContext(ctx, `SELECT count(*) FROM namespaces`).Scan(&count); err != nil {
		t.Fatalf("read during write: %v", err)
	}
	if count != 0 {
		t.Errorf("reader saw %d rows before the write committed, want 0", count)
	}

	// The writer's BEGIN IMMEDIATE must already hold the SQLite writer slot even
	// though the callback has not issued a statement yet, and the resulting
	// error must be classified as lock contention.
	raw, err := sql.Open(driverName, path+"?_pragma=busy_timeout(0)")
	if err != nil {
		t.Fatalf("open raw connection: %v", err)
	}
	defer func() { _ = raw.Close() }()
	if _, err := raw.ExecContext(ctx, "BEGIN IMMEDIATE"); !isBusyError(err) {
		t.Errorf("second BEGIN IMMEDIATE error = %v, want SQLITE_BUSY/SQLITE_LOCKED", err)
	}

	close(release)
	select {
	case err := <-writeDone:
		if err != nil {
			t.Fatalf("write transaction: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("write transaction did not finish")
	}

	if got := queryInt(t, s.db, `SELECT count(*) FROM namespaces WHERE id = 'ns-w'`); got != 1 {
		t.Errorf("committed rows = %d, want 1", got)
	}
}

type sqliteCodeError struct {
	code int
}

func (e sqliteCodeError) Error() string {
	return fmt.Sprintf("sqlite failure with code %d", e.code)
}

func (e sqliteCodeError) Code() int {
	return e.code
}

func TestBusyErrorWrapping(t *testing.T) {
	cases := []struct {
		name     string
		err      error
		wantBusy bool
		wantCode int
	}{
		{"busy", sqliteCodeError{code: 5}, true, 5},
		{"locked", sqliteCodeError{code: 6}, true, 6},
		{"extended busy", sqliteCodeError{code: 5 | (2 << 8)}, true, 5 | (2 << 8)},
		{"message database is locked", errors.New("database is locked"), true, 0},
		{"message table locked", errors.New("database table is locked"), true, 0},
		{"constraint", sqliteCodeError{code: 19}, false, 0},
		{"plain", errors.New("boom"), false, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := wrapBusyError(tc.err)
			if !errors.Is(got, tc.err) {
				t.Errorf("wrapBusyError lost the cause: %v", got)
			}
			if !tc.wantBusy {
				if errors.Is(got, ErrDatabaseBusy) {
					t.Errorf("non-busy error was wrapped as busy: %v", got)
				}
				return
			}
			if !errors.Is(got, ErrDatabaseBusy) {
				t.Errorf("errors.Is(err, ErrDatabaseBusy) = false: %v", got)
			}
			var busy *BusyError
			if !errors.As(got, &busy) {
				t.Fatalf("wrapBusyError returned %T, want *BusyError", got)
			}
			if busy.Code != tc.wantCode {
				t.Errorf("BusyError.Code = %d, want %d", busy.Code, tc.wantCode)
			}
		})
	}
}
