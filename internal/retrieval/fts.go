// Package retrieval implements the read-side lanes that turn a text query into
// ranked memory atoms. The FTS lane is the exact-name, identifier, and error-code
// lane: SQLite FTS5 BM25 ranking plus scope, validity, and TTL filters.
package retrieval

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"zmem/internal/domain"
	"zmem/internal/segment"
	"zmem/internal/store"
)

// Lane errors. Callers match them with errors.Is. Driver errors are never
// surfaced directly: a malformed FTS5 expression becomes ErrInvalidQuery so the
// raw SQL and driver text stay inside this package.
var (
	// ErrEmptyQuery reports a query that is empty after trimming whitespace.
	ErrEmptyQuery = errors.New("retrieval: empty query")
	// ErrInvalidQuery reports a query FTS5 cannot parse.
	ErrInvalidQuery = errors.New("retrieval: invalid FTS5 query")
)

// Defaults applied by NewFTSLane and by a zero-valued limit on a lane.
const (
	defaultLimit = 20
	defaultMax   = 100
)

// Filter scopes an FTS search. A zero value searches every namespace, using the
// lane clock and the default active/valid/expiry visibility rules.
type Filter struct {
	// NamespaceID restricts hits to one namespace when non-empty.
	NamespaceID string
	// GrantedAgent restricts hits to atoms explicitly shared with one agent
	// (V3.3 §1): the shard's namespace was entered because of grants, so
	// only granted rows are visible. Empty means no grant restriction.
	GrantedAgent string
	// OwnerAgent restricts hits to one writing agent when non-empty.
	OwnerAgent string
	// Visibility restricts hits to one sharing boundary when non-empty.
	Visibility domain.Visibility
	// At is the instant used for validity and expiry evaluation. Nil means the
	// lane's clock (Now) is used.
	At *time.Time
	// IncludeInactive skips the status, validity, and expiry filters, so
	// superseded/expired/out-of-window rows are eligible. Scope filters still
	// apply.
	IncludeInactive bool
	// Limit is the maximum number of hits. Values <= 0 use DefaultLimit;
	// values above MaxLimit are capped.
	Limit int
}

// ScoreDetails explains one hit's ranking. BM25 is the raw FTS5 value, where
// more negative is better; Rank is 1-based after ordering.
type ScoreDetails struct {
	BM25 float64
	Rank int
}

// Hit is one ranked atom. Score is -BM25, so higher is better.
type Hit struct {
	Atom    domain.Atom
	Score   float64
	Details ScoreDetails
}

// FTSLane searches the FTS5 projection. Store is required; Now and the limit
// bounds have defaults installed by NewFTSLane.
type FTSLane struct {
	Store        *store.Store
	Now          func() time.Time
	DefaultLimit int
	MaxLimit     int
}

// NewFTSLane returns a lane with Now=time.Now, DefaultLimit=20, and MaxLimit=100.
func NewFTSLane(s *store.Store) *FTSLane {
	return &FTSLane{
		Store:        s,
		Now:          time.Now,
		DefaultLimit: defaultLimit,
		MaxLimit:     defaultMax,
	}
}

// Search runs the FTS lane. It trims the query, rejects empty input with
// ErrEmptyQuery, and wraps FTS5 parse failures with ErrInvalidQuery. Results are
// ordered by BM25 ascending (best first) with atom id ascending as the stable
// tie-break; each hit carries the full atom fetched through Store.GetAtom.
func (l *FTSLane) Search(ctx context.Context, query string, filter Filter) ([]Hit, error) {
	query = segment.TokenizeQuery(strings.TrimSpace(query))
	if query == "" {
		return nil, ErrEmptyQuery
	}
	if l == nil || l.Store == nil {
		return nil, fmt.Errorf("retrieval: FTS lane requires an open store")
	}
	if ctx == nil {
		ctx = context.Background()
	}

	limit := filter.Limit
	if limit <= 0 {
		limit = l.DefaultLimit
	}
	if limit <= 0 {
		limit = defaultLimit
	}
	maxLimit := l.MaxLimit
	if maxLimit <= 0 {
		maxLimit = defaultMax
	}
	if limit > maxLimit {
		limit = maxLimit
	}

	// The FTS projection stores one row per active atom. Joining memory_atoms
	// lets the filters run against the authoritative row while bm25() ranks the
	// matching projection entries.
	at := time.Now().UTC()
	if l.Now != nil {
		at = l.Now().UTC()
	}
	if filter.At != nil {
		at = filter.At.UTC()
	}
	micros := at.UnixMicro()

	statement := `SELECT memory_fts.memory_id, bm25(memory_fts) AS score
	                FROM memory_fts
	                JOIN memory_atoms AS a ON a.id = memory_fts.memory_id
	               WHERE memory_fts MATCH ?`
	args := make([]any, 0, 9)
	args = append(args, query)

	if !filter.IncludeInactive {
		statement += ` AND a.status = 'active'`
		statement += ` AND (a.valid_from IS NULL OR a.valid_from <= ?)`
		statement += ` AND (a.valid_to IS NULL OR a.valid_to > ?)`
		statement += ` AND (a.expires_at IS NULL OR a.expires_at > ?)`
		args = append(args, micros, micros, micros)
	}
	if filter.NamespaceID != "" {
		statement += ` AND a.namespace_id = ?`
		args = append(args, filter.NamespaceID)
	}
	if filter.GrantedAgent != "" {
		statement += ` AND EXISTS (SELECT 1 FROM shares sh
		                              WHERE sh.atom_id = a.id
		                                AND sh.granted_to_agent = ?
		                                AND (sh.expires_at IS NULL OR sh.expires_at > ?))`
		args = append(args, filter.GrantedAgent, micros)
	}
	if filter.OwnerAgent != "" {
		statement += ` AND a.owner_agent = ?`
		args = append(args, filter.OwnerAgent)
	}
	if filter.Visibility != "" {
		statement += ` AND a.visibility = ?`
		args = append(args, string(filter.Visibility))
	}
	statement += ` ORDER BY bm25(memory_fts) ASC, memory_fts.memory_id ASC LIMIT ?`
	args = append(args, limit)

	type scored struct {
		id   string
		bm25 float64
	}
	ranked := make([]scored, 0, limit)

	err := func() error {
		rows, err := l.Store.ReadRows(ctx, statement, args...)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()

		for rows.Next() {
			var row scored
			if err := rows.Scan(&row.id, &row.bm25); err != nil {
				return err
			}
			ranked = append(ranked, row)
		}
		return rows.Err()
	}()
	if err != nil {
		if isFTSQueryError(err) {
			return nil, fmt.Errorf("%w: malformed FTS5 syntax", ErrInvalidQuery)
		}
		return nil, fmt.Errorf("retrieval: FTS search: %w", err)
	}

	hits := make([]Hit, 0, len(ranked))
	for i, row := range ranked {
		atom, err := l.Store.GetAtom(ctx, row.id)
		if err != nil {
			return nil, fmt.Errorf("retrieval: load atom %s for FTS hit: %w", row.id, err)
		}
		hits = append(hits, Hit{
			Atom:    atom,
			Score:   -row.bm25,
			Details: ScoreDetails{BM25: row.bm25, Rank: i + 1},
		})
	}
	return hits, nil
}

// isFTSQueryError reports whether err is an FTS5 expression parse failure.
// modernc.org/sqlite surfaces these with SQLite's "fts5:" prefix or one of the
// parser diagnostics below; other database errors keep their own identity.
func isFTSQueryError(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "fts5") ||
		strings.Contains(msg, "syntax error") ||
		strings.Contains(msg, "unterminated string")
}
