package store

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
)

// ReadRows runs query as a plain pooled read, without the process-wide write
// lock or a transaction. Use it only for pure SELECT statements: the DSN sets
// _txlock=immediate, so even a read-only BeginTx reserves the writer slot. A
// lock-free read is the only path that does not serialize with writers.
//
// The caller owns the returned rows: consume them and Close them. Until Close,
// database/sql keeps the connection checked out of the pool.
func (s *Store) ReadRows(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	if s == nil || s.db == nil {
		return nil, fmt.Errorf("store: store is not open")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if strings.TrimSpace(query) == "" {
		return nil, fmt.Errorf("store: read rows: query is empty")
	}

	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, wrapBusyError(fmt.Errorf("store: read rows: %w", err))
	}
	return rows, nil
}
