package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"zmem/internal/domain"
)

// ErrArtifactNotFound reports a missing artifacts row.
var ErrArtifactNotFound = errors.New("store: artifact not found")

// storedArtifactColumns is the column order scanArtifact expects.
const storedArtifactColumns = `
    id, COALESCE(run_id, ''), kind, path, sha256, bytes, expires_at, created_at`

// InsertArtifact records one artifact row. The file itself is written by the
// caller under the configured artifacts directory.
func (s *Store) InsertArtifact(ctx context.Context, artifact domain.Artifact) (domain.Artifact, error) {
	if s == nil || s.db == nil {
		return domain.Artifact{}, fmt.Errorf("store: store is not open")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := artifact.Validate(); err != nil {
		return domain.Artifact{}, err
	}

	var stored domain.Artifact
	err := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		_, execErr := tx.ExecContext(ctx, `
INSERT INTO artifacts (id, run_id, kind, path, sha256, bytes, expires_at, created_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
			artifact.ID, nullString(artifact.RunID), string(artifact.Kind), artifact.Path,
			artifact.SHA256, artifact.Bytes, artifact.ExpiresAt.UnixMicro(), artifact.CreatedAt.UnixMicro())
		if execErr != nil {
			return fmt.Errorf("store: insert artifact %s: %w", artifact.ID, execErr)
		}
		loaded, loadErr := getArtifactTx(ctx, tx, artifact.ID)
		if loadErr != nil {
			return loadErr
		}
		stored = loaded
		return nil
	})
	if err != nil {
		return domain.Artifact{}, err
	}
	return stored, nil
}

// GetArtifact loads one artifact row by id.
func (s *Store) GetArtifact(ctx context.Context, id string) (domain.Artifact, error) {
	if s == nil || s.db == nil {
		return domain.Artifact{}, fmt.Errorf("store: store is not open")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if strings.TrimSpace(id) == "" {
		return domain.Artifact{}, fmt.Errorf("%w: artifact.id", domain.ErrMissingID)
	}
	row := s.db.QueryRowContext(ctx, `SELECT`+storedArtifactColumns+` FROM artifacts WHERE id = ?`, id)
	artifact, err := scanArtifact(row)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.Artifact{}, fmt.Errorf("%w: %s", ErrArtifactNotFound, id)
	}
	if err != nil {
		return domain.Artifact{}, fmt.Errorf("store: get artifact %s: %w", id, err)
	}
	return artifact, nil
}

// ExpireArtifacts deletes artifact rows whose TTL passed, flags the run steps
// that referenced them, and returns the ids so the caller can unlink the files.
// The row is deleted before the file so a crash leaves an unreferenced file, not
// a dangling pointer.
func (s *Store) ExpireArtifacts(ctx context.Context, now time.Time) ([]string, error) {
	if s == nil || s.db == nil {
		return nil, fmt.Errorf("store: store is not open")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if now.IsZero() {
		return nil, fmt.Errorf("%w: now", domain.ErrMissingRecordedAt)
	}

	ids := make([]string, 0)
	err := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		rows, queryErr := tx.QueryContext(ctx,
			`SELECT id FROM artifacts WHERE expires_at <= ? ORDER BY expires_at ASC`, now.UnixMicro())
		if queryErr != nil {
			return fmt.Errorf("store: select expired artifacts: %w", queryErr)
		}
		for rows.Next() {
			var id string
			if scanErr := rows.Scan(&id); scanErr != nil {
				_ = rows.Close()
				return fmt.Errorf("store: select expired artifacts: %w", scanErr)
			}
			ids = append(ids, id)
		}
		if closeErr := rows.Err(); closeErr != nil {
			_ = rows.Close()
			return fmt.Errorf("store: select expired artifacts: %w", closeErr)
		}
		_ = rows.Close()
		if len(ids) == 0 {
			return nil
		}

		for _, id := range ids {
			if _, execErr := tx.ExecContext(ctx,
				`UPDATE run_steps SET artifact_expired = 1 WHERE artifact_id = ?`, id); execErr != nil {
				return fmt.Errorf("store: flag expired artifact %s: %w", id, execErr)
			}
			if _, execErr := tx.ExecContext(ctx, `DELETE FROM artifacts WHERE id = ?`, id); execErr != nil {
				return fmt.Errorf("store: delete expired artifact %s: %w", id, execErr)
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return ids, nil
}

// getArtifactTx loads one artifact inside an open write transaction.
func getArtifactTx(ctx context.Context, tx *sql.Tx, id string) (domain.Artifact, error) {
	row := tx.QueryRowContext(ctx, `SELECT`+storedArtifactColumns+` FROM artifacts WHERE id = ?`, id)
	artifact, err := scanArtifact(row)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.Artifact{}, fmt.Errorf("%w: %s", ErrArtifactNotFound, id)
	}
	if err != nil {
		return domain.Artifact{}, fmt.Errorf("store: get artifact %s: %w", id, err)
	}
	return artifact, nil
}

// scanArtifact maps one artifacts row into the domain value.
func scanArtifact(row rowScanner) (domain.Artifact, error) {
	var (
		artifact  domain.Artifact
		kind      string
		expiresAt int64
		createdAt int64
	)
	if err := row.Scan(
		&artifact.ID, &artifact.RunID, &kind, &artifact.Path, &artifact.SHA256,
		&artifact.Bytes, &expiresAt, &createdAt,
	); err != nil {
		return domain.Artifact{}, err
	}
	artifact.Kind = domain.ArtifactKind(kind)
	artifact.ExpiresAt = time.UnixMicro(expiresAt).UTC()
	artifact.CreatedAt = time.UnixMicro(createdAt).UTC()
	return artifact, nil
}
