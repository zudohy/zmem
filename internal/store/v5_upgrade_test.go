package store

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"zmem/internal/domain"
)

func tempDBPath(t *testing.T) string {
	t.Helper()
	return filepath.Join(t.TempDir(), "zmem.db")
}

// TestMigrateV11RebuildPreservesEvents covers the upgrade path every existing
// v9/v10 database takes: a memory_events table still carrying the pre-verified
// CHECK must be rebuilt in place with its rows and sequence order intact, and
// the verified audit type must become insertable afterwards. Fresh databases
// skip this path via the migration guard, so only this test exercises the
// rebuild statements.
func TestMigrateV11RebuildPreservesEvents(t *testing.T) {
	ctx := context.Background()
	path := tempDBPath(t)

	if _, err := Migrate(ctx, path); err != nil {
		t.Fatalf("initial migrate: %v", err)
	}
	s, err := Open(path)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	seedNamespace(t, s, "ns-v11-upgrade", "agent-v11")
	atom := baseAtom("atom-v11-upgrade", "ns-v11-upgrade")
	atom.FactClass = domain.FactClassState
	if _, err := s.InsertAtom(ctx, atom); err != nil {
		t.Fatalf("insert atom: %v", err)
	}
	before, err := s.ListEvents(ctx, EventFilter{})
	if err != nil {
		t.Fatalf("list events before rewind: %v", err)
	}
	if len(before) == 0 {
		t.Fatal("fixture produced no events")
	}
	if err := s.Close(); err != nil {
		t.Fatalf("close store: %v", err)
	}

	rewind := openTestDB(t, path)
	legacy := []string{
		`ALTER TABLE memory_events RENAME TO memory_events_newcheck`,
		`CREATE TABLE memory_events (
			seq          INTEGER PRIMARY KEY AUTOINCREMENT,
			atom_id      TEXT NOT NULL REFERENCES memory_atoms(id) ON DELETE CASCADE,
			namespace_id TEXT NOT NULL REFERENCES namespaces(id) ON DELETE CASCADE,
			type         TEXT NOT NULL CHECK (type IN ('created', 'updated', 'superseded', 'deleted', 'expired', 'accessed', 'restored')),
			actor_agent  TEXT REFERENCES agents(id) ON DELETE SET NULL,
			data         TEXT NOT NULL DEFAULT '{}',
			recorded_at  INTEGER NOT NULL
		)`,
		`INSERT INTO memory_events (seq, atom_id, namespace_id, type, actor_agent, data, recorded_at)
			SELECT seq, atom_id, namespace_id, type, actor_agent, data, recorded_at FROM memory_events_newcheck`,
		`DROP TABLE memory_events_newcheck`,
		`PRAGMA user_version = 10`,
	}
	for _, stmt := range legacy {
		if _, err := rewind.Exec(stmt); err != nil {
			t.Fatalf("rewind statement %q: %v", stmt, err)
		}
	}
	if err := rewind.Close(); err != nil {
		t.Fatalf("close rewind: %v", err)
	}

	version, err := Migrate(ctx, path)
	if err != nil {
		t.Fatalf("upgrade migrate: %v", err)
	}
	if version != SchemaVersion {
		t.Fatalf("migrated version = %d, want %d", version, SchemaVersion)
	}

	after, err := Open(path)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer func() { _ = after.Close() }()
	events, err := after.ListEvents(ctx, EventFilter{})
	if err != nil {
		t.Fatalf("list events after upgrade: %v", err)
	}
	if len(events) != len(before) {
		t.Fatalf("events after rebuild = %d, want %d preserved", len(events), len(before))
	}
	if len(events) > 0 && events[0].Seq != before[0].Seq {
		t.Fatalf("first event seq drifted: %d, want %d", events[0].Seq, before[0].Seq)
	}

	at := time.Now().UTC().Truncate(time.Microsecond)
	if err := after.RecordVerification(ctx, atom.ID, "agent-v11", at); err != nil {
		t.Fatalf("verified event insert after rebuild: %v", err)
	}
	verified, err := after.ListEvents(ctx, EventFilter{AtomID: atom.ID})
	if err != nil {
		t.Fatalf("list verified events: %v", err)
	}
	found := false
	for _, event := range verified {
		if event.Type == domain.MemoryEventVerified {
			found = true
		}
	}
	if !found {
		t.Fatalf("no verified event after rebuild, got %d events", len(verified))
	}
}
