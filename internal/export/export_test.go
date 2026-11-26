package export

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"zmem/internal/store"
)

func TestRoundTrip(t *testing.T) {
	ctx := context.Background()

	t.Run("round trip", func(t *testing.T) {
		s, sourcePath := newTestStore(t)
		seedRoundTrip(t, s)
		expected := roundTripCounts()

		work := t.TempDir()
		archive := filepath.Join(work, "snapshot.mem")
		if err := Export(ctx, s, archive, ExportOptions{}); err != nil {
			t.Fatalf("Export: %v", err)
		}

		m, entries := readTestArchive(t, archive)
		if m.FormatVersion != archiveFormatVersion {
			t.Errorf("format_version = %d, want %d", m.FormatVersion, archiveFormatVersion)
		}
		if m.SchemaVersion != store.SchemaVersion {
			t.Errorf("schema_version = %d, want %d", m.SchemaVersion, store.SchemaVersion)
		}
		if len(m.Files) != 1 {
			t.Fatalf("manifest files = %+v, want exactly zmem.db", m.Files)
		}
		file := m.Files[0]
		if file.Name != databaseFileName {
			t.Errorf("manifest file name = %q, want %q", file.Name, databaseFileName)
		}
		assertArchiveSafeName(t, file.Name)
		assertNoSidecarEntries(t, entries)
		assertManifestDigest(t, file, entries[databaseFileName])
		assertCounts(t, "manifest counts", m.Counts, expected)

		sourceCounts, err := countTables(ctx, sourcePath)
		if err != nil {
			t.Fatalf("count source tables: %v", err)
		}
		assertCounts(t, "manifest vs source counts", m.Counts, sourceCounts)

		targetDir := filepath.Join(work, "imported")
		if err := os.MkdirAll(targetDir, 0o700); err != nil {
			t.Fatalf("create target dir: %v", err)
		}
		target := filepath.Join(targetDir, databaseFileName)
		result, err := Import(ctx, archive, target, ImportOptions{})
		if err != nil {
			t.Fatalf("Import: %v", err)
		}
		if result.BackupPath != "" {
			t.Errorf("BackupPath = %q, want empty for a fresh target", result.BackupPath)
		}
		if result.SchemaVersion != m.SchemaVersion {
			t.Errorf("result schema_version = %d, want %d", result.SchemaVersion, m.SchemaVersion)
		}
		assertCounts(t, "result counts", result.Counts, m.Counts)

		importedVersion, importedCounts, err := inspectSnapshot(ctx, target)
		if err != nil {
			t.Fatalf("inspect imported database: %v", err)
		}
		if importedVersion != store.SchemaVersion {
			t.Errorf("imported user_version = %d, want %d", importedVersion, store.SchemaVersion)
		}
		assertCounts(t, "imported counts", importedCounts, expected)
		if got := queryString(t, target, `SELECT content_hash FROM memory_atoms WHERE id = ?`, "atom-roundtrip"); got != "hash-roundtrip-1" {
			t.Errorf("imported atom content_hash = %q, want hash-roundtrip-1", got)
		}
		matches := queryStrings(t, target, `SELECT memory_id FROM memory_fts WHERE memory_fts MATCH ?`, "zebra")
		if len(matches) != 1 || matches[0] != "atom-roundtrip" {
			t.Errorf("FTS MATCH zebra = %v, want [atom-roundtrip]", matches)
		}
	})

	t.Run("10k atoms", func(t *testing.T) {
		s, _ := newTestStore(t)
		const ns = "ns-bulk"
		seedNamespace(t, s, ns)
		seedBulkAtoms(t, s, ns, 10000)

		work := t.TempDir()
		archive := filepath.Join(work, "bulk.mem")
		if err := Export(ctx, s, archive, ExportOptions{}); err != nil {
			t.Fatalf("Export 10k: %v", err)
		}
		m, entries := readTestArchive(t, archive)
		if got := m.Counts["memory_atoms"]; got != 10000 {
			t.Errorf("manifest memory_atoms = %d, want 10000", got)
		}
		assertManifestDigest(t, m.Files[0], entries[databaseFileName])

		targetDir := filepath.Join(work, "imported")
		if err := os.MkdirAll(targetDir, 0o700); err != nil {
			t.Fatalf("create target dir: %v", err)
		}
		target := filepath.Join(targetDir, databaseFileName)
		if _, err := Import(ctx, archive, target, ImportOptions{}); err != nil {
			t.Fatalf("Import 10k: %v", err)
		}

		_, counts, err := inspectSnapshot(ctx, target)
		if err != nil {
			t.Fatalf("inspect imported 10k database: %v", err)
		}
		if got := counts["memory_atoms"]; got != 10000 {
			t.Errorf("imported memory_atoms = %d, want 10000", got)
		}
		if got := counts["memory_fts"]; got != 10000 {
			t.Errorf("imported memory_fts = %d, want 10000 after rebuild", got)
		}
		if got := queryString(t, target, `SELECT content_hash FROM memory_atoms WHERE id = ?`, "atom-09999"); got != "hash-09999" {
			t.Errorf("imported atom-09999 content_hash = %q, want hash-09999", got)
		}
		if got := queryString(t, target, `SELECT text FROM memory_atoms WHERE id = ?`, "atom-09999"); got != "bulk atom 09999 zebra" {
			t.Errorf("imported atom-09999 text = %q, want bulk atom 09999 zebra", got)
		}
	})

	t.Run("corrupt archive", func(t *testing.T) {
		s, _ := newTestStore(t)
		seedRoundTrip(t, s)
		work := t.TempDir()
		archive := filepath.Join(work, "valid.mem")
		if err := Export(ctx, s, archive, ExportOptions{}); err != nil {
			t.Fatalf("Export: %v", err)
		}
		_, original := readTestArchive(t, archive)

		t.Run("malformed manifest", func(t *testing.T) {
			entries := cloneEntries(original)
			entries[manifestFileName] = []byte("{not valid json")
			corrupt := filepath.Join(t.TempDir(), "corrupt-manifest.mem")
			writeTestArchive(t, corrupt, entries)

			target, targetDir := freshTarget(t)
			if _, err := Import(ctx, corrupt, target, ImportOptions{}); !errors.Is(err, ErrInvalidArchive) {
				t.Fatalf("Import malformed manifest error = %v, want ErrInvalidArchive", err)
			}
			assertTargetAbsentAndClean(t, target, targetDir)
		})

		t.Run("checksum mismatch", func(t *testing.T) {
			entries := cloneEntries(original)
			data := entries[databaseFileName]
			if len(data) < 2 {
				t.Fatalf("exported database is too small to tamper (%d bytes)", len(data))
			}
			data[len(data)/2] ^= 0xff
			corrupt := filepath.Join(t.TempDir(), "corrupt-db.mem")
			writeTestArchive(t, corrupt, entries)

			target, targetDir := freshTarget(t)
			if _, err := Import(ctx, corrupt, target, ImportOptions{}); !errors.Is(err, ErrChecksumMismatch) {
				t.Fatalf("Import tampered database error = %v, want ErrChecksumMismatch", err)
			}
			assertTargetAbsentAndClean(t, target, targetDir)
		})
	})

	t.Run("unsafe path", func(t *testing.T) {
		dbData := []byte("not actually a database, validation happens first")
		for _, unsafeName := range []string{
			"../evil.db",
			"/absolute/evil.db",
			"C:/volume/evil.db",
			`..\backslash\evil.db`,
		} {
			t.Run(unsafeName, func(t *testing.T) {
				entries := map[string][]byte{
					manifestFileName: manifestBytes(t, unsafeName, dbData),
					unsafeName:       dbData,
				}
				archive := filepath.Join(t.TempDir(), "unsafe.mem")
				writeTestArchive(t, archive, entries)

				target, targetDir := freshTarget(t)
				if _, err := Import(ctx, archive, target, ImportOptions{}); !errors.Is(err, ErrUnsafePath) {
					t.Fatalf("Import %q error = %v, want ErrUnsafePath", unsafeName, err)
				}
				assertTargetAbsentAndClean(t, target, targetDir)
			})
		}
	})

	t.Run("non-empty target", func(t *testing.T) {
		source, _ := newTestStore(t)
		seedRoundTrip(t, source)
		work := t.TempDir()
		archive := filepath.Join(work, "snapshot.mem")
		if err := Export(ctx, source, archive, ExportOptions{}); err != nil {
			t.Fatalf("Export: %v", err)
		}

		targetDir := filepath.Join(work, "target")
		if err := os.MkdirAll(targetDir, 0o700); err != nil {
			t.Fatalf("create target dir: %v", err)
		}
		target := filepath.Join(targetDir, databaseFileName)
		old, err := store.Open(target)
		if err != nil {
			t.Fatalf("open target: %v", err)
		}
		seedNamespace(t, old, "ns-old")
		insertRawAtom(t, old, "ns-old", "atom-old", "old atom stays here")
		if err := old.Close(); err != nil {
			t.Fatalf("close target: %v", err)
		}
		before := fileDigestForTest(t, target)

		if _, err := Import(ctx, archive, target, ImportOptions{}); !errors.Is(err, ErrTargetNotEmpty) {
			t.Fatalf("Import without Force error = %v, want ErrTargetNotEmpty", err)
		}
		if after := fileDigestForTest(t, target); after != before {
			t.Fatalf("target changed after refused import: %s -> %s", before, after)
		}
		if got := queryInt64(t, target, `SELECT COUNT(*) FROM memory_atoms`); got != 1 {
			t.Fatalf("refused import left %d atoms, want 1", got)
		}

		if err := os.WriteFile(target+"-wal", []byte("stale-wal"), 0o600); err != nil {
			t.Fatalf("write stale wal: %v", err)
		}
		if err := os.WriteFile(target+"-shm", []byte("stale-shm"), 0o600); err != nil {
			t.Fatalf("write stale shm: %v", err)
		}

		result, err := Import(ctx, archive, target, ImportOptions{Force: true})
		if err != nil {
			t.Fatalf("Import with Force: %v", err)
		}
		if result.BackupPath == "" {
			t.Fatal("BackupPath is empty, want a pre-replacement backup")
		}
		if !strings.HasPrefix(result.BackupPath, target+".bak-") {
			t.Errorf("BackupPath = %q, want prefix %q", result.BackupPath, target+".bak-")
		}
		info, err := os.Stat(result.BackupPath)
		if err != nil {
			t.Fatalf("stat backup: %v", err)
		}
		if !info.IsDir() {
			t.Fatalf("backup %s is not a directory", result.BackupPath)
		}
		_, backupCounts, err := inspectSnapshot(ctx, filepath.Join(result.BackupPath, databaseFileName))
		if err != nil {
			t.Fatalf("inspect backup database: %v", err)
		}
		if got := backupCounts["memory_atoms"]; got != 1 {
			t.Errorf("backup memory_atoms = %d, want 1", got)
		}
		if got := queryString(t, filepath.Join(result.BackupPath, databaseFileName),
			`SELECT text FROM memory_atoms WHERE id = ?`, "atom-old"); got != "old atom stays here" {
			t.Errorf("backup atom text = %q, want old atom stays here", got)
		}
		if got := queryInt64(t, target, `SELECT COUNT(*) FROM memory_atoms`); got != 2 {
			t.Errorf("imported target atoms = %d, want 2", got)
		}
		if got := queryStrings(t, target, `SELECT memory_id FROM memory_fts WHERE memory_fts MATCH ?`, "zebra"); len(got) != 1 || got[0] != "atom-roundtrip" {
			t.Errorf("imported target FTS MATCH zebra = %v, want [atom-roundtrip]", got)
		}
		assertNoStaleSidecar(t, target+"-wal", "stale-wal")
		assertNoStaleSidecar(t, target+"-shm", "stale-shm")
	})

	t.Run("killed export", func(t *testing.T) {
		s, _ := newTestStore(t)
		seedNamespace(t, s, "ns-killed")
		outDir := filepath.Join(t.TempDir(), "out")
		if err := os.MkdirAll(outDir, 0o700); err != nil {
			t.Fatalf("create output dir: %v", err)
		}
		dest := filepath.Join(outDir, "snapshot.mem")

		original := renameArchive
		renameArchive = func(string, string) error { return errors.New("injected rename failure") }
		t.Cleanup(func() { renameArchive = original })

		if err := Export(ctx, s, dest, ExportOptions{}); err == nil {
			t.Fatal("Export succeeded despite injected rename failure")
		}
		if _, err := os.Stat(dest); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("destination exists after failed export: %v", err)
		}
		if _, err := os.Stat(dest + archiveTempSuffix); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("temp archive exists after failed export: %v", err)
		}
		remaining, err := os.ReadDir(outDir)
		if err != nil {
			t.Fatalf("read output dir: %v", err)
		}
		if len(remaining) != 0 {
			t.Errorf("output dir entries after failed export = %v, want none", entryNames(remaining))
		}
	})
}

func newTestStore(t *testing.T) (*store.Store, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), databaseFileName)
	s, err := store.Open(path)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s, path
}

func roundTripCounts() map[string]int64 {
	return map[string]int64{
		"namespaces":       1,
		"agents":           2,
		"source_events":    1,
		"memory_atoms":     2,
		"memory_events":    1,
		"entities":         2,
		"edges":            1,
		"atom_links":       1,
		"atom_entities":    1,
		"shares":           1,
		"jobs":             1,
		"predicates":       5,
		"atom_embeddings":  1,
		"embedding_models": 1,
		"memory_fts":       2,
		"failure_fts":      0,
		"runs":             0,
		"run_steps":        0,
		"artifacts":        0,
		"capture_stats":    0,
	}
}

func seedRoundTrip(t *testing.T, s *store.Store) {
	t.Helper()
	ctx := context.Background()
	const ns = "ns-roundtrip"
	now := time.Now().UnixMicro()

	err := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		statements := []struct {
			sql  string
			args []any
		}{
			{`INSERT INTO namespaces (id, name, created_at) VALUES (?, ?, ?)`, []any{ns, ns, now}},
			{`INSERT INTO agents (id, namespace_id, name, created_at) VALUES (?, ?, ?, ?)`, []any{"agent-1", ns, "agent-1", now}},
			{`INSERT INTO agents (id, namespace_id, name, created_at) VALUES (?, ?, ?, ?)`, []any{"agent-2", ns, "agent-2", now}},
			{`INSERT INTO source_events (id, namespace_id, agent_id, type, content, content_hash, trust, recorded_at)
			  VALUES (?, ?, ?, 'message', ?, ?, 'user', ?)`,
				[]any{"event-1", ns, "agent-1", "User likes Berlin", "content-hash-1", now}},
			{`INSERT INTO entities (id, namespace_id, name, canonical_name, type, created_at, updated_at)
			  VALUES (?, ?, ?, ?, 'person', ?, ?)`,
				[]any{"ent-alice", ns, "Alice", "alice", now, now}},
			{`INSERT INTO entities (id, namespace_id, name, canonical_name, type, created_at, updated_at)
			  VALUES (?, ?, ?, ?, 'person', ?, ?)`,
				[]any{"ent-bob", ns, "Bob", "bob", now, now}},
			{`INSERT INTO memory_atoms
			      (id, root_id, version, namespace_id, owner_agent, visibility, kind, text,
			       subject_entity_id, subject_name, predicate, object_literal, object_literal_type,
			       evidence_span, trust, confidence, importance, status, recorded_at, content_hash)
			  VALUES (?, ?, 1, ?, ?, 'private', 'fact', ?, ?, ?, ?, ?, 'text', ?, 'user', 0.9, 0.7, 'active', ?, ?)`,
				[]any{"atom-roundtrip", "atom-roundtrip", ns, "agent-1",
					"The quick brown zebra jumps over the lazy dog", "ent-alice", "Alice", "likes", "Berlin",
					"The quick brown zebra jumps over the lazy dog", now, "hash-roundtrip-1"}},
			{`INSERT INTO memory_atoms
			      (id, root_id, version, namespace_id, owner_agent, visibility, kind, text,
			       subject_entity_id, subject_name, predicate, object_literal, object_literal_type,
			       evidence_span, trust, confidence, importance, status, recorded_at, content_hash)
			  VALUES (?, ?, 1, ?, ?, 'private', 'fact', ?, ?, ?, ?, ?, 'text', ?, 'user', 0.5, 0.5, 'active', ?, ?)`,
				[]any{"atom-sleep", "atom-sleep", ns, "agent-2",
					"Cats sleep quietly", "ent-bob", "Bob", "likes", "sofa",
					"Cats sleep quietly", now, "hash-roundtrip-2"}},
			{`INSERT INTO memory_events (atom_id, namespace_id, type, actor_agent, data, recorded_at)
			  VALUES (?, ?, 'created', ?, '{}', ?)`,
				[]any{"atom-roundtrip", ns, "agent-1", now}},
			{`INSERT INTO edges (id, namespace_id, from_entity_id, to_entity_id, predicate, fact, confidence, recorded_at)
			  VALUES (?, ?, ?, ?, 'knows', ?, 0.8, ?)`,
				[]any{"edge-1", ns, "ent-alice", "ent-bob", "Alice knows Bob", now}},
			{`INSERT INTO atom_links (from_atom_id, to_atom_id, type, created_at)
			  VALUES (?, ?, 'supports', ?)`,
				[]any{"atom-roundtrip", "atom-sleep", now}},
			{`INSERT INTO atom_entities (atom_id, entity_id, role, created_at)
			  VALUES (?, ?, 'subject', ?)`,
				[]any{"atom-roundtrip", "ent-alice", now}},
			{`INSERT INTO shares (id, namespace_id, atom_id, granted_by_agent, granted_to_agent, permission, created_at)
			  VALUES (?, ?, ?, ?, ?, 'read', ?)`,
				[]any{"share-1", ns, "atom-roundtrip", "agent-1", "agent-2", now}},
			{`INSERT INTO jobs (id, namespace_id, kind, status, created_at, updated_at)
			  VALUES (?, ?, 'extract', 'pending', ?, ?)`,
				[]any{"job-1", ns, now, now}},
			{`INSERT INTO embedding_models (id, name, provider, dim, created_at)
			  VALUES (?, ?, 'local', 1, ?)`,
				[]any{"model-1", "test-model", now}},
			{`INSERT INTO atom_embeddings (atom_id, model_id, dim, vector, created_at)
			  VALUES (?, ?, 1, ?, ?)`,
				[]any{"atom-roundtrip", "model-1", []byte{0x00, 0x00, 0x80, 0x3f}, now}},
			{`INSERT INTO memory_fts (memory_id, text_tokens) VALUES (?, ?)`,
				[]any{"atom-roundtrip", "the quick brown zebra jumps over the lazy dog"}},
			{`INSERT INTO memory_fts (memory_id, text_tokens) VALUES (?, ?)`,
				[]any{"atom-sleep", "cats sleep quietly"}},
		}
		for i, statement := range statements {
			if _, err := tx.ExecContext(ctx, statement.sql, statement.args...); err != nil {
				return fmt.Errorf("seed statement %d: %w", i+1, err)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("seed round-trip data: %v", err)
	}
}

func seedNamespace(t *testing.T, s *store.Store, namespaceID string) {
	t.Helper()
	ctx := context.Background()
	now := time.Now().UnixMicro()
	err := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx,
			`INSERT INTO namespaces (id, name, created_at) VALUES (?, ?, ?)`,
			namespaceID, namespaceID, now)
		return err
	})
	if err != nil {
		t.Fatalf("seed namespace %s: %v", namespaceID, err)
	}
}

func insertRawAtom(t *testing.T, s *store.Store, namespaceID, id, text string) {
	t.Helper()
	insertRawAtomCount(t, s, namespaceID, id, text, time.Now().UnixMicro())
}

func insertRawAtomCount(t *testing.T, s *store.Store, namespaceID, id, text string, recordedAt int64) {
	t.Helper()
	ctx := context.Background()
	err := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx,
			`INSERT INTO memory_atoms
			     (id, root_id, version, namespace_id, visibility, kind, text,
			      subject_name, predicate, evidence_span, trust, confidence, importance,
			      status, recorded_at, content_hash)
			 VALUES (?, ?, 1, ?, 'private', 'fact', ?, 'bulk', 'likes', ?, 'user', 0.5, 0.5, 'active', ?, ?)`,
			id, id, namespaceID, text, text, recordedAt, "hash-"+strings.TrimPrefix(id, "atom-"))
		return err
	})
	if err != nil {
		t.Fatalf("insert atom %s: %v", id, err)
	}
}

func seedBulkAtoms(t *testing.T, s *store.Store, namespaceID string, count int) {
	t.Helper()
	ctx := context.Background()
	now := time.Now().UnixMicro()
	err := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		stmt, err := tx.PrepareContext(ctx,
			`INSERT INTO memory_atoms
			     (id, root_id, version, namespace_id, visibility, kind, text,
			      subject_name, predicate, evidence_span, trust, confidence, importance,
			      status, recorded_at, content_hash)
			 VALUES (?, ?, 1, ?, 'private', 'fact', ?, 'bulk', 'likes', ?, 'user', 0.5, 0.5, 'active', ?, ?)`)
		if err != nil {
			return err
		}
		defer func() { _ = stmt.Close() }()
		for i := 0; i < count; i++ {
			id := fmt.Sprintf("atom-%05d", i)
			text := fmt.Sprintf("bulk atom %05d zebra", i)
			if _, err := stmt.ExecContext(ctx, id, id, namespaceID, text, text, now, fmt.Sprintf("hash-%05d", i)); err != nil {
				return fmt.Errorf("insert atom %d: %w", i, err)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("seed %d bulk atoms: %v", count, err)
	}
}

func readTestArchive(t *testing.T, archive string) (manifest, map[string][]byte) {
	t.Helper()
	zr, err := zip.OpenReader(archive)
	if err != nil {
		t.Fatalf("open archive %s: %v", archive, err)
	}
	defer func() { _ = zr.Close() }()

	entries := make(map[string][]byte, len(zr.File))
	for _, f := range zr.File {
		rc, err := f.Open()
		if err != nil {
			t.Fatalf("open archive entry %s: %v", f.Name, err)
		}
		data, err := io.ReadAll(rc)
		closeErr := rc.Close()
		if err != nil {
			t.Fatalf("read archive entry %s: %v", f.Name, err)
		}
		if closeErr != nil {
			t.Fatalf("close archive entry %s: %v", f.Name, closeErr)
		}
		entries[f.Name] = data
	}

	manifestData, ok := entries[manifestFileName]
	if !ok {
		t.Fatalf("archive %s has no %s", archive, manifestFileName)
	}
	var m manifest
	if err := json.Unmarshal(manifestData, &m); err != nil {
		t.Fatalf("decode manifest: %v", err)
	}
	return m, entries
}

func writeTestArchive(t *testing.T, archive string, entries map[string][]byte) {
	t.Helper()
	names := make([]string, 0, len(entries))
	for name := range entries {
		names = append(names, name)
	}
	sort.Strings(names)

	f, err := os.Create(archive)
	if err != nil {
		t.Fatalf("create test archive %s: %v", archive, err)
	}
	zw := zip.NewWriter(f)
	for _, name := range names {
		w, err := zw.CreateHeader(&zip.FileHeader{Name: name, Method: zip.Deflate})
		if err != nil {
			t.Fatalf("add entry %q: %v", name, err)
		}
		if _, err := w.Write(entries[name]); err != nil {
			t.Fatalf("write entry %q: %v", name, err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatalf("finalize test archive: %v", err)
	}
	if err := f.Close(); err != nil {
		t.Fatalf("close test archive: %v", err)
	}
}

func manifestBytes(t *testing.T, fileName string, data []byte) []byte {
	t.Helper()
	sum := sha256.Sum256(data)
	m := manifest{
		FormatVersion: archiveFormatVersion,
		SchemaVersion: store.SchemaVersion,
		CreatedAt:     time.Now().UTC().Format(time.RFC3339Nano),
		Counts:        map[string]int64{},
		Files: []manifestFile{{
			Name:   fileName,
			Size:   int64(len(data)),
			SHA256: hex.EncodeToString(sum[:]),
		}},
	}
	encoded, err := json.Marshal(m)
	if err != nil {
		t.Fatalf("encode manifest: %v", err)
	}
	return encoded
}

func cloneEntries(entries map[string][]byte) map[string][]byte {
	clone := make(map[string][]byte, len(entries))
	for name, data := range entries {
		clone[name] = bytes.Clone(data)
	}
	return clone
}

func freshTarget(t *testing.T) (string, string) {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "target")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatalf("create target dir: %v", err)
	}
	return filepath.Join(dir, databaseFileName), dir
}

func assertTargetAbsentAndClean(t *testing.T, target, targetDir string) {
	t.Helper()
	if _, err := os.Stat(target); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("target %s exists after failed import: %v", target, err)
	}
	entries, err := os.ReadDir(targetDir)
	if err != nil {
		t.Fatalf("read target dir: %v", err)
	}
	if len(entries) != 0 {
		t.Errorf("target dir entries after failed import = %v, want none", entryNames(entries))
	}
}

func assertArchiveSafeName(t *testing.T, name string) {
	t.Helper()
	if name == "" || strings.Contains(name, `\`) || strings.Contains(name, ":") ||
		strings.HasPrefix(name, "/") || name == ".." || strings.HasPrefix(name, "../") {
		t.Errorf("archive name %q is not a clean relative path", name)
	}
	if strings.Contains(strings.ToLower(name), "-wal") || strings.Contains(strings.ToLower(name), "-shm") {
		t.Errorf("archive name %q looks like a sidecar file", name)
	}
}

func assertNoSidecarEntries(t *testing.T, entries map[string][]byte) {
	t.Helper()
	for name := range entries {
		lower := strings.ToLower(name)
		if strings.Contains(lower, "-wal") || strings.Contains(lower, "-shm") {
			t.Errorf("archive contains sidecar entry %q", name)
		}
	}
}

func assertManifestDigest(t *testing.T, file manifestFile, data []byte) {
	t.Helper()
	if file.Size != int64(len(data)) {
		t.Errorf("manifest size for %q = %d, actual %d", file.Name, file.Size, len(data))
	}
	sum := sha256.Sum256(data)
	if got, want := hex.EncodeToString(sum[:]), strings.ToLower(file.SHA256); got != want {
		t.Errorf("manifest sha256 for %q = %s, actual %s", file.Name, want, got)
	}
}

func assertCounts(t *testing.T, label string, got, want map[string]int64) {
	t.Helper()
	if len(got) != len(want) {
		t.Errorf("%s has %d tables, want %d: got %v want %v", label, len(got), len(want), got, want)
	}
	for table, count := range want {
		if got[table] != count {
			t.Errorf("%s[%s] = %d, want %d", label, table, got[table], count)
		}
	}
}

func assertNoStaleSidecar(t *testing.T, sidecar, stale string) {
	t.Helper()
	data, err := os.ReadFile(sidecar)
	if errors.Is(err, fs.ErrNotExist) {
		return
	}
	if err != nil {
		t.Fatalf("read sidecar %s: %v", sidecar, err)
	}
	if string(data) == stale {
		t.Errorf("sidecar %s still holds pre-import content", sidecar)
	}
}

func countTables(ctx context.Context, dbPath string) (map[string]int64, error) {
	_, counts, err := inspectSnapshot(ctx, dbPath)
	return counts, err
}

func fileDigestForTest(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func openReadOnly(t *testing.T, dbPath string) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", readOnlyDSN(dbPath))
	if err != nil {
		t.Fatalf("open read-only %s: %v", dbPath, err)
	}
	if err := db.Ping(); err != nil {
		_ = db.Close()
		t.Fatalf("ping read-only %s: %v", dbPath, err)
	}
	return db
}

func queryString(t *testing.T, dbPath, query string, args ...any) string {
	t.Helper()
	db := openReadOnly(t, dbPath)
	defer func() { _ = db.Close() }()
	var value string
	if err := db.QueryRow(query, args...).Scan(&value); err != nil {
		t.Fatalf("query %q: %v", query, err)
	}
	return value
}

func queryStrings(t *testing.T, dbPath, query string, args ...any) []string {
	t.Helper()
	db := openReadOnly(t, dbPath)
	defer func() { _ = db.Close() }()
	rows, err := db.Query(query, args...)
	if err != nil {
		t.Fatalf("query %q: %v", query, err)
	}
	defer func() { _ = rows.Close() }()
	values := make([]string, 0, 1)
	for rows.Next() {
		var value string
		if err := rows.Scan(&value); err != nil {
			t.Fatalf("scan query %q: %v", query, err)
		}
		values = append(values, value)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate query %q: %v", query, err)
	}
	return values
}

func queryInt64(t *testing.T, dbPath, query string, args ...any) int64 {
	t.Helper()
	db := openReadOnly(t, dbPath)
	defer func() { _ = db.Close() }()
	var value int64
	if err := db.QueryRow(query, args...).Scan(&value); err != nil {
		t.Fatalf("query %q: %v", query, err)
	}
	return value
}

func entryNames(entries []fs.DirEntry) []string {
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	return names
}
