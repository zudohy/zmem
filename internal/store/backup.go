package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// backupTimestamp is a filename-safe UTC timestamp used to keep corrupt-file
// backups unique.
func backupTimestamp() string {
	return time.Now().UTC().Format("20060102T150405.000000000Z")
}

// backupVacuum writes a consistent snapshot of the open database to
// <path>.bak-<version>. VACUUM INTO reads through the connection, so committed
// WAL frames are included without copying -wal/-shm. The backup is written
// before the schema changes and never overwrites an existing file.
func backupVacuum(ctx context.Context, db *sql.DB, path string, version int) (string, error) {
	target := fmt.Sprintf("%s.bak-%d", path, version)
	if _, err := os.Stat(target); err == nil {
		target = fmt.Sprintf("%s.bak-%d-%s", path, version, backupTimestamp())
	} else if !errors.Is(err, fs.ErrNotExist) {
		return "", fmt.Errorf("store: stat backup target %s: %w", target, err)
	}

	if err := vacuumInto(ctx, db, target); err != nil {
		return "", fmt.Errorf("store: vacuum backup %s: %w", target, err)
	}
	return target, nil
}

// vacuumInto writes the open database to target with VACUUM INTO, which reads
// through the connection and therefore includes committed WAL frames.
func vacuumInto(ctx context.Context, db *sql.DB, target string) error {
	if _, err := db.ExecContext(ctx, "VACUUM INTO "+quoteSQLString(target)); err != nil {
		return fmt.Errorf("vacuum into %s: %w", target, err)
	}
	return nil
}

// backupCorruptSet copies the raw database files aside before the migration
// refuses to run. memory.db, memory.db-wal, and memory.db-shm are copied
// together so the backup set is consistent; missing sidecars are skipped.
func backupCorruptSet(path, detail string) (string, error) {
	dir := fmt.Sprintf("%s.bak-corrupt-%s", path, backupTimestamp())
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", fmt.Errorf("store: create corrupt backup dir %s: %w", dir, err)
	}

	copied := 0
	for _, suffix := range []string{"", "-wal", "-shm"} {
		src := path + suffix
		info, err := os.Stat(src)
		switch {
		case errors.Is(err, fs.ErrNotExist):
			continue
		case err != nil:
			return dir, fmt.Errorf("store: stat %s: %w", src, err)
		case info.IsDir():
			return dir, fmt.Errorf("store: %s is a directory, expected a file", src)
		}
		if err := copyFile(src, filepath.Join(dir, filepath.Base(src))); err != nil {
			return dir, fmt.Errorf("store: copy %s: %w", src, err)
		}
		copied++
	}
	if copied == 0 {
		return dir, fmt.Errorf("store: no database files found at %s (integrity detail: %s)", path, detail)
	}
	return dir, nil
}

// copyFile duplicates src into dst, fsyncing before close so a backup survives
// a crash. dst must not already exist.
func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer func() { _ = in.Close() }()

	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		return err
	}
	if err := out.Sync(); err != nil {
		_ = out.Close()
		return err
	}
	return out.Close()
}

// quoteSQLString renders s as an SQL string literal. SQLite does not process
// backslash escapes, so only single quotes need doubling.
func quoteSQLString(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "''") + "'"
}
