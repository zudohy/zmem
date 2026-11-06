package lifecycle

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"testing"
	"time"

	"memory-core/internal/domain"
	"memory-core/internal/store"
)

const (
	purgedTestMarker      = "SENSITIVE-TOKEN"
	purgedTestAtoms       = 20
	purgedTestDeletedAgo  = 10 * 24 * time.Hour
	purgedTestRetention   = 5
	purgedTestPayloadSize = 7000
)

// TestPruneRetentionAndReextract proves the retention contract end to end:
// age/max-atoms expiry reduces the active set without touching source or memory
// events, explicit purge-after scrubs only old deleted atom content and its
// derived rows, terminal jobs are cleaned up, vacuum shrinks the files, and a
// retained source event can still be re-extracted after purge.
func TestPruneRetentionAndReextract(t *testing.T) {
	f := newLifecycleFixture(t)
	now := lifecycleNow
	source := f.ingest(lifecycleContent)
	secondAgent := seedOtherAgent(t, f)
	entityID := "ent-retention-secret"
	f.seedEntity(entityID, "RetentionSubject")
	seedEmbeddingModel(t, f, "model-retention", 4096)
	seedRetentionJobs(t, f, now)

	activeIDs := []string{"active-old-1", "active-old-2", "active-new-1", "active-new-2"}
	ages := map[string]time.Duration{
		"active-old-1": 40 * 24 * time.Hour,
		"active-old-2": 35 * 24 * time.Hour,
		"active-new-1": 10 * 24 * time.Hour,
		"active-new-2": 5 * 24 * time.Hour,
	}
	for _, id := range activeIDs {
		insertRetentionAtom(t, f, id, now.Add(-ages[id]), nil, source.ID, "ordinary "+id)
	}
	dueID := "active-due"
	expires := now.Add(-time.Hour)
	insertRetentionAtom(t, f, dueID, now.Add(-24*time.Hour), &expires, source.ID, "ordinary due atom")

	deletedIDs := make([]string, 0, purgedTestAtoms)
	for i := 0; i < purgedTestAtoms; i++ {
		id := fmt.Sprintf("deleted-%02d", i)
		text := sensitivePayload(id)
		insertRetentionAtom(t, f, id, now.Add(-50*24*time.Hour), nil, source.ID, text)
		if err := f.lifecycle.Delete(f.ctx, id, lifecycleActor); err != nil {
			t.Fatalf("Delete(%s): %v", id, err)
		}
		rawExec(t, f, `UPDATE memory_atoms SET updated_at = ? WHERE id = ?`,
			now.Add(-purgedTestDeletedAgo).UnixMicro(), id)
		rawExec(t, f,
			`INSERT INTO shares (id, namespace_id, atom_id, granted_by_agent, granted_to_agent, permission, created_at)
			 VALUES (?, ?, ?, ?, ?, 'read', ?)`,
			"share-"+id, lifecycleNamespaceID, id, lifecycleAgentID, secondAgent, now.UnixMicro())
		rawExec(t, f,
			`INSERT INTO atom_entities (atom_id, entity_id, role, created_at) VALUES (?, ?, 'mention', ?)`,
			id, entityID, now.UnixMicro())
		rawExec(t, f,
			`INSERT INTO atom_embeddings (atom_id, model_id, dim, vector, created_at) VALUES (?, ?, ?, ?, ?)`,
			id, "model-retention", 4096, make([]byte, 4096*4), now.UnixMicro())
		deletedIDs = append(deletedIDs, id)
	}
	recentDeletedID := "deleted-recent"
	insertRetentionAtom(t, f, recentDeletedID, now.Add(-50*24*time.Hour), nil, source.ID, sensitivePayload(recentDeletedID))
	if err := f.lifecycle.Delete(f.ctx, recentDeletedID, lifecycleActor); err != nil {
		t.Fatalf("Delete(%s): %v", recentDeletedID, err)
	}
	rawExec(t, f, `UPDATE memory_atoms SET updated_at = ? WHERE id = ?`,
		now.Add(-24*time.Hour).UnixMicro(), recentDeletedID)

	rawExec(t, f,
		`INSERT INTO atom_links (from_atom_id, to_atom_id, type, created_at) VALUES (?, ?, 'mentions', ?)`,
		deletedIDs[0], "active-new-2", now.UnixMicro())
	rawExec(t, f,
		`INSERT INTO atom_links (from_atom_id, to_atom_id, type, created_at) VALUES (?, ?, 'supports', ?)`,
		"active-new-2", deletedIDs[1], now.UnixMicro())
	rawExec(t, f,
		`INSERT INTO memory_fts (memory_id, text_tokens) VALUES (?, ?)`,
		deletedIDs[0], "sensitive token residual")
	rawExec(t, f,
		`INSERT INTO atom_embeddings (atom_id, model_id, dim, vector, created_at) VALUES (?, ?, ?, ?, ?)`,
		"active-new-2", "model-retention", 4096, make([]byte, 4096*4), now.UnixMicro())

	sourceBefore := f.count(`SELECT COUNT(*) FROM source_events`)
	eventsBefore := f.count(`SELECT COUNT(*) FROM memory_events`)
	eventsForPurgedBefore := len(f.eventsFor(deletedIDs[0]))

	first, err := f.store.Prune(f.ctx, store.PruneOptions{
		NamespaceID: lifecycleNamespaceID,
		Days:        30,
		MaxAtoms:    1,
		Actor:       lifecycleActor,
		Now:         now,
	})
	if err != nil {
		t.Fatalf("Prune expiry: %v", err)
	}
	if first.Expired != 4 {
		t.Fatalf("expired = %d (%v), want 4", first.Expired, first.ExpiredAtomIDs)
	}
	expired := make(map[string]bool, len(first.ExpiredAtomIDs))
	for _, id := range first.ExpiredAtomIDs {
		expired[id] = true
	}
	for _, id := range []string{"active-old-1", "active-old-2", "active-due", "active-new-1"} {
		if !expired[id] {
			t.Fatalf("expired ids %v missing %s", first.ExpiredAtomIDs, id)
		}
	}
	if first.Purged != 0 {
		t.Fatalf("purged without --purge-after = %d, want 0", first.Purged)
	}
	if first.JobsDeleted != 3 {
		t.Fatalf("jobs deleted = %d, want 3", first.JobsDeleted)
	}
	assertActiveCount(t, f, 1)
	if got := f.count(`SELECT COUNT(*) FROM source_events`); got != sourceBefore {
		t.Fatalf("source_events after expiry = %d, want %d", got, sourceBefore)
	}
	if got := f.count(`SELECT COUNT(*) FROM memory_events`); got != eventsBefore+first.Expired {
		t.Fatalf("memory_events after expiry = %d, want %d (old %d + %d expiry events)",
			got, eventsBefore+first.Expired, eventsBefore, first.Expired)
	}
	if got := f.count(`SELECT COUNT(*) FROM jobs WHERE status = 'pending'`); got != 1 {
		t.Fatalf("pending jobs after cleanup = %d, want 1", got)
	}
	if got := f.count(`SELECT COUNT(*) FROM jobs WHERE status = 'done'`); got != 1 {
		t.Fatalf("recent done jobs after cleanup = %d, want 1", got)
	}

	eventsBeforePurge := f.count(`SELECT COUNT(*) FROM memory_events`)
	second, err := f.store.Prune(f.ctx, store.PruneOptions{
		NamespaceID:    lifecycleNamespaceID,
		PurgeAfterDays: purgedTestRetention,
		Actor:          lifecycleActor,
		Now:            now,
	})
	if err != nil {
		t.Fatalf("Prune purge: %v", err)
	}
	if second.Purged != purgedTestAtoms {
		t.Fatalf("purged = %d, want %d", second.Purged, purgedTestAtoms)
	}
	if second.JobsDeleted != 0 {
		t.Fatalf("jobs deleted on purge pass = %d, want 0", second.JobsDeleted)
	}
	if !second.Vacuumed || second.VacuumError != "" {
		t.Fatalf("vacuum = (%t, %q), want (true, \"\")", second.Vacuumed, second.VacuumError)
	}
	if second.DBBytesAfter >= second.DBBytesBefore {
		t.Fatalf("database bytes %d -> %d, want a decrease", second.DBBytesBefore, second.DBBytesAfter)
	}
	if got := f.count(`SELECT COUNT(*) FROM memory_events`); got != eventsBeforePurge {
		t.Fatalf("memory_events changed by purge: %d -> %d", eventsBeforePurge, got)
	}
	if got := f.count(`SELECT COUNT(*) FROM source_events`); got != sourceBefore {
		t.Fatalf("source_events after purge = %d, want %d", got, sourceBefore)
	}
	if got := f.count(`SELECT COUNT(*) FROM atom_embeddings`); got != 1 {
		t.Fatalf("embeddings after purge = %d, want 1 (live atom only)", got)
	}
	if second.EmbeddingsDeleted < purgedTestAtoms {
		t.Fatalf("embeddings deleted = %d, want at least %d", second.EmbeddingsDeleted, purgedTestAtoms)
	}

	purged := f.mustAtom(deletedIDs[0])
	if purged.Status != domain.StatusDeleted {
		t.Fatalf("purged atom status = %s, want deleted", purged.Status)
	}
	if purged.Evidence.SourceEventID != source.ID {
		t.Fatalf("purged atom source_event_id = %q, want %q", purged.Evidence.SourceEventID, source.ID)
	}
	assertNoSensitiveContent(t, f, deletedIDs[0])
	if got := len(f.eventsFor(deletedIDs[0])); got != eventsForPurgedBefore {
		t.Fatalf("purged atom events = %d, want %d", got, eventsForPurgedBefore)
	}
	if got := f.count(`SELECT COUNT(*) FROM shares WHERE atom_id = ?`, deletedIDs[0]); got != 0 {
		t.Fatalf("shares for purged atom = %d, want 0", got)
	}
	if got := f.count(`SELECT COUNT(*) FROM atom_links WHERE from_atom_id = ? OR to_atom_id = ?`,
		deletedIDs[0], deletedIDs[0]); got != 0 {
		t.Fatalf("atom_links for purged atom = %d, want 0", got)
	}
	if got := f.count(`SELECT COUNT(*) FROM atom_links WHERE from_atom_id = ? OR to_atom_id = ?`,
		deletedIDs[1], deletedIDs[1]); got != 0 {
		t.Fatalf("inbound atom_links for purged atom = %d, want 0", got)
	}
	if got := f.count(`SELECT COUNT(*) FROM atom_entities WHERE atom_id = ?`, deletedIDs[0]); got != 0 {
		t.Fatalf("atom_entities for purged atom = %d, want 0", got)
	}
	if got := f.count(`SELECT COUNT(*) FROM atom_embeddings WHERE atom_id = ?`, deletedIDs[0]); got != 0 {
		t.Fatalf("atom_embeddings for purged atom = %d, want 0", got)
	}
	if got := f.count(`SELECT COUNT(*) FROM memory_fts WHERE memory_id = ?`, deletedIDs[0]); got != 0 {
		t.Fatalf("fts row for purged atom = %d, want 0", got)
	}

	recent := f.mustAtom(recentDeletedID)
	if recent.Status != domain.StatusDeleted || !strings.Contains(recent.Text, purgedTestMarker) {
		t.Fatalf("recent deleted atom was unexpectedly purged: status=%s text=%q", recent.Status, recent.Text)
	}

	diff, err := f.lifecycle.Diff(f.ctx, source.ID)
	if err != nil {
		t.Fatalf("Diff after purge: %v", err)
	}
	if len(diff.Added) == 0 {
		t.Fatal("Diff after purge added no candidates; retained source event was not re-extractable")
	}
	result := f.apply(source.ID)
	if len(result.AddedAtomIDs) == 0 {
		t.Fatal("Apply after purge added no atoms")
	}
	if _, err := f.store.GetSourceEvent(f.ctx, source.ID); err != nil {
		t.Fatalf("retained source event unreadable after re-extract: %v", err)
	}

	t.Logf("retention pass: expired=%d purged=%d jobs=%d embeddings=%d bytes=%d->%d vacuumed=%t",
		first.Expired, second.Purged, second.JobsDeleted, second.EmbeddingsDeleted,
		second.DBBytesBefore, second.DBBytesAfter, second.Vacuumed)
}

// insertRetentionAtom inserts one fresh active atom through the production store
// path so its FTS row and created event are real.
func insertRetentionAtom(t *testing.T, f *lifecycleFixture, id string, recordedAt time.Time, expiresAt *time.Time, sourceEventID, text string) {
	t.Helper()
	atom := domain.Atom{
		ID:          id,
		RootID:      id,
		Version:     1,
		NamespaceID: lifecycleNamespaceID,
		OwnerAgent:  lifecycleAgentID,
		Visibility:  domain.VisibilityNamespace,
		Kind:        domain.KindNote,
		Text:        text,
		Claim:       retentionClaim(text),
		Evidence:    domain.Evidence{SourceEventID: sourceEventID, Span: text, Start: 0, End: len(text)},
		Trust:       domain.TrustUser,
		Confidence:  0.9,
		Importance:  0.5,
		Status:      domain.StatusActive,
		RecordedAt:  recordedAt.UTC(),
		ExpiresAt:   expiresAt,
	}
	if _, err := f.store.InsertAtom(f.ctx, atom); err != nil {
		t.Fatalf("InsertAtom(%s): %v", id, err)
	}
}

// retentionClaim builds a unique multi-value claim whose object literal carries
// the test payload.
func retentionClaim(text string) domain.Claim {
	return domain.Claim{
		Subject:    domain.EntityRef{Name: "RetentionSubject"},
		Predicate:  "note",
		Object:     domain.ClaimObject{Literal: text, LiteralType: domain.LiteralText},
		Qualifiers: map[string]string{"secret": purgedTestMarker},
		Polarity:   domain.PolarityPositive,
	}
}

// sensitivePayload returns a text field long enough that purging it releases
// several SQLite pages.
func sensitivePayload(id string) string {
	body := strings.Repeat(purgedTestMarker+"-payload-", purgedTestPayloadSize/(len(purgedTestMarker)+9))
	if len(body) > 7900 {
		body = body[:7900]
	}
	return body + " " + id
}

// seedOtherAgent inserts a second agent for share rows.
func seedOtherAgent(t *testing.T, f *lifecycleFixture) string {
	t.Helper()
	id := "agent-retention-other"
	rawExec(t, f,
		`INSERT INTO agents (id, namespace_id, name, created_at) VALUES (?, ?, ?, ?)`,
		id, lifecycleNamespaceID, id, lifecycleNow.UnixMicro())
	return id
}

// seedEmbeddingModel inserts the model row atom_embeddings references.
func seedEmbeddingModel(t *testing.T, f *lifecycleFixture, id string, dim int) {
	t.Helper()
	rawExec(t, f,
		`INSERT INTO embedding_models (id, name, provider, dim, created_at) VALUES (?, ?, 'test', ?, ?)`,
		id, id, dim, lifecycleNow.UnixMicro())
}

// seedRetentionJobs inserts old terminal jobs, one recent terminal job, and one
// old pending job. Only the three old terminal jobs may be removed.
func seedRetentionJobs(t *testing.T, f *lifecycleFixture, now time.Time) {
	t.Helper()
	jobs := []struct {
		id     string
		status string
		age    time.Duration
	}{
		{"job-old-done", "done", 40 * 24 * time.Hour},
		{"job-old-failed", "failed", 40 * 24 * time.Hour},
		{"job-old-canceled", "canceled", 40 * 24 * time.Hour},
		{"job-recent-done", "done", 24 * time.Hour},
		{"job-old-pending", "pending", 40 * 24 * time.Hour},
	}
	for _, job := range jobs {
		updated := now.Add(-job.age).UnixMicro()
		rawExec(t, f,
			`INSERT INTO jobs (id, namespace_id, kind, status, payload, attempts, max_attempts,
			                   last_error, created_at, updated_at)
			 VALUES (?, ?, 'expire', ?, '{}', 0, 3, '', ?, ?)`,
			job.id, lifecycleNamespaceID, job.status, updated, updated)
	}
}

// rawExec runs one statement through the store write path.
func rawExec(t *testing.T, f *lifecycleFixture, query string, args ...any) {
	t.Helper()
	if err := f.store.WithWriteTx(context.Background(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(context.Background(), query, args...)
		return err
	}); err != nil {
		t.Fatalf("exec %q: %v", query, err)
	}
}

// mustAtom loads one atom including inactive versions.
func (f *lifecycleFixture) mustAtom(id string) domain.Atom {
	f.t.Helper()
	atom, err := f.store.GetAtom(f.ctx, id)
	if err != nil {
		f.t.Fatalf("GetAtom(%s): %v", id, err)
	}
	return atom
}

// assertNoSensitiveContent verifies every text-bearing column was replaced.
func assertNoSensitiveContent(t *testing.T, f *lifecycleFixture, id string) {
	t.Helper()
	var (
		text, evidence, qualifiers string
		objectLiteral              sql.NullString
	)
	if err := f.store.WithWriteTx(f.ctx, func(tx *sql.Tx) error {
		return tx.QueryRowContext(f.ctx,
			`SELECT text, evidence_span, object_literal, qualifiers FROM memory_atoms WHERE id = ?`, id).
			Scan(&text, &evidence, &objectLiteral, &qualifiers)
	}); err != nil {
		t.Fatalf("read purged columns for %s: %v", id, err)
	}
	for name, value := range map[string]string{
		"text":       text,
		"evidence":   evidence,
		"object":     objectLiteral.String,
		"qualifiers": qualifiers,
	} {
		if strings.Contains(value, purgedTestMarker) {
			t.Fatalf("purged atom %s still exposes %s: %q", id, name, value)
		}
	}
	if !strings.Contains(text, store.PurgedContentPlaceholder) {
		t.Fatalf("purged atom text = %q, want placeholder", text)
	}
	if !strings.Contains(evidence, store.PurgedContentPlaceholder) {
		t.Fatalf("purged atom evidence = %q, want placeholder", evidence)
	}
}
