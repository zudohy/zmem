package security

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"memory-core/internal/export"
	"memory-core/internal/pipeline"
)

// secretFixture holds fake credentials only. Every raw value must disappear
// before it reaches the store or an export.
type secretFixture struct {
	content  string
	metadata map[string]string
	raw      []string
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

	content := fmt.Sprintf(
		"Deploy notes: openai=%s aws=%s github=%s\nAuthorization: Bearer %s\nconfig api_key=%s\nprivate key:\n%s",
		openAI, aws, github, bearer, apiKey, pem,
	)

	return secretFixture{
		content: content,
		metadata: map[string]string{
			"openai_key":    openAI,
			"authorization": "Bearer " + bearer,
			"team":          "platform",
		},
		raw: []string{openAI, aws, github, bearer, apiKey, pem, pemBody},
		markers: []string{
			"[REDACTED:openai_key]",
			"[REDACTED:aws_access_key]",
			"[REDACTED:github_token]",
			"[REDACTED:bearer_token]",
			"[REDACTED:api_key]",
			"[REDACTED:private_key]",
		},
	}
}

// TestMemArchiveSecretScan ingests raw secrets through admission, exports a
// .mem snapshot, and independently scans both the archive bytes and the
// extracted database. Redacted forms must remain so the pipeline is visible.
func TestMemArchiveSecretScan(t *testing.T) {
	st := openSecurityStore(t)
	seedSecurityTenants(t, st)
	ctx := context.Background()
	fixture := newSecretFixture()

	event, created, err := (&pipeline.Admission{Store: st}).Ingest(ctx, pipeline.SourceEventInput{
		NamespaceID:    securityNamespaceID,
		AgentID:        securityAgentID,
		Content:        fixture.content,
		IdempotencyKey: "security-archive-scan",
		Metadata:       fixture.metadata,
	})
	if err != nil {
		t.Fatalf("admission ingest: %v", err)
	}
	if !created {
		t.Fatal("admission created = false, want true")
	}
	assertNoRawSecrets(t, "returned event content", event.Content, fixture.raw)
	for _, marker := range fixture.markers {
		if !strings.Contains(event.Content, marker) {
			t.Errorf("returned event content is missing redaction marker %s", marker)
		}
	}
	for _, name := range []string{"openai_key", "aws_access_key", "github_token", "bearer_token", "api_key", "private_key"} {
		if event.RedactionReport[name] == "" {
			t.Errorf("redaction report is missing pattern %q: %#v", name, event.RedactionReport)
		}
	}

	archive := filepath.Join(t.TempDir(), "security-scan.mem")
	if err := export.Export(ctx, st, archive, export.ExportOptions{}); err != nil {
		t.Fatalf("export: %v", err)
	}

	archiveBytes, err := os.ReadFile(archive)
	if err != nil {
		t.Fatalf("read archive: %v", err)
	}
	assertNoRawSecrets(t, ".mem archive bytes", string(archiveBytes), fixture.raw)
	for _, marker := range fixture.markers {
		if !strings.Contains(string(archiveBytes), marker) {
			t.Errorf(".mem archive bytes are missing redaction marker %s", marker)
		}
	}

	db := openArchiveDB(t, extractArchiveDB(t, archive))
	rows, err := db.Query(
		`SELECT content, metadata, redaction_report, COALESCE(idempotency_key, '')
		   FROM source_events`)
	if err != nil {
		t.Fatalf("query exported source_events: %v", err)
	}
	defer func() { _ = rows.Close() }()

	scanned := 0
	for rows.Next() {
		var content, metadata, report, key string
		if err := rows.Scan(&content, &metadata, &report, &key); err != nil {
			t.Fatalf("scan exported source event: %v", err)
		}
		scanned++
		assertNoRawSecrets(t, "exported content", content, fixture.raw)
		assertNoRawSecrets(t, "exported metadata", metadata, fixture.raw)
		assertNoRawSecrets(t, "exported redaction report", report, fixture.raw)
		assertNoRawSecrets(t, "exported idempotency key", key, fixture.raw)
		for _, marker := range fixture.markers {
			if !strings.Contains(content, marker) {
				t.Errorf("exported content is missing redaction marker %s", marker)
			}
		}
		for _, name := range []string{"openai_key", "aws_access_key", "github_token", "bearer_token", "api_key", "private_key"} {
			if !strings.Contains(report, `"`+name+`"`) {
				t.Errorf("exported redaction report is missing pattern %q: %s", name, report)
			}
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate exported source events: %v", err)
	}
	if scanned != 1 {
		t.Fatalf("exported source_events = %d, want 1", scanned)
	}
}

// assertNoRawSecrets reports only the secret length so a failure never copies
// the credential into test output.
func assertNoRawSecrets(t *testing.T, label, text string, secrets []string) {
	t.Helper()
	for _, secret := range secrets {
		if strings.Contains(text, secret) {
			t.Errorf("%s contains a raw secret (length %d)", label, len(secret))
		}
	}
}
