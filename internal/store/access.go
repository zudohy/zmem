package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"math"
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

// RecordAccess records one retrieval access for every atom in atomIDs in a

// RecordAccess records one retrieval access for every atom in atomIDs in a
// single write transaction. Each atom gets its access_count incremented,
// last_accessed set to at in UTC microseconds, updated_at advanced, and an
// accessed memory event with actor as the audit subject. A missing atom fails
// the whole call with ErrAtomNotFound and rolls back every earlier update.
//
// RecordAccess never writes a decay multiplier, score, text, claim, or status;
// only access statistics and the audit event change. Two V4.3 C6 extensions
// are the sanctioned exceptions: (1) an atom with ExpiresAt whose remaining
// life has fallen under half its original horizon gets extended by a
// diminishing amount (TTL, TTL/2, TTL/3, ... — no hard cap); (2) importance
// creeps up by 0.01 per access, capped at 0.89 for non-procedure atoms so
// neither extraction (F1) nor usage alone can reach Core Blocks territory.
// Procedure atoms may grow to 1.0.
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
			newExpires, newQualifiers, newImportance := renewExpiresAt(current, accessedAt)
			if newExpires == nil && newQualifiers == nil && newImportance == current.Importance {
				if _, err := tx.ExecContext(ctx,
					`UPDATE memory_atoms
					    SET access_count = access_count + 1, last_accessed = ?, updated_at = ?
					  WHERE id = ?`,
					micros, micros, atomID); err != nil {
					return fmt.Errorf("store: record access for atom %s: %w", atomID, err)
				}
			} else {
				var qualArg any
				if newQualifiers != nil {
					qualArg = *newQualifiers
				}
				var expArg any
				if newExpires != nil {
					expArg = newExpires.UTC().UnixMicro()
				}
				if _, err := tx.ExecContext(ctx,
					`UPDATE memory_atoms
					    SET access_count = access_count + 1, last_accessed = ?, updated_at = ?,
					        expires_at = COALESCE(?, expires_at),
					        qualifiers = COALESCE(?, qualifiers),
					        importance = ?
					  WHERE id = ?`,
					micros, micros, expArg, qualArg, newImportance, atomID); err != nil {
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

// RecordVerification records one independent confirmation for a state atom:
// verified_at is set to at (UTC microseconds) and a verified memory event is
// appended. When the confirming actor differs from the atom's owner — a
// probe re-asserting a user-claimed state, for example — the corroborated_by
// qualifier records the independent source. It is the only sanctioned write
// that extends a state atom's validity anchor; access statistics, decay,
// text, claim, and status are never touched. A missing atom fails with
// ErrAtomNotFound.
func (s *Store) RecordVerification(ctx context.Context, atomID, actor string, at time.Time) error {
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
	verifiedAt := at.UTC()
	micros := verifiedAt.UnixMicro()

	return s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		atom, err := getAtomTx(ctx, tx, atomID)
		if err != nil {
			return err
		}
		var corroborated any
		if actor != "" && actor != atom.OwnerAgent {
			qualifiers := map[string]string{}
			for key, value := range atom.Claim.Qualifiers {
				qualifiers[key] = value
			}
			if qualifiers["corroborated_by"] != actor {
				qualifiers["corroborated_by"] = actor
				encoded, marshalErr := json.Marshal(qualifiers)
				if marshalErr == nil {
					corroborated = string(encoded)
				}
			}
		}
		if _, err := tx.ExecContext(ctx,
			`UPDATE memory_atoms
			    SET verified_at = ?, updated_at = ?, qualifiers = COALESCE(?, qualifiers)
			  WHERE id = ?`,
			micros, micros, corroborated, atomID); err != nil {
			return fmt.Errorf("store: record verification for atom %s: %w", atomID, err)
		}
		return appendMemoryEvent(ctx, tx, atomID, atom.NamespaceID, domain.MemoryEventVerified, "",
			map[string]any{"source": actor}, verifiedAt)
	})
}

// SetFactClassification records the V5.1 migration decision for one atom:
// its fact_class and the backfilled verified_at anchor, with an updated
// event carrying the decision as audit data. Text, claim, and status are
// never touched.
func (s *Store) SetFactClassification(ctx context.Context, atomID string, factClass domain.FactClass, verifiedAt *time.Time, actor string) error {
	if s == nil || s.db == nil {
		return fmt.Errorf("store: store is not open")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if !factClass.Valid() {
		return fmt.Errorf("%w: %s", domain.ErrInvalidFactClass, factClass)
	}
	atomID = strings.TrimSpace(atomID)
	if atomID == "" {
		return fmt.Errorf("%w: atom.id", domain.ErrMissingID)
	}
	now := time.Now().UTC()
	var verifiedArg any
	if verifiedAt != nil {
		verifiedArg = verifiedAt.UTC().UnixMicro()
	}

	return s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		atom, err := getAtomTx(ctx, tx, atomID)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx,
			`UPDATE memory_atoms
			    SET fact_class = ?, verified_at = COALESCE(?, verified_at), updated_at = ?
			  WHERE id = ?`,
			string(factClass), verifiedArg, now.UnixMicro(), atomID); err != nil {
			return fmt.Errorf("store: set fact classification for atom %s: %w", atomID, err)
		}
		return appendMemoryEvent(ctx, tx, atomID, atom.NamespaceID, domain.MemoryEventUpdated, actor,
			map[string]any{"fact_class": string(factClass), "reason": "v5_fact_migration"}, now)
	})
}

// TouchAtomEvidence repoints an atom's evidence to the given source event.
// It is part of the verification write (V5.1 S5): after an independent
// corroboration, the evidence anchor moves to the latest confirming event so
// the next same-session restatement is recognized as non-independent.
func (s *Store) TouchAtomEvidence(ctx context.Context, atomID, sourceEventID string) error {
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
	_, err := s.db.ExecContext(ctx,
		`UPDATE memory_atoms
		    SET source_event_id = ?, updated_at = ?
		  WHERE id = ?`,
		sourceEventID, now.UnixMicro(), atomID)
	if err != nil {
		return fmt.Errorf("store: touch evidence for atom %s: %w", atomID, err)
	}
	return nil
}

// renewExpiresAt computes the extended expiry and qualifiers for one access,
// or (nil, nil) when nothing changes. V4.3 C6: the horizon decays with each
// renewal (TTL, TTL/2, TTL/3, ...) instead of hitting a hard cap, and the
// importance creeps up with use — but non-procedure atoms cap at 0.89 so
// neither extraction (F1) nor usage alone can reach Core Blocks territory.
func renewExpiresAt(current domain.Atom, now time.Time) (*time.Time, *string, float64) {
	// Importance gain (C6): every access earns a small bump.
	importance := current.Importance
	if current.Claim.Predicate == "procedure" {
		importance = math.Min(1.0, importance+0.01)
	} else {
		importance = math.Min(0.89, importance+0.01)
	}

	if current.ExpiresAt == nil || current.RecordedAt.IsZero() {
		return nil, nil, importance
	}
	horizon := current.ExpiresAt.Sub(current.RecordedAt)
	if horizon <= 0 {
		return nil, nil, importance
	}
	renewals := 0
	if raw, ok := current.Claim.Qualifiers["ttl_renewals"]; ok {
		renewals, _ = strconv.Atoi(raw)
	}
	if current.ExpiresAt.Sub(now) >= horizon/2 {
		return nil, nil, importance
	}
	// V4.3: diminishing renewal — each renewal extends by horizon/(1+n)
	renewAmount := horizon / time.Duration(renewals+1)
	candidate := now.UTC().Add(renewAmount)
	qualifiers := map[string]string{}
	for key, value := range current.Claim.Qualifiers {
		qualifiers[key] = value
	}
	qualifiers["ttl_renewals"] = strconv.Itoa(renewals + 1)
	encoded, err := json.Marshal(qualifiers)
	if err != nil {
		return nil, nil, importance
	}
	text := string(encoded)
	return &candidate, &text, importance
}
