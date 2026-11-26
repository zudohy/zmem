package store

import (
	"context"
	"testing"
	"time"

	"zmem/internal/domain"
)

// failureFTSTestNote mirrors the atom shape the daemon's tool-error path
// commits: a trust=tool note with the tool_error predicate.
func failureFTSTestNote(namespaceID, agentID, id, text string) domain.Atom {
	return domain.Atom{
		ID:          id,
		NamespaceID: namespaceID,
		OwnerAgent:  agentID,
		Visibility:  domain.VisibilityNamespace,
		Kind:        domain.KindNote,
		Text:        text,
		Claim: domain.Claim{
			Subject:    domain.EntityRef{Name: "user"},
			Predicate:  "tool_error",
			Object:     domain.ClaimObject{Literal: text, LiteralType: domain.LiteralText},
			Qualifiers: map[string]string{},
			Polarity:   domain.PolarityPositive,
		},
		Evidence:   domain.Evidence{Span: text},
		Trust:      domain.TrustTool,
		Confidence: 0.5,
		Importance: 0.5,
		Status:     domain.StatusActive,
		RecordedAt: time.Now().UTC(),
	}
}

func countFailureFTSRows(t *testing.T, s *Store, noteID string) int {
	t.Helper()
	var count int
	if err := s.db.QueryRowContext(context.Background(),
		`SELECT COUNT(1) FROM failure_fts WHERE note_id = ?`, noteID).Scan(&count); err != nil {
		t.Fatalf("count failure_fts rows: %v", err)
	}
	return count
}

func countMainFTSRows(t *testing.T, s *Store, noteID string) int {
	t.Helper()
	var count int
	if err := s.db.QueryRowContext(context.Background(),
		`SELECT COUNT(1) FROM memory_fts WHERE memory_id = ?`, noteID).Scan(&count); err != nil {
		t.Fatalf("count memory_fts rows: %v", err)
	}
	return count
}

func TestFailureFTSLifecycle(t *testing.T) {
	s := newAtomTestStore(t)
	seedNamespace(t, s, "ns-a", "agent-a")
	ctx := context.Background()

	note := failureFTSTestNote("ns-a", "agent-a", "note-1", "ParserError while loading config")
	result, err := s.UpsertFailureNote(ctx, note, FailureSlotKey("ns-a", "bash", "ParserError while loading config"))
	if err != nil {
		t.Fatalf("UpsertFailureNote: %v", err)
	}
	if !result.Created || result.AtomID != "note-1" {
		t.Fatalf("upsert result = %+v, want created note-1", result)
	}

	t.Run("shadow is searchable", func(t *testing.T) {
		hits, err := s.SearchFailureNotes(ctx, "ns-a", "ParserError", 10)
		if err != nil {
			t.Fatalf("SearchFailureNotes: %v", err)
		}
		if len(hits) != 1 || hits[0].ID != "note-1" {
			t.Fatalf("hits = %v, want note-1 only", hits)
		}
	})

	t.Run("main projection never sees the note", func(t *testing.T) {
		if got := countMainFTSRows(t, s, "note-1"); got != 0 {
			t.Fatalf("memory_fts rows for note-1 = %d, want 0", got)
		}
		if got := countFailureFTSRows(t, s, "note-1"); got != 1 {
			t.Fatalf("failure_fts rows for note-1 = %d, want 1", got)
		}
	})

	t.Run("bump keeps exactly one shadow row", func(t *testing.T) {
		bump := failureFTSTestNote("ns-a", "agent-a", "note-1", "ParserError while loading config")
		again, err := s.UpsertFailureNote(ctx, bump, FailureSlotKey("ns-a", "bash", "ParserError while loading config"))
		if err != nil {
			t.Fatalf("second UpsertFailureNote: %v", err)
		}
		if again.Created || again.OccurrenceCount != 2 {
			t.Fatalf("bump result = %+v, want occurrence 2", again)
		}
		if got := countFailureFTSRows(t, s, "note-1"); got != 1 {
			t.Fatalf("failure_fts rows after bump = %d, want 1", got)
		}
	})

	t.Run("rebuild keeps the noindex split", func(t *testing.T) {
		if err := s.RebuildFTS(ctx); err != nil {
			t.Fatalf("RebuildFTS: %v", err)
		}
		if got := countMainFTSRows(t, s, "note-1"); got != 0 {
			t.Fatalf("memory_fts rows after rebuild = %d, want 0", got)
		}
		if got := countFailureFTSRows(t, s, "note-1"); got != 1 {
			t.Fatalf("failure_fts rows after rebuild = %d, want 1", got)
		}
	})

	t.Run("namespace isolation", func(t *testing.T) {
		seedNamespace(t, s, "ns-b", "agent-b")
		other, err := s.SearchFailureNotes(ctx, "ns-b", "ParserError", 10)
		if err != nil {
			t.Fatalf("SearchFailureNotes(ns-b): %v", err)
		}
		if len(other) != 0 {
			t.Fatalf("ns-b hits = %v, want none", other)
		}
	})

	t.Run("status transition removes the shadow row", func(t *testing.T) {
		if err := s.UpdateAtomStatus(ctx, "note-1", domain.StatusExpired, "agent-a"); err != nil {
			t.Fatalf("UpdateAtomStatus: %v", err)
		}
		if got := countFailureFTSRows(t, s, "note-1"); got != 0 {
			t.Fatalf("failure_fts rows after expire = %d, want 0", got)
		}
		hits, err := s.SearchFailureNotes(ctx, "ns-a", "ParserError", 10)
		if err != nil {
			t.Fatalf("SearchFailureNotes after expire: %v", err)
		}
		if len(hits) != 0 {
			t.Fatalf("hits after expire = %v, want none", hits)
		}
	})
}
