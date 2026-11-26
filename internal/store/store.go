// Package store owns the SQLite database: migration, schema, backups, and the
// persistence entry points used by the daemon. It depends only on
// database/sql and the pure-Go modernc.org/sqlite driver, so CGO_ENABLED=0
// builds work everywhere.
package store

import (
	"context"
	"database/sql"
	"fmt"
	"net/url"

	// Register the pure-Go SQLite driver under the name "sqlite".
	_ "modernc.org/sqlite"
)

// driverName is the database/sql driver registered by modernc.org/sqlite.
const driverName = "sqlite"

// ftsTokenVersion identifies the tokenization scheme both FTS projections were
// built with. Bump it whenever tokenize() changes or a projection is added
// so Open rebuilds the indexes instead of silently serving stale tokens.
const ftsTokenVersion = 3

// connectionPragmas are applied by the driver to every physical connection the
// pool opens, so a freshly checked-out connection cannot silently fall back to
// SQLite defaults. The values are the store contract: WAL journaling, enforced
// foreign keys, a 5s busy wait, NORMAL synchronous (safe under WAL), a ~20 MB
// page cache, and a 256 MB memory-mapped I/O window.
var connectionPragmas = []string{
	"busy_timeout(5000)",
	"foreign_keys(ON)",
	"journal_mode(WAL)",
	"synchronous(NORMAL)",
	"cache_size(-20000)",
	"mmap_size(268435456)",
}

// databaseDSN builds the modernc.org/sqlite DSN for path. The driver applies
// repeated _pragma options on connection setup (busy_timeout first) and
// _txlock=immediate makes every database/sql transaction begin with
// BEGIN IMMEDIATE, so no writer can be upgraded from a read lock partway
// through.
func databaseDSN(path string) string {
	q := url.Values{}
	q.Set("_txlock", "immediate")
	for _, pragma := range connectionPragmas {
		q.Add("_pragma", pragma)
	}
	return path + "?" + q.Encode()
}

// Store is an open database whose schema is at SchemaVersion. Closing it
// releases the connection pool.
type Store struct {
	db   *sql.DB
	path string
}

// Open opens the database at path, applying pending migrations and the
// connection pragmas every pooled connection inherits. It is the entry point
// callers should use; Migrate is exposed for tools that only need the schema.
func Open(path string) (*Store, error) {
	return OpenContext(context.Background(), path)
}

// OpenContext is Open with a caller-supplied context.
func OpenContext(ctx context.Context, path string) (*Store, error) {
	db, _, err := migrateDatabase(ctx, path)
	if err != nil {
		return nil, err
	}
	st := &Store{db: db, path: path}
	if err := st.ensureFTSTokenVersion(ctx); err != nil {
		_ = db.Close()
		return nil, err
	}
	return st, nil
}

// ensureFTSTokenVersion rebuilds the FTS projection once whenever the
// tokenization scheme advances, using the database header's application_id as
// the persisted marker.
func (s *Store) ensureFTSTokenVersion(ctx context.Context) error {
	var applied int64
	if err := s.db.QueryRowContext(ctx, `PRAGMA application_id`).Scan(&applied); err != nil {
		return fmt.Errorf("store: read application_id: %w", err)
	}
	if applied == ftsTokenVersion {
		return nil
	}
	if err := s.RebuildFTS(ctx); err != nil {
		return fmt.Errorf("store: rebuild fts for token version %d: %w", ftsTokenVersion, err)
	}
	if _, err := s.db.ExecContext(ctx, fmt.Sprintf(`PRAGMA application_id = %d`, ftsTokenVersion)); err != nil {
		return fmt.Errorf("store: stamp application_id: %w", err)
	}
	return nil
}

// Path returns the database file path this store was opened with.
func (s *Store) Path() string {
	if s == nil {
		return ""
	}
	return s.path
}

// Version returns the schema version recorded in the database header.
func (s *Store) Version(ctx context.Context) (int, error) {
	if s == nil || s.db == nil {
		return 0, fmt.Errorf("store: store is not open")
	}
	return readUserVersion(ctx, s.db)
}

// Close releases the connection pool.
func (s *Store) Close() error {
	if s == nil || s.db == nil {
		return nil
	}
	return s.db.Close()
}
