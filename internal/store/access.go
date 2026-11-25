package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"

	"zmem/internal/domain"
)

// AppendAccessAudit appends one accessed memory event that records an
// authorization decision. It never changes the atom row: no status,
// access_count, last_accessed, or updated_at write happens. The namespace must
// match the atom's namespace, and a missing atom reports ErrAtomNotFound.
func (s *Store) AppendAccessAudit(ctx context.Context, atomID, namespaceID, actor string, data map[string]any) error {
	if s == nil || s.db == nil {
		return fmt.Errorf("store: store is not open")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	atomID = strings.TrimSpace(atomID)
	if atomID == "" {
		return fmt.Errorf("%w: atom.id", domain.ErrMissingID)
	}
	now := time.Now().UTC()
	if data == nil {
		data = map[string]any{}
	}

	return s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		atom, err := getAtomTx(ctx, tx, atomID)
		if err != nil {
			return err
		}
		namespace := strings.TrimSpace(namespaceID)
		if namespace == "" {
			namespace = atom.NamespaceID
		}
		if namespace != atom.NamespaceID {
			return fmt.Errorf("%w: audit=%s atom=%s", ErrNamespaceMismatch, namespace, atom.NamespaceID)
		}
		return appendMemoryEvent(ctx, tx, atom.ID, namespace, domain.MemoryEventAccessed, actor, data, now)
	})
}

// maxTTLRenewals caps how often a hit memory's lifetime may be extended; the
// total lifetime never exceeds three times its original horizon.
const maxTTLRenewals = 3

// RecordAccess records one retrieval access for every atom in atomIDs in a
// single write transaction. Each atom gets its access_count incremented,
// last_accessed set to at in UTC microseconds, updated_at advanced, and an
// accessed memory event with actor as the audit subject. A missing atom fails
// the whole call with ErrAtomNotFound and rolls back every earlier update.
//
// RecordAccess never writes a decay multiplier, score, text, claim, or status;
// only access statistics and the audit event change. The one sanctioned
// exception: an atom with ExpiresAt whose remaining life has fallen under half
// its original horizon gets extended by that horizon, capped at three
// extensions, so frequently used memories survive while nothing lives forever.
func (s *Store) RecordAccess(ctx context.Context, atomIDs []string, actor string, at time.Time) error {
	if s == nil || s.db == nil {
		return fmt.Errorf("store: store is not open")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if len(atomIDs) == 0 {
		return nil
	}

	accessedAt := at.UTC()
	micros := accessedAt.UnixMicro()

	return s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		for _, atomID := range atomIDs {
			current, err := getAtomTx(ctx, tx, atomID)
			if err != nil {
				return err
			}
			newExpires, newQualifiers := renewExpiresAt(current, accessedAt)
			if newExpires == nil && newQualifiers == nil {
				if _, err := tx.ExecContext(ctx,
					`UPDATE memory_atoms
					    SET access_count = access_count + 1, last_accessed = ?, updated_at = ?
					  WHERE id = ?`,
					micros, micros, atomID); err != nil {
					return fmt.Errorf("store: record access for atom %s: %w", atomID, err)
				}
			} else {
				if _, err := tx.ExecContext(ctx,
					`UPDATE memory_atoms
					    SET access_count = access_count + 1, last_accessed = ?, updated_at = ?,
					        expires_at = COALESCE(?, expires_at), qualifiers = COALESCE(?, qualifiers)
					  WHERE id = ?`,
					micros, micros, timePtrMicros(newExpires), nullString(*newQualifiers), atomID); err != nil {
					return fmt.Errorf("store: record access for atom %s: %w", atomID, err)
				}
			}
			if err := appendMemoryEvent(ctx, tx, atomID, current.NamespaceID, domain.MemoryEventAccessed, actor, nil, accessedAt); err != nil {
				return err
			}
		}
		return nil
	})
}

// renewExpiresAt computes the extended expiry and qualifiers for one access,
// or (nil, nil) when nothing changes. The horizon is the original
// ExpiresAt minus RecordedAt; extension happens once less than half of it
// remains, and at most maxTTLRenewals times in total.
func renewExpiresAt(current domain.Atom, now time.Time) (*time.Time, *string) {
	if current.ExpiresAt == nil || current.RecordedAt.IsZero() {
		return nil, nil
	}
	horizon := current.ExpiresAt.Sub(current.RecordedAt)
	if horizon <= 0 {
		return nil, nil
	}
	renewals := 0
	if raw, ok := current.Claim.Qualifiers["ttl_renewals"]; ok {
		renewals, _ = strconv.Atoi(raw)
	}
	if renewals >= maxTTLRenewals {
		return nil, nil
	}
	if current.ExpiresAt.Sub(now) >= horizon/2 {
		return nil, nil
	}
	candidate := now.UTC().Add(horizon)
	maxExpiry := current.RecordedAt.UTC().Add(horizon * (maxTTLRenewals + 1))
	if candidate.After(maxExpiry) {
		candidate = maxExpiry
	}
	qualifiers := map[string]string{}
	for key, value := range current.Claim.Qualifiers {
		qualifiers[key] = value
	}
	qualifiers["ttl_renewals"] = strconv.Itoa(renewals + 1)
	encoded, err := json.Marshal(qualifiers)
	if err != nil {
		return nil, nil
	}
	text := string(encoded)
	return &candidate, &text
}
