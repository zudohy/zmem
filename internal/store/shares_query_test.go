package store

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"zmem/internal/domain"
)

func seedSharesTestAtom(t *testing.T, s *Store, namespaceID, id string) domain.Atom {
	t.Helper()
	atom := domain.Atom{
		ID:          id,
		RootID:      id,
		Version:     1,
		NamespaceID: namespaceID,
		Visibility:  domain.VisibilityNamespace,
		Kind:        domain.KindFact,
		Text:        "shared zebra " + id,
		Claim: domain.Claim{
			Subject:   domain.EntityRef{Name: "Alice"},
			Predicate: "mentions",
			Object:    domain.ClaimObject{Literal: id, LiteralType: domain.LiteralText},
			Polarity:  domain.PolarityPositive,
		},
		Evidence:   domain.Evidence{Span: id},
		Trust:      domain.TrustUser,
		Confidence: 0.9,
		Importance: 0.5,
		Status:     domain.StatusActive,
		RecordedAt: time.Now().UTC(),
	}
	stored, err := s.InsertAtom(context.Background(), atom)
	if err != nil {
		t.Fatalf("insert atom %s: %v", id, err)
	}
	return stored
}

func insertTestShare(t *testing.T, s *Store, id, namespaceID, atomID, by, to string, expiresAt any) {
	t.Helper()
	ctx := context.Background()
	err := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx,
			`INSERT INTO shares (id, namespace_id, atom_id, granted_by_agent, granted_to_agent, permission, created_at, expires_at)
			 VALUES (?, ?, ?, ?, ?, 'read', ?, ?)`,
			id, namespaceID, atomID, by, to, time.Now().UnixMicro(), expiresAt)
		return err
	})
	if err != nil {
		t.Fatalf("insert share %s: %v", id, err)
	}
}

func TestAtomSharedWith(t *testing.T) {
	s := newAtomTestStore(t)
	seedNamespace(t, s, "ns-a", "agent-a", "agent-b")
	atom := seedSharesTestAtom(t, s, "ns-a", "shared-1")
	expired := seedSharesTestAtom(t, s, "ns-a", "expired-1")

	now := time.Now().UTC().Add(time.Minute)
	insertTestShare(t, s, "sh-1", "ns-a", atom.ID, "agent-a", "agent-b", nil)
	insertTestShare(t, s, "sh-2", "ns-a", expired.ID, "agent-a", "agent-b", now.Add(-time.Hour).UnixMicro())

	cases := []struct {
		name    string
		atomID  string
		agentID string
		want    bool
	}{
		{"granted pair is shared", atom.ID, "agent-b", true},
		{"ungranted agent is not shared", atom.ID, "agent-a", false},
		{"expired grant is not shared", expired.ID, "agent-b", false},
		{"missing atom is not shared", "no-such-atom", "agent-b", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := s.AtomSharedWith(context.Background(), tc.atomID, tc.agentID, now)
			if err != nil {
				t.Fatalf("AtomSharedWith: %v", err)
			}
			if got != tc.want {
				t.Fatalf("AtomSharedWith(%s, %s) = %t, want %t", tc.atomID, tc.agentID, got, tc.want)
			}
		})
	}
}

func TestListGrantedNamespaces(t *testing.T) {
	s := newAtomTestStore(t)
	seedNamespace(t, s, "ns-a", "agent-a", "agent-b")
	seedNamespace(t, s, "ns-b", "agent-c")
	atomA := seedSharesTestAtom(t, s, "ns-a", "granted-a")
	atomB := seedSharesTestAtom(t, s, "ns-b", "granted-b")
	expired := seedSharesTestAtom(t, s, "ns-b", "granted-expired")

	now := time.Now().UTC().Add(time.Minute)
	insertTestShare(t, s, "sh-a", "ns-a", atomA.ID, "agent-a", "agent-b", nil)
	insertTestShare(t, s, "sh-b", "ns-b", atomB.ID, "agent-c", "agent-b", nil)
	insertTestShare(t, s, "sh-e", "ns-b", expired.ID, "agent-c", "agent-b", now.Add(-time.Hour).UnixMicro())

	got, err := s.ListGrantedNamespaces(context.Background(), "agent-b", now)
	if err != nil {
		t.Fatalf("ListGrantedNamespaces: %v", err)
	}
	want := []string{"ns-a", "ns-b"}
	if len(got) != len(want) {
		t.Fatalf("granted namespaces = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("granted namespaces = %v, want %v", got, want)
		}
	}

	none, err := s.ListGrantedNamespaces(context.Background(), "agent-a", now)
	if err != nil {
		t.Fatalf("ListGrantedNamespaces(agent-a): %v", err)
	}
	if len(none) != 0 {
		t.Fatalf("agent-a granted namespaces = %v, want none", none)
	}
}
