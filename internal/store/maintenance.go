package store

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// PruneBackups removes "<db>.bak-*" files in dir, keeping the newest keep by
// modification time. It never touches the live database and returns the
// number of files removed.
func PruneBackups(dir, base string, keep int) (int, error) {
	if keep < 0 {
		keep = 0
	}
	matches, err := filepath.Glob(filepath.Join(dir, base+".bak-*"))
	if err != nil {
		return 0, fmt.Errorf("store: glob backups: %w", err)
	}
	type backupFile struct {
		path string
		mod  time.Time
	}
	files := make([]backupFile, 0, len(matches))
	for _, path := range matches {
		info, err := os.Stat(path)
		if err != nil {
			continue
		}
		files = append(files, backupFile{path: path, mod: info.ModTime()})
	}
	sort.Slice(files, func(i, j int) bool { return files[i].mod.After(files[j].mod) })
	removed := 0
	for i := keep; i < len(files); i++ {
		if err := os.Remove(files[i].path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return removed, fmt.Errorf("store: remove backup %s: %w", files[i].path, err)
		}
		removed++
	}
	return removed, nil
}

// IntegrityCheck runs PRAGMA integrity_check on the store and returns a
// *IntegrityError when SQLite does not answer "ok".
func (s *Store) IntegrityCheck(ctx context.Context) error {
	if s == nil || s.db == nil {
		return fmt.Errorf("store: store is not open")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	return checkIntegrity(ctx, s.db, s.path)
}

// VacuumInto writes a consistent snapshot of the store to target using SQLite's
// VACUUM INTO, the same WAL-safe mechanism migrations use. It refuses to
// overwrite an existing file and must not be called from inside WithWriteTx.
func (s *Store) VacuumInto(ctx context.Context, target string) error {
	if s == nil || s.db == nil {
		return fmt.Errorf("store: store is not open")
	}
	if strings.TrimSpace(target) == "" {
		return fmt.Errorf("store: vacuum target is empty")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if _, err := os.Stat(target); err == nil {
		return fmt.Errorf("store: vacuum target %s already exists", target)
	} else if !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("store: stat vacuum target %s: %w", target, err)
	}
	return wrapBusyError(vacuumInto(ctx, s.db, target))
}

// Vacuum checkpoints the WAL and rebuilds the database file to return free pages
// to the filesystem. It must run outside WithWriteTx: SQLite rejects VACUUM
// inside a transaction. A concurrent reader can make the checkpoint or rebuild
// wait on the busy timeout; callers see the wrapped busy error.
func (s *Store) Vacuum(ctx context.Context) error {
	if s == nil || s.db == nil {
		return fmt.Errorf("store: store is not open")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if _, err := s.db.ExecContext(ctx, `PRAGMA wal_checkpoint(TRUNCATE)`); err != nil {
		return wrapBusyError(fmt.Errorf("store: checkpoint before vacuum: %w", err))
	}
	if _, err := s.db.ExecContext(ctx, `VACUUM`); err != nil {
		return wrapBusyError(fmt.Errorf("store: vacuum: %w", err))
	}
	return nil
}
