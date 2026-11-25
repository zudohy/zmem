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
