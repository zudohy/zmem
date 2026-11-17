package store

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"zmem/internal/domain"
)

// openCaptureStore returns a migrated store in a temp directory.
func openCaptureStore(t *testing.T) *Store {
	t.Helper()
	st, err := Open(filepath.Join(t.TempDir(), "capture.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

func TestCaptureSchema(t *testing.T) {
	st := openCaptureStore(t)

	for _, table := range []string{"runs", "run_steps", "artifacts", "capture_stats"} {
		var name string
		err := st.db.QueryRow(
			`SELECT name FROM sqlite_master WHERE type = 'table' AND name = ?`, table).Scan(&name)
		if err != nil {
			t.Fatalf("table %s missing: %v", table, err)
		}
	}

	var version int
	if err := st.db.QueryRow(`PRAGMA user_version`).Scan(&version); err != nil {
		t.Fatalf("user_version: %v", err)
	}
	if version != SchemaVersion {
		t.Fatalf("user_version = %d, want %d", version, SchemaVersion)
	}

	for _, column := range []string{"session_id", "run_id", "parent_event_id", "bytes"} {
		var count int
		if err := st.db.QueryRow(
			`SELECT count(*) FROM pragma_table_info('source_events') WHERE name = ?`, column).Scan(&count); err != nil {
			t.Fatalf("pragma_table_info: %v", err)
		}
		if count != 1 {
			t.Fatalf("source_events.%s missing after migration", column)
		}
	}
}

func TestRunLifecycle(t *testing.T) {
	st := openCaptureStore(t)
	seedNamespace(t, st, "ns", "agent")
	ctx := context.Background()
	start := time.Now().UTC().Truncate(time.Microsecond)

	created, err := st.CreateRun(ctx, domain.Run{
		ID:          "run_1",
		SessionID:   "sess_1",
		NamespaceID: "ns",
		OwnerAgent:  "agent",
		Goal:        "make the tests pass",
		Status:      domain.RunOpen,
		VCSRef:      "main@abc1234",
		StartedAt:   start,
	})
	if err != nil {
		t.Fatalf("CreateRun: %v", err)
	}
	if created.Status != domain.RunOpen || created.ClosedBy != "" {
		t.Fatalf("created run = %+v, want open with no closed_by", created)
	}

	if _, err := st.AppendRunStep(ctx, domain.RunStep{
		RunID: "run_1", StartedAt: start.Add(2 * time.Second), CallID: "call_b",
		Kind: domain.StepKindTool, Tool: "bash", Status: domain.StepStatusOK,
		Summary: "pnpm test -> exit 0", Attempt: 1,
	}); err != nil {
		t.Fatalf("AppendRunStep b: %v", err)
	}
	if _, err := st.AppendRunStep(ctx, domain.RunStep{
		RunID: "run_1", StartedAt: start.Add(time.Second), CallID: "call_a",
		Kind: domain.StepKindTool, Tool: "read", Status: domain.StepStatusError,
		Summary: "read -> exit 1", Attempt: 1,
	}); err != nil {
		t.Fatalf("AppendRunStep a: %v", err)
	}

	steps, err := st.ListRunSteps(ctx, "run_1")
	if err != nil {
		t.Fatalf("ListRunSteps: %v", err)
	}
	if len(steps) != 2 {
		t.Fatalf("steps = %d, want 2", len(steps))
	}
	if steps[0].CallID != "call_a" || steps[1].CallID != "call_b" {
		t.Fatalf("steps out of order: %s then %s", steps[0].CallID, steps[1].CallID)
	}
	if steps[0].Seq == steps[1].Seq {
		t.Fatalf("seq must be unique, got %d then %d", steps[0].Seq, steps[1].Seq)
	}

	ended := start.Add(time.Minute)
	closed, err := st.CloseRun(ctx, "run_1", domain.RunDone, domain.ClosedByStop, ended, "")
	if err != nil {
		t.Fatalf("CloseRun: %v", err)
	}
	if closed.Status != domain.RunDone || closed.ClosedBy != domain.ClosedByStop {
		t.Fatalf("closed run = %+v", closed)
	}
	if closed.EndedAt == nil || !closed.EndedAt.Equal(ended) {
		t.Fatalf("ended_at = %v, want %v", closed.EndedAt, ended)
	}

	if _, err := st.CloseRun(ctx, "run_1", domain.RunDone, domain.ClosedByStop, ended, ""); !errors.Is(err, ErrRunConflict) {
		t.Fatalf("second CloseRun err = %v, want ErrRunConflict", err)
	}

	runs, err := st.ListRuns(ctx, RunFilter{SessionID: "sess_1"})
	if err != nil {
		t.Fatalf("ListRuns: %v", err)
	}
	if len(runs) != 1 || runs[0].ID != "run_1" {
		t.Fatalf("ListRuns = %+v", runs)
	}
}

func TestCloseRunRejectsRetroOnTruncatedClose(t *testing.T) {
	st := openCaptureStore(t)
	seedNamespace(t, st, "ns", "agent")
	ctx := context.Background()
	start := time.Now().UTC()

	if _, err := st.CreateRun(ctx, domain.Run{
		ID: "run_t", SessionID: "sess_t", NamespaceID: "ns", OwnerAgent: "agent",
		Status: domain.RunOpen, StartedAt: start,
	}); err != nil {
		t.Fatalf("CreateRun: %v", err)
	}

	_, err := st.CloseRun(ctx, "run_t", domain.RunAbandoned, domain.ClosedByTimeout, start.Add(time.Minute), "atom_1")
	if !errors.Is(err, domain.ErrInvalidClosedBy) {
		t.Fatalf("retro on timeout err = %v, want ErrInvalidClosedBy", err)
	}
}

func TestArtifactExpiryFlagsSteps(t *testing.T) {
	st := openCaptureStore(t)
	seedNamespace(t, st, "ns", "agent")
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Microsecond)

	if _, err := st.CreateRun(ctx, domain.Run{
		ID: "run_a", SessionID: "sess_a", NamespaceID: "ns", OwnerAgent: "agent",
		Status: domain.RunOpen, StartedAt: now,
	}); err != nil {
		t.Fatalf("CreateRun: %v", err)
	}

	artifact, err := st.InsertArtifact(ctx, domain.Artifact{
		ID: "art_1", RunID: "run_a", Kind: domain.ArtifactStdout,
		Path: "/tmp/art_1.txt", SHA256: strings.Repeat("a", 64), Bytes: 128,
		CreatedAt: now.Add(-time.Hour), ExpiresAt: now.Add(-time.Minute),
	})
	if err != nil {
		t.Fatalf("InsertArtifact: %v", err)
	}
	if artifact.Kind != domain.ArtifactStdout || artifact.Bytes != 128 {
		t.Fatalf("inserted artifact = %+v", artifact)
	}

	if _, err := st.AppendRunStep(ctx, domain.RunStep{
		RunID: "run_a", StartedAt: now, CallID: "call_1", Kind: domain.StepKindTool,
		Tool: "bash", Status: domain.StepStatusOK, ArtifactID: "art_1",
		Summary: "bash -> exit 0", Attempt: 1,
	}); err != nil {
		t.Fatalf("AppendRunStep: %v", err)
	}

	expired, err := st.ExpireArtifacts(ctx, now)
	if err != nil {
		t.Fatalf("ExpireArtifacts: %v", err)
	}
	if len(expired) != 1 || expired[0] != "art_1" {
		t.Fatalf("expired = %v, want [art_1]", expired)
	}
	if _, err := st.GetArtifact(ctx, "art_1"); !errors.Is(err, ErrArtifactNotFound) {
		t.Fatalf("GetArtifact after expiry err = %v, want ErrArtifactNotFound", err)
	}

	steps, err := st.ListRunSteps(ctx, "run_a")
	if err != nil {
		t.Fatalf("ListRunSteps: %v", err)
	}
	if len(steps) != 1 || !steps[0].ArtifactExpired {
		t.Fatalf("step artifact_expired = %+v, want true", steps)
	}
}

func TestCaptureStatsUpsert(t *testing.T) {
	st := openCaptureStore(t)
	ctx := context.Background()

	first := domain.CaptureStat{
		NamespaceID: "ns", Hook: "tool.execute.after", Day: "2026-11-16",
		Received: 10, Accepted: 9, Rejected: 1, Dropped: 0, AvgBytes: 512,
	}
	if err := st.BumpCaptureStat(ctx, first); err != nil {
		t.Fatalf("BumpCaptureStat first: %v", err)
	}
	second := domain.CaptureStat{
		NamespaceID: "ns", Hook: "tool.execute.after", Day: "2026-11-16",
		Received: 5, Accepted: 5, Rejected: 0, Dropped: 2, AvgBytes: 900,
	}
	if err := st.BumpCaptureStat(ctx, second); err != nil {
		t.Fatalf("BumpCaptureStat second: %v", err)
	}

	stats, err := st.ListCaptureStats(ctx, "ns")
	if err != nil {
		t.Fatalf("ListCaptureStats: %v", err)
	}
	if len(stats) != 1 {
		t.Fatalf("stats rows = %d, want 1", len(stats))
	}
	got := stats[0]
	if got.Received != 15 || got.Accepted != 14 || got.Rejected != 1 || got.Dropped != 2 {
		t.Fatalf("counters = %+v, want 15/14/1/2", got)
	}
	if got.AvgBytes != 900 {
		t.Fatalf("avg_bytes = %d, want latest 900", got.AvgBytes)
	}
}

func TestSourceEventCarriesCaptureFields(t *testing.T) {
	st := openCaptureStore(t)
	seedNamespace(t, st, "ns", "agent")
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Microsecond)

	err := st.WithWriteTx(ctx, func(tx *sql.Tx) error {
		_, execErr := tx.ExecContext(ctx, `
INSERT INTO source_events (id, namespace_id, agent_id, type, content, content_hash,
                           idempotency_key, trust, occurred_at, recorded_at, metadata,
                           redaction_report, session_id, run_id, parent_event_id, bytes)
VALUES (?, ?, ?, 'tool', ?, ?, ?, 'tool', ?, ?, '{}', '{}', ?, ?, ?, ?)`,
			"evt_1", "ns", "agent", "bash: pnpm test -> exit 0", "hash_1", "idem_1",
			now.UnixMicro(), now.UnixMicro(), "sess_1", "run_1", "evt_0", 128)
		return execErr
	})
	if err != nil {
		t.Fatalf("insert source event: %v", err)
	}

	event, err := st.GetSourceEvent(ctx, "evt_1")
	if err != nil {
		t.Fatalf("GetSourceEvent: %v", err)
	}
	if event.Type != domain.SourceTool || event.Trust != domain.TrustTool {
		t.Fatalf("event type/trust = %s/%s", event.Type, event.Trust)
	}
	if event.SessionID != "sess_1" || event.RunID != "run_1" || event.ParentEventID != "evt_0" {
		t.Fatalf("capture fields = %q/%q/%q", event.SessionID, event.RunID, event.ParentEventID)
	}
	if event.Bytes != 128 {
		t.Fatalf("bytes = %d, want 128", event.Bytes)
	}
}
