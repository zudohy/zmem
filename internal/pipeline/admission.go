// Package pipeline implements source-event admission: content validation,
// secret redaction, idempotent persistence, and content hashing before any
// extraction stage runs.
package pipeline

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"zmem/internal/domain"
	"zmem/internal/store"
)

// Default admission bounds. A source event must carry at least this many runes
// of meaningful content and at most the upper bound; callers can override both
// on Admission.
const (
	// DefaultMinRunes is the default minimum content length after trimming.
	DefaultMinRunes = 3
	// DefaultMaxRunes is the default maximum content length after trimming.
	DefaultMaxRunes = 100000
)

// Admission sentinels. Every failure class is matchable with errors.Is. Error
// messages intentionally contain no content or secret values.
var (
	// ErrBlankContent reports content that is empty or only whitespace.
	ErrBlankContent = errors.New("pipeline: source event content is blank")
	// ErrTooShort reports content below Admission.MinRunes after trimming.
	ErrTooShort = errors.New("pipeline: source event content is too short")
	// ErrTooLong reports content above Admission.MaxRunes after trimming.
	ErrTooLong = errors.New("pipeline: source event content is too long")
	// ErrNoiseContent reports content with no letters or digits.
	ErrNoiseContent = errors.New("pipeline: source event content has no meaningful characters")
	// ErrInvalidSourceType reports a source type outside the domain enum.
	ErrInvalidSourceType = errors.New("pipeline: invalid source event type")
	// ErrInvalidNamespace reports a missing namespace, either empty or absent
	// from the namespaces table.
	ErrInvalidNamespace = errors.New("pipeline: invalid namespace")
)

// SourceEventInput is the caller-supplied source event. ID and OccurredAt are
// optional; Type defaults to message; empty IdempotencyKey always inserts.
type SourceEventInput struct {
	ID             string
	NamespaceID    string
	AgentID        string
	Type           domain.SourceType
	Content        string
	IdempotencyKey string
	OccurredAt     *time.Time
	Metadata       map[string]string
	SessionID      string
	RunID          string
	ParentEventID  string
	// Trust defaults from Type: tool -> tool, import -> external, else user.
	Trust domain.Trust
	// Body is the bounded tool-result payload; it is redacted and truncated here.
	Body string
}

// Admission validates, redacts, and persists source events. The zero value is
// not usable until Store is set; MinRunes and MaxRunes default to 3 and 100000,
// Redactor defaults to NewRedactor, and Now defaults to time.Now.
type Admission struct {
	Store    *store.Store
	Redactor *Redactor
	MinRunes int
	MaxRunes int
	Now      func() time.Time
}

// sourceEventInsertSQL writes every column this package owns. idempotency_key,
// agent_id, and occurred_at bind NULL when absent so the schema's partial
// uniqueness (and its NULL semantics) stay intact.
const sourceEventInsertSQL = `
INSERT INTO source_events (
    id, namespace_id, agent_id, type, content, content_hash,
    idempotency_key, trust, occurred_at, recorded_at, metadata, redaction_report,
    session_id, run_id, parent_event_id, bytes, body, body_bytes, body_truncated, body_sha256
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`

// sourceEventSelectColumns is the column order scanSourceEvent expects.
const sourceEventSelectColumns = `
    id, namespace_id, COALESCE(agent_id, ''), type, content, content_hash,
    COALESCE(idempotency_key, ''), trust, occurred_at, recorded_at, metadata,
    redaction_report, session_id, run_id, parent_event_id, bytes,
    body, body_bytes, body_truncated, body_sha256`

// rowScanner is satisfied by *sql.Row.
type rowScanner interface {
	Scan(dest ...any) error
}

// Ingest validates input, redacts content and every metadata value, and stores
// the event in one Store.WithWriteTx transaction. It returns created=true for a
// new row. When input.IdempotencyKey is non-empty and the (namespace, key) pair
// already exists, Ingest returns the stored event with created=false and writes
// nothing, even if the new content differs. Empty keys are stored as NULL and
// always insert.
//
// Admitted content is always trust=user. ContentHash is the lowercase hex
// SHA-256 of the redacted content. RecordedAt is Now() in UTC; OccurredAt is
// preserved.
// truncateContentRunes keeps the head and tail of an over-long event under
// the rune cap, mirroring the result-body truncation so both capture paths
// behave the same way. It returns the truncated text and the removed count.
func truncateContentRunes(content string, limit int) (string, int) {
	runes := []rune(content)
	if len(runes) <= limit {
		return content, 0
	}
	marker := fmt.Sprintf("\n[... truncated %d runes ...]\n", len(runes)-limit)
	markerRunes := []rune(marker)
	keep := limit - len(markerRunes)
	if keep < 1 {
		keep = 1
	}
	head := keep / 2
	tail := keep - head
	return string(runes[:head]) + marker + string(runes[len(runes)-tail:]), len(runes) - keep
}

func (a *Admission) Ingest(ctx context.Context, input SourceEventInput) (domain.SourceEvent, bool, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if a == nil || a.Store == nil {
		return domain.SourceEvent{}, false, fmt.Errorf("pipeline: store is not open")
	}

	minRunes, maxRunes := a.limits()
	trimmed := strings.TrimSpace(input.Content)
	if trimmed == "" {
		return domain.SourceEvent{}, false, ErrBlankContent
	}
	contentRunes := utf8.RuneCountInString(trimmed)
	if contentRunes < minRunes {
		return domain.SourceEvent{}, false, fmt.Errorf("%w: got %d runes, minimum %d", ErrTooShort, contentRunes, minRunes)
	}
	truncatedRunes := 0
	if contentRunes > maxRunes {
		// F3: store an over-long event truncated instead of rejecting it, so
		// a long prompt keeps its capture even when only its ends matter.
		var removed int
		trimmed, removed = truncateContentRunes(trimmed, maxRunes)
		truncatedRunes = removed
		contentRunes = utf8.RuneCountInString(trimmed)
	}
	if !hasMeaningfulRune(trimmed) {
		return domain.SourceEvent{}, false, ErrNoiseContent
	}

	sourceType := input.Type
	if sourceType == "" {
		sourceType = domain.SourceMessage
	}
	if !sourceType.Valid() {
		return domain.SourceEvent{}, false, fmt.Errorf("%w: %q", ErrInvalidSourceType, sourceType)
	}

	namespaceID := strings.TrimSpace(input.NamespaceID)
	if namespaceID == "" {
		return domain.SourceEvent{}, false, fmt.Errorf("%w: namespace is empty", ErrInvalidNamespace)
	}
	agentID := strings.TrimSpace(input.AgentID)
	sessionID := strings.TrimSpace(input.SessionID)
	if sessionID == "" {
		sessionID = strings.TrimSpace(input.Metadata["session_id"])
	}
	idempotencyKey := strings.TrimSpace(input.IdempotencyKey)

	id := strings.TrimSpace(input.ID)
	if id == "" {
		generated, err := newSourceEventID()
		if err != nil {
			return domain.SourceEvent{}, false, err
		}
		id = generated
	}

	var occurredAt *time.Time
	if input.OccurredAt != nil {
		preserved := *input.OccurredAt
		occurredAt = &preserved
	}

	redactor := a.Redactor
	if redactor == nil {
		redactor = NewRedactor()
	}
	clock := time.Now
	if a.Now != nil {
		clock = a.Now
	}
	recordedAt := clock().UTC()
	if occurredAt == nil {
		fallback := recordedAt
		occurredAt = &fallback
	}

	var (
		stored  domain.SourceEvent
		created bool
	)
	err := a.Store.WithWriteTx(ctx, func(tx *sql.Tx) error {
		if idempotencyKey != "" {
			existing, err := getSourceEventByKeyTx(ctx, tx, namespaceID, idempotencyKey)
			switch {
			case err == nil:
				stored = existing
				created = false
				return nil
			case errors.Is(err, sql.ErrNoRows):
				// Fall through to the namespace check and insert.
			default:
				return fmt.Errorf("pipeline: read idempotent source event: %w", err)
			}
		}

		var exists int
		if err := tx.QueryRowContext(ctx,
			`SELECT 1 FROM namespaces WHERE id = ?`, namespaceID).Scan(&exists); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return fmt.Errorf("%w: %s", ErrInvalidNamespace, namespaceID)
			}
			return fmt.Errorf("pipeline: check namespace: %w", err)
		}

		redactedContent, report := redactor.Redact(trimmed)
		metadata := make(map[string]string, len(input.Metadata))
		for key, value := range input.Metadata {
			redactedValue, valueReport := redactor.Redact(value)
			metadata[key] = redactedValue
			mergeCounts(report, valueReport)
		}
		if truncatedRunes > 0 {
			metadata["content_truncated"] = "1"
			report["truncated_runes"] = strconv.Itoa(truncatedRunes)
		}
		finalizeReport(report)

		metadataJSON, err := json.Marshal(metadata)
		if err != nil {
			return fmt.Errorf("pipeline: encode metadata: %w", err)
		}
		reportJSON, err := json.Marshal(report)
		if err != nil {
			return fmt.Errorf("pipeline: encode redaction report: %w", err)
		}

		redactedBody, bodyReport := redactor.Redact(input.Body)
		mergeCounts(report, bodyReport)
		bodyText, bodyWasTruncated := truncateHeadTail(redactedBody, bodyLimitBytes(input.Metadata))
		bodyDigest := sha256.Sum256([]byte(redactedBody))

		hash := sha256.Sum256([]byte(redactedContent))
		trust := input.Trust
		if trust == "" {
			trust = defaultTrustForType(sourceType)
		}
		if !trust.Valid() {
			return fmt.Errorf("%w: %q", domain.ErrInvalidTrust, trust)
		}
		event := domain.SourceEvent{
			ID:              id,
			NamespaceID:     namespaceID,
			AgentID:         agentID,
			Type:            sourceType,
			Content:         redactedContent,
			ContentHash:     hex.EncodeToString(hash[:]),
			IdempotencyKey:  idempotencyKey,
			Trust:           trust,
			SessionID:       sessionID,
			RunID:           strings.TrimSpace(input.RunID),
			ParentEventID:   strings.TrimSpace(input.ParentEventID),
			Bytes:           int64(len(redactedContent)),
			Body:            bodyText,
			BodyBytes:       int64(len([]byte(redactedBody))),
			BodyTruncated:   bodyWasTruncated,
			BodySHA256:      hex.EncodeToString(bodyDigest[:]),
			OccurredAt:      occurredAt,
			RecordedAt:      recordedAt,
			Metadata:        metadata,
			RedactionReport: report,
		}
		if err := event.Validate(); err != nil {
			return err
		}

		if _, err := tx.ExecContext(ctx, sourceEventInsertSQL,
			event.ID,
			event.NamespaceID,
			nullIfEmpty(event.AgentID),
			string(event.Type),
			event.Content,
			event.ContentHash,
			nullIfEmpty(event.IdempotencyKey),
			string(event.Trust),
			timeToMicros(event.OccurredAt),
			event.RecordedAt.UnixMicro(),
			string(metadataJSON),
			string(reportJSON),
			event.SessionID,
			event.RunID,
			event.ParentEventID,
			event.Bytes,
			event.Body,
			event.BodyBytes,
			boolInt(event.BodyTruncated),
			event.BodySHA256,
		); err != nil {
			return fmt.Errorf("pipeline: insert source event: %w", err)
		}

		stored, err = getSourceEventByIDTx(ctx, tx, event.ID)
		if err != nil {
			return fmt.Errorf("pipeline: read stored source event: %w", err)
		}
		created = true
		return nil
	})
	if err != nil {
		return domain.SourceEvent{}, false, err
	}
	return stored, created, nil
}

// bodyLimitBytes keeps successful output small and gives failures room for a
// stack trace. Truncation itself happens after redaction.
func bodyLimitBytes(metadata map[string]string) int {
	if strings.TrimSpace(metadata["status"]) == "error" || strings.TrimSpace(metadata["error"]) != "" {
		return 32 * 1024
	}
	return 8 * 1024
}

// truncateHeadTail keeps the head and the tail, marking the gap. Trailing lines
// usually carry the failure, so dropping only the head would lose the point.
func truncateHeadTail(text string, limit int) (string, bool) {
	runes := []rune(text)
	if limit <= 0 || len(runes) <= limit {
		return text, false
	}
	marker := fmt.Sprintf("\n[... truncated %d bytes ...]\n", len([]byte(text))-limit)
	keep := limit - len([]rune(marker))
	if keep < 1 {
		keep = 1
	}
	head := keep / 2
	tail := keep - head
	return string(runes[:head]) + marker + string(runes[len(runes)-tail:]), true
}

// boolInt renders a bool the way SQLite expects it.
func boolInt(value bool) int64 {
	if value {
		return 1
	}
	return 0
}

// defaultTrustForType maps a source type onto the trust level it implies.
func defaultTrustForType(t domain.SourceType) domain.Trust {
	switch t {
	case domain.SourceTool:
		return domain.TrustTool
	case domain.SourceImport:
		return domain.TrustExternal
	default:
		return domain.TrustUser
	}
}

// limits resolves the configured content bounds with their zero-value defaults.
func (a *Admission) limits() (int, int) {
	minRunes, maxRunes := DefaultMinRunes, DefaultMaxRunes
	if a.MinRunes > 0 {
		minRunes = a.MinRunes
	}
	if a.MaxRunes > 0 {
		maxRunes = a.MaxRunes
	}
	return minRunes, maxRunes
}

// hasMeaningfulRune reports whether s contains at least one letter or number.
// Whitespace, punctuation, symbols, and emoji alone are noise.
func hasMeaningfulRune(s string) bool {
	for _, r := range s {
		if unicode.IsLetter(r) || unicode.IsNumber(r) {
			return true
		}
	}
	return false
}

// newSourceEventID returns 128 random bits as lowercase hex.
func newSourceEventID() (string, error) {
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", fmt.Errorf("pipeline: generate source event id: %w", err)
	}
	return hex.EncodeToString(raw[:]), nil
}

// getSourceEventByIDTx loads one stored event through the caller's write
// transaction.
func getSourceEventByIDTx(ctx context.Context, tx *sql.Tx, id string) (domain.SourceEvent, error) {
	row := tx.QueryRowContext(ctx,
		`SELECT`+sourceEventSelectColumns+` FROM source_events WHERE id = ?`, id)
	return scanSourceEvent(row)
}

// getSourceEventByKeyTx loads the unique event for a non-empty (namespace, key)
// pair. A missing row is sql.ErrNoRows so the caller can insert.
func getSourceEventByKeyTx(ctx context.Context, tx *sql.Tx, namespaceID, key string) (domain.SourceEvent, error) {
	row := tx.QueryRowContext(ctx,
		`SELECT`+sourceEventSelectColumns+`
		   FROM source_events
		  WHERE namespace_id = ? AND idempotency_key = ?`, namespaceID, key)
	return scanSourceEvent(row)
}

// scanSourceEvent maps one source_events row into the domain value.
func scanSourceEvent(row rowScanner) (domain.SourceEvent, error) {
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
		body                     string
		bodyBytes, bodyTrunc     int64
		bodySHA                  string
		byteCount                int64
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
		&bodySHA,
	); err != nil {
		return domain.SourceEvent{}, err
	}

	metadata, err := decodeStringMap(metadataJSON)
	if err != nil {
		return domain.SourceEvent{}, fmt.Errorf("pipeline: decode metadata: %w", err)
	}
	report, err := decodeStringMap(reportJSON)
	if err != nil {
		return domain.SourceEvent{}, fmt.Errorf("pipeline: decode redaction report: %w", err)
	}

	event.AgentID = agentID
	event.Type = domain.SourceType(sourceType)
	event.IdempotencyKey = idempotencyKey
	event.Trust = domain.Trust(trust)
	event.SessionID = sessionID
	event.RunID = runID
	event.ParentEventID = parentEventID
	event.Bytes = byteCount
	event.Body = body
	event.BodyBytes = bodyBytes
	event.BodyTruncated = bodyTrunc != 0
	event.BodySHA256 = bodySHA
	if occurredAt.Valid {
		converted := time.UnixMicro(occurredAt.Int64).UTC()
		event.OccurredAt = &converted
	}
	event.RecordedAt = time.UnixMicro(recordedAt).UTC()
	event.Metadata = metadata
	event.RedactionReport = report
	return event, nil
}

// decodeStringMap decodes a JSON string map, normalizing an empty or null
// payload to an empty map so callers never receive a nil report or metadata.
func decodeStringMap(raw string) (map[string]string, error) {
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

// nullIfEmpty binds an empty string as SQL NULL.
func nullIfEmpty(value string) any {
	if value == "" {
		return nil
	}
	return value
}

// timeToMicros binds a nil time as SQL NULL and a non-nil time as INTEGER Unix
// microseconds, matching the schema convention.
func timeToMicros(value *time.Time) any {
	if value == nil {
		return nil
	}
	return value.UnixMicro()
}
