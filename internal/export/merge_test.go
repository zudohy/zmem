package export

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"
	"time"

	"zmem/internal/store"
)

// insertMergeAtom writes one active atom with ownerless attribution (the raw
// shape the archive round-trip uses) and a content hash derived from the text,
// so identical text across stores exercises the exact-hash dedup path.
func insertMergeAtom(t *testing.T, s *store.Store, id, text string) {
	t.Helper()
	err := s.WithWriteTx(context.Background(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(context.Background(),
			`INSERT INTO memory_atoms
			     (id, root_id, version, namespace_id, visibility, kind, text,
			      subject_name, predicate, object_literal, object_literal_type, evidence_span,
			      trust, confidence, importance, status, recorded_at, content_hash)
			 VALUES (?, ?, 1, ?, 'namespace', 'fact', ?, 'subject', 'mentions', ?, 'text', ?,
			      'user', 0.5, 0.5, 'active', ?, ?)`,
			id, id, "default", text, text, text, time.Now().UnixMicro(), "hash-"+text)
		return err
	})
	if err != nil {
		t.Fatalf("insert atom %s: %v", id, err)
	}
}

func countAtoms(t *testing.T, s *store.Store) int {
	t.Helper()
	atoms, err := s.ListAtoms(context.Background(), store.AtomFilter{IncludeInactive: true, Limit: 1000})
	if err != nil {
		t.Fatalf("list atoms: %v", err)
	}
	return len(atoms)
}

func TestMergeDryRunPlansWithoutWriting(t *testing.T) {
	ctx := context.Background()
	source, _ := newTestStore(t)
	target, _ := newTestStore(t)
	seedNamespace(t, source, "default")
	seedNamespace(t, target, "default")

	insertMergeAtom(t, source, "src-1", "alpha memory")
	insertMergeAtom(t, source, "src-2", "beta memory")
	insertMergeAtom(t, target, "src-1", "alpha memory")
	insertMergeAtom(t, target, "tgt-1", "gamma memory")

	archive := filepath.Join(t.TempDir(), "merge.mem")
	if err := Export(ctx, source, archive, ExportOptions{}); err != nil {
		t.Fatalf("export source: %v", err)
	}

	report, err := Merge(ctx, target, archive, MergeOptions{DryRun: true})
	if err != nil {
		t.Fatalf("dry-run merge: %v", err)
	}
	if !report.DryRun {
		t.Fatalf("report.DryRun = false, want true")
	}
	if report.Inserted != 1 || report.Skipped != 1 || report.Superseded != 0 || report.Failed != 0 {
		t.Fatalf("dry-run report = %+v, want inserted 1 skipped 1", report)
	}
	if report.BackupPath != "" {
		t.Fatalf("dry-run wrote a backup: %s", report.BackupPath)
	}
	if got := countAtoms(t, target); got != 2 {
		t.Fatalf("dry-run changed target: %d atoms, want 2", got)
	}
}

func TestMergeFoldsArchiveIntoTarget(t *testing.T) {
	ctx := context.Background()
	source, _ := newTestStore(t)
	target, _ := newTestStore(t)
	seedNamespace(t, source, "default")
	seedNamespace(t, target, "default")

	insertMergeAtom(t, source, "src-1", "alpha memory")
	insertMergeAtom(t, source, "src-2", "beta memory")
	insertMergeAtom(t, target, "src-1", "alpha memory")
	insertMergeAtom(t, target, "tgt-1", "gamma memory")

	archive := filepath.Join(t.TempDir(), "merge.mem")
	if err := Export(ctx, source, archive, ExportOptions{}); err != nil {
		t.Fatalf("export source: %v", err)
	}

	report, err := Merge(ctx, target, archive, MergeOptions{Actor: "main"})
	if err != nil {
		t.Fatalf("merge: %v", err)
	}
	if report.DryRun {
		t.Fatalf("report.DryRun = true, want false")
	}
	if report.Inserted != 1 || report.Skipped != 1 || report.Superseded != 0 || report.Failed != 0 {
		t.Fatalf("merge report = %+v, want inserted 1 skipped 1", report)
	}
	if report.BackupPath == "" {
		t.Fatalf("real merge did not back up the target")
	}
	if got := countAtoms(t, target); got != 3 {
		t.Fatalf("target atoms = %d, want 3", got)
	}
}
