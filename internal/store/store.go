// Package store owns the SQLite database: migration, schema, backups, and the
// persistence entry points used by the daemon. It depends only on
// database/sql and the pure-Go modernc.org/sqlite driver, so CGO_ENABLED=0
// builds work everywhere.
package store

import (
	"context"
	"database/sql"
	"fmt"

	// Register the pure-Go SQLite driver under the name "sqlite".
	_ "modernc.org/sqlite"
)

// driverName is the database/sql driver registered by modernc.org/sqlite.
const driverName = "sqlite"

// Store is an open database whose schema is at SchemaVersion. Closing it
// releases the connection pool.
type Store struct {
	db   *sql.DB
	path string
}

// Open opens the database at path, applying pending migrations. It is the
// entry point callers should use; Migrate is exposed for tools that only need
// the schema.
func Open(path string) (*Store, error) {
	return OpenContext(context.Background(), path)
}

// OpenContext is Open with a caller-supplied context.
func OpenContext(ctx context.Context, path string) (*Store, error) {
	db, _, err := migrateDatabase(ctx, path)
	if err != nil {
		return nil, err
	}
	return &Store{db: db, path: path}, nil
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
