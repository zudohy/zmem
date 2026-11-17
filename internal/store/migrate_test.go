package store

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// wantTables is the base schema contract for migration 001. FTS5 shadow tables
// (memory_fts_data and friends) are implementation details and are not listed.
var wantTables = []string{
	"namespaces",
	"agents",
	"source_events",
	"entities",
	"edges",
	"memory_atoms",
	"memory_events",
	"atom_links",
	"atom_entities",
	"shares",
	"jobs",
	"predicates",
	"embedding_models",
	"atom_embeddings",
	"memory_fts",
}

func TestMigrateFreshAndRerun(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "zmem.db")

	version, err := Migrate(ctx, path)
	if err != nil {
		t.Fatalf("Migrate fresh: %v", err)
	}
	if version != SchemaVersion {
		t.Fatalf("Migrate fresh returned version %d, want %d", version, SchemaVersion)
	}

	db := openTestDB(t, path)

	if got := queryInt(t, db, "PRAGMA user_version"); got != SchemaVersion {
		t.Errorf("user_version = %d, want %d", got, SchemaVersion)
	}

	tables := queryStringSet(t, db, "SELECT name FROM sqlite_master WHERE type = 'table'")
	for _, want := range wantTables {
		if !tables[want] {
			t.Errorf("missing table %q (tables: %v)", want, sortedKeys(tables))
		}
	}

	atomsSQL := querySchemaSQL(t, db, "memory_atoms")
	if !strings.Contains(normalizeSQL(atomsSQL), "trust TEXT NOT NULL DEFAULT 'user'") {
		t.Errorf("memory_atoms missing trust default: %s", normalizeSQL(atomsSQL))
	}
	if !strings.Contains(normalizeSQL(atomsSQL), "single_slot TEXT") {
		t.Errorf("memory_atoms missing single_slot: %s", normalizeSQL(atomsSQL))
	}
	if !strings.Contains(normalizeSQL(atomsSQL), "recorded_at INTEGER NOT NULL") {
		t.Errorf("memory_atoms recorded_at is not an integer timestamp: %s", normalizeSQL(atomsSQL))
	}

	eventsSQL := normalizeSQL(querySchemaSQL(t, db, "memory_events"))
	if !strings.Contains(eventsSQL, "seq INTEGER PRIMARY KEY AUTOINCREMENT") {
		t.Errorf("memory_events.seq is not AUTOINCREMENT: %s", eventsSQL)
	}

	hashIndex := normalizeSQL(querySchemaSQL(t, db, "ux_memory_atoms_active_content_hash"))
	if !strings.Contains(hashIndex, "UNIQUE INDEX") ||
		!strings.Contains(hashIndex, "ON memory_atoms(namespace_id, content_hash) WHERE status = 'active'") {
		t.Errorf("active content-hash index is not the required partial unique index: %s", hashIndex)
	}

	slotIndex := normalizeSQL(querySchemaSQL(t, db, "ux_memory_atoms_active_single_slot"))
	if !strings.Contains(slotIndex, "UNIQUE INDEX") ||
		!strings.Contains(slotIndex, "ON memory_atoms(namespace_id, single_slot)") ||
		!strings.Contains(slotIndex, "WHERE status = 'active' AND single_slot IS NOT NULL") {
		t.Errorf("active single-slot index is not the required partial unique index: %s", slotIndex)
	}

	fts := normalizeSQL(querySchemaSQL(t, db, "memory_fts"))
	if !strings.Contains(fts, "memory_id UNINDEXED") ||
		!strings.Contains(fts, "text_tokens") ||
		!strings.Contains(fts, "tokenize = 'unicode61'") {
		t.Errorf("memory_fts is not the required FTS5 table: %s", fts)
	}
	if _, err := db.Exec(`INSERT INTO memory_fts (memory_id, text_tokens) VALUES ('atom-fts', 'hello world memory')`); err != nil {
		t.Fatalf("insert into memory_fts: %v", err)
	}
	var ftsID string
	if err := db.QueryRow(`SELECT memory_id FROM memory_fts WHERE memory_fts MATCH 'hello'`).Scan(&ftsID); err != nil {
		t.Fatalf("query memory_fts: %v", err)
	}
	if ftsID != "atom-fts" {
		t.Errorf("FTS match returned %q, want atom-fts", ftsID)
	}

	gotPredicates := map[string]string{}
	rows, err := db.Query(`SELECT name, cardinality FROM predicates`)
	if err != nil {
		t.Fatalf("query predicates: %v", err)
	}
	for rows.Next() {
		var name, cardinality string
		if err := rows.Scan(&name, &cardinality); err != nil {
			t.Fatalf("scan predicate: %v", err)
		}
		gotPredicates[name] = cardinality
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate predicates: %v", err)
	}
	if err := rows.Close(); err != nil {
		t.Fatalf("close predicates rows: %v", err)
	}
	wantPredicates := map[string]string{
		"lives_in": "single",
		"works_at": "single",
		"prefers":  "multi",
		"likes":    "multi",
		"uses":     "multi",
	}
	for name, cardinality := range wantPredicates {
		if gotPredicates[name] != cardinality {
			t.Errorf("predicate %q cardinality = %q, want %q", name, gotPredicates[name], cardinality)
		}
	}

	// The partial predicates are only useful if they actually bite.
	assertAtomIndexesEnforce(t, db)

	schemaBefore := queryInt(t, db, "SELECT count(*) FROM sqlite_master")
	predicatesBefore := queryInt(t, db, "SELECT count(*) FROM predicates")
	if err := db.Close(); err != nil {
		t.Fatalf("close db: %v", err)
	}

	version, err = Migrate(ctx, path)
	if err != nil {
		t.Fatalf("Migrate rerun: %v", err)
	}
	if version != SchemaVersion {
		t.Fatalf("Migrate rerun returned version %d, want %d", version, SchemaVersion)
	}

	db = openTestDB(t, path)
	defer func() { _ = db.Close() }()
	if got := queryInt(t, db, "PRAGMA user_version"); got != SchemaVersion {
		t.Errorf("user_version after rerun = %d, want %d", got, SchemaVersion)
	}
	if got := queryInt(t, db, "SELECT count(*) FROM sqlite_master"); got != schemaBefore {
		t.Errorf("schema object count after rerun = %d, want %d", got, schemaBefore)
	}
	if got := queryInt(t, db, "SELECT count(*) FROM predicates"); got != predicatesBefore {
		t.Errorf("predicate count after rerun = %d, want %d", got, predicatesBefore)
	}
	if matches, err := filepath.Glob(path + ".bak-*"); err != nil {
		t.Fatalf("glob backups: %v", err)
	} else if len(matches) != 0 {
		t.Errorf("rerun created unexpected backups: %v", matches)
	}
}

// assertAtomIndexesEnforce proves both partial unique indexes are active: a
// duplicate active content hash and a duplicate active single_slot are rejected,
// while the same hash becomes insertable again after the old row leaves the
// active status.
func assertAtomIndexesEnforce(t *testing.T, db *sql.DB) {
	t.Helper()

	if _, err := db.Exec(`INSERT INTO namespaces (id, name, created_at) VALUES ('ns-1', 'test', 1)`); err != nil {
		t.Fatalf("insert namespace: %v", err)
	}

	const insertAtom = `
INSERT INTO memory_atoms (
    id, root_id, version, namespace_id, kind, text, predicate, evidence_span,
    recorded_at, content_hash, status, single_slot
) VALUES (?, ?, 1, 'ns-1', 'fact', 'Alice lives in Berlin', 'lives_in', 'Alice lives in Berlin', 1, ?, 'active', ?)`

	if _, err := db.Exec(insertAtom, "atom-1", "atom-1", "hash-1", nil); err != nil {
		t.Fatalf("insert atom-1: %v", err)
	}
	if _, err := db.Exec(insertAtom, "atom-2", "atom-2", "hash-1", nil); err == nil {
		t.Fatal("duplicate active content_hash was accepted, want unique partial index violation")
	}
	if _, err := db.Exec(`UPDATE memory_atoms SET status = 'deleted' WHERE id = 'atom-1'`); err != nil {
		t.Fatalf("soft delete atom-1: %v", err)
	}
	if _, err := db.Exec(insertAtom, "atom-3", "atom-3", "hash-1", nil); err != nil {
		t.Fatalf("re-add content hash after delete: %v", err)
	}

	if _, err := db.Exec(insertAtom, "atom-4", "atom-4", "hash-4", "alice|lives_in"); err != nil {
		t.Fatalf("insert atom-4: %v", err)
	}
	if _, err := db.Exec(insertAtom, "atom-5", "atom-5", "hash-5", "alice|lives_in"); err == nil {
		t.Fatal("duplicate active single_slot was accepted, want unique partial index violation")
	}
}

func TestMigrateReadableDatabaseWALBackup(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "zmem.db")

	writer := openTestDB(t, path)
	defer func() { _ = writer.Close() }()
	if _, err := writer.Exec(`PRAGMA journal_mode = WAL`); err != nil {
		t.Fatalf("enable WAL: %v", err)
	}
	if _, err := writer.Exec(`CREATE TABLE pre_migration_marker (value TEXT NOT NULL)`); err != nil {
		t.Fatalf("create pre-migration table: %v", err)
	}
	if _, err := writer.Exec(`INSERT INTO pre_migration_marker (value) VALUES ('kept in wal')`); err != nil {
		t.Fatalf("insert pre-migration row: %v", err)
	}

	version, err := Migrate(ctx, path)
	if err != nil {
		t.Fatalf("Migrate existing WAL database: %v", err)
	}
	if version != SchemaVersion {
		t.Fatalf("Migrate returned version %d, want %d", version, SchemaVersion)
	}

	backupPath := fmt.Sprintf("%s.bak-%d", path, SchemaVersion)
	if _, err := os.Stat(backupPath); err != nil {
		t.Fatalf("missing VACUUM INTO backup %s: %v", backupPath, err)
	}
	backup := openTestDB(t, backupPath)
	defer func() { _ = backup.Close() }()
	var marker string
	if err := backup.QueryRow(`SELECT value FROM pre_migration_marker`).Scan(&marker); err != nil {
		t.Fatalf("read pre-migration row from backup: %v", err)
	}
	if marker != "kept in wal" {
		t.Errorf("backup marker = %q, want %q (WAL frames must be included)", marker, "kept in wal")
	}

	migrated := openTestDB(t, path)
	defer func() { _ = migrated.Close() }()
	if got := queryInt(t, migrated, "PRAGMA user_version"); got != SchemaVersion {
		t.Errorf("migrated user_version = %d, want %d", got, SchemaVersion)
	}
}

func TestMigrateCorruptDatabaseWithWALBacksUpAndRefuses(t *testing.T) {
	ctx := context.Background()

	t.Run("missing sqlite header", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, "zmem.db")

		mainBytes := bytes.Repeat([]byte("this is not a sqlite database\n"), 64)
		walBytes := []byte("garbage wal contents with no valid header")
		shmBytes := []byte("garbage shm contents with no valid header")
		writeFile(t, path, mainBytes)
		writeFile(t, path+"-wal", walBytes)
		writeFile(t, path+"-shm", shmBytes)

		version, err := Migrate(ctx, path)
		if err == nil {
			t.Fatalf("Migrate accepted a corrupt database at version %d", version)
		}
		corrupt := requireCorruptError(t, err)
		if corrupt.BackupDir == "" {
			t.Fatal("CorruptDatabaseError.BackupDir is empty")
		}

		wantFiles := []struct {
			name string
			data []byte
		}{
			{"zmem.db", mainBytes},
			{"zmem.db-wal", walBytes},
			{"zmem.db-shm", shmBytes},
		}
		assertBackupSet(t, corrupt.BackupDir, wantFiles)
		assertNoVacuumBackup(t, path)
	})

	t.Run("integrity check failure", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, "zmem.db")

		// A valid magic string with an invalid page size: SQLite accepts the
		// file far enough to run integrity_check, which then fails.
		mainBytes := make([]byte, 4096)
		copy(mainBytes, "SQLite format 3\x00")
		mainBytes[18] = 2 // file format write version: WAL
		mainBytes[19] = 2 // file format read version: WAL
		writeFile(t, path, mainBytes)
		writeFile(t, path+"-wal", []byte("garbage wal contents with no valid header"))

		version, err := Migrate(ctx, path)
		if err == nil {
			t.Fatalf("Migrate accepted a corrupt database at version %d", version)
		}
		corrupt := requireCorruptError(t, err)
		if !strings.Contains(strings.ToLower(corrupt.Detail), "malformed") &&
			!strings.Contains(strings.ToLower(corrupt.Detail), "not a database") {
			t.Errorf("corrupt detail does not look like an SQLite format failure: %q", corrupt.Detail)
		}
		if _, statErr := os.Stat(filepath.Join(corrupt.BackupDir, "zmem.db")); statErr != nil {
			t.Errorf("integrity-failure backup has no zmem.db: %v", statErr)
		}
		assertNoVacuumBackup(t, path)
	})
}

func requireCorruptError(t *testing.T, err error) *CorruptDatabaseError {
	t.Helper()
	var corrupt *CorruptDatabaseError
	if !errors.As(err, &corrupt) {
		t.Fatalf("Migrate error = %T %v, want *CorruptDatabaseError", err, err)
	}
	if !errors.Is(err, ErrCorruptDatabase) {
		t.Errorf("errors.Is(err, ErrCorruptDatabase) = false: %v", err)
	}
	return corrupt
}

func assertBackupSet(t *testing.T, backupDir string, wantFiles []struct {
	name string
	data []byte
}) {
	t.Helper()
	for _, want := range wantFiles {
		got, readErr := os.ReadFile(filepath.Join(backupDir, want.name))
		if readErr != nil {
			t.Errorf("read backup %s: %v", want.name, readErr)
			continue
		}
		if !bytes.Equal(got, want.data) {
			t.Errorf("backup %s differs from the original bytes", want.name)
		}
	}
	if entries, readErr := os.ReadDir(backupDir); readErr != nil {
		t.Errorf("read backup dir: %v", readErr)
	} else if len(entries) != len(wantFiles) {
		t.Errorf("backup dir has %d entries, want %d (consistent db+wal+shm set)", len(entries), len(wantFiles))
	}
}

func assertNoVacuumBackup(t *testing.T, path string) {
	t.Helper()
	if _, statErr := os.Stat(path + ".bak-1"); !errors.Is(statErr, fs.ErrNotExist) {
		t.Errorf("corrupt database produced a VACUUM backup %s.bak-1 (stat err: %v)", path, statErr)
	}
}

func writeFile(t *testing.T, path string, data []byte) {
	t.Helper()
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

func TestSplitStatements(t *testing.T) {
	script := "-- leading comment; with semicolon\n" +
		"CREATE TABLE a (x TEXT DEFAULT 'a;b');\n" +
		"/* block ; comment */\n" +
		"INSERT INTO a (x) VALUES ('it''s; fine');\n"
	got := splitStatements(script)
	want := []string{
		"CREATE TABLE a (x TEXT DEFAULT 'a;b')",
		"INSERT INTO a (x) VALUES ('it''s; fine')",
	}
	if len(got) != len(want) {
		t.Fatalf("splitStatements returned %d statements, want %d: %#v", len(got), len(want), got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("statement %d = %q, want %q", i, got[i], want[i])
		}
	}
}

func openTestDB(t *testing.T, path string) *sql.DB {
	t.Helper()
	db, err := sql.Open(driverName, path)
	if err != nil {
		t.Fatalf("open test db: %v", err)
	}
	return db
}

func queryStringSet(t *testing.T, db *sql.DB, query string) map[string]bool {
	t.Helper()
	rows, err := db.Query(query)
	if err != nil {
		t.Fatalf("query %q: %v", query, err)
	}
	defer func() { _ = rows.Close() }()

	set := map[string]bool{}
	for rows.Next() {
		var value string
		if err := rows.Scan(&value); err != nil {
			t.Fatalf("scan %q: %v", query, err)
		}
		set[value] = true
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate %q: %v", query, err)
	}
	return set
}

func querySchemaSQL(t *testing.T, db *sql.DB, name string) string {
	t.Helper()
	var sqlText sql.NullString
	if err := db.QueryRow(`SELECT sql FROM sqlite_master WHERE name = ?`, name).Scan(&sqlText); err != nil {
		t.Fatalf("query sqlite_master sql for %q: %v", name, err)
	}
	if !sqlText.Valid {
		t.Fatalf("schema object %q has no SQL text", name)
	}
	return sqlText.String
}

func queryInt(t *testing.T, db *sql.DB, query string) int {
	t.Helper()
	var value int
	if err := db.QueryRow(query).Scan(&value); err != nil {
		t.Fatalf("query %q: %v", query, err)
	}
	return value
}

func normalizeSQL(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

func sortedKeys(set map[string]bool) []string {
	keys := make([]string, 0, len(set))
	for key := range set {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	return keys
}
