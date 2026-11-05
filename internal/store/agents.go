package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"memory-core/internal/domain"
)

// ErrAgentNotFound reports a missing or unusable agent row. Callers match it
// with errors.Is; neither message nor wrapped detail contains a token value.
var ErrAgentNotFound = errors.New("store: agent not found")

// agentSelectColumns is the column order scanAgent expects. token_hash and
// token_expires_at are nullable in practice, so they are normalized on read.
const agentSelectColumns = `
    id, namespace_id, name, COALESCE(token_hash, ''), token_expires_at,
    disabled, created_at`

// GetAgent loads one agent by id regardless of its disabled or expiry state.
// Authentication callers decide whether the returned identity is usable; the
// store keeps the lookup read-only and state-neutral.
func (s *Store) GetAgent(ctx context.Context, id string) (domain.Agent, error) {
	if s == nil || s.db == nil {
		return domain.Agent{}, fmt.Errorf("store: store is not open")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	id = strings.TrimSpace(id)
	if id == "" {
		return domain.Agent{}, fmt.Errorf("%w: agent.id", domain.ErrMissingID)
	}

	row := s.db.QueryRowContext(ctx,
		`SELECT`+agentSelectColumns+` FROM agents WHERE id = ?`, id)
	agent, err := scanAgent(row)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.Agent{}, fmt.Errorf("%w: %s", ErrAgentNotFound, id)
	}
	if err != nil {
		return domain.Agent{}, fmt.Errorf("store: get agent %s: %w", id, err)
	}
	return agent, nil
}

// FindAgentByTokenHash resolves a SHA-256 hexadecimal token hash to its agent.
// Disabled agents and agents whose token expired at or before now are excluded.
// An empty hash never matches the schema's default empty token_hash column.
func (s *Store) FindAgentByTokenHash(ctx context.Context, hash string, now time.Time) (domain.Agent, error) {
	if s == nil || s.db == nil {
		return domain.Agent{}, fmt.Errorf("store: store is not open")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	hash = strings.TrimSpace(hash)
	if hash == "" {
		return domain.Agent{}, fmt.Errorf("%w: token hash is empty", ErrAgentNotFound)
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}

	row := s.db.QueryRowContext(ctx,
		`SELECT`+agentSelectColumns+`
		   FROM agents
		  WHERE token_hash = ?
		    AND disabled = 0
		    AND (token_expires_at IS NULL OR token_expires_at > ?)
		  LIMIT 1`,
		hash, now.UTC().UnixMicro())
	agent, err := scanAgent(row)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.Agent{}, fmt.Errorf("%w: token hash", ErrAgentNotFound)
	}
	if err != nil {
		return domain.Agent{}, fmt.Errorf("store: find agent by token hash: %w", err)
	}
	return agent, nil
}

// scanAgent maps one agents row into the domain value.
func scanAgent(row rowScanner) (domain.Agent, error) {
	var (
		agent     domain.Agent
		tokenHash string
		expiresAt sql.NullInt64
		disabled  int
		createdAt int64
	)
	if err := row.Scan(
		&agent.ID,
		&agent.NamespaceID,
		&agent.Name,
		&tokenHash,
		&expiresAt,
		&disabled,
		&createdAt,
	); err != nil {
		return domain.Agent{}, err
	}
	agent.TokenHash = tokenHash
	if expiresAt.Valid {
		expires := time.UnixMicro(expiresAt.Int64).UTC()
		agent.TokenExpiresAt = &expires
	}
	agent.Disabled = disabled != 0
	agent.CreatedAt = time.UnixMicro(createdAt).UTC()
	return agent, nil
}
