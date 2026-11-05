package pipeline

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"memory-core/internal/domain"
	"memory-core/internal/store"
)

// e2eFixedNow is the single clock used by admission, normalization, validation,
// and commit so relative date qualifiers and persisted timestamps are
// deterministic.
var e2eFixedNow = time.Date(2026, 11, 5, 12, 0, 0, 0, time.UTC)

const (
	e2eNamespaceID  = "ns-e2e"
	e2eAgentID      = "agent-e2e"
	e2eConversation = "I prefer dark mode. I decided to use SQLite. I need to write tests tomorrow. Remember the blue notebook."
)

// e2eProvider is the deterministic test-only fake provider. It produces the
// admission input from a fixed conversation; it performs no network or model
// call and has no clock of its own.
type e2eProvider struct {
	conversation string
	occurredAt   time.Time
}

// input returns the admission input for one namespace and agent.
func (p e2eProvider) input(namespaceID, agentID string) SourceEventInput {
	occurredAt := p.occurredAt
	return SourceEventInput{
		NamespaceID:    namespaceID,
		AgentID:        agentID,
		Type:           domain.SourceMessage,
		Content:        p.conversation,
		IdempotencyKey: "e2e-conversation",
		OccurredAt:     &occurredAt,
		Metadata:       map[string]string{"channel": "end-to-end"},
	}
}

// TestEndToEnd wires the real ingestion stages in order:
// Admission.Ingest -> Atomizer.AtomizeSource -> Normalizer.NormalizeAll ->
// Validator.Validate -> Committer.Commit -> SQLite/FTS5.
//
// Every stage is a synchronous function call. This test starts no goroutines or
// background workers, so it has nothing to leak and uses no sleeps or
// wall-clock timing. The happy path runs three times against fresh stores to
// confirm repeated synchronous completion.
func TestEndToEnd(t *testing.T) {
	t.Run("happy path", func(t *testing.T) {
		for run := 1; run <= 3; run++ {
			t.Run(fmt.Sprintf("run %d", run), func(t *testing.T) {
				e2eHappyPath(t)
			})
		}
	})

	t.Run("commit failure leaves no partial atoms", func(t *testing.T) {
		e2eCommitFailure(t)
	})
}

// e2eHappyPath runs the full pipeline once and asserts the persisted outcome.
func e2eHappyPath(t *testing.T) {
	t.Helper()
	ctx := context.Background()
	s := e2eOpenStore(t, filepath.Join(t.TempDir(), "memory.db"))
	e2eSeedTenant(t, s)

	// Stage 1: admission.
	provider := e2eProvider{conversation: e2eConversation, occurredAt: e2eFixedNow}
	admission := &Admission{Store: s, Now: func() time.Time { return e2eFixedNow }}
	source, created, err := admission.Ingest(ctx, provider.input(e2eNamespaceID, e2eAgentID))
	if err != nil {
		t.Fatalf("Admission.Ingest: %v", err)
	}
	if !created {
		t.Fatal("Admission.Ingest created = false, want true on a fresh store")
	}
	if source.ID == "" {
		t.Fatal("Admission.Ingest source.ID is empty")
	}
	if source.Content != e2eConversation {
		t.Fatalf("admitted content = %q, want %q", source.Content, e2eConversation)
	}
	if source.Trust != domain.TrustUser {
		t.Fatalf("admitted trust = %q, want %q", source.Trust, domain.TrustUser)
	}

	raw := e2eReadSourceEvent(t, s, source.ID)
	if raw.content != e2eConversation {
		t.Fatalf("stored source content = %q, want %q", raw.content, e2eConversation)
	}
	if raw.trust != string(domain.TrustUser) {
		t.Fatalf("stored source trust = %q, want %q", raw.trust, domain.TrustUser)
	}
	if raw.namespaceID != e2eNamespaceID || raw.agentID != e2eAgentID {
		t.Fatalf("stored source tenant = (%q, %q), want (%q, %q)",
			raw.namespaceID, raw.agentID, e2eNamespaceID, e2eAgentID)
	}
	if got := e2eCount(t, s, `SELECT COUNT(*) FROM source_events WHERE namespace_id = ?`, e2eNamespaceID); got != 1 {
		t.Fatalf("source_events rows = %d, want 1", got)
	}

	// Stages 2-4: atomizer, normalizer, validator.
	candidates := NewAtomizer().AtomizeSource(source)
	if len(candidates) != 4 {
		t.Fatalf("atomizer candidates = %d, want 4", len(candidates))
	}
	policies, err := LoadPredicatePolicies(ctx, s)
	if err != nil {
		t.Fatalf("LoadPredicatePolicies: %v", err)
	}
	normalizer := &Normalizer{Policies: policies, Now: func() time.Time { return e2eFixedNow }}
	normalized := normalizer.NormalizeAll(candidates)
	validator := &Validator{Now: func() time.Time { return e2eFixedNow }}
	report := validator.Validate(source, normalized)
	if len(report.Rejected) != 0 {
		t.Fatalf("validator rejected %d candidates: %+v", len(report.Rejected), report.Rejected)
	}
	if len(report.Accepted) != 4 {
		t.Fatalf("validator accepted = %d, want 4", len(report.Accepted))
	}

	acceptedByKind := make(map[domain.Kind]NormalizedCandidate, len(report.Accepted))
	for _, candidate := range report.Accepted {
		if _, exists := acceptedByKind[candidate.Kind]; exists {
			t.Fatalf("duplicate accepted kind %q", candidate.Kind)
		}
		acceptedByKind[candidate.Kind] = candidate
		if candidate.Evidence.SourceEventID != source.ID {
			t.Fatalf("%s candidate source event = %q, want %q", candidate.Kind, candidate.Evidence.SourceEventID, source.ID)
		}
		if candidate.Claim.Subject.Name != "user" {
			t.Fatalf("%s candidate subject = %q, want user", candidate.Kind, candidate.Claim.Subject.Name)
		}
		if candidate.Trust != domain.TrustUser {
			t.Fatalf("%s candidate trust = %q, want %q", candidate.Kind, candidate.Trust, domain.TrustUser)
		}
	}

	preference, ok := acceptedByKind[domain.KindPreference]
	if !ok {
		t.Fatal("no preference candidate accepted")
	}
	if preference.Predicate != "prefers" || preference.Claim.Object.Literal != "dark mode" {
		t.Fatalf("preference = predicate %q object %q, want prefers/dark mode", preference.Predicate, preference.Claim.Object.Literal)
	}

	decision, ok := acceptedByKind[domain.KindDecision]
	if !ok {
		t.Fatal("no decision candidate accepted")
	}
	if decision.Predicate != "decided" || decision.Claim.Object.Literal != "use SQLite" {
		t.Fatalf("decision = predicate %q object %q, want decided/use SQLite", decision.Predicate, decision.Claim.Object.Literal)
	}

	task, ok := acceptedByKind[domain.KindTask]
	if !ok {
		t.Fatal("no task candidate accepted")
	}
	if task.Predicate != "task" || task.Text != "I need to write tests tomorrow" {
		t.Fatalf("task = predicate %q text %q, want task/I need to write tests tomorrow", task.Predicate, task.Text)
	}
	if got := task.Claim.Qualifiers["date"]; got != "2026-11-06" {
		t.Fatalf("task date qualifier = %q, want 2026-11-06", got)
	}

	note, ok := acceptedByKind[domain.KindNote]
	if !ok {
		t.Fatal("no note candidate accepted")
	}
	if note.Predicate != "note" || note.Text != "Remember the blue notebook" {
		t.Fatalf("note = predicate %q text %q, want note/Remember the blue notebook", note.Predicate, note.Text)
	}

	// Stage 5: commit one atom per accepted candidate.
	committer := &Committer{Store: s, Now: func() time.Time { return e2eFixedNow }}
	committed := make(map[string]NormalizedCandidate, len(report.Accepted))
	for _, candidate := range report.Accepted {
		result, err := committer.Commit(ctx, source, candidate)
		if err != nil {
			t.Fatalf("Committer.Commit(%q): %v", candidate.Text, err)
		}
		if result.Deduped {
			t.Fatalf("Committer.Commit(%q) deduped, want a fresh atom", candidate.Text)
		}
		if result.SupersededID != "" {
			t.Fatalf("Committer.Commit(%q) superseded %q, want no supersede", candidate.Text, result.SupersededID)
		}
		if len(result.Contradicts) != 0 {
			t.Fatalf("Committer.Commit(%q) contradictions = %v, want none", candidate.Text, result.Contradicts)
		}
		if _, exists := committed[result.Atom.ID]; exists {
			t.Fatalf("duplicate committed atom ID %q", result.Atom.ID)
		}
		committed[result.Atom.ID] = candidate
	}
	if len(committed) != len(report.Accepted) {
		t.Fatalf("committed atoms = %d, want %d", len(committed), len(report.Accepted))
	}

	// Stage 6: persisted atoms.
	atoms, err := s.ListAtoms(ctx, store.AtomFilter{NamespaceID: e2eNamespaceID})
	if err != nil {
		t.Fatalf("ListAtoms: %v", err)
	}
	if len(atoms) != len(report.Accepted) {
		t.Fatalf("active atoms = %d, want %d", len(atoms), len(report.Accepted))
	}
	if got := e2eCount(t, s, `SELECT COUNT(*) FROM memory_atoms WHERE namespace_id = ? AND status <> 'active'`, e2eNamespaceID); got != 0 {
		t.Fatalf("non-active atoms = %d, want 0", got)
	}

	atomIDByKind := make(map[domain.Kind]string, len(atoms))
	for _, atom := range atoms {
		candidate, ok := committed[atom.ID]
		if !ok {
			t.Fatalf("atom %q was not returned by Committer.Commit", atom.ID)
		}
		if atom.RootID != atom.ID {
			t.Fatalf("atom %q root_id = %q, want its own id", atom.ID, atom.RootID)
		}
		if atom.Version != 1 {
			t.Fatalf("atom %q version = %d, want 1", atom.ID, atom.Version)
		}
		if atom.Status != domain.StatusActive {
			t.Fatalf("atom %q status = %q, want %q", atom.ID, atom.Status, domain.StatusActive)
		}
		if atom.NamespaceID != e2eNamespaceID {
			t.Fatalf("atom %q namespace = %q, want %q", atom.ID, atom.NamespaceID, e2eNamespaceID)
		}
		if atom.OwnerAgent != e2eAgentID {
			t.Fatalf("atom %q owner = %q, want %q", atom.ID, atom.OwnerAgent, e2eAgentID)
		}
		if atom.Visibility != domain.VisibilityNamespace {
			t.Fatalf("atom %q visibility = %q, want %q", atom.ID, atom.Visibility, domain.VisibilityNamespace)
		}
		if atom.Evidence.SourceEventID != source.ID {
			t.Fatalf("atom %q source event = %q, want %q", atom.ID, atom.Evidence.SourceEventID, source.ID)
		}
		if atom.Trust != domain.TrustUser {
			t.Fatalf("atom %q trust = %q, want %q", atom.ID, atom.Trust, domain.TrustUser)
		}
		if atom.Text != candidate.Text || atom.Evidence.Span != candidate.Evidence.Span {
			t.Fatalf("atom %q text/evidence = %q/%q, want %q/%q",
				atom.ID, atom.Text, atom.Evidence.Span, candidate.Text, candidate.Evidence.Span)
		}
		if atom.Claim.Predicate != candidate.Claim.Predicate {
			t.Fatalf("atom %q predicate = %q, want %q", atom.ID, atom.Claim.Predicate, candidate.Claim.Predicate)
		}
		if atom.EventTime == nil || atom.EventTime.UnixMicro() != e2eFixedNow.UnixMicro() {
			t.Fatalf("atom %q event_time = %v, want %v", atom.ID, atom.EventTime, e2eFixedNow)
		}
		if atom.RecordedAt.UnixMicro() != e2eFixedNow.UnixMicro() {
			t.Fatalf("atom %q recorded_at = %v, want %v", atom.ID, atom.RecordedAt, e2eFixedNow)
		}
		if atom.ContentHash == "" {
			t.Fatalf("atom %q content_hash is empty", atom.ID)
		}
		atomIDByKind[candidate.Kind] = atom.ID
	}
	if len(atomIDByKind) != 4 {
		t.Fatalf("committed kinds = %d, want 4", len(atomIDByKind))
	}

	// Stage 7: FTS5 projection. Each token must find exactly its own atom.
	if got := e2eCount(t, s, `SELECT COUNT(*) FROM memory_fts`); got != len(atoms) {
		t.Fatalf("memory_fts rows = %d, want %d", got, len(atoms))
	}
	ftsCases := []struct {
		token string
		kind  domain.Kind
	}{
		{token: "sqlite", kind: domain.KindDecision},
		{token: "dark", kind: domain.KindPreference},
		{token: "tests", kind: domain.KindTask},
		{token: "notebook", kind: domain.KindNote},
	}
	for _, tc := range ftsCases {
		matches := e2eFTSMatches(t, s, tc.token)
		wantID := atomIDByKind[tc.kind]
		if len(matches) != 1 || matches[0] != wantID {
			t.Fatalf("FTS5 MATCH %q = %v, want exactly [%s]", tc.token, matches, wantID)
		}
	}
	if matches := e2eFTSMatches(t, s, "kubernetes"); len(matches) != 0 {
		t.Fatalf("FTS5 MATCH %q = %v, want no rows", "kubernetes", matches)
	}

	// Stage 8: one created event per committed atom.
	events, err := s.ListEvents(ctx, store.EventFilter{NamespaceID: e2eNamespaceID})
	if err != nil {
		t.Fatalf("ListEvents: %v", err)
	}
	if len(events) != len(atoms) {
		t.Fatalf("memory_events rows = %d, want %d", len(events), len(atoms))
	}
	eventAtomIDs := make(map[string]struct{}, len(events))
	for _, event := range events {
		if event.Type != domain.MemoryEventCreated {
			t.Fatalf("event for atom %q has type %q, want %q", event.AtomID, event.Type, domain.MemoryEventCreated)
		}
		if event.NamespaceID != e2eNamespaceID {
			t.Fatalf("event for atom %q namespace = %q, want %q", event.AtomID, event.NamespaceID, e2eNamespaceID)
		}
		if event.ActorAgent != e2eAgentID {
			t.Fatalf("event for atom %q actor = %q, want %q", event.AtomID, event.ActorAgent, e2eAgentID)
		}
		if _, ok := committed[event.AtomID]; !ok {
			t.Fatalf("event for atom %q does not match a committed atom", event.AtomID)
		}
		if _, duplicate := eventAtomIDs[event.AtomID]; duplicate {
			t.Fatalf("atom %q has more than one event", event.AtomID)
		}
		eventAtomIDs[event.AtomID] = struct{}{}
		if version, ok := event.Data["version"]; !ok || fmt.Sprint(version) != "1" {
			t.Fatalf("created event for atom %q version = %v, want 1", event.AtomID, event.Data["version"])
		}
		if rootID, ok := event.Data["root_id"].(string); !ok || rootID != event.AtomID {
			t.Fatalf("created event for atom %q root_id = %v, want %q", event.AtomID, event.Data["root_id"], event.AtomID)
		}
	}
	if len(eventAtomIDs) != len(atoms) {
		t.Fatalf("atoms with a created event = %d, want %d", len(eventAtomIDs), len(atoms))
	}
}

// e2eCommitFailure runs stages 1-4 against a fresh store, closes the store, and
// then proves the commit fails on a real closed-database error without leaving
// any atom, FTS, or event row. The source event may remain because admission
// already committed it.
func e2eCommitFailure(t *testing.T) {
	t.Helper()
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "memory.db")
	s := e2eOpenStore(t, path)
	e2eSeedTenant(t, s)

	provider := e2eProvider{conversation: e2eConversation, occurredAt: e2eFixedNow}
	admission := &Admission{Store: s, Now: func() time.Time { return e2eFixedNow }}
	source, created, err := admission.Ingest(ctx, provider.input(e2eNamespaceID, e2eAgentID))
	if err != nil {
		t.Fatalf("Admission.Ingest: %v", err)
	}
	if !created {
		t.Fatal("Admission.Ingest created = false, want true on a fresh store")
	}

	candidates := NewAtomizer().AtomizeSource(source)
	policies, err := LoadPredicatePolicies(ctx, s)
	if err != nil {
		t.Fatalf("LoadPredicatePolicies: %v", err)
	}
	report := (&Validator{Now: func() time.Time { return e2eFixedNow }}).Validate(
		source,
		(&Normalizer{Policies: policies, Now: func() time.Time { return e2eFixedNow }}).NormalizeAll(candidates),
	)
	if len(report.Rejected) != 0 {
		t.Fatalf("validator rejected %d candidates: %+v", len(report.Rejected), report.Rejected)
	}
	if len(report.Accepted) == 0 {
		t.Fatal("validator accepted no candidates")
	}

	// Closing the store makes Committer.Commit hit the real database-closed
	// error from Store.CommitAtom rather than a synthetic failure.
	if err := s.Close(); err != nil {
		t.Fatalf("close store before commit: %v", err)
	}
	committer := &Committer{Store: s, Now: func() time.Time { return e2eFixedNow }}
	if _, err := committer.Commit(ctx, source, report.Accepted[0]); err == nil {
		t.Fatal("Committer.Commit on a closed store returned nil error, want a database error")
	}

	reopened := e2eOpenStore(t, path)
	if got := e2eCount(t, reopened, `SELECT COUNT(*) FROM memory_atoms WHERE namespace_id = ?`, e2eNamespaceID); got != 0 {
		t.Fatalf("memory_atoms rows after failed commit = %d, want 0", got)
	}
	if got := e2eCount(t, reopened, `SELECT COUNT(*) FROM memory_events WHERE namespace_id = ?`, e2eNamespaceID); got != 0 {
		t.Fatalf("memory_events rows after failed commit = %d, want 0", got)
	}
	// memory_fts has no namespace column. This database holds exactly one
	// namespace, so an empty table proves the failed commit indexed nothing.
	if got := e2eCount(t, reopened, `SELECT COUNT(*) FROM memory_fts`); got != 0 {
		t.Fatalf("memory_fts rows after failed commit = %d, want 0", got)
	}
	if got := e2eCount(t, reopened, `SELECT COUNT(*) FROM source_events WHERE namespace_id = ?`, e2eNamespaceID); got != 1 {
		t.Fatalf("source_events rows after failed commit = %d, want 1", got)
	}
	raw := e2eReadSourceEvent(t, reopened, source.ID)
	if raw.content != e2eConversation || raw.trust != string(domain.TrustUser) {
		t.Fatalf("reopened source event = content %q trust %q, want %q/%q",
			raw.content, raw.trust, e2eConversation, domain.TrustUser)
	}
}

// e2eOpenStore opens a real SQLite store and registers its close.
func e2eOpenStore(t *testing.T, path string) *store.Store {
	t.Helper()
	s, err := store.Open(path)
	if err != nil {
		t.Fatalf("store.Open(%s): %v", path, err)
	}
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Errorf("close store %s: %v", path, err)
		}
	})
	return s
}

// e2eSeedTenant inserts the namespace and agent the pipeline requires. Namespace
// and agent CRUD is not part of this task, so the fixture uses raw SQL.
func e2eSeedTenant(t *testing.T, s *store.Store) {
	t.Helper()
	ctx := context.Background()
	now := e2eFixedNow.UnixMicro()
	err := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO namespaces (id, name, created_at) VALUES (?, ?, ?)`,
			e2eNamespaceID, e2eNamespaceID, now); err != nil {
			return fmt.Errorf("insert namespace: %w", err)
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO agents (id, namespace_id, name, created_at) VALUES (?, ?, ?, ?)`,
			e2eAgentID, e2eNamespaceID, e2eAgentID, now); err != nil {
			return fmt.Errorf("insert agent: %w", err)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("seed namespace and agent: %v", err)
	}
}

// e2eSourceRow is the subset of source_events asserted by the test.
type e2eSourceRow struct {
	id          string
	namespaceID string
	agentID     string
	content     string
	trust       string
}

// e2eReadSourceEvent reads one source_events row directly.
func e2eReadSourceEvent(t *testing.T, s *store.Store, id string) e2eSourceRow {
	t.Helper()
	ctx := context.Background()
	var row e2eSourceRow
	err := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		return tx.QueryRowContext(ctx,
			`SELECT id, namespace_id, COALESCE(agent_id, ''), content, trust
			   FROM source_events WHERE id = ?`, id).
			Scan(&row.id, &row.namespaceID, &row.agentID, &row.content, &row.trust)
	})
	if err != nil {
		t.Fatalf("read source event %s: %v", id, err)
	}
	return row
}

// e2eCount runs one count query inside a write transaction; the store exposes no
// dedicated read API for arbitrary aggregates.
func e2eCount(t *testing.T, s *store.Store, query string, args ...any) int {
	t.Helper()
	ctx := context.Background()
	var count int
	err := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		return tx.QueryRowContext(ctx, query, args...).Scan(&count)
	})
	if err != nil {
		t.Fatalf("count query %q: %v", query, err)
	}
	return count
}

// e2eFTSMatches returns the memory_id values matching an FTS5 query.
func e2eFTSMatches(t *testing.T, s *store.Store, query string) []string {
	t.Helper()
	ctx := context.Background()
	ids := make([]string, 0, 1)
	err := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx,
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
		t.Fatalf("FTS5 MATCH %q: %v", query, err)
	}
	return ids
}
