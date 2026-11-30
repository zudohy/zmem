package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"zmem/internal/domain"
)

// Atom store errors. Callers match these with errors.Is; the domain validation
// errors from domain.Atom.Validate are returned unchanged so field-level
// matching (domain.ErrMissingID and friends) keeps working.
var (
	// ErrAtomNotFound reports a missing atom row.
	ErrAtomNotFound = errors.New("store: atom not found")
	// ErrAtomNotActive reports a supersede attempt against a row that is not
	// the current active version.
	ErrAtomNotActive = errors.New("store: atom is not active")
	// ErrAtomStatusUnchanged reports a no-op status transition.
	ErrAtomStatusUnchanged = errors.New("store: atom already has the requested status")
	// ErrInvalidStatusTransition reports a transition this store does not own
	// (superseded is written only by SupersedeAtom).
	ErrInvalidStatusTransition = errors.New("store: invalid atom status transition")
	// ErrNamespaceMismatch reports a supersede whose new version belongs to a
	// different namespace than the row it replaces.
	ErrNamespaceMismatch = errors.New("store: atom namespace mismatch")
	// ErrFreshVersionRequired reports an InsertAtom call with version != 1.
	// Version numbers above 1 belong to SupersedeAtom, which owns the chain.
	ErrFreshVersionRequired = errors.New("store: fresh atom insert must use version 1")
	// ErrDuplicateAtom reports a collision with the active content-hash unique
	// index in the same namespace.
	ErrDuplicateAtom = errors.New("store: duplicate active atom content hash")
	// ErrSingleSlotConflict reports a collision with the active single-slot
	// unique index in the same namespace.
	ErrSingleSlotConflict = errors.New("store: active atom already occupies this single-cardinality slot")
)

// AtomFilter scopes ListAtoms. A zero value lists active atoms across every
// namespace. IncludeInactive is required before superseded, deleted, expired,
// or candidate rows can be returned; the validity window is evaluated in SQL.
type AtomFilter struct {
	NamespaceID     string
	OwnerAgent      string
	Status          domain.Status
	Visibility      domain.Visibility
	ValidAt         *time.Time
	IncludeInactive bool
	Limit           int
}

// atomSelectColumns is the column order scanAtom expects. updated_at is
// bookkeeping only and not part of the domain value.
const atomSelectColumns = `
    id, root_id, version, namespace_id, owner_agent, visibility, kind, text,
    subject_entity_id, subject_name, predicate,
    object_entity_id, object_literal, object_literal_type,
    qualifiers, polarity, source_event_id, evidence_span, evidence_start,
    evidence_end, trust, confidence, importance, status, event_time, valid_from,
    valid_to, recorded_at, expires_at, supersedes_id, superseded_by,
    last_accessed, access_count, content_hash, single_slot, fact_class,
    verified_at`

// atomInsertSQL inserts every atom column the domain carries. Timestamps are
// bound as INTEGER Unix microseconds and optional values bind NULL.
const atomInsertSQL = `
INSERT INTO memory_atoms (
    id, root_id, version, namespace_id, owner_agent, visibility, kind, text,
    subject_entity_id, subject_name, predicate,
    object_entity_id, object_literal, object_literal_type,
    qualifiers, polarity, source_event_id, evidence_span, evidence_start,
    evidence_end, trust, confidence, importance, status, event_time, valid_from,
    valid_to, recorded_at, expires_at, supersedes_id, superseded_by,
    last_accessed, access_count, content_hash, single_slot, fact_class,
    verified_at
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`

// rowScanner is satisfied by *sql.Row and *sql.Rows.
type rowScanner interface {
	Scan(dest ...any) error
}

// InsertAtom stores one new version-1 atom and appends its created event in the
// same write transaction. It normalizes derived fields, validates the atom,
// computes a content hash when one is absent, derives single_slot from the
// registered predicate cardinality, and returns the stored value.
func (s *Store) InsertAtom(ctx context.Context, atom domain.Atom) (domain.Atom, error) {
	if s == nil || s.db == nil {
		return domain.Atom{}, fmt.Errorf("store: store is not open")
	}
	if ctx == nil {
		ctx = context.Background()
	}

	atom.Normalize()
	if atom.RootID != atom.ID {
		return domain.Atom{}, fmt.Errorf("store: fresh atom insert requires root_id == id (root_id=%q id=%q)", atom.RootID, atom.ID)
	}
	if atom.Version != 1 {
		return domain.Atom{}, fmt.Errorf("%w: version=%d", ErrFreshVersionRequired, atom.Version)
	}
	if err := atom.Validate(); err != nil {
		return domain.Atom{}, err
	}
	if atom.ContentHash == "" {
		atom.ContentHash = contentHash(atom.Text)
	}

	var stored domain.Atom
	err := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		var err error
		stored, err = insertFreshAtomTx(ctx, tx, atom, true)
		return err
	})
	if err != nil {
		return domain.Atom{}, err
	}
	return stored, nil
}

// insertFreshAtomTx writes one new active atom and its created event inside the
// caller's write transaction. Callers have already normalized, validated, and
// content-hashed the atom; single_slot is derived from the predicate registry
// unless occupySlot is false, which the V5.1 cross-trust coexistence path
// uses so two active atoms may hold one logical slot as a linked conflict.
func insertFreshAtomTx(ctx context.Context, tx *sql.Tx, atom domain.Atom, occupySlot bool) (domain.Atom, error) {
	if occupySlot {
		slot, err := deriveSingleSlot(ctx, tx, atom)
		if err != nil {
			return domain.Atom{}, err
		}
		atom.SingleSlot = slot
	} else {
		atom.SingleSlot = ""
	}
	if err := insertAtomRow(ctx, tx, atom); err != nil {
		return domain.Atom{}, classifyAtomWriteError(err)
	}
	if atom.Status == domain.StatusActive {
		if err := indexAtomFTS(ctx, tx, atom.ID, atom.Text); err != nil {
			return domain.Atom{}, err
		}
	}
	if err := appendMemoryEvent(ctx, tx, atom.ID, atom.NamespaceID, domain.MemoryEventCreated, atom.OwnerAgent,
		map[string]any{
			"version": atom.Version,
			"root_id": atom.RootID,
		}, atom.RecordedAt); err != nil {
		return domain.Atom{}, err
	}
	return atom, nil
}

// GetAtom loads one atom by id, including inactive versions.
func (s *Store) GetAtom(ctx context.Context, id string) (domain.Atom, error) {
	if s == nil || s.db == nil {
		return domain.Atom{}, fmt.Errorf("store: store is not open")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if strings.TrimSpace(id) == "" {
		return domain.Atom{}, fmt.Errorf("%w: atom.id", domain.ErrMissingID)
	}

	row := s.db.QueryRowContext(ctx, `SELECT`+atomSelectColumns+` FROM memory_atoms WHERE id = ?`, id)
	atom, err := scanAtom(row)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.Atom{}, fmt.Errorf("%w: %s", ErrAtomNotFound, id)
	}
	if err != nil {
		return domain.Atom{}, fmt.Errorf("store: get atom %s: %w", id, err)
	}
	return atom, nil
}

// ListAtoms returns atoms matching filter. Inactive statuses are excluded
// unless IncludeInactive is set; a ValidAt filter keeps only rows whose
// validity window covers that instant and whose TTL has not passed.
func (s *Store) ListAtoms(ctx context.Context, filter AtomFilter) ([]domain.Atom, error) {
	if s == nil || s.db == nil {
		return nil, fmt.Errorf("store: store is not open")
	}
	if ctx == nil {
		ctx = context.Background()
	}

	query := `SELECT` + atomSelectColumns + ` FROM memory_atoms WHERE 1 = 1`
	args := make([]any, 0, 8)

	if !filter.IncludeInactive {
		query += ` AND status = 'active'`
	}
	if filter.NamespaceID != "" {
		query += ` AND namespace_id = ?`
		args = append(args, filter.NamespaceID)
	}
	if filter.OwnerAgent != "" {
		query += ` AND owner_agent = ?`
		args = append(args, filter.OwnerAgent)
	}
	if filter.Status != "" {
		query += ` AND status = ?`
		args = append(args, string(filter.Status))
	}
	if filter.Visibility != "" {
		query += ` AND visibility = ?`
		args = append(args, string(filter.Visibility))
	}
	if filter.ValidAt != nil {
		at := filter.ValidAt.UnixMicro()
		query += ` AND (valid_from IS NULL OR valid_from <= ?)` +
			` AND (valid_to IS NULL OR valid_to > ?)` +
			` AND (expires_at IS NULL OR expires_at > ?)`
		args = append(args, at, at, at)
	}
	// Version chains are ordered by their server-recorded fields, never by
	// client timestamps; root_id groups a chain and version orders it.
	query += ` ORDER BY recorded_at DESC, root_id ASC, version DESC`
	if filter.Limit > 0 {
		query += ` LIMIT ?`
		args = append(args, filter.Limit)
	}

	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("store: list atoms: %w", err)
	}
	defer func() { _ = rows.Close() }()

	atoms := make([]domain.Atom, 0)
	for rows.Next() {
		atom, err := scanAtom(rows)
		if err != nil {
			return nil, fmt.Errorf("store: list atoms: %w", err)
		}
		atoms = append(atoms, atom)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: list atoms: %w", err)
	}
	return atoms, nil
}

// UpdateAtomStatus moves an atom between lifecycle states without deleting the
// row. Soft delete, expiry, restore, and candidate adjudication are supported;
// moving a row to superseded is reserved for SupersedeAtom. Leaving active
// clears single_slot, restoring to active re-derives it, and every transition
// appends a matching memory event.
func (s *Store) UpdateAtomStatus(ctx context.Context, id string, status domain.Status, actor string) error {
	if s == nil || s.db == nil {
		return fmt.Errorf("store: store is not open")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if strings.TrimSpace(id) == "" {
		return fmt.Errorf("%w: atom.id", domain.ErrMissingID)
	}
	if !status.Valid() {
		return fmt.Errorf("%w: %q", domain.ErrInvalidStatus, status)
	}
	if status == domain.StatusSuperseded {
		return fmt.Errorf("%w: use SupersedeAtom to write the superseded state", ErrInvalidStatusTransition)
	}

	return s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		return updateAtomStatusTx(ctx, tx, id, status, actor)
	})
}

// updateAtomStatusTx is the transaction body behind UpdateAtomStatus and
// CommitAtomBatch. It validates the transition, moves the row without deleting
// it, clears single_slot when leaving active, re-derives it on restore, keeps
// the FTS projection in sync, and appends the matching memory event.
func updateAtomStatusTx(ctx context.Context, tx *sql.Tx, id string, status domain.Status, actor string) error {
	if tx == nil {
		return fmt.Errorf("store: update atom status requires an open transaction")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	now := time.Now().UTC()
	current, err := getAtomTx(ctx, tx, id)
	if err != nil {
		return err
	}
	if current.Status == status {
		return fmt.Errorf("%w: atom %s is already %s", ErrAtomStatusUnchanged, id, status)
	}
	if current.Status == domain.StatusSuperseded {
		return fmt.Errorf("%w: atom %s is superseded", ErrInvalidStatusTransition, id)
	}

	var slot string
	if status == domain.StatusActive {
		slot, err = deriveSingleSlot(ctx, tx, current)
		if err != nil {
			return err
		}
	}
	res, err := tx.ExecContext(ctx,
		`UPDATE memory_atoms SET status = ?, single_slot = ?, updated_at = ? WHERE id = ?`,
		string(status), nullString(slot), now.UnixMicro(), id)
	if err != nil {
		return classifyAtomWriteError(err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("store: update atom %s status: %w", id, err)
	}
	if affected != 1 {
		return fmt.Errorf("%w: %s", ErrAtomNotFound, id)
	}
	if status == domain.StatusActive {
		if err := indexAtomFTS(ctx, tx, id, current.Text); err != nil {
			return err
		}
	} else if err := unindexAtomFTS(ctx, tx, id); err != nil {
		return err
	}
	// The failure shadow is a no-op delete for regular atoms; for a failure
	// note leaving active it is the lifecycle hook that keeps failure_fts
	// from leaking retired notes (V3.3 §4).
	if status != domain.StatusActive {
		if _, err := tx.ExecContext(ctx, `DELETE FROM failure_fts WHERE note_id = ?`, id); err != nil {
			return fmt.Errorf("store: unindex failure note %s: %w", id, err)
		}
	}
	return appendMemoryEvent(ctx, tx, id, current.NamespaceID, eventTypeForStatus(status), actor,
		map[string]any{
			"from": string(current.Status),
			"to":   string(status),
		}, now)
}

// ListAtomsBySourceEvent returns every atom whose evidence points at one
// source event, ordered by id. Reextract diffs use it as the "existing"
// side of the comparison.
func (s *Store) ListAtomsBySourceEvent(ctx context.Context, eventID string) ([]domain.Atom, error) {
	if s == nil || s.db == nil {
		return nil, fmt.Errorf("store: store is not open")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	eventID = strings.TrimSpace(eventID)
	if eventID == "" {
		return nil, fmt.Errorf("%w: source event id", domain.ErrMissingID)
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT`+atomSelectColumns+` FROM memory_atoms WHERE source_event_id = ? ORDER BY id`, eventID)
	if err != nil {
		return nil, fmt.Errorf("store: list atoms by source event: %w", err)
	}
	defer func() { _ = rows.Close() }()
	return scanAtoms(rows)
}

// scanAtoms consumes an open atom row set.
func scanAtoms(rows *sql.Rows) ([]domain.Atom, error) {
	atoms := make([]domain.Atom, 0)
	for rows.Next() {
		atom, err := scanAtom(rows)
		if err != nil {
			return nil, fmt.Errorf("store: scan atom: %w", err)
		}
		atoms = append(atoms, atom)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: iterate atoms: %w", err)
	}
	return atoms, nil
}

// SupersedeAtom retires the active atom oldID and inserts next as the next
// version in one write transaction. The old row gets status='superseded',
// valid_to at the new version's effective start, superseded_by=next.ID, and a
// cleared single_slot. The new row takes root_id and version from the old
// chain, records supersedes_id, and both events are appended in order.
func (s *Store) SupersedeAtom(ctx context.Context, oldID string, next domain.Atom, actor string) (domain.Atom, error) {
	if s == nil || s.db == nil {
		return domain.Atom{}, fmt.Errorf("store: store is not open")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if strings.TrimSpace(oldID) == "" {
		return domain.Atom{}, fmt.Errorf("%w: atom.id", domain.ErrMissingID)
	}

	var stored domain.Atom
	err := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		var err error
		stored, err = supersedeAtomTx(ctx, tx, oldID, next, actor)
		return err
	})
	if err != nil {
		return domain.Atom{}, err
	}
	return stored, nil
}

// supersedeAtomTx retires the active atom oldID and inserts next as the next
// version in the caller's write transaction. It owns the version chain so
// SupersedeAtom and CommitAtom share one supersede implementation.
func supersedeAtomTx(ctx context.Context, tx *sql.Tx, oldID string, next domain.Atom, actor string) (domain.Atom, error) {
	if tx == nil {
		return domain.Atom{}, fmt.Errorf("store: supersede atom requires an open transaction")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	old, err := getAtomTx(ctx, tx, oldID)
	if err != nil {
		return domain.Atom{}, err
	}
	if old.Status != domain.StatusActive {
		return domain.Atom{}, fmt.Errorf("%w: %s is %s", ErrAtomNotActive, oldID, old.Status)
	}
	if next.NamespaceID != old.NamespaceID {
		return domain.Atom{}, fmt.Errorf("%w: old=%s next=%s", ErrNamespaceMismatch, old.NamespaceID, next.NamespaceID)
	}
	if strings.TrimSpace(next.ID) == "" {
		return domain.Atom{}, fmt.Errorf("%w: atom.id", domain.ErrMissingID)
	}
	if next.ID == old.ID {
		return domain.Atom{}, fmt.Errorf("store: superseding atom must use a new id (got %s)", next.ID)
	}

	next.RootID = old.RootID
	if next.RootID == "" {
		next.RootID = old.ID
	}
	next.Version = old.Version + 1
	next.SupersedesID = old.ID
	next.Status = domain.StatusActive
	next.Normalize()
	if err := next.Validate(); err != nil {
		return domain.Atom{}, err
	}
	if next.ContentHash == "" {
		next.ContentHash = contentHash(next.Text)
	}

	slot, err := deriveSingleSlot(ctx, tx, next)
	if err != nil {
		return domain.Atom{}, err
	}
	next.SingleSlot = slot

	validTo := next.EffectiveValidFrom().UnixMicro()
	// Retire the old row before the new active row lands: both partial
	// unique indexes (content hash and single slot) only cover active rows,
	// and superseded_by cannot point at next until next exists.
	res, err := tx.ExecContext(ctx,
		`UPDATE memory_atoms
		    SET status = 'superseded', single_slot = NULL, updated_at = ?
		  WHERE id = ? AND status = 'active'`,
		next.RecordedAt.UnixMicro(), old.ID)
	if err != nil {
		return domain.Atom{}, classifyAtomWriteError(err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return domain.Atom{}, fmt.Errorf("store: supersede atom %s: %w", oldID, err)
	}
	if affected != 1 {
		return domain.Atom{}, fmt.Errorf("%w: %s", ErrAtomNotActive, oldID)
	}

	if err := insertAtomRow(ctx, tx, next); err != nil {
		return domain.Atom{}, classifyAtomWriteError(err)
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE memory_atoms SET valid_to = ?, superseded_by = ?, updated_at = ? WHERE id = ?`,
		validTo, next.ID, next.RecordedAt.UnixMicro(), old.ID); err != nil {
		return domain.Atom{}, classifyAtomWriteError(err)
	}
	if err := unindexAtomFTS(ctx, tx, old.ID); err != nil {
		return domain.Atom{}, err
	}
	if err := indexAtomFTS(ctx, tx, next.ID, next.Text); err != nil {
		return domain.Atom{}, err
	}
	if err := appendMemoryEvent(ctx, tx, old.ID, old.NamespaceID, domain.MemoryEventSuperseded, actor,
		map[string]any{
			"superseded_by": next.ID,
			"version":       next.Version,
			"valid_to":      validTo,
		}, next.RecordedAt); err != nil {
		return domain.Atom{}, err
	}
	if err := appendMemoryEvent(ctx, tx, next.ID, next.NamespaceID, domain.MemoryEventCreated, next.OwnerAgent,
		map[string]any{
			"version":       next.Version,
			"root_id":       next.RootID,
			"supersedes_id": old.ID,
		}, next.RecordedAt); err != nil {
		return domain.Atom{}, err
	}

	return next, nil
}

// insertAtomRow writes one fully normalized atom inside an existing write
// transaction. Callers have already validated the atom and derived
// single_slot/content_hash.
func insertAtomRow(ctx context.Context, tx *sql.Tx, atom domain.Atom) error {
	_, err := tx.ExecContext(ctx, atomInsertSQL, atomInsertArgs(atom)...)
	return err
}

// atomInsertArgs maps the domain value onto the column order in atomInsertSQL.
func atomInsertArgs(atom domain.Atom) []any {
	var (
		objectEntityID    any
		objectLiteral     any
		objectLiteralType any
	)
	if atom.Claim.Object.IsEntity() {
		objectEntityID = atom.Claim.Object.Entity.ID
	}
	if atom.Claim.Object.IsLiteral() {
		objectLiteral = atom.Claim.Object.Literal
		if atom.Claim.Object.LiteralType != "" {
			objectLiteralType = string(atom.Claim.Object.LiteralType)
		}
	}

	return []any{
		atom.ID,
		atom.RootID,
		atom.Version,
		atom.NamespaceID,
		nullString(atom.OwnerAgent),
		string(atom.Visibility),
		string(atom.Kind),
		atom.Text,
		nullString(atom.Claim.Subject.ID),
		atom.Claim.Subject.Name,
		atom.Claim.Predicate,
		objectEntityID,
		objectLiteral,
		objectLiteralType,
		qualifiersJSON(atom.Claim.Qualifiers),
		string(atom.Claim.Polarity),
		nullString(atom.Evidence.SourceEventID),
		atom.Evidence.Span,
		atom.Evidence.Start,
		atom.Evidence.End,
		string(atom.Trust),
		atom.Confidence,
		atom.Importance,
		string(atom.Status),
		timePtrMicros(atom.EventTime),
		timePtrMicros(atom.ValidFrom),
		timePtrMicros(atom.ValidTo),
		atom.RecordedAt.UnixMicro(),
		timePtrMicros(atom.ExpiresAt),
		nullString(atom.SupersedesID),
		nullString(atom.SupersededBy),
		timePtrMicros(atom.LastAccessed),
		atom.AccessCount,
		atom.ContentHash,
		nullString(atom.SingleSlot),
		string(atom.FactClass),
		timePtrMicros(atom.VerifiedAt),
	}
}

// scanAtom maps one memory_atoms row into the domain value. Entity names and
// literal types are schema columns; entity type is not persisted in v1, so an
// entity reference comes back with its ID and (for subjects) Name only.
func scanAtom(row rowScanner) (domain.Atom, error) {
	var (
		atom                                                 domain.Atom
		version                                              int
		ownerAgent                                           sql.NullString
		visibility, kind, predicate, qualifiers, polarity    string
		subjectEntityID, objectEntityID                      sql.NullString
		objectLiteral, objectLiteralType                     sql.NullString
		sourceEventID                                        sql.NullString
		trustStr, statusStr, factClass                       string
		confidence, importance                               float64
		eventTime, validFrom, validTo, recordedAt, expiresAt sql.NullInt64
		lastAccessed, verifiedAt                             sql.NullInt64
		supersedesID, supersededBy, singleSlot               sql.NullString
		accessCount                                          int64
		evidenceStart, evidenceEnd                           int
		evidenceSpan, text, subjectName, contentHash         string
		rootID, namespaceID                                  string
	)

	err := row.Scan(
		&atom.ID, &rootID, &version, &namespaceID, &ownerAgent, &visibility, &kind, &text,
		&subjectEntityID, &subjectName, &predicate,
		&objectEntityID, &objectLiteral, &objectLiteralType,
		&qualifiers, &polarity, &sourceEventID, &evidenceSpan, &evidenceStart,
		&evidenceEnd, &trustStr, &confidence, &importance, &statusStr, &eventTime, &validFrom,
		&validTo, &recordedAt, &expiresAt, &supersedesID, &supersededBy,
		&lastAccessed, &accessCount, &contentHash, &singleSlot, &factClass,
		&verifiedAt,
	)
	if err != nil {
		return domain.Atom{}, err
	}

	atom.RootID = rootID
	atom.Version = version
	atom.NamespaceID = namespaceID
	atom.OwnerAgent = ownerAgent.String
	atom.Visibility = domain.Visibility(visibility)
	atom.Kind = domain.Kind(kind)
	atom.Text = text
	if subjectEntityID.Valid {
		atom.Claim.Subject.ID = subjectEntityID.String
	}
	atom.Claim.Subject.Name = subjectName
	atom.Claim.Predicate = predicate
	if objectEntityID.Valid && objectEntityID.String != "" {
		atom.Claim.Object.Entity = &domain.EntityRef{ID: objectEntityID.String}
	}
	if objectLiteral.Valid {
		atom.Claim.Object.Literal = objectLiteral.String
		atom.Claim.Object.LiteralType = domain.LiteralType(objectLiteralType.String)
	}
	if err := json.Unmarshal([]byte(qualifiers), &atom.Claim.Qualifiers); err != nil {
		return domain.Atom{}, fmt.Errorf("decode qualifiers for atom %s: %w", atom.ID, err)
	}
	atom.Claim.Polarity = domain.Polarity(polarity)
	atom.Evidence = domain.Evidence{
		SourceEventID: sourceEventID.String,
		Span:          evidenceSpan,
		Start:         evidenceStart,
		End:           evidenceEnd,
	}
	atom.Trust = domain.Trust(trustStr)
	atom.Confidence = confidence
	atom.Importance = importance
	atom.Status = domain.Status(statusStr)
	atom.EventTime = nullableTime(eventTime)
	atom.ValidFrom = nullableTime(validFrom)
	atom.ValidTo = nullableTime(validTo)
	if recordedAt.Valid {
		atom.RecordedAt = time.UnixMicro(recordedAt.Int64).UTC()
	}
	atom.ExpiresAt = nullableTime(expiresAt)
	atom.SupersedesID = supersedesID.String
	atom.SupersededBy = supersededBy.String
	atom.LastAccessed = nullableTime(lastAccessed)
	atom.AccessCount = accessCount
	atom.ContentHash = contentHash
	atom.SingleSlot = singleSlot.String
	atom.FactClass = domain.FactClass(factClass)
	atom.VerifiedAt = nullableTime(verifiedAt)
	return atom, nil
}

// getAtomTx loads one atom through the caller's transaction so the version
// chain reads its old row under the same write lock it will update it with.
func getAtomTx(ctx context.Context, tx *sql.Tx, id string) (domain.Atom, error) {
	row := tx.QueryRowContext(ctx, `SELECT`+atomSelectColumns+` FROM memory_atoms WHERE id = ?`, id)
	atom, err := scanAtom(row)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.Atom{}, fmt.Errorf("%w: %s", ErrAtomNotFound, id)
	}
	if err != nil {
		return domain.Atom{}, fmt.Errorf("store: get atom %s: %w", id, err)
	}
	return atom, nil
}

// deriveSingleSlot returns subject_entity_id || '|' || predicate when the
// registered predicate cardinality is 'single'. Unknown predicates behave as
// 'multi', so multi-value relations leave the slot NULL.
//
// A name-only subject has no stable identity: two distinct names would both
// derive "<empty>|predicate" and the second would silently supersede the first.
// The slot is therefore left NULL whenever Subject.ID is blank, matching the
// pipeline normalizer's missing_subject_entity policy; the caller then takes the
// multi-cardinality path and never enforces a cross-subject slot.
func deriveSingleSlot(ctx context.Context, tx *sql.Tx, atom domain.Atom) (string, error) {
	if strings.TrimSpace(atom.Claim.Subject.ID) == "" {
		return "", nil
	}
	var cardinality string
	err := tx.QueryRowContext(ctx, `SELECT cardinality FROM predicates WHERE name = ?`, atom.Claim.Predicate).Scan(&cardinality)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("store: read predicate %q cardinality: %w", atom.Claim.Predicate, err)
	}
	if domain.Cardinality(cardinality) != domain.CardinalitySingle {
		return "", nil
	}
	return atom.Claim.Subject.ID + "|" + atom.Claim.Predicate, nil
}

// appendMemoryEvent inserts one audit event with the sequence NextSeq predicts
// inside the caller's write transaction. It shares appendEventTx with
// AppendEvent so every memory_events row has one insert path.
func appendMemoryEvent(ctx context.Context, tx *sql.Tx, atomID, namespaceID string, eventType domain.MemoryEventType, actor string, data map[string]any, recordedAt time.Time) error {
	_, err := appendEventTx(ctx, tx, domain.MemoryEvent{
		AtomID:      atomID,
		NamespaceID: namespaceID,
		Type:        eventType,
		ActorAgent:  actor,
		Data:        data,
		RecordedAt:  recordedAt,
	})
	return err
}

// eventTypeForStatus maps a target lifecycle status onto its audit event.
func eventTypeForStatus(status domain.Status) domain.MemoryEventType {
	switch status {
	case domain.StatusDeleted:
		return domain.MemoryEventDeleted
	case domain.StatusExpired:
		return domain.MemoryEventExpired
	case domain.StatusActive:
		return domain.MemoryEventRestored
	default:
		return domain.MemoryEventUpdated
	}
}

// classifyAtomWriteError labels the two partial unique-index collisions the
// atom store expects; every other error is returned untouched.
func classifyAtomWriteError(err error) error {
	if err == nil {
		return nil
	}
	msg := strings.ToLower(err.Error())
	switch {
	case strings.Contains(msg, "unique constraint failed: memory_atoms.namespace_id, memory_atoms.single_slot"):
		return fmt.Errorf("%w: %v", ErrSingleSlotConflict, err)
	case strings.Contains(msg, "unique constraint failed: memory_atoms.namespace_id, memory_atoms.content_hash"):
		return fmt.Errorf("%w: %v", ErrDuplicateAtom, err)
	default:
		return err
	}
}

// contentHash is SHA-256 over whitespace-normalized text, matching the active
// content-hash uniqueness rule.
func contentHash(text string) string {
	normalized := strings.Join(strings.Fields(text), " ")
	sum := sha256.Sum256([]byte(normalized))
	return hex.EncodeToString(sum[:])
}

// qualifiersJSON encodes a qualifier map; the empty map becomes the schema
// default '{}' rather than NULL.
func qualifiersJSON(qualifiers map[string]string) string {
	if len(qualifiers) == 0 {
		return "{}"
	}
	encoded, err := json.Marshal(qualifiers)
	if err != nil {
		return "{}"
	}
	return string(encoded)
}

// nullString binds an empty string as SQL NULL.
func nullString(value string) any {
	if value == "" {
		return nil
	}
	return value
}

// timePtrMicros binds a nil timestamp as SQL NULL and a non-nil timestamp as
// INTEGER Unix microseconds.
func timePtrMicros(value *time.Time) any {
	if value == nil {
		return nil
	}
	return value.UnixMicro()
}

// nullableTime converts a nullable INTEGER Unix-microsecond column back into a
// UTC time pointer.
func nullableTime(value sql.NullInt64) *time.Time {
	if !value.Valid {
		return nil
	}
	converted := time.UnixMicro(value.Int64).UTC()
	return &converted
}
