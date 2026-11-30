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

// AtomCommitResult reports the outcome of one CommitAtom call. Atom is always
// the stored, active atom: the existing row when the commit deduplicated, or
// the newly inserted/superseding version otherwise. SupersededID names the
// retired active row for a single-cardinality replacement, and Contradicts
// lists the active atoms a multi-cardinality commit linked against.
type AtomCommitResult struct {
	Atom         domain.Atom
	Deduped      bool
	SupersededID string
	Contradicts  []string
}

// CommitAtom persists one fresh active atom after exact-hash dedup,
// canonical-claim dedup, predicate-cardinality resolution, supersede, and
// contradiction linking, all inside one Store.WithWriteTx transaction. The
// caller's identity fields (root_id, version, status, supersede pointers, and
// single_slot) are always reset: a commit starts a new version chain unless an
// active single-cardinality slot forces the new atom to become the next
// version of the existing chain.
//
// The method never calls InsertAtom, SupersedeAtom, or LinkAtoms, because those
// own their transactions. Instead it reuses the same unexported row, index,
// event, and supersede helpers under the caller's transaction.
func (s *Store) CommitAtom(ctx context.Context, atom domain.Atom) (AtomCommitResult, error) {
	if s == nil || s.db == nil {
		return AtomCommitResult{}, fmt.Errorf("store: store is not open")
	}
	if ctx == nil {
		ctx = context.Background()
	}

	var result AtomCommitResult
	err := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		var err error
		result, err = commitAtomTx(ctx, tx, atom)
		return err
	})
	if err != nil {
		return AtomCommitResult{}, err
	}
	return result, nil
}

// CommitAtomBatch applies lifecycle removals and atom additions in one write
// transaction. Removals run first as soft-delete status transitions, which
// clears single_slot before the additions are committed, so a re-extracted
// claim can occupy a slot released in the same batch. Every add goes through
// the same dedup/cardinality path as CommitAtom. Any error rolls back the whole
// batch: no removal, atom, event, FTS, or link row from this call survives.
//
// removeIDs must name active atoms; an already-deleted or missing row fails the
// batch. The returned results align with add in input order.
func (s *Store) CommitAtomBatch(ctx context.Context, add []domain.Atom, removeIDs []string, actor string) ([]AtomCommitResult, error) {
	if s == nil || s.db == nil {
		return nil, fmt.Errorf("store: store is not open")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if len(add) == 0 && len(removeIDs) == 0 {
		return []AtomCommitResult{}, nil
	}

	results := make([]AtomCommitResult, 0, len(add))
	err := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		for _, id := range removeIDs {
			if err := updateAtomStatusTx(ctx, tx, id, domain.StatusDeleted, actor); err != nil {
				return err
			}
		}
		for _, atom := range add {
			result, err := commitAtomTx(ctx, tx, atom)
			if err != nil {
				return err
			}
			results = append(results, result)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return results, nil
}

// defaultExpiresAt assigns the per-kind TTL horizon when the caller left
// ExpiresAt unset: preference 180d, task 30d, everything else (decision
// included) has no default horizon and lives until superseded or pruned.
func defaultExpiresAt(atom domain.Atom) *time.Time {
	if atom.ExpiresAt != nil {
		return atom.ExpiresAt
	}
	var horizon time.Duration
	switch atom.Kind {
	case domain.KindPreference:
		horizon = 180 * 24 * time.Hour
	case domain.KindTask:
		horizon = 30 * 24 * time.Hour
	default:
		return nil
	}
	base := atom.RecordedAt
	if base.IsZero() {
		base = time.Now().UTC()
	}
	expires := base.UTC().Add(horizon)
	return &expires
}

// commitAtomTx is the transaction body behind CommitAtom and CommitAtomBatch.
// It resets caller identity/lifecycle fields, then resolves exact-hash dedup,
// canonical-claim dedup, single-cardinality supersede, or multi-cardinality
// contradiction linking inside the caller's write transaction.
func commitAtomTx(ctx context.Context, tx *sql.Tx, atom domain.Atom) (AtomCommitResult, error) {
	if tx == nil {
		return AtomCommitResult{}, fmt.Errorf("store: commit atom requires an open transaction")
	}
	if ctx == nil {
		ctx = context.Background()
	}

	atom.RootID = atom.ID
	atom.Version = 1
	atom.Status = domain.StatusActive
	atom.SupersedesID = ""
	atom.SupersededBy = ""
	atom.SingleSlot = ""
	atom.Normalize()
	atom.ExpiresAt = defaultExpiresAt(atom)
	if err := atom.Validate(); err != nil {
		return AtomCommitResult{}, err
	}
	if strings.TrimSpace(atom.ContentHash) == "" {
		atom.ContentHash = contentHash(atom.Text)
	}

	// Exact hash dedup: the partial unique index allows at most one active
	// row per namespace and content hash, so a matching row is the answer.
	existing, found, err := findActiveAtomByContentHashTx(ctx, tx, atom.NamespaceID, atom.ContentHash)
	if err != nil {
		return AtomCommitResult{}, err
	}
	if found {
		return AtomCommitResult{Atom: existing, Deduped: true}, nil
	}

	// Canonical claim dedup: text may differ while the structured assertion
	// is identical. Polarity and qualifiers stay in the key so a negation or
	// a different time scope is never deduplicated away.
	claimKey := canonicalClaimKeyOf(atom)
	active, err := listActiveAtomsForClaimTx(ctx, tx, atom)
	if err != nil {
		return AtomCommitResult{}, err
	}
	for _, candidate := range active {
		if canonicalClaimKeyOf(candidate) == claimKey {
			return AtomCommitResult{Atom: candidate, Deduped: true}, nil
		}
	}

	// The registered cardinality decides the path. deriveSingleSlot returns
	// the exact subject_entity_id||'|'||predicate slot only for a single
	// predicate with a real subject entity; unknown, multi, and name-only
	// subjects yield an empty slot so distinct names never collapse.
	slot, err := deriveSingleSlot(ctx, tx, atom)
	if err != nil {
		return AtomCommitResult{}, err
	}
	if slot != "" {
		old, found, err := findActiveAtomBySingleSlotTx(ctx, tx, atom.NamespaceID, slot)
		if err != nil {
			return AtomCommitResult{}, err
		}
		if found {
			// V5.1 S2 cross-trust gate: a replacement may only come from the
			// same trust tier. A user assertion never silently retires a tool
			// observation (or the reverse) 鈥?both coexist, linked as a
			// contradiction the next same-tier write (or a probe) settles.
			// The newcomer does not occupy the single-cardinality slot: the
			// partial unique index forbids two active holders, and the
			// contradiction link carries the conflict instead.
			if old.Trust != atom.Trust {
				stored, err := insertFreshAtomTx(ctx, tx, atom, false)
				if err != nil {
					return AtomCommitResult{}, err
				}
				if _, err := tx.ExecContext(ctx,
					`INSERT OR IGNORE INTO atom_links (from_atom_id, to_atom_id, type, created_at)
					 VALUES (?, ?, ?, ?)`,
					stored.ID, old.ID, string(domain.LinkContradicts), stored.RecordedAt.UnixMicro()); err != nil {
					return AtomCommitResult{}, fmt.Errorf("store: link contradiction %s -> %s: %w", stored.ID, old.ID, err)
				}
				return AtomCommitResult{Atom: stored, Contradicts: []string{old.ID}}, nil
			}
			stored, err := supersedeAtomTx(ctx, tx, old.ID, atom, atom.OwnerAgent)
			if err != nil {
				return AtomCommitResult{}, err
			}
			return AtomCommitResult{Atom: stored, SupersededID: old.ID}, nil
		}
		stored, err := insertFreshAtomTx(ctx, tx, atom, true)
		if err != nil {
			return AtomCommitResult{}, err
		}
		return AtomCommitResult{Atom: stored}, nil
	}

	// Multi cardinality: keep every active atom and record the conflicting
	// ones before inserting the new row so the contradiction set contains
	// only pre-existing atoms.
	contradicts := make([]string, 0)
	for _, candidate := range active {
		if contradictsAtom(atom, candidate) {
			contradicts = append(contradicts, candidate.ID)
		}
	}
	stored, err := insertFreshAtomTx(ctx, tx, atom, true)
	if err != nil {
		return AtomCommitResult{}, err
	}
	for _, existingID := range contradicts {
		if _, err := tx.ExecContext(ctx,
			`INSERT OR IGNORE INTO atom_links (from_atom_id, to_atom_id, type, created_at)
			 VALUES (?, ?, ?, ?)`,
			stored.ID, existingID, string(domain.LinkContradicts), stored.RecordedAt.UnixMicro()); err != nil {
			return AtomCommitResult{}, fmt.Errorf("store: link contradiction %s -> %s: %w", stored.ID, existingID, err)
		}
	}
	return AtomCommitResult{Atom: stored, Contradicts: contradicts}, nil
}

// findActiveAtomByContentHashTx loads the active atom holding hash in the
// namespace. The partial unique index makes the match unique.
func findActiveAtomByContentHashTx(ctx context.Context, tx *sql.Tx, namespaceID, hash string) (domain.Atom, bool, error) {
	row := tx.QueryRowContext(ctx,
		`SELECT`+atomSelectColumns+`
		   FROM memory_atoms
		  WHERE namespace_id = ? AND status = 'active' AND content_hash = ?
		  LIMIT 1`,
		namespaceID, hash)
	atom, err := scanAtom(row)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.Atom{}, false, nil
	}
	if err != nil {
		return domain.Atom{}, false, fmt.Errorf("store: read active atom by content hash: %w", err)
	}
	return atom, true, nil
}

// findActiveAtomBySingleSlotTx loads the active atom holding slot in the
// namespace. The partial unique index makes the match unique.
func findActiveAtomBySingleSlotTx(ctx context.Context, tx *sql.Tx, namespaceID, slot string) (domain.Atom, bool, error) {
	row := tx.QueryRowContext(ctx,
		`SELECT`+atomSelectColumns+`
		   FROM memory_atoms
		  WHERE namespace_id = ? AND status = 'active' AND single_slot = ?
		  LIMIT 1`,
		namespaceID, slot)
	atom, err := scanAtom(row)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.Atom{}, false, nil
	}
	if err != nil {
		return domain.Atom{}, false, fmt.Errorf("store: read active atom by single slot: %w", err)
	}
	return atom, true, nil
}

// listActiveAtomsForClaimTx returns the active atoms that could share atom's
// canonical claim: same namespace and predicate, narrowed to the same subject
// entity when the incoming claim carries one. Name-only subjects stay in the
// result because canonicalization decides whether the names match.
func listActiveAtomsForClaimTx(ctx context.Context, tx *sql.Tx, atom domain.Atom) ([]domain.Atom, error) {
	query := `SELECT` + atomSelectColumns + `
	    FROM memory_atoms
	   WHERE namespace_id = ? AND status = 'active'
	     AND lower(trim(predicate)) = lower(trim(?))`
	args := []any{atom.NamespaceID, atom.Claim.Predicate}
	if subjectID := strings.TrimSpace(atom.Claim.Subject.ID); subjectID != "" {
		query += ` AND subject_entity_id = ?`
		args = append(args, subjectID)
	}
	query += ` ORDER BY id ASC`

	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("store: list active atoms for claim: %w", err)
	}
	defer func() { _ = rows.Close() }()

	atoms := make([]domain.Atom, 0, 4)
	for rows.Next() {
		candidate, err := scanAtom(rows)
		if err != nil {
			return nil, fmt.Errorf("store: list active atoms for claim: %w", err)
		}
		atoms = append(atoms, candidate)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: list active atoms for claim: %w", err)
	}
	return atoms, nil
}

// canonicalClaimKey is the deterministic equality key behind canonical-claim
// dedup. Subject and object prefer the entity ID and fall back to a normalized
// name/literal; qualifiers use JSON with sorted keys because encoding/json
// sorts map keys, and polarity is included so negations stay distinct.
type canonicalClaimKey struct {
	subject    string
	predicate  string
	object     string
	polarity   domain.Polarity
	qualifiers string
}

// canonicalClaimKeyOf derives the canonical key for one atom.
func canonicalClaimKeyOf(atom domain.Atom) canonicalClaimKey {
	return canonicalClaimKey{
		subject:    canonicalSubject(atom.Claim.Subject),
		predicate:  canonicalName(atom.Claim.Predicate),
		object:     canonicalObject(atom.Claim.Object),
		polarity:   atom.Claim.Polarity,
		qualifiers: qualifiersJSON(atom.Claim.Qualifiers),
	}
}

// canonicalSubject keys a subject by entity ID when present, otherwise by
// normalized name.
func canonicalSubject(subject domain.EntityRef) string {
	if id := strings.TrimSpace(subject.ID); id != "" {
		return "id:" + id
	}
	return "name:" + canonicalName(subject.Name)
}

// canonicalObject keys an object by entity ID when present, otherwise by
// normalized literal.
func canonicalObject(object domain.ClaimObject) string {
	if object.IsEntity() {
		return "id:" + strings.TrimSpace(object.Entity.ID)
	}
	return "literal:" + canonicalName(object.Literal)
}

// canonicalName trims, collapses internal whitespace, and lowercases a name or
// literal so canonical keys are stable across formatting differences.
func canonicalName(value string) string {
	return strings.ToLower(strings.Join(strings.Fields(value), " "))
}

// contradictsAtom reports whether a multi-cardinality commit should link to an
// existing active atom: same canonical subject, predicate, and object, opposite
// polarity, and overlapping validity windows. Device qualifiers do not change
// the contradiction relation.
func contradictsAtom(next, existing domain.Atom) bool {
	nextKey := canonicalClaimKeyOf(next)
	existingKey := canonicalClaimKeyOf(existing)
	if nextKey.subject != existingKey.subject ||
		nextKey.predicate != existingKey.predicate ||
		nextKey.object != existingKey.object {
		return false
	}
	if nextKey.polarity == existingKey.polarity {
		return false
	}
	return validityWindowsOverlap(next, existing)
}

// validityWindowsOverlap reports whether two half-open validity windows
// intersect. A nil ValidTo means the window is open-ended.
func validityWindowsOverlap(a, b domain.Atom) bool {
	aStart := a.EffectiveValidFrom().UnixMicro()
	bStart := b.EffectiveValidFrom().UnixMicro()
	if a.ValidTo != nil && bStart >= a.ValidTo.UnixMicro() {
		return false
	}
	if b.ValidTo != nil && aStart >= b.ValidTo.UnixMicro() {
		return false
	}
	return true
}
