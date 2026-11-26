package pipeline

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"zmem/internal/domain"
	"zmem/internal/export"
	"zmem/internal/store"
)

// secretFixture is the shared capture used by the happy-path, persistence,
// and export checks. Every raw value is a fake credential, never a real one.
type secretFixture struct {
	content  string
	metadata map[string]string
	raw      []string
	report   map[string]string
	markers  []string
}

func newSecretFixture() secretFixture {
	openAI := "sk-proj-AbCdEf0123456789GhIjKlMnOpQrStUv"
	aws := "AKIAIOSFODNN7EXAMPLE"
	github := "ghp_1234567890abcdefghijklmnopqrstuvwxyz"
	bearer := "eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9.eyJzdWIiOiIxMjM0NTY3ODkwIn0.SflKxwRJSMeKKF2QT4fwpMeJf36POk6yJV_adQssw5c"
	apiKey := "plain-api-secret-1234567890"
	pemBody := "MIIEowIBAAKCAQEA7fakekeybody0123456789abcdefghijklmnopqrstuvwxyz"
	pem := "-----BEGIN RSA PRIVATE KEY-----\n" + pemBody + "\n-----END RSA PRIVATE KEY-----"
	custom := "CUSTOM-ABCD1234"

	content := fmt.Sprintf(
		"Deploy notes: openai=%s aws=%s github=%s\nAuthorization: Bearer %s\nconfig api_key=%s\nprivate key:\n%s\ncustom token %s",
		openAI, aws, github, bearer, apiKey, pem, custom,
	)

	return secretFixture{
		content: content,
		metadata: map[string]string{
			"openai_key":    openAI,
			"authorization": "Bearer " + bearer,
			"team":          "platform",
		},
		raw: []string{openAI, aws, github, bearer, apiKey, pem, pemBody, custom},
		report: map[string]string{
			"openai_key":     "2",
			"aws_access_key": "1",
			"github_token":   "1",
			"bearer_token":   "2",
			"api_key":        "1",
			"private_key":    "1",
			"custom_token":   "1",
			"total":          "9",
		},
		markers: []string{
			"[REDACTED:openai_key]",
			"[REDACTED:aws_access_key]",
			"[REDACTED:github_token]",
			"[REDACTED:bearer_token]",
			"[REDACTED:api_key]",
			"[REDACTED:private_key]",
			"[REDACTED:custom_token]",
		},
	}
}

type testEnv struct {
	store      *store.Store
	ctx        context.Context
	now        time.Time
	ns         string
	otherNS    string
	agent      string
	otherAgent string
}

func newTestEnv(t *testing.T) *testEnv {
	t.Helper()

	path := filepath.Join(t.TempDir(), "zmem.db")
	s, err := store.Open(path)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Errorf("close store: %v", err)
		}
	})

	e := &testEnv{
		store:      s,
		ctx:        context.Background(),
		now:        time.Date(2026, 11, 5, 12, 0, 0, 0, time.UTC),
		ns:         "ns-main",
		otherNS:    "ns-other",
		agent:      "agent-main",
		otherAgent: "agent-other",
	}

	err = s.WithWriteTx(e.ctx, func(tx *sql.Tx) error {
		now := e.now.UnixMicro()
		statements := []struct {
			query string
			args  []any
		}{
			{`INSERT INTO namespaces (id, name, created_at) VALUES (?, ?, ?)`, []any{e.ns, e.ns, now}},
			{`INSERT INTO namespaces (id, name, created_at) VALUES (?, ?, ?)`, []any{e.otherNS, e.otherNS, now}},
			{`INSERT INTO agents (id, namespace_id, name, created_at) VALUES (?, ?, ?, ?)`, []any{e.agent, e.ns, e.agent, now}},
			{`INSERT INTO agents (id, namespace_id, name, created_at) VALUES (?, ?, ?, ?)`, []any{e.otherAgent, e.otherNS, e.otherAgent, now}},
		}
		for i, statement := range statements {
			if _, err := tx.ExecContext(e.ctx, statement.query, statement.args...); err != nil {
				return fmt.Errorf("seed statement %d: %w", i+1, err)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("seed namespaces and agents: %v", err)
	}
	return e
}

// admission returns an Admission with a default Redactor plus the configurable
// custom pattern used by the fixture.
func (e *testEnv) admission(t *testing.T) *Admission {
	t.Helper()
	r := NewRedactor()
	r.AddPattern("custom_token", regexp.MustCompile(`\bCUSTOM-[A-Z0-9]{8}\b`), "")
	return &Admission{
		Store:    e.store,
		Redactor: r,
		Now:      func() time.Time { return e.now },
	}
}

const rawSourceEventSelect = `
    SELECT id, namespace_id, COALESCE(agent_id, ''), type, content, content_hash,
           COALESCE(idempotency_key, ''), trust, occurred_at, recorded_at, metadata,
           redaction_report
      FROM source_events`

type rawSourceEvent struct {
	ID              string
	NamespaceID     string
	AgentID         string
	Type            string
	Content         string
	ContentHash     string
	IdempotencyKey  string
	Trust           string
	OccurredAt      sql.NullInt64
	RecordedAt      int64
	Metadata        string
	RedactionReport string
}

func (e *testEnv) rawByID(t *testing.T, id string) rawSourceEvent {
	t.Helper()
	var raw rawSourceEvent
	err := e.store.WithWriteTx(e.ctx, func(tx *sql.Tx) error {
		return tx.QueryRowContext(e.ctx, rawSourceEventSelect+` WHERE id = ?`, id).Scan(
			&raw.ID,
			&raw.NamespaceID,
			&raw.AgentID,
			&raw.Type,
			&raw.Content,
			&raw.ContentHash,
			&raw.IdempotencyKey,
			&raw.Trust,
			&raw.OccurredAt,
			&raw.RecordedAt,
			&raw.Metadata,
			&raw.RedactionReport,
		)
	})
	if err != nil {
		t.Fatalf("read source event %s: %v", id, err)
	}
	return raw
}

func (e *testEnv) count(t *testing.T, query string, args ...any) int {
	t.Helper()
	var count int
	err := e.store.WithWriteTx(e.ctx, func(tx *sql.Tx) error {
		return tx.QueryRowContext(e.ctx, query, args...).Scan(&count)
	})
	if err != nil {
		t.Fatalf("count query: %v", err)
	}
	return count
}

func (e *testEnv) ftsMatches(t *testing.T, query string) []string {
	t.Helper()
	ids := make([]string, 0, 1)
	err := e.store.WithWriteTx(e.ctx, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(e.ctx,
			`SELECT memory_id FROM memory_fts WHERE memory_fts MATCH ?`, query)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				return err
			}
			ids = append(ids, id)
		}
		return rows.Err()
	})
	if err != nil {
		t.Fatalf("fts match %q: %v", query, err)
	}
	return ids
}

func TestAdmissionRedactionIdempotency(t *testing.T) {
	t.Run("normal capture", func(t *testing.T) {
		env := newTestEnv(t)
		admission := env.admission(t)
		fixture := newSecretFixture()
		occurred := time.Date(2026, 11, 4, 9, 30, 0, 0, time.UTC)

		event, created, err := admission.Ingest(env.ctx, SourceEventInput{
			NamespaceID:    env.ns,
			AgentID:        env.agent,
			Content:        fixture.content,
			IdempotencyKey: "normal-key",
			OccurredAt:     &occurred,
			Metadata:       fixture.metadata,
		})
		if err != nil {
			t.Fatalf("Ingest: %v", err)
		}
		if !created {
			t.Fatal("created = false, want true")
		}
		if event.ID == "" {
			t.Fatal("event ID is empty")
		}
		if event.Type != domain.SourceMessage {
			t.Errorf("type = %q, want %q", event.Type, domain.SourceMessage)
		}
		if event.Trust != domain.TrustUser {
			t.Errorf("trust = %q, want %q", event.Trust, domain.TrustUser)
		}
		if event.NamespaceID != env.ns || event.AgentID != env.agent {
			t.Errorf("namespace/agent = %q/%q, want %q/%q", event.NamespaceID, event.AgentID, env.ns, env.agent)
		}
		if event.IdempotencyKey != "normal-key" {
			t.Errorf("idempotency key = %q, want normal-key", event.IdempotencyKey)
		}
		if !event.RecordedAt.Equal(env.now) {
			t.Errorf("recorded_at = %s, want %s", event.RecordedAt, env.now)
		}
		if event.OccurredAt == nil || !event.OccurredAt.Equal(occurred) {
			t.Errorf("occurred_at = %v, want %s", event.OccurredAt, occurred)
		}

		assertNoSecrets(t, "returned content", event.Content, fixture.raw)
		assertMarkers(t, "returned content", event.Content, fixture.markers)
		if !reflect.DeepEqual(event.Metadata, map[string]string{
			"openai_key":    "[REDACTED:openai_key]",
			"authorization": "[REDACTED:bearer_token]",
			"team":          "platform",
		}) {
			t.Errorf("metadata = %v, want redacted values only", event.Metadata)
		}
		for key, value := range event.Metadata {
			assertNoSecrets(t, "metadata "+key, value, fixture.raw)
		}

		if !reflect.DeepEqual(event.RedactionReport, fixture.report) {
			t.Errorf("redaction report = %v, want %v", event.RedactionReport, fixture.report)
		}
		for name, value := range event.RedactionReport {
			assertNoSecrets(t, "report name", name, fixture.raw)
			assertNoSecrets(t, "report value", value, fixture.raw)
		}

		hash := sha256.Sum256([]byte(event.Content))
		if want := hex.EncodeToString(hash[:]); event.ContentHash != want {
			t.Errorf("content_hash = %s, want %s", event.ContentHash, want)
		}

		raw := env.rawByID(t, event.ID)
		if raw.Content != event.Content {
			t.Error("stored content does not match the returned redacted content")
		}
		if raw.ContentHash != event.ContentHash {
			t.Errorf("stored content_hash = %s, want %s", raw.ContentHash, event.ContentHash)
		}
		if raw.Type != string(domain.SourceMessage) {
			t.Errorf("stored type = %q, want message", raw.Type)
		}
		if raw.Trust != string(domain.TrustUser) {
			t.Errorf("stored trust = %q, want user", raw.Trust)
		}
		if raw.IdempotencyKey != "normal-key" {
			t.Errorf("stored idempotency_key = %q, want normal-key", raw.IdempotencyKey)
		}
		if raw.RecordedAt != env.now.UnixMicro() {
			t.Errorf("stored recorded_at = %d, want %d", raw.RecordedAt, env.now.UnixMicro())
		}
		if !raw.OccurredAt.Valid || raw.OccurredAt.Int64 != occurred.UnixMicro() {
			t.Errorf("stored occurred_at = %v, want %d", raw.OccurredAt, occurred.UnixMicro())
		}
		if got := decodeJSONMap(t, "stored metadata", raw.Metadata); !reflect.DeepEqual(got, event.Metadata) {
			t.Errorf("stored metadata = %v, want %v", got, event.Metadata)
		}
		if got := decodeJSONMap(t, "stored redaction report", raw.RedactionReport); !reflect.DeepEqual(got, event.RedactionReport) {
			t.Errorf("stored redaction report = %v, want %v", got, event.RedactionReport)
		}
	})

	t.Run("duplicate key", func(t *testing.T) {
		env := newTestEnv(t)
		admission := env.admission(t)

		first, created, err := admission.Ingest(env.ctx, SourceEventInput{
			NamespaceID:    env.ns,
			AgentID:        env.agent,
			Content:        "the first remembered detail for the project",
			IdempotencyKey: "dup-key",
		})
		if err != nil {
			t.Fatalf("first Ingest: %v", err)
		}
		if !created {
			t.Fatal("first created = false, want true")
		}

		second, created, err := admission.Ingest(env.ctx, SourceEventInput{
			NamespaceID:    env.ns,
			AgentID:        env.agent,
			Content:        "a completely different detail that must not replace the first",
			IdempotencyKey: "dup-key",
		})
		if err != nil {
			t.Fatalf("second Ingest: %v", err)
		}
		if created {
			t.Fatal("second created = true, want false")
		}
		if second.ID != first.ID {
			t.Errorf("second ID = %q, want original %q", second.ID, first.ID)
		}
		if second.Content != first.Content {
			t.Error("second call returned different content than the original event")
		}
		if got := env.count(t,
			`SELECT COUNT(*) FROM source_events WHERE namespace_id = ? AND idempotency_key = ?`,
			env.ns, "dup-key"); got != 1 {
			t.Errorf("rows for duplicate key = %d, want 1", got)
		}

		other, created, err := admission.Ingest(env.ctx, SourceEventInput{
			NamespaceID:    env.otherNS,
			AgentID:        env.otherAgent,
			Content:        "the same key is independent in another namespace",
			IdempotencyKey: "dup-key",
		})
		if err != nil {
			t.Fatalf("other namespace Ingest: %v", err)
		}
		if !created {
			t.Fatal("other namespace created = false, want true")
		}
		if other.ID == first.ID {
			t.Error("other namespace reused the first namespace event ID")
		}
		if got := env.count(t,
			`SELECT COUNT(*) FROM source_events WHERE namespace_id = ? AND idempotency_key = ?`,
			env.otherNS, "dup-key"); got != 1 {
			t.Errorf("rows for other namespace key = %d, want 1", got)
		}

		firstEmpty, created, err := admission.Ingest(env.ctx, SourceEventInput{
			NamespaceID: env.ns,
			AgentID:     env.agent,
			Content:     "empty key first inserted content",
		})
		if err != nil {
			t.Fatalf("first empty-key Ingest: %v", err)
		}
		if !created {
			t.Fatal("first empty key created = false, want true")
		}
		secondEmpty, created, err := admission.Ingest(env.ctx, SourceEventInput{
			NamespaceID: env.ns,
			AgentID:     env.agent,
			Content:     "empty key second inserted content",
		})
		if err != nil {
			t.Fatalf("second empty-key Ingest: %v", err)
		}
		if !created {
			t.Fatal("second empty key created = false, want true")
		}
		if firstEmpty.ID == secondEmpty.ID {
			t.Error("empty keys reused the same event ID")
		}
		if got := env.count(t,
			`SELECT COUNT(*) FROM source_events WHERE namespace_id = ? AND idempotency_key IS NULL`,
			env.ns); got != 2 {
			t.Errorf("rows with NULL idempotency key = %d, want 2", got)
		}
	})

	t.Run("overlong content is truncated instead of rejected", func(t *testing.T) {
		env := newTestEnv(t)
		admission := env.admission(t)
		overlong := strings.Repeat("a", DefaultMaxRunes) + "TAILMARKER"

		stored, created, err := admission.Ingest(context.Background(), SourceEventInput{
			NamespaceID: env.ns,
			Content:     overlong,
		})
		if err != nil {
			t.Fatalf("Ingest overlong content: %v", err)
		}
		if !created {
			t.Fatalf("created = false, want true")
		}
		runes := utf8.RuneCountInString(stored.Content)
		if runes > DefaultMaxRunes {
			t.Fatalf("stored content = %d runes, want <= %d", runes, DefaultMaxRunes)
		}
		if !strings.Contains(stored.Content, "TAILMARKER") {
			t.Fatalf("tail lost during truncation: %q", stored.Content[max(0, len(stored.Content)-80):])
		}
		if stored.Metadata["content_truncated"] != "1" {
			t.Fatalf("content_truncated flag missing: %#v", stored.Metadata)
		}
		if stored.RedactionReport["truncated_runes"] == "" {
			t.Fatalf("truncated_runes missing from report: %#v", stored.RedactionReport)
		}
	})

	t.Run("validation failures", func(t *testing.T) {
		env := newTestEnv(t)
		admission := env.admission(t)

		cases := []struct {
			name  string
			input SourceEventInput
			want  error
		}{
			{
				name:  "blank",
				input: SourceEventInput{NamespaceID: env.ns, Content: "  \t\n"},
				want:  ErrBlankContent,
			},
			{
				name:  "too short",
				input: SourceEventInput{NamespaceID: env.ns, Content: "ok"},
				want:  ErrTooShort,
			},
			{
				name:  "noise",
				input: SourceEventInput{NamespaceID: env.ns, Content: "!!! ??? ---"},
				want:  ErrNoiseContent,
			},
			{
				name:  "invalid type",
				input: SourceEventInput{NamespaceID: env.ns, Type: domain.SourceType("bogus"), Content: "valid content"},
				want:  ErrInvalidSourceType,
			},
			{
				name:  "empty namespace",
				input: SourceEventInput{Content: "valid content"},
				want:  ErrInvalidNamespace,
			},
			{
				name:  "unknown namespace",
				input: SourceEventInput{NamespaceID: "ns-missing", Content: "valid content"},
				want:  ErrInvalidNamespace,
			},
		}

		for _, testCase := range cases {
			t.Run(testCase.name, func(t *testing.T) {
				event, created, err := admission.Ingest(env.ctx, testCase.input)
				if created {
					t.Fatal("created = true, want false")
				}
				if event.ID != "" {
					t.Errorf("event ID = %q, want zero value", event.ID)
				}
				if !errors.Is(err, testCase.want) {
					t.Fatalf("error = %v, want errors.Is(%v)", err, testCase.want)
				}
				if got := env.count(t, `SELECT COUNT(*) FROM source_events`); got != 0 {
					t.Errorf("source_events rows = %d, want 0", got)
				}
			})
		}
	})

	t.Run("persistence scan", func(t *testing.T) {
		env := newTestEnv(t)
		admission := env.admission(t)
		fixture := newSecretFixture()

		event, _, err := admission.Ingest(env.ctx, SourceEventInput{
			NamespaceID:    env.ns,
			AgentID:        env.agent,
			Content:        fixture.content,
			IdempotencyKey: "persistence-scan-key",
			Metadata:       fixture.metadata,
		})
		if err != nil {
			t.Fatalf("Ingest: %v", err)
		}

		raw := env.rawByID(t, event.ID)
		assertNoSecrets(t, "stored content", raw.Content, fixture.raw)
		assertNoSecrets(t, "stored metadata", raw.Metadata, fixture.raw)
		assertNoSecrets(t, "stored redaction_report", raw.RedactionReport, fixture.raw)
		assertNoSecrets(t, "stored idempotency_key", raw.IdempotencyKey, fixture.raw)
	})

	t.Run("fts derived atom", func(t *testing.T) {
		env := newTestEnv(t)
		const secret = "ZEBRAQUARTZ9876543210"

		r := NewRedactor()
		r.AddPattern("zebra_token", regexp.MustCompile(`\bZEBRAQUARTZ[0-9]{10}\b`), "")
		admission := &Admission{
			Store:    env.store,
			Redactor: r,
			Now:      func() time.Time { return env.now },
		}

		event, created, err := admission.Ingest(env.ctx, SourceEventInput{
			NamespaceID: env.ns,
			AgentID:     env.agent,
			Content:     "the launch code is " + secret + " and it must stay private",
		})
		if err != nil {
			t.Fatalf("Ingest: %v", err)
		}
		if !created {
			t.Fatal("created = false, want true")
		}
		if strings.Contains(event.Content, secret) {
			t.Error("redacted content still contains the distinctive secret")
		}
		if !strings.Contains(event.Content, "[REDACTED:zebra_token]") {
			t.Errorf("redacted content = %q, want zebra marker", event.Content)
		}

		atom, err := env.store.InsertAtom(env.ctx, domain.Atom{
			ID:          "atom-fts-1",
			NamespaceID: env.ns,
			OwnerAgent:  env.agent,
			Visibility:  domain.VisibilityPrivate,
			Kind:        domain.KindNote,
			Text:        event.Content,
			Claim: domain.Claim{
				Subject:   domain.EntityRef{Name: "user"},
				Predicate: "prefers",
				Object: domain.ClaimObject{
					Literal:     event.Content,
					LiteralType: domain.LiteralText,
				},
				Polarity: domain.PolarityPositive,
			},
			Evidence: domain.Evidence{
				SourceEventID: event.ID,
				Span:          event.Content,
			},
			Trust:      domain.TrustUser,
			Confidence: 0.5,
			Importance: 0.5,
			Status:     domain.StatusActive,
			RecordedAt: env.now,
		})
		if err != nil {
			t.Fatalf("InsertAtom: %v", err)
		}

		if matches := env.ftsMatches(t, secret); len(matches) != 0 {
			t.Errorf("FTS MATCH raw secret = %v, want none", matches)
		}
		matches := env.ftsMatches(t, "redacted")
		if len(matches) != 1 || matches[0] != atom.ID {
			t.Errorf("FTS MATCH redacted = %v, want [%s]", matches, atom.ID)
		}
	})

	t.Run("export and logs", func(t *testing.T) {
		env := newTestEnv(t)
		admission := env.admission(t)
		fixture := newSecretFixture()

		event, _, err := admission.Ingest(env.ctx, SourceEventInput{
			NamespaceID:    env.ns,
			AgentID:        env.agent,
			Content:        fixture.content,
			IdempotencyKey: "export-log-key-1",
			Metadata:       fixture.metadata,
		})
		if err != nil {
			t.Fatalf("Ingest: %v", err)
		}
		if event.ID == "" {
			t.Fatal("event ID is empty")
		}

		var logBuffer bytes.Buffer
		originalWriter := log.Writer()
		log.SetOutput(&logBuffer)
		t.Cleanup(func() { log.SetOutput(originalWriter) })

		if _, _, err := admission.Ingest(env.ctx, SourceEventInput{
			NamespaceID:    env.ns,
			AgentID:        env.agent,
			Content:        fixture.content,
			IdempotencyKey: "export-log-key-2",
			Metadata:       fixture.metadata,
		}); err != nil {
			t.Fatalf("second Ingest: %v", err)
		}

		archive := filepath.Join(t.TempDir(), "snapshot.mem")
		if err := export.Export(env.ctx, env.store, archive, export.ExportOptions{}); err != nil {
			t.Fatalf("export.Export: %v", err)
		}

		assertNoSecrets(t, "log output", logBuffer.String(), fixture.raw)

		archiveBytes, err := os.ReadFile(archive)
		if err != nil {
			t.Fatalf("read archive: %v", err)
		}
		assertNoSecrets(t, ".mem bytes", string(archiveBytes), fixture.raw)

		dbPath := extractMemoryDB(t, archive)
		db := openReadOnlyDB(t, dbPath)
		rows, err := db.Query(
			`SELECT content, metadata, redaction_report, COALESCE(idempotency_key, '')
			   FROM source_events`)
		if err != nil {
			t.Fatalf("query exported source_events: %v", err)
		}
		defer func() { _ = rows.Close() }()

		count := 0
		for rows.Next() {
			var content, metadata, report, key string
			if err := rows.Scan(&content, &metadata, &report, &key); err != nil {
				t.Fatalf("scan exported source_event: %v", err)
			}
			count++
			assertNoSecrets(t, "exported content", content, fixture.raw)
			assertNoSecrets(t, "exported metadata", metadata, fixture.raw)
			assertNoSecrets(t, "exported redaction_report", report, fixture.raw)
			assertNoSecrets(t, "exported idempotency_key", key, fixture.raw)
		}
		if err := rows.Err(); err != nil {
			t.Fatalf("iterate exported source_events: %v", err)
		}
		if count != 2 {
			t.Errorf("exported source_events = %d, want 2", count)
		}
	})
}

func assertNoSecret(t *testing.T, label, text, secret string) {
	t.Helper()
	if strings.Contains(text, secret) {
		t.Errorf("%s contains a raw secret (length %d)", label, len(secret))
	}
}

func assertNoSecrets(t *testing.T, label, text string, secrets []string) {
	t.Helper()
	for _, secret := range secrets {
		assertNoSecret(t, label, text, secret)
	}
}

func assertMarkers(t *testing.T, label, text string, markers []string) {
	t.Helper()
	for _, marker := range markers {
		if !strings.Contains(text, marker) {
			t.Errorf("%s is missing marker %s", label, marker)
		}
	}
}

func decodeJSONMap(t *testing.T, label, raw string) map[string]string {
	t.Helper()
	var values map[string]string
	if err := json.Unmarshal([]byte(raw), &values); err != nil {
		t.Fatalf("decode %s: %v", label, err)
	}
	if values == nil {
		values = map[string]string{}
	}
	return values
}

// extractMemoryDB copies zmem.db out of a .mem archive into a temp path.
func extractMemoryDB(t *testing.T, archive string) string {
	t.Helper()
	reader, err := zip.OpenReader(archive)
	if err != nil {
		t.Fatalf("open archive: %v", err)
	}
	defer func() { _ = reader.Close() }()

	for _, file := range reader.File {
		if file.Name != "zmem.db" {
			continue
		}
		source, err := file.Open()
		if err != nil {
			t.Fatalf("open archived zmem.db: %v", err)
		}
		destination := filepath.Join(t.TempDir(), "zmem.db")
		target, err := os.Create(destination)
		if err != nil {
			_ = source.Close()
			t.Fatalf("create extracted zmem.db: %v", err)
		}
		_, copyErr := io.Copy(target, source)
		targetCloseErr := target.Close()
		sourceCloseErr := source.Close()
		if copyErr != nil {
			t.Fatalf("copy archived zmem.db: %v", copyErr)
		}
		if targetCloseErr != nil {
			t.Fatalf("close extracted zmem.db: %v", targetCloseErr)
		}
		if sourceCloseErr != nil {
			t.Fatalf("close archived zmem.db entry: %v", sourceCloseErr)
		}
		return destination
	}
	t.Fatal("archive has no zmem.db entry")
	return ""
}

// openReadOnlyDB opens an extracted database through SQLite URI mode=ro. The
// sqlite driver is registered by the store package imported above.
func openReadOnlyDB(t *testing.T, path string) *sql.DB {
	t.Helper()
	slash := filepath.ToSlash(path)
	if !strings.HasPrefix(slash, "/") {
		slash = "/" + slash
	}
	dsn := "file://" + slash + "?mode=ro&_pragma=busy_timeout(5000)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		t.Fatalf("open read-only database: %v", err)
	}
	if err := db.Ping(); err != nil {
		_ = db.Close()
		t.Fatalf("ping read-only database: %v", err)
	}
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Errorf("close read-only database: %v", err)
		}
	})
	return db
}
