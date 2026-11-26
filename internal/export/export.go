// Package export writes and reads the portable .mem snapshot format: one
// SQLite database plus a JSON manifest, packaged in a zip and installed with a
// rename so a destination is never partially written.
//
// Export takes a WAL-safe snapshot with Store.VacuumInto, so committed frames
// are included without ever copying a live -wal or -shm file. Import validates
// the archive, checks every byte against the manifest, backs up a non-empty
// target before replacing it, rebuilds FTS, and verifies database integrity.
package export

import (
	"archive/zip"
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
	"strings"
	"time"

	"zmem/internal/store"
)

const (
	// archiveFormatVersion is the manifest format this package writes and
	// accepts. A future layout bumps it and adds a reader for the old one.
	archiveFormatVersion = 1
	// manifestFileName is the always-present manifest entry.
	manifestFileName = "manifest.json"
	// databaseFileName is the single database entry in a format-1 archive.
	databaseFileName = "zmem.db"
	// archiveTempSuffix is appended to the destination while it is written.
	archiveTempSuffix = ".tmp"
)

// ExportOptions controls Export.
type ExportOptions struct {
	// Force allows replacing an existing destination archive. Without it an
	// existing destination is refused with ErrArchiveExists.
	Force bool
}

// manifestFile is one archived file described relative to the archive root.
type manifestFile struct {
	Name   string `json:"name"`
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
}

// manifest is the format-1 archive manifest. Counts is keyed by schema table
// name and is written with sorted keys by encoding/json.
type manifest struct {
	FormatVersion int    `json:"format_version"`
	SchemaVersion int    `json:"schema_version"`
	CreatedAt     string `json:"created_at"`
	// ExportedAt mirrors CreatedAt under an explicit name (F4): merge
	// adjudication reads the export time without re-parsing semantics.
	ExportedAt string `json:"exported_at"`
	// SourceMaxRecordedAt is the source store's newest event time (RFC 3339),
	// the lamport-style tiebreak that keeps merge adjudication fair across
	// machines with skewed clocks. Empty in archives written before F4.
	SourceMaxRecordedAt string           `json:"source_max_recorded_at,omitempty"`
	Counts              map[string]int64 `json:"counts"`
	Files               []manifestFile   `json:"files"`
}

// renameArchive is the final archive install step; a test overrides it to prove
// a failed rename leaves neither the destination nor its .tmp behind.
var renameArchive = os.Rename

// Export writes a .mem archive of s to dest.
//
// An existing dest is refused unless opts.Force. The database is snapshotted
// into a temp directory beside dest with VACUUM INTO, inspected for integrity,
// counted, and hashed; manifest.json and zmem.db are then written to
// <dest>.tmp as a zip, fsynced, and renamed into place. Every error path removes
// the temp archive and the temp directory, so dest is either the old archive or
// a complete new one.
func Export(ctx context.Context, s *store.Store, dest string, opts ExportOptions) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if strings.TrimSpace(dest) == "" {
		return fmt.Errorf("export: destination path is empty")
	}
	dest = filepath.Clean(dest)

	parent := filepath.Dir(dest)
	if info, err := os.Stat(parent); err != nil {
		return fmt.Errorf("export: stat destination directory %s: %w", parent, err)
	} else if !info.IsDir() {
		return fmt.Errorf("export: destination directory %s is not a directory", parent)
	}

	if info, err := os.Stat(dest); err == nil {
		if !opts.Force {
			return fmt.Errorf("%w: %s", ErrArchiveExists, dest)
		}
		if info.IsDir() {
			return fmt.Errorf("export: destination %s is a directory", dest)
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("export: stat destination %s: %w", dest, err)
	}

	tempArchive := dest + archiveTempSuffix
	if err := os.RemoveAll(tempArchive); err != nil {
		return fmt.Errorf("export: clear stale temp archive %s: %w", tempArchive, err)
	}
	defer func() { _ = os.RemoveAll(tempArchive) }()

	tempDir, err := os.MkdirTemp(parent, ".mem-export-*")
	if err != nil {
		return fmt.Errorf("export: create temp directory beside %s: %w", dest, err)
	}
	defer func() { _ = os.RemoveAll(tempDir) }()

	snapshotPath := filepath.Join(tempDir, databaseFileName)
	if err := s.VacuumInto(ctx, snapshotPath); err != nil {
		return fmt.Errorf("export: snapshot database: %w", err)
	}

	schemaVersion, counts, err := inspectSnapshot(ctx, snapshotPath)
	if err != nil {
		return err
	}
	size, digest, err := fileDigest(snapshotPath)
	if err != nil {
		return err
	}

	createdAt := time.Now().UTC().Format(time.RFC3339Nano)
	m := manifest{
		FormatVersion:       archiveFormatVersion,
		SchemaVersion:       schemaVersion,
		CreatedAt:           createdAt,
		ExportedAt:          createdAt,
		SourceMaxRecordedAt: sourceMaxRecordedAt(ctx, snapshotPath),
		Counts:              counts,
		Files: []manifestFile{{
			Name:   databaseFileName,
			Size:   size,
			SHA256: digest,
		}},
	}
	if err := writeArchive(tempArchive, snapshotPath, m); err != nil {
		return err
	}
	if err := installArchive(tempArchive, dest, opts.Force); err != nil {
		return fmt.Errorf("export: install archive %s: %w", dest, err)
	}
	return nil
}

// readOnlyDSN opens path through SQLite's URI mode=ro. The snapshot is never
// opened for writing, so inspecting it cannot create sidecars or change it.
func readOnlyDSN(path string) string {
	slash := filepath.ToSlash(path)
	if !strings.HasPrefix(slash, "/") {
		slash = "/" + slash
	}
	return "file://" + slash + "?mode=ro&_pragma=busy_timeout(5000)"
}

// inspectSnapshot verifies a VACUUM INTO snapshot and reads its schema version
// and per-table row counts. FTS shadow tables are implementation detail and are
// excluded; the virtual memory_fts table itself is counted.
// sourceMaxRecordedAt reads the newest source-event time from a snapshot for
// the merge adjudication tiebreak (F4). It returns "" for an empty or
// unreadable snapshot so old and minimal archives keep working.
func sourceMaxRecordedAt(ctx context.Context, path string) string {
	db, err := sql.Open("sqlite", readOnlyDSN(path))
	if err != nil {
		return ""
	}
	defer func() { _ = db.Close() }()
	var micros int64
	if err := db.QueryRowContext(ctx,
		`SELECT COALESCE(MAX(recorded_at), 0) FROM source_events`).Scan(&micros); err != nil || micros <= 0 {
		return ""
	}
	return time.UnixMicro(micros).UTC().Format(time.RFC3339)
}

func inspectSnapshot(ctx context.Context, path string) (int, map[string]int64, error) {
	db, err := sql.Open("sqlite", readOnlyDSN(path))
	if err != nil {
		return 0, nil, fmt.Errorf("export: open snapshot %s: %w", path, err)
	}
	defer func() { _ = db.Close() }()

	if err := db.PingContext(ctx); err != nil {
		return 0, nil, fmt.Errorf("export: open snapshot %s: %w", path, err)
	}

	var detail string
	if err := db.QueryRowContext(ctx, "PRAGMA integrity_check").Scan(&detail); err != nil {
		return 0, nil, fmt.Errorf("export: integrity check snapshot %s: %w", path, err)
	}
	if !strings.EqualFold(strings.TrimSpace(detail), "ok") {
		return 0, nil, fmt.Errorf("export: snapshot %s failed integrity_check: %s", path, detail)
	}

	var version int
	if err := db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil {
		return 0, nil, fmt.Errorf("export: read snapshot schema version: %w", err)
	}

	rows, err := db.QueryContext(ctx,
		`SELECT name FROM sqlite_master
		  WHERE type = 'table'
		    AND name NOT LIKE 'sqlite\_%' ESCAPE '\'
		    AND name NOT LIKE 'memory\_fts\_%' ESCAPE '\'
		    AND name NOT LIKE 'failure\_fts\_%' ESCAPE '\'
		  ORDER BY name`)
	if err != nil {
		return 0, nil, fmt.Errorf("export: list snapshot tables: %w", err)
	}
	tables := make([]string, 0, 16)
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			_ = rows.Close()
			return 0, nil, fmt.Errorf("export: scan snapshot table name: %w", err)
		}
		tables = append(tables, name)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return 0, nil, fmt.Errorf("export: iterate snapshot tables: %w", err)
	}
	if err := rows.Close(); err != nil {
		return 0, nil, fmt.Errorf("export: close snapshot table rows: %w", err)
	}

	counts := make(map[string]int64, len(tables))
	for _, table := range tables {
		var count int64
		query := "SELECT COUNT(*) FROM " + quoteIdent(table)
		if err := db.QueryRowContext(ctx, query).Scan(&count); err != nil {
			return 0, nil, fmt.Errorf("export: count table %s: %w", table, err)
		}
		counts[table] = count
	}
	return version, counts, nil
}

// quoteIdent quotes a SQLite identifier discovered from sqlite_master.
func quoteIdent(name string) string {
	return `"` + strings.ReplaceAll(name, `"`, `""`) + `"`
}

// fileDigest returns path's size and lowercase hex SHA-256.
func fileDigest(path string) (int64, string, error) {
	f, err := os.Open(path)
	if err != nil {
		return 0, "", fmt.Errorf("export: open %s: %w", path, err)
	}
	defer func() { _ = f.Close() }()

	h := sha256.New()
	size, err := io.Copy(h, f)
	if err != nil {
		return 0, "", fmt.Errorf("export: hash %s: %w", path, err)
	}
	return size, hex.EncodeToString(h.Sum(nil)), nil
}

// writeArchive writes manifest.json and the database snapshot to dest as a zip,
// fsyncs it, and closes it. The caller owns dest cleanup on error.
func writeArchive(dest, databasePath string, m manifest) error {
	f, err := os.OpenFile(dest, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return fmt.Errorf("export: create temp archive %s: %w", dest, err)
	}
	complete := false
	defer func() {
		if !complete {
			_ = f.Close()
			_ = os.Remove(dest)
		}
	}()

	zw := zip.NewWriter(f)
	manifestJSON, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return fmt.Errorf("export: encode manifest: %w", err)
	}
	manifestJSON = append(manifestJSON, '\n')

	mw, err := zw.CreateHeader(&zip.FileHeader{Name: manifestFileName, Method: zip.Deflate})
	if err != nil {
		return fmt.Errorf("export: add manifest to archive: %w", err)
	}
	if _, err := mw.Write(manifestJSON); err != nil {
		return fmt.Errorf("export: write manifest: %w", err)
	}

	dw, err := zw.CreateHeader(&zip.FileHeader{Name: databaseFileName, Method: zip.Store})
	if err != nil {
		return fmt.Errorf("export: add database to archive: %w", err)
	}
	in, err := os.Open(databasePath)
	if err != nil {
		return fmt.Errorf("export: open snapshot %s: %w", databasePath, err)
	}
	_, copyErr := io.Copy(dw, in)
	closeErr := in.Close()
	if copyErr != nil {
		return fmt.Errorf("export: write database to archive: %w", copyErr)
	}
	if closeErr != nil {
		return fmt.Errorf("export: close snapshot %s: %w", databasePath, closeErr)
	}
	if err := zw.Close(); err != nil {
		return fmt.Errorf("export: finalize archive %s: %w", dest, err)
	}
	if err := f.Sync(); err != nil {
		return fmt.Errorf("export: fsync archive %s: %w", dest, err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("export: close archive %s: %w", dest, err)
	}
	complete = true
	return nil
}

// installArchive renames the completed temp archive to dest. On Windows a rename
// over an existing file fails; with Force the old archive is moved aside first
// and restored if the second rename fails.
func installArchive(tmpArchive, dest string, force bool) error {
	err := renameArchive(tmpArchive, dest)
	if err == nil || !force {
		return err
	}

	info, statErr := os.Stat(dest)
	if statErr != nil || info.IsDir() {
		return err
	}
	old := dest + ".old-" + archiveTimestamp()
	if moveErr := os.Rename(dest, old); moveErr != nil {
		return err
	}
	if moveErr := renameArchive(tmpArchive, dest); moveErr != nil {
		_ = os.Rename(old, dest)
		return moveErr
	}
	_ = os.Remove(old)
	return nil
}

// archiveTimestamp is a filename-safe UTC timestamp for backup and swap names.
func archiveTimestamp() string {
	return time.Now().UTC().Format("20060102T150405.000000000Z")
}
