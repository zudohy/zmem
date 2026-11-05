package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"time"

	"memory-core/internal/domain"
)

// Event log errors. Callers match these with errors.Is; validation errors from
// domain.MemoryEvent.Validate are returned unchanged so field-level matching
// keeps working.
var (
	// ErrEventNotFound reports a missing memory_events row.
	ErrEventNotFound = errors.New("store: memory event not found")
	// ErrEventConflict reports an explicit sequence that is already used by a
	// different event or that skips past the next append position.
	ErrEventConflict = errors.New("store: memory event sequence conflict")
	// ErrEventLogTruncated reports a gap in the append-only sequence, which
	// means a row was removed outside the store.
	ErrEventLogTruncated = errors.New("store: memory event log is truncated")
)

// EventLogTruncatedError carries the sequence position where replay found a
// gap and the sequence it expected to see there.
type EventLogTruncatedError struct {
	Expected int64
	Actual   int64
}

// Error implements error.
func (e *EventLogTruncatedError) Error() string {
	if e == nil {
		return ErrEventLogTruncated.Error()
	}
	return fmt.Sprintf("%s: expected seq %d, got %d", ErrEventLogTruncated, e.Expected, e.Actual)
}

// Unwrap exposes the sentinel to errors.Is.
func (e *EventLogTruncatedError) Unwrap() error { return ErrEventLogTruncated }

// EventFilter scopes ListEvents. Zero fields select every event; AfterSeq and
// Limit are applied only when positive. Results are always ordered by seq
// ascending.
type EventFilter struct {
	NamespaceID string
	AtomID      string
	Type        domain.MemoryEventType
	AfterSeq    int64
	Limit       int
}

// AtomEventState is the deterministic lifecycle state replay derives for one
// atom from its memory_events history. It never carries atom text or claim
// content: replay reconstructs bookkeeping, not source material.
type AtomEventState struct {
	AtomID        string
	NamespaceID   string
	Status        domain.Status
	Version       int
	RootID        string
	SupersededBy  string
	ValidTo       *time.Time
	FirstSeq      int64
	LastSeq       int64
	EventCount    int
	LastEventType domain.MemoryEventType
}

// ReplaySnapshot is the complete state rebuilt from the event log. Atoms are
// sorted by AtomID so callers get identical output on every replay.
type ReplaySnapshot struct {
	ThroughSeq int64
	Atoms      []AtomEventState
}

// SnapshotHook receives a deep copy of a successful replay snapshot, exactly
// once per Replay call, so a snapshot writer can persist it. Returning an error
// aborts Replay and is reported to the caller.
type SnapshotHook func(ReplaySnapshot) error

// eventSelectColumns is the column order scanEvent expects.
const eventSelectColumns = ` seq, atom_id, namespace_id, type, actor_agent, data, recorded_at`

// ListEvents returns events matching filter ordered by seq ascending. A Limit
// of zero or less means no limit.
func (s *Store) ListEvents(ctx context.Context, filter EventFilter) ([]domain.MemoryEvent, error) {
	if s == nil || s.db == nil {
		return nil, fmt.Errorf("store: store is not open")
	}
	if ctx == nil {
		ctx = context.Background()
	}

	query := `SELECT` + eventSelectColumns + ` FROM memory_events WHERE 1 = 1`
	args := make([]any, 0, 5)

	if filter.NamespaceID != "" {
		query += ` AND namespace_id = ?`
		args = append(args, filter.NamespaceID)
	}
	if filter.AtomID != "" {
		query += ` AND atom_id = ?`
		args = append(args, filter.AtomID)
	}
	if filter.Type != "" {
		query += ` AND type = ?`
		args = append(args, string(filter.Type))
	}
	if filter.AfterSeq > 0 {
		query += ` AND seq > ?`
		args = append(args, filter.AfterSeq)
	}
	query += ` ORDER BY seq ASC`
	if filter.Limit > 0 {
		query += ` LIMIT ?`
		args = append(args, filter.Limit)
	}

	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("store: list memory events: %w", err)
	}
	defer func() { _ = rows.Close() }()

	events := make([]domain.MemoryEvent, 0)
	for rows.Next() {
		event, _, err := scanEvent(rows)
		if err != nil {
			return nil, fmt.Errorf("store: list memory events: %w", err)
		}
		events = append(events, event)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: list memory events: %w", err)
	}
	return events, nil
}

// GetEvent loads one event by its sequence id. A missing sequence reports
// ErrEventNotFound.
func (s *Store) GetEvent(ctx context.Context, seq int64) (domain.MemoryEvent, error) {
	if s == nil || s.db == nil {
		return domain.MemoryEvent{}, fmt.Errorf("store: store is not open")
	}
	if ctx == nil {
		ctx = context.Background()
	}

	row := s.db.QueryRowContext(ctx, `SELECT`+eventSelectColumns+` FROM memory_events WHERE seq = ?`, seq)
	event, _, err := scanEvent(row)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.MemoryEvent{}, fmt.Errorf("%w: seq %d", ErrEventNotFound, seq)
	}
	if err != nil {
		return domain.MemoryEvent{}, fmt.Errorf("store: get memory event %d: %w", seq, err)
	}
	return event, nil
}

// AppendEvent validates and appends one event, assigning the next sequence when
// event.Seq is zero. An explicit Seq equal to max+1 inserts normally; a lower
// Seq is idempotent only when the stored row is equivalent on every persisted
// field (including the encoded data JSON), and otherwise reports
// ErrEventConflict. A Seq beyond max+1 also reports ErrEventConflict. The
// returned value is the stored event (the existing one for an idempotent call).
func (s *Store) AppendEvent(ctx context.Context, event domain.MemoryEvent) (domain.MemoryEvent, error) {
	if s == nil || s.db == nil {
		return domain.MemoryEvent{}, fmt.Errorf("store: store is not open")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := event.Validate(); err != nil {
		return domain.MemoryEvent{}, err
	}

	var stored domain.MemoryEvent
	err := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		var err error
		stored, err = appendEventTx(ctx, tx, event)
		return err
	})
	if err != nil {
		return domain.MemoryEvent{}, err
	}
	return stored, nil
}

// Replay rebuilds deterministic per-atom lifecycle state by reading every event
// ordered by seq. It is read-only: it never inserts, updates, or deletes rows.
// The sequence must start at 1 and increase by exactly one; a gap returns an
// EventLogTruncatedError carrying the expected and actual seq. After a
// successful replay, a non-nil hook is called exactly once with a deep copy of
// the snapshot.
func (s *Store) Replay(ctx context.Context, hook SnapshotHook) (ReplaySnapshot, error) {
	if s == nil || s.db == nil {
		return ReplaySnapshot{}, fmt.Errorf("store: store is not open")
	}
	if ctx == nil {
		ctx = context.Background()
	}

	events, err := s.ListEvents(ctx, EventFilter{})
	if err != nil {
		return ReplaySnapshot{}, err
	}

	states := make(map[string]*AtomEventState)
	expected := int64(1)
	for _, event := range events {
		if event.Seq != expected {
			return ReplaySnapshot{}, &EventLogTruncatedError{Expected: expected, Actual: event.Seq}
		}
		expected++

		state := states[event.AtomID]
		if state == nil {
			state = &AtomEventState{
				AtomID:      event.AtomID,
				NamespaceID: event.NamespaceID,
				FirstSeq:    event.Seq,
			}
			states[event.AtomID] = state
		}
		applyEventToState(state, event)
		state.LastSeq = event.Seq
		state.EventCount++
		state.LastEventType = event.Type
	}

	atoms := make([]AtomEventState, 0, len(states))
	for _, state := range states {
		atoms = append(atoms, *state)
	}
	sort.Slice(atoms, func(i, j int) bool { return atoms[i].AtomID < atoms[j].AtomID })

	snapshot := ReplaySnapshot{ThroughSeq: expected - 1, Atoms: atoms}
	if hook != nil {
		if err := hook(cloneReplaySnapshot(snapshot)); err != nil {
			return ReplaySnapshot{}, fmt.Errorf("store: replay snapshot hook: %w", err)
		}
	}
	return snapshot, nil
}

// appendEventTx is the single memory_events insert path. It is shared by the
// internal atom write paths (which pass Seq 0) and by AppendEvent (which may
// pass an explicit sequence for idempotent retries).
func appendEventTx(ctx context.Context, tx *sql.Tx, event domain.MemoryEvent) (domain.MemoryEvent, error) {
	if tx == nil {
		return domain.MemoryEvent{}, fmt.Errorf("store: append memory event requires an open transaction")
	}

	nextSeq, err := NextSeq(ctx, tx)
	if err != nil {
		return domain.MemoryEvent{}, err
	}
	switch {
	case event.Seq < 0:
		return domain.MemoryEvent{}, fmt.Errorf("%w: negative seq %d", ErrEventConflict, event.Seq)
	case event.Seq == 0:
		event.Seq = nextSeq
	case event.Seq < nextSeq:
		existing, rawData, err := getEventTx(ctx, tx, event.Seq)
		if err != nil {
			return domain.MemoryEvent{}, err
		}
		payload, err := eventDataJSON(event.Data)
		if err != nil {
			return domain.MemoryEvent{}, fmt.Errorf("store: encode %s event for atom %s: %w", event.Type, event.AtomID, err)
		}
		if eventEquivalent(existing, rawData, event, payload) {
			return existing, nil
		}
		return domain.MemoryEvent{}, fmt.Errorf("%w: seq %d already stores a different event", ErrEventConflict, event.Seq)
	case event.Seq > nextSeq:
		return domain.MemoryEvent{}, fmt.Errorf("%w: seq %d skips ahead of next seq %d", ErrEventConflict, event.Seq, nextSeq)
	}

	payload, err := eventDataJSON(event.Data)
	if err != nil {
		return domain.MemoryEvent{}, fmt.Errorf("store: encode %s event for atom %s: %w", event.Type, event.AtomID, err)
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO memory_events (seq, atom_id, namespace_id, type, actor_agent, data, recorded_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?)`,
		event.Seq, event.AtomID, event.NamespaceID, string(event.Type), nullString(event.ActorAgent), payload, event.RecordedAt.UnixMicro()); err != nil {
		return domain.MemoryEvent{}, fmt.Errorf("store: append %s event for atom %s: %w", event.Type, event.AtomID, err)
	}
	return event, nil
}

// getEventTx loads one event and its raw data JSON through the caller's
// transaction so an idempotent append compares the stored bytes.
func getEventTx(ctx context.Context, tx *sql.Tx, seq int64) (domain.MemoryEvent, string, error) {
	row := tx.QueryRowContext(ctx, `SELECT`+eventSelectColumns+` FROM memory_events WHERE seq = ?`, seq)
	event, rawData, err := scanEvent(row)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.MemoryEvent{}, "", fmt.Errorf("%w: seq %d", ErrEventNotFound, seq)
	}
	if err != nil {
		return domain.MemoryEvent{}, "", fmt.Errorf("store: get memory event %d: %w", seq, err)
	}
	return event, rawData, nil
}

// scanEvent maps one memory_events row into the domain value and returns the
// raw data JSON for byte-level idempotency checks.
func scanEvent(row rowScanner) (domain.MemoryEvent, string, error) {
	var (
		event      domain.MemoryEvent
		eventType  string
		actorAgent sql.NullString
		rawData    string
		recordedAt int64
	)
	if err := row.Scan(&event.Seq, &event.AtomID, &event.NamespaceID, &eventType, &actorAgent, &rawData, &recordedAt); err != nil {
		return domain.MemoryEvent{}, "", err
	}
	data, err := decodeEventData(rawData)
	if err != nil {
		return domain.MemoryEvent{}, "", fmt.Errorf("decode data for event %d: %w", event.Seq, err)
	}
	event.Type = domain.MemoryEventType(eventType)
	event.ActorAgent = actorAgent.String
	event.Data = data
	event.RecordedAt = time.UnixMicro(recordedAt).UTC()
	return event, rawData, nil
}

// decodeEventData decodes a JSON object payload and normalizes a JSON null or
// an empty payload to an empty map.
func decodeEventData(raw string) (map[string]any, error) {
	var data map[string]any
	if err := json.Unmarshal([]byte(raw), &data); err != nil {
		return nil, err
	}
	if data == nil {
		data = map[string]any{}
	}
	return data, nil
}

// eventDataJSON encodes an event payload. A nil map becomes the JSON object
// "{}" rather than "null", matching the column's object contract.
func eventDataJSON(data map[string]any) (string, error) {
	if data == nil {
		data = map[string]any{}
	}
	encoded, err := json.Marshal(data)
	if err != nil {
		return "", err
	}
	return string(encoded), nil
}

// eventEquivalent reports whether an incoming event matches a stored row on
// every persisted field. Data is compared as encoded JSON bytes.
func eventEquivalent(stored domain.MemoryEvent, storedData string, incoming domain.MemoryEvent, incomingData string) bool {
	return stored.AtomID == incoming.AtomID &&
		stored.NamespaceID == incoming.NamespaceID &&
		stored.Type == incoming.Type &&
		stored.ActorAgent == incoming.ActorAgent &&
		storedData == incomingData &&
		stored.RecordedAt.UnixMicro() == incoming.RecordedAt.UnixMicro()
}

// applyEventToState folds one event into an atom's lifecycle state. Created and
// superseded events set version, root, and validity; status transitions set the
// explicit "to" target; updated and accessed events change only the bookkeeping
// the caller records after this call.
func applyEventToState(state *AtomEventState, event domain.MemoryEvent) {
	switch event.Type {
	case domain.MemoryEventCreated:
		if version, ok := eventInt64(event.Data, "version"); ok {
			state.Version = int(version)
		}
		if rootID, ok := eventString(event.Data, "root_id"); ok && rootID != "" {
			state.RootID = rootID
		}
		state.Status = domain.StatusActive
	case domain.MemoryEventSuperseded:
		state.Status = domain.StatusSuperseded
		if supersededBy, ok := eventString(event.Data, "superseded_by"); ok {
			state.SupersededBy = supersededBy
		}
		if validTo, ok := eventInt64(event.Data, "valid_to"); ok {
			converted := time.UnixMicro(validTo).UTC()
			state.ValidTo = &converted
		}
	case domain.MemoryEventDeleted:
		state.Status = domain.StatusDeleted
	case domain.MemoryEventExpired:
		state.Status = domain.StatusExpired
	case domain.MemoryEventRestored:
		state.Status = domain.StatusActive
	case domain.MemoryEventUpdated, domain.MemoryEventAccessed:
		// Bookkeeping only: last seq, count, and last event type.
	}
	if to, ok := eventString(event.Data, "to"); ok {
		if status := domain.Status(to); status.Valid() {
			state.Status = status
		}
	}
}

// eventInt64 reads a JSON numeric payload field. JSON decoding yields float64,
// while events built in process may carry an int; both are accepted.
func eventInt64(data map[string]any, key string) (int64, bool) {
	raw, ok := data[key]
	if !ok || raw == nil {
		return 0, false
	}
	switch value := raw.(type) {
	case float64:
		return int64(value), true
	case float32:
		return int64(value), true
	case int:
		return int64(value), true
	case int8:
		return int64(value), true
	case int16:
		return int64(value), true
	case int32:
		return int64(value), true
	case int64:
		return value, true
	case uint:
		return int64(value), true
	case uint8:
		return int64(value), true
	case uint16:
		return int64(value), true
	case uint32:
		return int64(value), true
	case uint64:
		return int64(value), true
	case json.Number:
		converted, err := value.Int64()
		if err != nil {
			return 0, false
		}
		return converted, true
	default:
		return 0, false
	}
}

// eventString reads a string payload field.
func eventString(data map[string]any, key string) (string, bool) {
	raw, ok := data[key]
	if !ok {
		return "", false
	}
	value, ok := raw.(string)
	return value, ok
}

// cloneReplaySnapshot deep-copies a snapshot so a hook cannot mutate the value
// Replay returns.
func cloneReplaySnapshot(snapshot ReplaySnapshot) ReplaySnapshot {
	clone := ReplaySnapshot{
		ThroughSeq: snapshot.ThroughSeq,
		Atoms:      make([]AtomEventState, len(snapshot.Atoms)),
	}
	copy(clone.Atoms, snapshot.Atoms)
	for i := range clone.Atoms {
		if clone.Atoms[i].ValidTo != nil {
			validTo := *clone.Atoms[i].ValidTo
			clone.Atoms[i].ValidTo = &validTo
		}
	}
	return clone
}
