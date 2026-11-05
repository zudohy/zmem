package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"memory-core/internal/domain"
)

// Tenancy store errors. Callers match these with errors.Is; the wrapped detail
// never contains a token value. ErrAgentNotFound is declared in agents.go with
// the read-only agent lookup it belongs to.
var (
	// ErrNamespaceNotFound reports a missing namespaces row.
	ErrNamespaceNotFound = errors.New("store: namespace not found")
	// ErrNamespaceConflict reports a duplicate namespace id or name.
	ErrNamespaceConflict = errors.New("store: namespace conflict")
	// ErrNamespaceNotEmpty reports a namespace delete refused because agents or
	// atoms still reference it. Deleting would cascade-delete retained history.
	ErrNamespaceNotEmpty = errors.New("store: namespace is not empty")
	// ErrAgentConflict reports a duplicate agent id, namespace/name pair, or
	// token hash.
	ErrAgentConflict = errors.New("store: agent conflict")
	// ErrShareNotFound reports a missing shares row.
	ErrShareNotFound = errors.New("store: share not found")
	// ErrShareConflict reports a duplicate share id or duplicate grant of the
	// same atom to the same agent.
	ErrShareConflict = errors.New("store: share conflict")
)

// namespaceSelectColumns is the column order scanNamespace expects.
const namespaceSelectColumns = ` id, name, created_at, metadata`

// shareSelectColumns is the column order scanShare expects.
const shareSelectColumns = `
    id, namespace_id, atom_id, granted_by_agent, granted_to_agent, permission,
    created_at, expires_at`

// CreateNamespace stores one namespace. The caller supplies the id; created_at
// defaults to now when zero. Duplicate ids or names report ErrNamespaceConflict.
func (s *Store) CreateNamespace(ctx context.Context, namespace domain.Namespace) (domain.Namespace, error) {
	if s == nil || s.db == nil {
		return domain.Namespace{}, fmt.Errorf("store: store is not open")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := namespace.Validate(); err != nil {
		return domain.Namespace{}, err
	}
	if namespace.CreatedAt.IsZero() {
		namespace.CreatedAt = time.Now().UTC()
	}
	namespace.Name = strings.TrimSpace(namespace.Name)
	if namespace.Metadata == nil {
		namespace.Metadata = map[string]string{}
	}

	err := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx,
			`INSERT INTO namespaces (id, name, created_at, metadata) VALUES (?, ?, ?, ?)`,
			namespace.ID, namespace.Name, namespace.CreatedAt.UnixMicro(),
			encodeMetadata(namespace.Metadata))
		return classifyTenancyWriteError(err)
	})
	if err != nil {
		return domain.Namespace{}, err
	}
	return namespace, nil
}

// GetNamespace loads one namespace by id.
func (s *Store) GetNamespace(ctx context.Context, id string) (domain.Namespace, error) {
	if s == nil || s.db == nil {
		return domain.Namespace{}, fmt.Errorf("store: store is not open")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	id = strings.TrimSpace(id)
	if id == "" {
		return domain.Namespace{}, fmt.Errorf("%w: namespace.id", domain.ErrMissingID)
	}

	row := s.db.QueryRowContext(ctx,
		`SELECT`+namespaceSelectColumns+` FROM namespaces WHERE id = ?`, id)
	namespace, err := scanNamespace(row)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.Namespace{}, fmt.Errorf("%w: %s", ErrNamespaceNotFound, id)
	}
	if err != nil {
		return domain.Namespace{}, fmt.Errorf("store: get namespace %s: %w", id, err)
	}
	return namespace, nil
}

// ListNamespaces returns every namespace ordered by name then id.
func (s *Store) ListNamespaces(ctx context.Context) ([]domain.Namespace, error) {
	if s == nil || s.db == nil {
		return nil, fmt.Errorf("store: store is not open")
	}
	if ctx == nil {
		ctx = context.Background()
	}

	rows, err := s.db.QueryContext(ctx,
		`SELECT`+namespaceSelectColumns+` FROM namespaces ORDER BY name ASC, id ASC`)
	if err != nil {
		return nil, fmt.Errorf("store: list namespaces: %w", err)
	}
	defer func() { _ = rows.Close() }()

	namespaces := make([]domain.Namespace, 0)
	for rows.Next() {
		namespace, err := scanNamespace(rows)
		if err != nil {
			return nil, fmt.Errorf("store: list namespaces: %w", err)
		}
		namespaces = append(namespaces, namespace)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: list namespaces: %w", err)
	}
	return namespaces, nil
}

// UpdateNamespace updates the name and metadata of an existing namespace. The
// id and created_at are immutable. A missing row reports ErrNamespaceNotFound
// and a duplicate name reports ErrNamespaceConflict.
func (s *Store) UpdateNamespace(ctx context.Context, namespace domain.Namespace) (domain.Namespace, error) {
	if s == nil || s.db == nil {
		return domain.Namespace{}, fmt.Errorf("store: store is not open")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := namespace.Validate(); err != nil {
		return domain.Namespace{}, err
	}
	if namespace.Metadata == nil {
		namespace.Metadata = map[string]string{}
	}

	err := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx,
			`UPDATE namespaces SET name = ?, metadata = ? WHERE id = ?`,
			strings.TrimSpace(namespace.Name), encodeMetadata(namespace.Metadata), namespace.ID)
		if err != nil {
			return classifyTenancyWriteError(err)
		}
		affected, err := res.RowsAffected()
		if err != nil {
			return fmt.Errorf("store: update namespace %s: %w", namespace.ID, err)
		}
		if affected != 1 {
			return fmt.Errorf("%w: %s", ErrNamespaceNotFound, namespace.ID)
		}
		return nil
	})
	if err != nil {
		return domain.Namespace{}, err
	}
	return s.GetNamespace(ctx, namespace.ID)
}

// DeleteNamespace removes an empty namespace. A namespace that still owns
// agents or atoms is refused with ErrNamespaceNotEmpty so history is never
// cascade-deleted.
func (s *Store) DeleteNamespace(ctx context.Context, id string) error {
	if s == nil || s.db == nil {
		return fmt.Errorf("store: store is not open")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	id = strings.TrimSpace(id)
	if id == "" {
		return fmt.Errorf("%w: namespace.id", domain.ErrMissingID)
	}

	return s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		var exists int
		err := tx.QueryRowContext(ctx, `SELECT 1 FROM namespaces WHERE id = ?`, id).Scan(&exists)
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("%w: %s", ErrNamespaceNotFound, id)
		}
		if err != nil {
			return fmt.Errorf("store: get namespace %s: %w", id, err)
		}

		var agents, atoms int
		if err := tx.QueryRowContext(ctx,
			`SELECT COUNT(*) FROM agents WHERE namespace_id = ?`, id).Scan(&agents); err != nil {
			return fmt.Errorf("store: count namespace %s agents: %w", id, err)
		}
		if err := tx.QueryRowContext(ctx,
			`SELECT COUNT(*) FROM memory_atoms WHERE namespace_id = ?`, id).Scan(&atoms); err != nil {
			return fmt.Errorf("store: count namespace %s atoms: %w", id, err)
		}
		if agents > 0 || atoms > 0 {
			return fmt.Errorf("%w: %s", ErrNamespaceNotEmpty, id)
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM namespaces WHERE id = ?`, id); err != nil {
			return fmt.Errorf("store: delete namespace %s: %w", id, err)
		}
		return nil
	})
}

// CreateAgent stores one agent. The namespace must exist and the token hash
// must be non-empty; the returned value round-trips through GetAgent. Duplicate
// ids, namespace/name pairs, and token hashes report ErrAgentConflict.
func (s *Store) CreateAgent(ctx context.Context, agent domain.Agent) (domain.Agent, error) {
	if s == nil || s.db == nil {
		return domain.Agent{}, fmt.Errorf("store: store is not open")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := agent.Validate(); err != nil {
		return domain.Agent{}, err
	}
	if strings.TrimSpace(agent.TokenHash) == "" {
		return domain.Agent{}, fmt.Errorf("%w: agent.token_hash", domain.ErrMissingField)
	}
	if agent.CreatedAt.IsZero() {
		agent.CreatedAt = time.Now().UTC()
	}

	err := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		var exists int
		err := tx.QueryRowContext(ctx,
			`SELECT 1 FROM namespaces WHERE id = ?`, agent.NamespaceID).Scan(&exists)
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("%w: %s", ErrNamespaceNotFound, agent.NamespaceID)
		}
		if err != nil {
			return fmt.Errorf("store: get namespace %s: %w", agent.NamespaceID, err)
		}
		_, err = tx.ExecContext(ctx,
			`INSERT INTO agents
			     (id, namespace_id, name, token_hash, token_expires_at, disabled, created_at, updated_at)
			 VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
			agent.ID, agent.NamespaceID, strings.TrimSpace(agent.Name), agent.TokenHash,
			timePtrMicros(agent.TokenExpiresAt), boolInt(agent.Disabled),
			agent.CreatedAt.UnixMicro(), agent.CreatedAt.UnixMicro())
		return classifyTenancyWriteError(err)
	})
	if err != nil {
		return domain.Agent{}, err
	}
	return s.GetAgent(ctx, agent.ID)
}

// ListAgents returns agents ordered by name then id. A non-empty namespaceID
// restricts the result to one namespace.
func (s *Store) ListAgents(ctx context.Context, namespaceID string) ([]domain.Agent, error) {
	if s == nil || s.db == nil {
		return nil, fmt.Errorf("store: store is not open")
	}
	if ctx == nil {
		ctx = context.Background()
	}

	query := `SELECT` + agentSelectColumns + ` FROM agents`
	args := make([]any, 0, 1)
	if strings.TrimSpace(namespaceID) != "" {
		query += ` WHERE namespace_id = ?`
		args = append(args, strings.TrimSpace(namespaceID))
	}
	query += ` ORDER BY name ASC, id ASC`

	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("store: list agents: %w", err)
	}
	defer func() { _ = rows.Close() }()

	agents := make([]domain.Agent, 0)
	for rows.Next() {
		agent, err := scanAgent(rows)
		if err != nil {
			return nil, fmt.Errorf("store: list agents: %w", err)
		}
		agents = append(agents, agent)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: list agents: %w", err)
	}
	return agents, nil
}

// UpdateAgent updates an agent's name, token hash, expiry, and disabled flag.
// Namespace membership is immutable. A missing row reports ErrAgentNotFound.
func (s *Store) UpdateAgent(ctx context.Context, agent domain.Agent) (domain.Agent, error) {
	if s == nil || s.db == nil {
		return domain.Agent{}, fmt.Errorf("store: store is not open")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	agent.ID = strings.TrimSpace(agent.ID)
	if agent.ID == "" {
		return domain.Agent{}, fmt.Errorf("%w: agent.id", domain.ErrMissingID)
	}
	agent.Name = strings.TrimSpace(agent.Name)
	if agent.Name == "" {
		return domain.Agent{}, fmt.Errorf("%w: agent.name", domain.ErrMissingField)
	}
	if strings.TrimSpace(agent.TokenHash) == "" {
		return domain.Agent{}, fmt.Errorf("%w: agent.token_hash", domain.ErrMissingField)
	}

	now := time.Now().UTC()
	err := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx,
			`UPDATE agents
			    SET name = ?, token_hash = ?, token_expires_at = ?, disabled = ?, updated_at = ?
			  WHERE id = ?`,
			agent.Name, agent.TokenHash, timePtrMicros(agent.TokenExpiresAt),
			boolInt(agent.Disabled), now.UnixMicro(), agent.ID)
		if err != nil {
			return classifyTenancyWriteError(err)
		}
		affected, err := res.RowsAffected()
		if err != nil {
			return fmt.Errorf("store: update agent %s: %w", agent.ID, err)
		}
		if affected != 1 {
			return fmt.Errorf("%w: %s", ErrAgentNotFound, agent.ID)
		}
		return nil
	})
	if err != nil {
		return domain.Agent{}, err
	}
	return s.GetAgent(ctx, agent.ID)
}

// DeleteAgent removes one agent. Atoms keep their owner text but the foreign
// key clears owner_agent; shares granted by or to the agent cascade away.
func (s *Store) DeleteAgent(ctx context.Context, id string) error {
	if s == nil || s.db == nil {
		return fmt.Errorf("store: store is not open")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	id = strings.TrimSpace(id)
	if id == "" {
		return fmt.Errorf("%w: agent.id", domain.ErrMissingID)
	}

	return s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `DELETE FROM agents WHERE id = ?`, id)
		if err != nil {
			return fmt.Errorf("store: delete agent %s: %w", id, err)
		}
		affected, err := res.RowsAffected()
		if err != nil {
			return fmt.Errorf("store: delete agent %s: %w", id, err)
		}
		if affected != 1 {
			return fmt.Errorf("%w: %s", ErrAgentNotFound, id)
		}
		return nil
	})
}

// CreateShare stores one grant. The atom, granter, and grantee must exist and
// the share namespace must match the atom's namespace. created_at defaults to
// now when zero; expires_at is optional. A duplicate id or duplicate
// (atom, grantee) grant reports ErrShareConflict.
func (s *Store) CreateShare(ctx context.Context, share domain.Share) (domain.Share, error) {
	if s == nil || s.db == nil {
		return domain.Share{}, fmt.Errorf("store: store is not open")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := share.Validate(); err != nil {
		return domain.Share{}, err
	}
	if strings.TrimSpace(share.GrantedByAgent) == "" {
		return domain.Share{}, fmt.Errorf("%w: share.granted_by_agent", domain.ErrMissingField)
	}
	if share.CreatedAt.IsZero() {
		share.CreatedAt = time.Now().UTC()
	}

	err := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		atom, err := getAtomTx(ctx, tx, share.AtomID)
		if err != nil {
			return err
		}
		if strings.TrimSpace(share.NamespaceID) == "" {
			share.NamespaceID = atom.NamespaceID
		} else if share.NamespaceID != atom.NamespaceID {
			return fmt.Errorf("%w: share=%s atom=%s", ErrNamespaceMismatch, share.NamespaceID, atom.NamespaceID)
		}
		if err := requireAgentTx(ctx, tx, share.GrantedByAgent); err != nil {
			return err
		}
		if err := requireAgentTx(ctx, tx, share.GrantedToAgent); err != nil {
			return err
		}

		_, err = tx.ExecContext(ctx,
			`INSERT INTO shares
			     (id, namespace_id, atom_id, granted_by_agent, granted_to_agent, permission, created_at, expires_at)
			 VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
			share.ID, share.NamespaceID, share.AtomID, share.GrantedByAgent,
			share.GrantedToAgent, string(share.Permission), share.CreatedAt.UnixMicro(),
			timePtrMicros(share.ExpiresAt))
		return classifyTenancyWriteError(err)
	})
	if err != nil {
		return domain.Share{}, err
	}
	return share, nil
}

// GetShare loads one share by id.
func (s *Store) GetShare(ctx context.Context, id string) (domain.Share, error) {
	if s == nil || s.db == nil {
		return domain.Share{}, fmt.Errorf("store: store is not open")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	id = strings.TrimSpace(id)
	if id == "" {
		return domain.Share{}, fmt.Errorf("%w: share.id", domain.ErrMissingID)
	}

	row := s.db.QueryRowContext(ctx,
		`SELECT`+shareSelectColumns+` FROM shares WHERE id = ?`, id)
	share, err := scanShare(row)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.Share{}, fmt.Errorf("%w: %s", ErrShareNotFound, id)
	}
	if err != nil {
		return domain.Share{}, fmt.Errorf("store: get share %s: %w", id, err)
	}
	return share, nil
}

// ListSharesForAgent returns shares granted to one agent, ordered by creation
// time then id.
func (s *Store) ListSharesForAgent(ctx context.Context, grantedToAgentID string) ([]domain.Share, error) {
	return s.listShares(ctx,
		`SELECT`+shareSelectColumns+` FROM shares WHERE granted_to_agent = ?
		  ORDER BY created_at ASC, id ASC`,
		strings.TrimSpace(grantedToAgentID))
}

// ListSharesGrantedBy returns shares created by one agent, ordered by creation
// time then id.
func (s *Store) ListSharesGrantedBy(ctx context.Context, grantedByAgentID string) ([]domain.Share, error) {
	return s.listShares(ctx,
		`SELECT`+shareSelectColumns+` FROM shares WHERE granted_by_agent = ?
		  ORDER BY created_at ASC, id ASC`,
		strings.TrimSpace(grantedByAgentID))
}

// ListSharesForAtom returns every share on one atom, ordered by creation time
// then id.
func (s *Store) ListSharesForAtom(ctx context.Context, atomID string) ([]domain.Share, error) {
	return s.listShares(ctx,
		`SELECT`+shareSelectColumns+` FROM shares WHERE atom_id = ?
		  ORDER BY created_at ASC, id ASC`,
		strings.TrimSpace(atomID))
}

// RevokeShare removes one share row.
func (s *Store) RevokeShare(ctx context.Context, id string) error {
	if s == nil || s.db == nil {
		return fmt.Errorf("store: store is not open")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	id = strings.TrimSpace(id)
	if id == "" {
		return fmt.Errorf("%w: share.id", domain.ErrMissingID)
	}

	return s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `DELETE FROM shares WHERE id = ?`, id)
		if err != nil {
			return fmt.Errorf("store: revoke share %s: %w", id, err)
		}
		affected, err := res.RowsAffected()
		if err != nil {
			return fmt.Errorf("store: revoke share %s: %w", id, err)
		}
		if affected != 1 {
			return fmt.Errorf("%w: %s", ErrShareNotFound, id)
		}
		return nil
	})
}

// listShares runs one deterministic share query.
func (s *Store) listShares(ctx context.Context, query, id string) ([]domain.Share, error) {
	if s == nil || s.db == nil {
		return nil, fmt.Errorf("store: store is not open")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if id == "" {
		return nil, fmt.Errorf("%w: id", domain.ErrMissingID)
	}

	rows, err := s.db.QueryContext(ctx, query, id)
	if err != nil {
		return nil, fmt.Errorf("store: list shares: %w", err)
	}
	defer func() { _ = rows.Close() }()

	shares := make([]domain.Share, 0)
	for rows.Next() {
		share, err := scanShare(rows)
		if err != nil {
			return nil, fmt.Errorf("store: list shares: %w", err)
		}
		shares = append(shares, share)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: list shares: %w", err)
	}
	return shares, nil
}

// requireAgentTx verifies one agents row exists inside the caller's transaction.
func requireAgentTx(ctx context.Context, tx *sql.Tx, id string) error {
	var exists int
	err := tx.QueryRowContext(ctx, `SELECT 1 FROM agents WHERE id = ?`, id).Scan(&exists)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("%w: %s", ErrAgentNotFound, id)
	}
	if err != nil {
		return fmt.Errorf("store: get agent %s: %w", id, err)
	}
	return nil
}

// scanNamespace maps one namespaces row into the domain value.
func scanNamespace(row rowScanner) (domain.Namespace, error) {
	var (
		namespace   domain.Namespace
		createdAt   int64
		rawMetadata string
	)
	if err := row.Scan(&namespace.ID, &namespace.Name, &createdAt, &rawMetadata); err != nil {
		return domain.Namespace{}, err
	}
	metadata, err := decodeMetadata(rawMetadata)
	if err != nil {
		return domain.Namespace{}, fmt.Errorf("decode metadata for namespace %s: %w", namespace.ID, err)
	}
	namespace.Metadata = metadata
	namespace.CreatedAt = time.UnixMicro(createdAt).UTC()
	return namespace, nil
}

// scanShare maps one shares row into the domain value.
func scanShare(row rowScanner) (domain.Share, error) {
	var (
		share      domain.Share
		permission string
		createdAt  int64
		expiresAt  sql.NullInt64
	)
	if err := row.Scan(
		&share.ID,
		&share.NamespaceID,
		&share.AtomID,
		&share.GrantedByAgent,
		&share.GrantedToAgent,
		&permission,
		&createdAt,
		&expiresAt,
	); err != nil {
		return domain.Share{}, err
	}
	share.Permission = domain.SharePermission(permission)
	share.CreatedAt = time.UnixMicro(createdAt).UTC()
	share.ExpiresAt = nullableTime(expiresAt)
	return share, nil
}

// encodeMetadata serializes a metadata map. An empty map becomes '{}' so the
// column keeps its object contract.
func encodeMetadata(metadata map[string]string) string {
	if len(metadata) == 0 {
		return "{}"
	}
	encoded, err := json.Marshal(metadata)
	if err != nil {
		return "{}"
	}
	return string(encoded)
}

// decodeMetadata deserializes a metadata column, normalizing JSON null and an
// empty payload to an empty map.
func decodeMetadata(raw string) (map[string]string, error) {
	if strings.TrimSpace(raw) == "" {
		return map[string]string{}, nil
	}
	var metadata map[string]string
	if err := json.Unmarshal([]byte(raw), &metadata); err != nil {
		return nil, err
	}
	if metadata == nil {
		metadata = map[string]string{}
	}
	return metadata, nil
}

// classifyTenancyWriteError maps the unique-index collisions of namespaces,
// agents, and shares to the tenancy conflict sentinels. Every other error is
// returned untouched.
func classifyTenancyWriteError(err error) error {
	if err == nil {
		return nil
	}
	msg := strings.ToLower(err.Error())
	if !strings.Contains(msg, "unique constraint failed") {
		return err
	}
	switch {
	case strings.Contains(msg, "namespaces.") || strings.Contains(msg, "index ux_namespaces_name"):
		return fmt.Errorf("%w: %v", ErrNamespaceConflict, err)
	case strings.Contains(msg, "agents.") || strings.Contains(msg, "ux_agents_token_hash"):
		return fmt.Errorf("%w: %v", ErrAgentConflict, err)
	case strings.Contains(msg, "shares."):
		return fmt.Errorf("%w: %v", ErrShareConflict, err)
	default:
		return err
	}
}

// boolInt maps a bool to the schema's 0/1 integer representation.
func boolInt(value bool) int {
	if value {
		return 1
	}
	return 0
}
