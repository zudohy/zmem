package store

import (
	"context"
	"slices"
	"testing"
	"time"

	"memory-core/internal/domain"
)

func TestFTSIndexRebuild(t *testing.T) {
	ctx := context.Background()
	s := newAtomTestStore(t)
	const ns = "ns-fts-rebuild"
	seedNamespace(t, s, ns, "agent-fts")

	mk := func(id, text string) domain.Atom {
		atom := baseAtom(id, ns)
		atom.OwnerAgent = "agent-fts"
		atom.Text = text
		atom.Evidence.Span = text
		return atom
	}

	keep, err := s.InsertAtom(ctx, mk("atom-fts-keep", "alpha memory keeper"))
	if err != nil {
		t.Fatalf("insert keep atom: %v", err)
	}
	removed, err := s.InsertAtom(ctx, mk("atom-fts-deleted", "beta memory deleted"))
	if err != nil {
		t.Fatalf("insert deleted atom: %v", err)
	}
	expired, err := s.InsertAtom(ctx, mk("atom-fts-expired", "gamma memory expired"))
	if err != nil {
		t.Fatalf("insert expired atom: %v", err)
	}

	requireStringSet(t, "after three active inserts", ftsRowIDs(t, s), keep.ID, removed.ID, expired.ID)
	if ids := ftsMatch(t, s, "memory"); len(ids) != 3 {
		t.Errorf("MATCH memory returned %v, want all three active atoms", ids)
	}

	if err := s.UpdateAtomStatus(ctx, removed.ID, domain.StatusDeleted, "agent-fts"); err != nil {
		t.Fatalf("delete atom: %v", err)
	}
	if err := s.UpdateAtomStatus(ctx, expired.ID, domain.StatusExpired, "agent-fts"); err != nil {
		t.Fatalf("expire atom: %v", err)
	}

	requireStringSet(t, "after delete and expire", ftsRowIDs(t, s), keep.ID)
	if ids := ftsMatch(t, s, "beta"); len(ids) != 0 {
		t.Errorf("MATCH beta returned %v, want none after soft delete", ids)
	}
	if ids := ftsMatch(t, s, "gamma"); len(ids) != 0 {
		t.Errorf("MATCH gamma returned %v, want none after expiry", ids)
	}
	if ids := ftsMatch(t, s, "alpha"); !slices.Equal(ids, []string{keep.ID}) {
		t.Errorf("MATCH alpha returned %v, want [%s]", ids, keep.ID)
	}

	if err := s.UpdateAtomStatus(ctx, removed.ID, domain.StatusActive, "agent-fts"); err != nil {
		t.Fatalf("restore deleted atom: %v", err)
	}
	requireStringSet(t, "after restore", ftsRowIDs(t, s), keep.ID, removed.ID)
	if ids := ftsMatch(t, s, "beta"); !slices.Equal(ids, []string{removed.ID}) {
		t.Errorf("MATCH beta after restore returned %v, want [%s]", ids, removed.ID)
	}
	if err := s.UpdateAtomStatus(ctx, removed.ID, domain.StatusDeleted, "agent-fts"); err != nil {
		t.Fatalf("re-delete restored atom: %v", err)
	}
	requireStringSet(t, "after re-delete", ftsRowIDs(t, s), keep.ID)

	// Corrupt the projection both ways the rebuild has to survive: drop every
	// real row and plant a bogus one.
	if _, err := s.db.Exec(`DELETE FROM memory_fts`); err != nil {
		t.Fatalf("corrupt fts by clearing: %v", err)
	}
	if _, err := s.db.Exec(`INSERT INTO memory_fts (memory_id, text_tokens) VALUES ('atom-fts-bogus', 'bogus token')`); err != nil {
		t.Fatalf("corrupt fts by planting bogus row: %v", err)
	}
	if ids := ftsRowIDs(t, s); !slices.Equal(ids, []string{"atom-fts-bogus"}) {
		t.Fatalf("pre-rebuild fts rows = %v, want only the bogus row", ids)
	}

	if err := s.RebuildFTS(ctx); err != nil {
		t.Fatalf("RebuildFTS: %v", err)
	}
	requireStringSet(t, "after rebuild", ftsRowIDs(t, s), keep.ID)
	if ids := ftsMatch(t, s, "bogus"); len(ids) != 0 {
		t.Errorf("MATCH bogus returned %v, want the planted row gone", ids)
	}
	if ids := ftsMatch(t, s, "beta"); len(ids) != 0 {
		t.Errorf("MATCH beta returned %v after rebuild, want none for deleted atom", ids)
	}
	if ids := ftsMatch(t, s, "alpha"); !slices.Equal(ids, []string{keep.ID}) {
		t.Errorf("MATCH alpha after rebuild returned %v, want [%s]", ids, keep.ID)
	}
	if got, want := ftsTokenStream(t, s, keep.ID), tokenize("alpha memory keeper"); got != want {
		t.Errorf("text_tokens = %q, want %q", got, want)
	}

	// The rebuilt index must be structurally coherent, not merely present.
	if _, err := s.db.Exec(`INSERT INTO memory_fts(memory_fts) VALUES('integrity-check')`); err != nil {
		t.Fatalf("fts integrity-check after rebuild: %v", err)
	}

	before := ftsSnapshot(t, s)
	if err := s.RebuildFTS(ctx); err != nil {
		t.Fatalf("second RebuildFTS: %v", err)
	}
	if err := s.RebuildFTS(ctx); err != nil {
		t.Fatalf("third RebuildFTS: %v", err)
	}
	if after := ftsSnapshot(t, s); !slices.Equal(before, after) {
		t.Errorf("rebuild is not idempotent: before %v after %v", before, after)
	}
	requireStringSet(t, "after repeated rebuild", ftsRowIDs(t, s), keep.ID)
}

func TestFTSAfterSupersede(t *testing.T) {
	ctx := context.Background()
	s := newAtomTestStore(t)
	const ns = "ns-fts-supersede"
	seedNamespace(t, s, ns, "agent-fts")
	seedEntity(t, s, ns, "ent-fts-alice", "Alice")

	v1 := baseAtom("atom-fts-super-v1", ns)
	v1.OwnerAgent = "agent-fts"
	v1.Text = "Alice lives in Berlin"
	v1.Claim.Subject = domain.EntityRef{ID: "ent-fts-alice", Name: "Alice"}
	v1.Claim.Predicate = "lives_in"
	v1.Claim.Object = domain.ClaimObject{Literal: "Berlin", LiteralType: domain.LiteralText}
	v1.Evidence.Span = v1.Text

	first, err := s.InsertAtom(ctx, v1)
	if err != nil {
		t.Fatalf("insert v1: %v", err)
	}
	if ids := ftsMatch(t, s, "berlin"); !slices.Equal(ids, []string{first.ID}) {
		t.Fatalf("MATCH berlin after insert = %v, want [%s]", ids, first.ID)
	}

	v2 := baseAtom("atom-fts-super-v2", ns)
	v2.OwnerAgent = "agent-fts"
	v2.RecordedAt = first.RecordedAt.Add(time.Minute)
	v2.Text = "Alice lives in Paris"
	v2.Claim.Subject = domain.EntityRef{ID: "ent-fts-alice", Name: "Alice"}
	v2.Claim.Predicate = "lives_in"
	v2.Claim.Object = domain.ClaimObject{Literal: "Paris", LiteralType: domain.LiteralText}
	v2.Evidence.Span = v2.Text

	second, err := s.SupersedeAtom(ctx, first.ID, v2, "agent-fts")
	if err != nil {
		t.Fatalf("supersede v1 -> v2: %v", err)
	}

	requireStringSet(t, "after supersede", ftsRowIDs(t, s), second.ID)
	if ids := ftsMatch(t, s, "berlin"); len(ids) != 0 {
		t.Errorf("MATCH berlin returned %v, want the superseded row gone", ids)
	}
	if ids := ftsMatch(t, s, "paris"); !slices.Equal(ids, []string{second.ID}) {
		t.Errorf("MATCH paris returned %v, want [%s]", ids, second.ID)
	}
	if got, want := ftsTokenStream(t, s, second.ID), "alice lives in paris"; got != want {
		t.Errorf("superseding text_tokens = %q, want %q", got, want)
	}
}

func TestFTSTokenizer(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want string
	}{
		{"latin lowercase and punctuation", "Hello, WORLD! v1.61.1", "hello world v1 61 1"},
		{"cjk bigrams", "记忆系统", "记忆 忆系 系统"},
		{"mixed runs", "Go记忆系统2", "go 记忆 忆系 系统 2"},
		{"single cjk rune", "记", "记"},
		{"separators only", " -- ...  \t\n ", ""},
		{"cjk across punctuation", "记忆，系统", "记忆 系统"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tokenize(tc.in); got != tc.want {
				t.Errorf("tokenize(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}

	ctx := context.Background()
	s := newAtomTestStore(t)
	const ns = "ns-fts-zh"
	seedNamespace(t, s, ns, "agent-fts")

	atom := baseAtom("atom-fts-zh", ns)
	atom.OwnerAgent = "agent-fts"
	atom.Text = "用户喜欢记忆系统"
	atom.Claim.Subject = domain.EntityRef{Name: "用户"}
	atom.Claim.Predicate = "likes"
	atom.Claim.Object = domain.ClaimObject{Literal: "记忆系统", LiteralType: domain.LiteralText}
	atom.Evidence.Span = atom.Text

	inserted, err := s.InsertAtom(ctx, atom)
	if err != nil {
		t.Fatalf("insert Chinese atom: %v", err)
	}
	for _, query := range []string{"记忆", "忆系", "系统"} {
		if ids := ftsMatch(t, s, query); !slices.Equal(ids, []string{inserted.ID}) {
			t.Errorf("MATCH %q returned %v, want [%s]", query, ids, inserted.ID)
		}
	}
	// Bigrams are the indexed unit: the unsegmented four-character run is not
	// present as a single token.
	if ids := ftsMatch(t, s, "记忆系统"); len(ids) != 0 {
		t.Errorf("MATCH 记忆系统 returned %v, want none (index stores bigrams)", ids)
	}
	if got, want := ftsTokenStream(t, s, inserted.ID), tokenize("用户喜欢记忆系统"); got != want {
		t.Errorf("Chinese text_tokens = %q, want %q", got, want)
	}
}

// ftsRowIDs returns every memory_id in the FTS projection, ordered.
func ftsRowIDs(t *testing.T, s *Store) []string {
	t.Helper()
	rows, err := s.db.Query(`SELECT memory_id FROM memory_fts ORDER BY memory_id`)
	if err != nil {
		t.Fatalf("list fts rows: %v", err)
	}
	defer func() { _ = rows.Close() }()
	ids := make([]string, 0)
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			t.Fatalf("scan fts row: %v", err)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate fts rows: %v", err)
	}
	return ids
}

// ftsMatch returns the memory_id values an FTS5 MATCH query finds, ordered.
func ftsMatch(t *testing.T, s *Store, query string) []string {
	t.Helper()
	rows, err := s.db.Query(`SELECT memory_id FROM memory_fts WHERE memory_fts MATCH ? ORDER BY memory_id`, query)
	if err != nil {
		t.Fatalf("fts MATCH %q: %v", query, err)
	}
	defer func() { _ = rows.Close() }()
	ids := make([]string, 0)
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			t.Fatalf("scan fts MATCH %q: %v", query, err)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate fts MATCH %q: %v", query, err)
	}
	return ids
}

// ftsTokenStream returns the stored token stream for one atom.
func ftsTokenStream(t *testing.T, s *Store, id string) string {
	t.Helper()
	var tokens string
	if err := s.db.QueryRow(`SELECT text_tokens FROM memory_fts WHERE memory_id = ?`, id).Scan(&tokens); err != nil {
		t.Fatalf("read fts tokens for %s: %v", id, err)
	}
	return tokens
}

// ftsSnapshot returns "id=tokens" lines so idempotence can be compared exactly.
func ftsSnapshot(t *testing.T, s *Store) []string {
	t.Helper()
	rows, err := s.db.Query(`SELECT memory_id, text_tokens FROM memory_fts ORDER BY memory_id`)
	if err != nil {
		t.Fatalf("snapshot fts: %v", err)
	}
	defer func() { _ = rows.Close() }()
	snapshot := make([]string, 0)
	for rows.Next() {
		var id, tokens string
		if err := rows.Scan(&id, &tokens); err != nil {
			t.Fatalf("scan fts snapshot: %v", err)
		}
		snapshot = append(snapshot, id+"="+tokens)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate fts snapshot: %v", err)
	}
	return snapshot
}

// requireStringSet compares got and want as sorted sets.
func requireStringSet(t *testing.T, label string, got []string, want ...string) {
	t.Helper()
	sortedGot := slices.Clone(got)
	sortedWant := slices.Clone(want)
	slices.Sort(sortedGot)
	slices.Sort(sortedWant)
	if !slices.Equal(sortedGot, sortedWant) {
		t.Errorf("%s = %v, want %v", label, sortedGot, sortedWant)
	}
}
