package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"zmem/internal/domain"
)

// DefaultTerminalJobRetentionDays is the age after which a done, failed, or
// canceled job is removed by Prune when the caller does not supply Days.
const DefaultTerminalJobRetentionDays = 30

// PurgedContentPlaceholder replaces every text-bearing column of a purged atom.
// The atom row itself is retained so source_event_id and memory_events survive.
const PurgedContentPlaceholder = "[purged]"

// purgedContentHashPrefix marks an atom whose content has already been scrubbed.
// Prune skips those rows so repeated runs stay idempotent.
const purgedContentHashPrefix = "purged:"

// ErrInvalidPruneOption reports a prune option a caller cannot mean to request.
var ErrInvalidPruneOption = errors.New("store: invalid prune option")

// PruneOptions controls one retention pass. A zero value for Days, MaxAtoms, or
// PurgeAfterDays disables that rule; job cleanup still runs at
// DefaultTerminalJobRetentionDays when Days is zero. NamespaceID is required so
// one tenant can never prune another tenant's rows. Now defaults to the wall
// clock and exists for deterministic tests.
//
// Age bases:
//   - Days: memory_atoms.recorded_at.
//   - PurgeAfterDays: COALESCE(memory_atoms.updated_at, memory_atoms.recorded_at),
//     i.e. the soft-delete transition time when it was recorded.
//   - terminal jobs: COALESCE(jobs.updated_at, jobs.created_at).
type PruneOptions struct {
	NamespaceID    string
	Days           int
	MaxAtoms       int
	PurgeAfterDays int
	Actor          string
	Now            time.Time
	// StaleState soft-expires active state atoms whose last verification is
	// older than StaleRetention (V5.1 S6 retention line). Evergreen atoms are
	// never touched by this rule.
	StaleState     bool
	StaleRetention time.Duration
}

// PruneReport is the observable result of one Prune call. DBBytesBefore and
// DBBytesAfter are the database file plus its WAL file, measured around the
// whole pass and after the trailing checkpoint/VACUUM.
type PruneReport struct {
	Expired           int
	ExpiredAtomIDs    []string
	Purged            int
	PurgedAtomIDs     []string
	JobsDeleted       int64
	EmbeddingsDeleted int64
	DBBytesBefore     int64
	DBBytesAfter      int64
	Vacuumed          bool
	VacuumError       string
}

// Prune applies retention in one write transaction and then vacuums outside it.
//
// Rules:
//   - active atoms whose expires_at has passed are soft-expired (always);
//   - with Days > 0, active atoms whose recorded_at is older than Days are
//     soft-expired as well;
//   - with MaxAtoms > 0, after the expiry passes the oldest active atoms in the
//     namespace are soft-expired until at most MaxAtoms remain, ordered by
//     recorded_at then id;
//   - with PurgeAfterDays > 0, the content of status='deleted' atoms soft-deleted
//     longer ago than that is scrubbed in place: text, evidence, claim payload,
//     qualifiers, links, shares, entities, embeddings, and the FTS row are
//     removed, while the atom row, its source_event_id, and every memory_event
//     are retained;
//   - terminal jobs older than Days (or DefaultTerminalJobRetentionDays) are
//     deleted, and embeddings that cannot be reached from an atom or model are
//     deleted.
//
// source_events and memory_events are never modified or deleted. Expiry appends
// one memory_event per transition (the existing lifecycle contract); purge
// appends and deletes none.
func (s *Store) Prune(ctx context.Context, opts PruneOptions) (PruneReport, error) {
	report := PruneReport{
		ExpiredAtomIDs: make([]string, 0),
		PurgedAtomIDs:  make([]string, 0),
	}
	if s == nil || s.db == nil {
		return report, fmt.Errorf("store: store is not open")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	opts.NamespaceID = strings.TrimSpace(opts.NamespaceID)
	if opts.NamespaceID == "" {
		return report, fmt.Errorf("%w: namespace_id is required", ErrInvalidPruneOption)
	}
	if opts.Days < 0 {
		return report, fmt.Errorf("%w: days must not be negative", ErrInvalidPruneOption)
	}
	if opts.MaxAtoms < 0 {
		return report, fmt.Errorf("%w: max_atoms must not be negative", ErrInvalidPruneOption)
	}
	if opts.PurgeAfterDays < 0 {
		return report, fmt.Errorf("%w: purge_after must not be negative", ErrInvalidPruneOption)
	}
	now := opts.Now
	if now.IsZero() {
		now = time.Now()
	}
	now = now.UTC()

	report.DBBytesBefore = s.workingSetBytes()

	err := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		expireIDs, err := expiringAtomIDsTx(ctx, tx, opts.NamespaceID, now, opts.Days)
		if err != nil {
			return err
		}
		if err := expireAtomsTx(ctx, tx, expireIDs, opts.Actor, &report); err != nil {
			return err
		}

		if opts.StaleState && opts.StaleRetention > 0 {
			staleIDs, err := staleStateAtomIDsTx(ctx, tx, opts.NamespaceID, now, opts.StaleRetention)
			if err != nil {
				return err
			}
			if err := expireAtomsTx(ctx, tx, staleIDs, opts.Actor, &report); err != nil {
				return err
			}
		}

		if opts.MaxAtoms > 0 {
			active, err := countActiveAtomsTx(ctx, tx, opts.NamespaceID)
			if err != nil {
				return err
			}
			if excess := active - int64(opts.MaxAtoms); excess > 0 {
				oldest, err := oldestActiveAtomIDsTx(ctx, tx, opts.NamespaceID, int(excess))
				if err != nil {
					return err
				}
				if err := expireAtomsTx(ctx, tx, oldest, opts.Actor, &report); err != nil {
					return err
				}
			}
		}

		if opts.PurgeAfterDays > 0 {
			purgeIDs, err := purgeCandidateIDsTx(ctx, tx, opts.NamespaceID, now, opts.PurgeAfterDays)
			if err != nil {
				return err
			}
			for _, id := range purgeIDs {
				embeddings, err := purgeAtomContentTx(ctx, tx, id)
				if err != nil {
					return err
				}
				report.Purged++
				report.PurgedAtomIDs = append(report.PurgedAtomIDs, id)
				report.EmbeddingsDeleted += embeddings
			}
		}

		orphans, err := deleteOrphanEmbeddingsTx(ctx, tx)
		if err != nil {
			return err
		}
		report.EmbeddingsDeleted += orphans

		jobs, err := deleteTerminalJobsTx(ctx, tx, now, opts.Days)
		if err != nil {
			return err
		}
		report.JobsDeleted = jobs
		return nil
	})
	if err != nil {
		return report, err
	}

	if err := s.Vacuum(ctx); err != nil {
		report.VacuumError = err.Error()
	} else {
		report.Vacuumed = true
	}
	report.DBBytesAfter = s.workingSetBytes()
	return report, nil
}

// expiringAtomIDsTx selects the active atoms a prune pass must expire: due TTL
// rows plus, when days > 0, rows whose recorded_at age exceeds the retention
// window. Ordering is deterministic (recorded_at, id).
func expiringAtomIDsTx(ctx context.Context, tx *sql.Tx, namespaceID string, now time.Time, days int) ([]string, error) {
	query := `SELECT id
	            FROM memory_atoms
	           WHERE namespace_id = ? AND status = 'active'
	             AND ((expires_at IS NOT NULL AND expires_at <= ?)`
	args := []any{namespaceID, now.UnixMicro()}
	if days > 0 {
		query += ` OR recorded_at < ?`
		args = append(args, daysBefore(now, days).UnixMicro())
	}
	query += `) ORDER BY recorded_at ASC, id ASC`
	return queryIDs(ctx, tx, query, args...)
}

// expireAtomsTx applies the expired transition to each id inside the caller's
// transaction, appending the normal lifecycle event through updateAtomStatusTx.
func expireAtomsTx(ctx context.Context, tx *sql.Tx, ids []string, actor string, report *PruneReport) error {
	for _, id := range ids {
		if err := updateAtomStatusTx(ctx, tx, id, domain.StatusExpired, actor); err != nil {
			if errors.Is(err, ErrAtomStatusUnchanged) {
				continue
			}
			return err
		}
		report.Expired++
		report.ExpiredAtomIDs = append(report.ExpiredAtomIDs, id)
	}
	return nil
}

// staleStateAtomIDsTx selects active state atoms whose last verification
// anchor (verified_at, else valid_from, else recorded_at) is older than
// retention. Evergreen atoms never match.
func staleStateAtomIDsTx(ctx context.Context, tx *sql.Tx, namespaceID string, now time.Time, retention time.Duration) ([]string, error) {
	return queryIDs(ctx, tx,
		`SELECT id
		   FROM memory_atoms
		  WHERE namespace_id = ? AND status = 'active' AND fact_class = 'state'
		    AND (? - COALESCE(verified_at, valid_from, recorded_at)) > ?
		  ORDER BY recorded_at ASC, id ASC`,
		namespaceID, now.UnixMicro(), retention.Microseconds())
}

// CountContradictionLinks returns the number of distinct contradiction links
// between active atoms. The V5.1 cross-trust gate is its only producer, so
// the count is the doctor-visible size of the coexisting-conflict set.
func (s *Store) CountContradictionLinks(ctx context.Context) (int64, error) {
	if s == nil || s.db == nil {
		return 0, fmt.Errorf("store: store is not open")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	var count int64
	err := s.db.QueryRowContext(ctx,
		`SELECT count(*)
		   FROM atom_links l
		  WHERE l.type = ?`,
		string(domain.LinkContradicts)).Scan(&count)
	if err != nil {
		return 0, fmt.Errorf("store: count contradiction links: %w", err)
	}
	return count, nil
}

// countActiveAtomsTx returns the active atom count in one namespace.
func countActiveAtomsTx(ctx context.Context, tx *sql.Tx, namespaceID string) (int64, error) {
	var count int64
	if err := tx.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM memory_atoms WHERE namespace_id = ? AND status = 'active'`,
		namespaceID).Scan(&count); err != nil {
		return 0, fmt.Errorf("store: count active atoms: %w", err)
	}
	return count, nil
}

// oldestActiveAtomIDsTx returns up to limit active atom ids ordered oldest
// first, with atom id as the stable tie-break.
func oldestActiveAtomIDsTx(ctx context.Context, tx *sql.Tx, namespaceID string, limit int) ([]string, error) {
	if limit <= 0 {
		return []string{}, nil
	}
	return queryIDs(ctx, tx,
		`SELECT id
		   FROM memory_atoms
		  WHERE namespace_id = ? AND status = 'active'
		  ORDER BY recorded_at ASC, id ASC
		  LIMIT ?`,
		namespaceID, limit)
}

// purgeCandidateIDsTx selects soft-deleted atoms whose delete age exceeds days.
// Rows already scrubbed are skipped so the pass is idempotent.
func purgeCandidateIDsTx(ctx context.Context, tx *sql.Tx, namespaceID string, now time.Time, days int) ([]string, error) {
	return queryIDs(ctx, tx,
		`SELECT id
		   FROM memory_atoms
		  WHERE namespace_id = ? AND status = 'deleted'
		    AND COALESCE(updated_at, recorded_at) < ?
		    AND content_hash NOT LIKE 'purged:%'
		  ORDER BY id ASC`,
		namespaceID, daysBefore(now, days).UnixMicro())
}

// purgeAtomContentTx scrubs one deleted atom in place and cascades its derived
// rows. It returns the number of atom_embeddings rows removed. The atom row,
// status, source_event_id, and every memory_event stay untouched.
func purgeAtomContentTx(ctx context.Context, tx *sql.Tx, id string) (int64, error) {
	res, err := tx.ExecContext(ctx, `DELETE FROM atom_embeddings WHERE atom_id = ?`, id)
	if err != nil {
		return 0, fmt.Errorf("store: purge atom %s embeddings: %w", id, err)
	}
	embeddings, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("store: purge atom %s embeddings count: %w", id, err)
	}

	for _, statement := range []struct {
		query string
		args  []any
	}{
		{`DELETE FROM shares WHERE atom_id = ?`, []any{id}},
		{`DELETE FROM atom_links WHERE from_atom_id = ? OR to_atom_id = ?`, []any{id, id}},
		{`DELETE FROM atom_entities WHERE atom_id = ?`, []any{id}},
		{`DELETE FROM memory_fts WHERE memory_id = ?`, []any{id}},
	} {
		if _, err := tx.ExecContext(ctx, statement.query, statement.args...); err != nil {
			return 0, fmt.Errorf("store: purge atom %s content: %w", id, err)
		}
	}

	res, err = tx.ExecContext(ctx,
		`UPDATE memory_atoms
		    SET text = ?, evidence_span = ?, evidence_start = 0, evidence_end = 0,
		        subject_name = '', subject_entity_id = NULL,
		        object_entity_id = NULL, object_literal = NULL, object_literal_type = NULL,
		        qualifiers = '{}', single_slot = NULL, content_hash = ?
		  WHERE id = ? AND status = 'deleted'`,
		PurgedContentPlaceholder, PurgedContentPlaceholder, purgedContentHashPrefix+id, id)
	if err != nil {
		return 0, fmt.Errorf("store: purge atom %s content: %w", id, err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("store: purge atom %s content count: %w", id, err)
	}
	if affected != 1 {
		return 0, fmt.Errorf("store: purge atom %s: atom is no longer deleted", id)
	}
	return embeddings, nil
}

// deleteOrphanEmbeddingsTx removes embeddings whose atom or model row is gone.
// Foreign keys make those rows unreachable in normal operation; the statement is
// kept as a repair for older or externally modified stores.
func deleteOrphanEmbeddingsTx(ctx context.Context, tx *sql.Tx) (int64, error) {
	res, err := tx.ExecContext(ctx,
		`DELETE FROM atom_embeddings
		  WHERE atom_id NOT IN (SELECT id FROM memory_atoms)
		     OR model_id NOT IN (SELECT id FROM embedding_models)`)
	if err != nil {
		return 0, fmt.Errorf("store: delete orphan embeddings: %w", err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("store: delete orphan embeddings count: %w", err)
	}
	return affected, nil
}

// deleteTerminalJobsTx removes done, failed, and canceled jobs older than the
// retention window. Pending and running jobs are never touched.
func deleteTerminalJobsTx(ctx context.Context, tx *sql.Tx, now time.Time, days int) (int64, error) {
	if days <= 0 {
		days = DefaultTerminalJobRetentionDays
	}
	res, err := tx.ExecContext(ctx,
		`DELETE FROM jobs
		  WHERE status IN ('done', 'failed', 'canceled')
		    AND COALESCE(updated_at, created_at) < ?`,
		daysBefore(now, days).UnixMicro())
	if err != nil {
		return 0, fmt.Errorf("store: delete terminal jobs: %w", err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("store: delete terminal jobs count: %w", err)
	}
	return affected, nil
}

// queryIDs runs a single-column id query and returns a non-nil slice.
func queryIDs(ctx context.Context, tx *sql.Tx, query string, args ...any) ([]string, error) {
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("store: select prune ids: %w", err)
	}
	defer func() { _ = rows.Close() }()

	ids := make([]string, 0)
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("store: scan prune id: %w", err)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: iterate prune ids: %w", err)
	}
	return ids, nil
}

// daysBefore subtracts a whole number of 24-hour days in UTC.
func daysBefore(now time.Time, days int) time.Time {
	return now.Add(-time.Duration(days) * 24 * time.Hour)
}

// workingSetBytes reports the database file plus its WAL file, which is the
// on-disk footprint a prune pass is expected to reduce.
func (s *Store) workingSetBytes() int64 {
	var total int64
	for _, suffix := range []string{"", "-wal"} {
		info, err := os.Stat(s.path + suffix)
		if err == nil {
			total += info.Size()
		}
	}
	return total
}
