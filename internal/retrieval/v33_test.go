package retrieval

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	"zmem/internal/domain"
)

// TestFTSGrantedShardHitAndIsolation is the V3.3 §7 A1 gate: an agent's shard
// search reaches exactly the atoms it may see — its own namespace
// unrestricted, foreign namespaces only through grants, and never the
// ungranted siblings inside a granted shard.
func TestFTSGrantedShardHitAndIsolation(t *testing.T) {
	s := newFTSStore(t)
	seedFTSScope(t, s, "ns-a", "agent-a")
	seedFTSScope(t, s, "ns-b", "agent-b")
	own := insertFTSAtom(t, s, ftsAtom("ns-a", "own-1", "shared zebra own"))
	granted := insertFTSAtom(t, s, ftsAtom("ns-b", "granted-1", "shared zebra granted"))
	ungranted := insertFTSAtom(t, s, ftsAtom("ns-b", "ungranted-1", "shared zebra private"))

	ctx := context.Background()
	err := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx,
			`INSERT INTO shares (id, namespace_id, atom_id, granted_by_agent, granted_to_agent, permission, created_at)
			 VALUES ('sh-gate', 'ns-b', ?, 'agent-b', 'agent-a', 'read', ?)`,
			granted.ID, ftsTestBase.UnixMicro())
		return err
	})
	if err != nil {
		t.Fatalf("insert share: %v", err)
	}

	t.Run("granted atom is found in the foreign shard", func(t *testing.T) {
		lane := NewFTSLane(s)
		hits, err := lane.Search(ctx, "zebra", Filter{NamespaceID: "ns-b", GrantedAgent: "agent-a", Limit: 10})
		if err != nil {
			t.Fatalf("FTS search: %v", err)
		}
		requireHitIDs(t, "granted shard", hits, granted.ID)
	})

	t.Run("ungranted sibling is isolated from the foreign shard", func(t *testing.T) {
		lane := NewFTSLane(s)
		hits, err := lane.Search(ctx, "zebra", Filter{NamespaceID: "ns-b", GrantedAgent: "agent-a", Limit: 10})
		if err != nil {
			t.Fatalf("FTS search: %v", err)
		}
		for _, hit := range hits {
			if hit.Atom.ID == ungranted.ID {
				t.Fatalf("ungranted atom %s leaked into the granted shard", ungranted.ID)
			}
		}
	})

	t.Run("sharded search fuses own and granted shards with shard tags", func(t *testing.T) {
		searcher := NewHybridSearcher(s)
		shards := []ShardSpec{
			{NamespaceID: "ns-a"},
			{NamespaceID: "ns-b", GrantedAgent: "agent-a"},
		}
		fused, err := searcher.SearchSharded(ctx, "zebra", shards, Filter{Limit: 10})
		if err != nil {
			t.Fatalf("SearchSharded: %v", err)
		}
		ids := make(map[string]FusedHit, len(fused))
		for _, hit := range fused {
			ids[hit.Atom.ID] = hit
		}
		if _, ok := ids[own.ID]; !ok {
			t.Fatalf("own-shard atom %s missing from fused results", own.ID)
		}
		if _, ok := ids[granted.ID]; !ok {
			t.Fatalf("granted atom %s missing from fused results", granted.ID)
		}
		if _, ok := ids[ungranted.ID]; ok {
			t.Fatalf("ungranted atom %s leaked into fused results", ungranted.ID)
		}
		if ids[granted.ID].Details.Shard != "ns-b" {
			t.Fatalf("granted hit shard = %q, want ns-b", ids[granted.ID].Details.Shard)
		}
		if ids[own.ID].Details.Shard != "ns-a" {
			t.Fatalf("own hit shard = %q, want ns-a", ids[own.ID].Details.Shard)
		}
	})

	t.Run("empty shard list returns no hits", func(t *testing.T) {
		searcher := NewHybridSearcher(s)
		fused, err := searcher.SearchSharded(ctx, "zebra", nil, Filter{Limit: 10})
		if err != nil {
			t.Fatalf("SearchSharded: %v", err)
		}
		if len(fused) != 0 {
			t.Fatalf("empty shard list returned %d hits, want 0", len(fused))
		}
	})
}

// TestFuseSharded pins the cross-shard RRF arithmetic: an atom in both lanes
// of its shard outranks a single-lane hit, and Shard rides along on the
// details.
func TestFuseSharded(t *testing.T) {
	shards := []ShardHits{
		{
			Shard:  "ns-a",
			FTS:    []Hit{{Atom: domain.Atom{ID: "x"}, Score: 1, Details: ScoreDetails{Rank: 1}}},
			Entity: []EntityHit{{Atom: domain.Atom{ID: "x"}, Rank: 1}},
		},
		{
			Shard: "ns-b",
			FTS:   []Hit{{Atom: domain.Atom{ID: "y"}, Score: 2, Details: ScoreDetails{Rank: 1}}},
		},
	}
	fused := FuseSharded(shards, RRFK, LaneWeights{})
	if len(fused) != 2 {
		t.Fatalf("fused hits = %d, want 2", len(fused))
	}
	if fused[0].Atom.ID != "x" || fused[1].Atom.ID != "y" {
		t.Fatalf("fused order = %s then %s, want x then y", fused[0].Atom.ID, fused[1].Atom.ID)
	}
	wantBoth := 2.0 / float64(RRFK+1)
	wantOne := 1.0 / float64(RRFK+1)
	if fused[0].Score != wantBoth {
		t.Fatalf("x score = %v, want %v", fused[0].Score, wantBoth)
	}
	if fused[1].Score != wantOne {
		t.Fatalf("y score = %v, want %v", fused[1].Score, wantOne)
	}
	if fused[0].Details.EntityRank != 1 || fused[1].Details.EntityRank != 0 {
		t.Fatalf("entity ranks = %d/%d, want 1/0", fused[0].Details.EntityRank, fused[1].Details.EntityRank)
	}
	if fused[0].Details.Shard != "ns-a" || fused[1].Details.Shard != "ns-b" {
		t.Fatalf("shards = %q/%q, want ns-a/ns-b", fused[0].Details.Shard, fused[1].Details.Shard)
	}
}

// TestApplyImportanceGain pins the gain layer: a lower-scoring but important
// atom overtakes a higher-scoring trivial one at the default alpha, and a
// zero alpha is a no-op.
func TestApplyImportanceGain(t *testing.T) {
	low := FusedHit{Atom: domain.Atom{ID: "low", Importance: 0.1}, Score: 0.0164}
	high := FusedHit{Atom: domain.Atom{ID: "high", Importance: 0.9}, Score: 0.0156}

	gained := ApplyImportanceGain([]FusedHit{low, high}, DefaultImportanceAlpha)
	if gained[0].Atom.ID != "high" {
		t.Fatalf("after gain top = %s, want high", gained[0].Atom.ID)
	}

	noop := ApplyImportanceGain([]FusedHit{low, high}, 0)
	if noop[0].Atom.ID != "low" {
		t.Fatalf("zero alpha reordered to %s, want low unchanged", noop[0].Atom.ID)
	}
}

// TestImportanceInversionCases is the V3.3 §7 A2 gate carrier: three
// importance-inversion groups from testdata, each of which the gain layer
// must flip in favour of the important memory.
func TestImportanceInversionCases(t *testing.T) {
	raw, err := os.ReadFile("testdata/inversion_cases.json")
	if err != nil {
		t.Fatalf("read inversion cases: %v", err)
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	var cases []struct {
		Name string `json:"name"`
		High struct {
			ID         string  `json:"id"`
			Importance float64 `json:"importance"`
			Base       float64 `json:"base"`
		} `json:"high"`
		Low struct {
			ID         string  `json:"id"`
			Importance float64 `json:"importance"`
			Base       float64 `json:"base"`
		} `json:"low"`
	}
	if err := decoder.Decode(&cases); err != nil {
		t.Fatalf("decode inversion cases: %v", err)
	}
	if len(cases) < 3 {
		t.Fatalf("inversion cases = %d, want at least 3", len(cases))
	}
	for _, tc := range cases {
		t.Run(tc.Name, func(t *testing.T) {
			hits := []FusedHit{
				{Atom: domain.Atom{ID: tc.Low.ID, Importance: tc.Low.Importance}, Score: tc.Low.Base},
				{Atom: domain.Atom{ID: tc.High.ID, Importance: tc.High.Importance}, Score: tc.High.Base},
			}
			gained := ApplyImportanceGain(hits, DefaultImportanceAlpha)
			if gained[0].Atom.ID != tc.High.ID {
				t.Fatalf("gain failed to invert: top = %s (score %v), want %s (score %v)",
					gained[0].Atom.ID, gained[0].Score, tc.High.ID, gained[1].Score)
			}
		})
	}
}

// TestDecayCoreExemption pins the V3.3 §2 core rule: importance at or above
// the threshold skips decay entirely, everything below keeps decaying.
func TestDecayCoreExemption(t *testing.T) {
	scorer := NewDecayScorer(0)
	stale := time.Now().UTC().Add(-90 * 24 * time.Hour)

	core := domain.Atom{ID: "core", Importance: 0.95, LastAccessed: &stale, AccessCount: 5}
	details := scorer.Score(core)
	if !details.Core {
		t.Fatalf("core atom not flagged: %+v", details)
	}
	if details.Multiplier != 1.0 {
		t.Fatalf("core multiplier = %v, want 1.0", details.Multiplier)
	}

	normal := domain.Atom{ID: "normal", Importance: 0.5, LastAccessed: &stale, AccessCount: 5}
	decayed := scorer.Score(normal)
	if decayed.Core {
		t.Fatalf("non-core atom flagged core: %+v", decayed)
	}
	if decayed.Multiplier >= 1.0 {
		t.Fatalf("stale non-core multiplier = %v, want < 1.0", decayed.Multiplier)
	}
}

// TestConfidenceFence pins the V3.3 §2 quality gate rendering: an explicitly
// low-confidence atom renders inside the untrusted fence, while zero
// confidence (unset, legacy) and confident atoms stay trusted.
func TestConfidenceFence(t *testing.T) {
	now := time.Now().UTC()
	trusted := domain.Atom{ID: "t", Text: "trusted memory", RecordedAt: now, Trust: domain.TrustUser, Confidence: 0.9}
	fenced := domain.Atom{ID: "f", Text: "shaky memory", RecordedAt: now, Trust: domain.TrustUser, Confidence: 0.5}
	unset := domain.Atom{ID: "u", Text: "legacy memory", RecordedAt: now, Trust: domain.TrustUser}

	block := NewContextBuilder(1000).BuildAtoms([]domain.Atom{trusted, fenced, unset})
	header := strings.Index(block.Text, ContextUntrustedHeader)
	if header < 0 {
		t.Fatalf("untrusted header missing: %q", block.Text)
	}
	if at := strings.Index(block.Text, "shaky memory"); at < header {
		t.Fatalf("low-confidence atom rendered outside the fence: %q", block.Text)
	}
	if at := strings.Index(block.Text, "trusted memory"); at > header {
		t.Fatalf("confident atom rendered inside the fence: %q", block.Text)
	}
	if at := strings.Index(block.Text, "legacy memory"); at > header {
		t.Fatalf("unset-confidence atom rendered inside the fence: %q", block.Text)
	}
}
