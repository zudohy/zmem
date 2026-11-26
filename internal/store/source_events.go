package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"zmem/internal/domain"
)

// ErrSourceEventNotFound reports a missing source_events row.
var ErrSourceEventNotFound = errors.New("store: source event not found")

// storedSourceEventColumns is the column order scanStoredSourceEvent expects.
const storedSourceEventColumns = `
    id, namespace_id, COALESCE(agent_id, ''), type, content, content_hash,
    COALESCE(idempotency_key, ''), trust, occurred_at, recorded_at, metadata,
    redaction_report, session_id, run_id, parent_event_id, bytes,
    body, body_bytes, body_truncated, body_expired, body_sha256`

// ScrubEventContents blanks the content of message events older than before
// whose evidence chain no longer needs them (F5). Rows, content hashes, and
// audit events stay intact — only the payload goes, and never for an event
// that an active atom still points at.
func (s *Store) ScrubEventContents(ctx context.Context, before time.Time) (int64, error) {
	if s == nil || s.db == nil {
		return 0, fmt.Errorf("store: store is not open")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	var affected int64
	err := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx,
			`UPDATE source_events
			    SET content = ''
			  WHERE type = 'message'
			    AND recorded_at < ?
			    AND content != ''
			    AND NOT EXISTS (
			        SELECT 1 FROM memory_atoms
			         WHERE memory_atoms.source_event_id = source_events.id
			           AND memory_atoms.status = 'active'
			    )`,
			before.UTC().UnixMicro())
		if err != nil {
			return fmt.Errorf("store: scrub event contents: %w", err)
		}
		var rowsErr error
		affected, rowsErr = res.RowsAffected()
		return rowsErr
	})
	if err != nil {
		return 0, err
	}
	return affected, nil
}

// GetSourceEvent loads one immutable source event by id, including its redacted
// content, trust, timestamps, metadata, and redaction report. A missing row
// reports ErrSourceEventNotFound.
func (s *Store) GetSourceEvent(ctx context.Context, id string) (domain.SourceEvent, error) {
	if s == nil || s.db == nil {
		return domain.SourceEvent{}, fmt.Errorf("store: store is not open")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if strings.TrimSpace(id) == "" {
		return domain.SourceEvent{}, fmt.Errorf("%w: source_event.id", domain.ErrMissingID)
	}

	row := s.db.QueryRowContext(ctx,
		`SELECT`+storedSourceEventColumns+` FROM source_events WHERE id = ?`, id)
	event, err := scanStoredSourceEvent(row)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.SourceEvent{}, fmt.Errorf("%w: %s", ErrSourceEventNotFound, id)
	}
	if err != nil {
		return domain.SourceEvent{}, fmt.Errorf("store: get source event %s: %w", id, err)
	}
	return event, nil
}

// scanStoredSourceEvent maps one source_events row into the domain value.
func scanStoredSourceEvent(row rowScanner) (domain.SourceEvent, error) {
	var (
		event                    domain.SourceEvent
		agentID                  string
		sourceType, trust        string
		idempotencyKey           string
		occurredAt               sql.NullInt64
		recordedAt               int64
		metadataJSON, reportJSON string
		sessionID, runID         string
		parentEventID            string
		byteCount                int64
		body                     string
		bodyBytes, bodyTrunc     int64
		bodyExpired              int64
		bodySHA                  string
	)
	if err := row.Scan(
		&event.ID,
		&event.NamespaceID,
		&agentID,
		&sourceType,
		&event.Content,
		&event.ContentHash,
		&idempotencyKey,
		&trust,
		&occurredAt,
		&recordedAt,
		&metadataJSON,
		&reportJSON,
		&sessionID,
		&runID,
		&parentEventID,
		&byteCount,
		&body,
		&bodyBytes,
		&bodyTrunc,
		&bodyExpired,
		&bodySHA,
	); err != nil {
		return domain.SourceEvent{}, err
	}

	metadata, err := decodeStoredStringMap(metadataJSON)
	if err != nil {
		return domain.SourceEvent{}, fmt.Errorf("decode metadata: %w", err)
	}
	report, err := decodeStoredStringMap(reportJSON)
	if err != nil {
		return domain.SourceEvent{}, fmt.Errorf("decode redaction report: %w", err)
	}

	event.AgentID = agentID
	event.Type = domain.SourceType(sourceType)
	event.IdempotencyKey = idempotencyKey
	event.Trust = domain.Trust(trust)
	if occurredAt.Valid {
		converted := time.UnixMicro(occurredAt.Int64).UTC()
		event.OccurredAt = &converted
	}
	event.RecordedAt = time.UnixMicro(recordedAt).UTC()
	event.Metadata = metadata
	event.RedactionReport = report
	event.SessionID = sessionID
	event.RunID = runID
	event.ParentEventID = parentEventID
	event.Bytes = byteCount
	event.Body = body
	event.BodyBytes = bodyBytes
	event.BodyTruncated = bodyTrunc != 0
	event.BodyExpired = bodyExpired != 0
	event.BodySHA256 = bodySHA
	return event, nil
}

// decodeStoredStringMap decodes a JSON string map, normalizing an empty or null
// payload to an empty map so callers never receive nil metadata or reports.
func decodeStoredStringMap(raw string) (map[string]string, error) {
	if raw == "" {
		return map[string]string{}, nil
	}
	var values map[string]string
	if err := json.Unmarshal([]byte(raw), &values); err != nil {
		return nil, err
	}
	if values == nil {
		values = map[string]string{}
	}
	return values, nil
}
