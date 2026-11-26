package retrieval

import (
	"context"
	"fmt"
	"sort"

	"zmem/internal/domain"
	"zmem/internal/store"
)

// RRFK is the reciprocal-rank-fusion smoothing constant. A lane rank of 1
// contributes 1/(RRFK+1) to an atom's fused score.
const RRFK = 60

// FusionDetails records how each lane scored one fused atom. A zero rank means
// the atom did not appear in that lane, so its contribution is zero.
type FusionDetails struct {
	FTSRank            int
	EntityRank         int
	FTSContribution    float64
	EntityContribution float64
	// Shard is the namespace whose local statistics produced the ranks
	// (V3.3 §1); empty when the caller never sharded.
	Shard string
}

// FusedHit is one atom after reciprocal-rank fusion.
type FusedHit struct {
	Atom    domain.Atom
	Score   float64
	Details FusionDetails
}

// FuseRRF combines the FTS and entity lanes with reciprocal-rank fusion at
// k=RRFK. An atom present in both lanes appears once, keeps both rank/
// contribution details, and receives the sum of its lane contributions.
// Results are ordered by descending score then ascending atom id, so equal
// scores from different lanes break deterministically.
func FuseRRF(fts []Hit, entity []EntityHit) []FusedHit {
	return fuseRRF(fts, entity, RRFK)
}

// LaneWeights scales each lane's RRF contribution (design V2.1 §3.2). A zero
// field means 1.0, so the zero value reproduces the unweighted behavior the
// golden set was built on.
type LaneWeights struct {
	FTS    float64
	Entity float64
}

func (w LaneWeights) fts() float64 {
	if w.FTS <= 0 {
		return 1
	}
	return w.FTS
}

func (w LaneWeights) entity() float64 {
	if w.Entity <= 0 {
		return 1
	}
	return w.Entity
}

// FuseRRFWeighted fuses with per-lane weights; it exists so operators can
// tune lane influence without forking the fusion code.
func FuseRRFWeighted(fts []Hit, entity []EntityHit, weights LaneWeights) []FusedHit {
	fused := fuseRRF(fts, entity, RRFK)
	if weights.fts() == 1 && weights.entity() == 1 {
		return fused
	}
	for i := range fused {
		if fused[i].Details.FTSRank > 0 {
			fused[i].Details.FTSContribution *= weights.fts()
		}
		if fused[i].Details.EntityRank > 0 {
			fused[i].Details.EntityContribution *= weights.entity()
		}
		fused[i].Score = fused[i].Details.FTSContribution + fused[i].Details.EntityContribution
	}
	sort.Slice(fused, func(i, j int) bool {
		if fused[i].Score == fused[j].Score {
			return fused[i].Atom.ID < fused[j].Atom.ID
		}
		return fused[i].Score > fused[j].Score
	})
	return fused
}

// fuseRRF is the k-parameter variant used by FuseRRF and by tests that need a
// different smoothing constant.
func fuseRRF(fts []Hit, entity []EntityHit, k int) []FusedHit {
	fused := make([]FusedHit, 0, len(fts)+len(entity))
	positions := make(map[string]int, len(fts)+len(entity))

	for _, hit := range fts {
		position, seen := positions[hit.Atom.ID]
		if !seen {
			position = len(fused)
			positions[hit.Atom.ID] = position
			fused = append(fused, FusedHit{Atom: hit.Atom})
		}
		contribution := 1 / float64(k+hit.Details.Rank)
		fused[position].Score += contribution
		fused[position].Details.FTSRank = hit.Details.Rank
		fused[position].Details.FTSContribution = contribution
	}

	for _, hit := range entity {
		position, seen := positions[hit.Atom.ID]
		if !seen {
			position = len(fused)
			positions[hit.Atom.ID] = position
			fused = append(fused, FusedHit{Atom: hit.Atom})
		}
		contribution := 1 / float64(k+hit.Rank)
		fused[position].Score += contribution
		fused[position].Details.EntityRank = hit.Rank
		fused[position].Details.EntityContribution = contribution
	}

	sort.Slice(fused, func(i, j int) bool {
		if fused[i].Score == fused[j].Score {
			return fused[i].Atom.ID < fused[j].Atom.ID
		}
		return fused[i].Score > fused[j].Score
	})
	return fused
}

// ShardSpec names one namespace to search and whether results there are
// restricted to atoms granted to one agent (V3.3 §1: a foreign namespace is
// only in scope because of grants, so only granted rows are visible there).
type ShardSpec struct {
	NamespaceID  string
	GrantedAgent string
}

// ShardHits is one shard's per-lane ranked lists, the input to FuseSharded.
type ShardHits struct {
	Shard  string
	FTS    []Hit
	Entity []EntityHit
}

// FuseSharded fuses per-shard, per-lane rankings with RRF (V3.3 §1). Ranking
// happens inside each (shard, lane), so BM25 statistics stay namespace-local,
// and RRF's rank-only nature makes cross-shard scores comparable without any
// score normalization. An atom lives in exactly one shard but may appear in
// both of its lanes.
func FuseSharded(shards []ShardHits, k int, weights LaneWeights) []FusedHit {
	fused := make([]FusedHit, 0)
	positions := make(map[string]int)
	addHit := func(atom domain.Atom, shard string) *FusedHit {
		position, seen := positions[atom.ID]
		if !seen {
			position = len(fused)
			positions[atom.ID] = position
			fused = append(fused, FusedHit{Atom: atom, Details: FusionDetails{Shard: shard}})
		}
		return &fused[position]
	}
	for _, shard := range shards {
		for _, hit := range shard.FTS {
			entry := addHit(hit.Atom, shard.Shard)
			contribution := weights.fts() / float64(k+hit.Details.Rank)
			entry.Score += contribution
			entry.Details.FTSRank = hit.Details.Rank
			entry.Details.FTSContribution = contribution
		}
		for _, hit := range shard.Entity {
			entry := addHit(hit.Atom, shard.Shard)
			contribution := weights.entity() / float64(k+hit.Rank)
			entry.Score += contribution
			entry.Details.EntityRank = hit.Rank
			entry.Details.EntityContribution = contribution
		}
	}
	sort.Slice(fused, func(i, j int) bool {
		if fused[i].Score == fused[j].Score {
			return fused[i].Atom.ID < fused[j].Atom.ID
		}
		return fused[i].Score > fused[j].Score
	})
	return fused
}

// DefaultImportanceAlpha is the gain layer's default weight (V3.3 §2): a
// maximally important atom gains 20% over a worthless one.
const DefaultImportanceAlpha = 0.2

// ApplyImportanceGain multiplies each fused score by (1 + alpha·importance)
// and re-sorts. It runs after fusion and before decay, so lane ranks are
// never manipulated by importance and decay still multiplies the gained
// score. A non-positive alpha returns the input unchanged.
func ApplyImportanceGain(hits []FusedHit, alpha float64) []FusedHit {
	if alpha <= 0 || len(hits) == 0 {
		return hits
	}
	out := make([]FusedHit, len(hits))
	for i, hit := range hits {
		hit.Score = hit.Score * (1 + alpha*hit.Atom.Importance)
		out[i] = hit
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Score == out[j].Score {
			return out[i].Atom.ID < out[j].Atom.ID
		}
		return out[i].Score > out[j].Score
	})
	return out
}

// HybridSearcher runs both retrieval lanes over the same query and fuses their
// ranked hits. Weights optionally scales lane contributions; the zero value
// keeps the golden-set ranking.
type HybridSearcher struct {
	FTS     *FTSLane
	Entity  *EntityLane
	Weights LaneWeights
}

// NewHybridSearcher returns a searcher wired to FTS and entity lanes over s.
func NewHybridSearcher(s *store.Store) *HybridSearcher {
	return &HybridSearcher{
		FTS:    NewFTSLane(s),
		Entity: NewEntityLane(s),
	}
}

// Search runs the FTS lane and the entity lane with the same filter, then fuses
// the results. A query with no entity match contributes nothing and falls
// through to the FTS hits. Lane errors, including ErrEmptyQuery, are returned
// unchanged.
func (h *HybridSearcher) Search(ctx context.Context, query string, filter Filter) ([]FusedHit, error) {
	if h == nil || h.FTS == nil || h.Entity == nil {
		return nil, fmt.Errorf("retrieval: hybrid search requires both lanes")
	}
	ftsHits, err := h.FTS.Search(ctx, query, filter)
	if err != nil {
		return nil, err
	}
	entityHits, err := h.Entity.Search(ctx, query, filter)
	if err != nil {
		return nil, err
	}
	if h.Weights != (LaneWeights{}) {
		return FuseRRFWeighted(ftsHits, entityHits, h.Weights), nil
	}
	return FuseRRF(ftsHits, entityHits), nil
}

// SearchSharded runs both lanes once per shard and fuses the per-shard lane
// rankings with FuseSharded (V3.3 §1). NamespaceID and GrantedAgent are set
// per shard from the spec; every other filter field applies to all shards.
// Lane errors propagate unchanged. An empty shard list returns no hits rather
// than an unscoped whole-store search.
func (h *HybridSearcher) SearchSharded(ctx context.Context, query string, shards []ShardSpec, filter Filter) ([]FusedHit, error) {
	if h == nil || h.FTS == nil || h.Entity == nil {
		return nil, fmt.Errorf("retrieval: hybrid search requires both lanes")
	}
	if len(shards) == 0 {
		return []FusedHit{}, nil
	}
	results := make([]ShardHits, 0, len(shards))
	for _, shard := range shards {
		shardFilter := filter
		shardFilter.NamespaceID = shard.NamespaceID
		shardFilter.GrantedAgent = shard.GrantedAgent
		ftsHits, err := h.FTS.Search(ctx, query, shardFilter)
		if err != nil {
			return nil, err
		}
		entityHits, err := h.Entity.Search(ctx, query, shardFilter)
		if err != nil {
			return nil, err
		}
		results = append(results, ShardHits{Shard: shard.NamespaceID, FTS: ftsHits, Entity: entityHits})
	}
	return FuseSharded(results, RRFK, h.Weights), nil
}
