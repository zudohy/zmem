package retrieval

import (
	"math"
	"sort"
	"time"

	"zmem/internal/domain"
)

// Decay tuning constants. The multiplier is bounded so recency can boost a hit
// by at most 50% and staleness can reduce it by no more than 70%.
const (
	defaultDecayHalfLife = 30 * 24 * time.Hour
	decayMinMultiplier   = 0.3
	decayMaxMultiplier   = 1.5
	decaySpan            = decayMaxMultiplier - decayMinMultiplier
)

// CoreImportanceThreshold is the importance at and above which an atom is a
// core block (V3.3 §2): pinned in injection order and exempt from decay, so
// time cannot demote a memory the consolidation layer promoted.
const CoreImportanceThreshold = 0.9

// DecayDetails explains one atom's recency adjustment. Reference is the instant
// the decay age is measured from; Days is the clamped age; HalfLifeDays is the
// configured half-life; Multiplier is the factor applied to the base score.
// Neutral reports that the atom carried no access statistics, so Multiplier is
// exactly 1.0 and the base score is unchanged. Core reports the core-block
// exemption (V3.3 §2): importance at or above the threshold skips decay.
type DecayDetails struct {
	Reference    time.Time
	Days         float64
	HalfLifeDays float64
	Multiplier   float64
	Neutral      bool
	Core         bool
}

// DecayScorer applies query-time recency decay. It never writes to an atom:
// the multiplier and final score exist only in the returned ScoredHit values.
type DecayScorer struct {
	HalfLife time.Duration
	Now      func() time.Time
}

// NewDecayScorer returns a scorer with Now=time.Now. A non-positive half-life
// falls back to 30 days.
func NewDecayScorer(halfLife time.Duration) *DecayScorer {
	if halfLife <= 0 {
		halfLife = defaultDecayHalfLife
	}
	return &DecayScorer{
		HalfLife: halfLife,
		Now:      time.Now,
	}
}

// Score computes the decay factor for one atom. A recorded LastAccessed is the
// reference; without it, a positive AccessCount makes RecordedAt the reference.
// Atoms with no access statistics are neutral and keep Multiplier 1.0. Future
// references clamp Days to zero, so the multiplier tops out at 1.5.
func (s *DecayScorer) Score(atom domain.Atom) DecayDetails {
	halfLifeDays := s.halfLifeDays()

	if atom.Importance >= CoreImportanceThreshold {
		return DecayDetails{
			HalfLifeDays: halfLifeDays,
			Multiplier:   1.0,
			Core:         true,
		}
	}

	var reference time.Time
	switch {
	case atom.LastAccessed != nil:
		reference = atom.LastAccessed.UTC()
	case atom.AccessCount > 0:
		reference = atom.RecordedAt.UTC()
	default:
		return DecayDetails{
			HalfLifeDays: halfLifeDays,
			Multiplier:   1.0,
			Neutral:      true,
		}
	}

	days := s.now().UTC().Sub(reference).Hours() / 24
	if days < 0 {
		days = 0
	}
	multiplier := decayMinMultiplier + decaySpan*math.Exp(-days/halfLifeDays)
	if multiplier < decayMinMultiplier {
		multiplier = decayMinMultiplier
	}
	if multiplier > decayMaxMultiplier {
		multiplier = decayMaxMultiplier
	}

	return DecayDetails{
		Reference:    reference,
		Days:         days,
		HalfLifeDays: halfLifeDays,
		Multiplier:   multiplier,
	}
}

// ScoredHit is one atom after query-time decay. BaseScore is the input score
// (BM25 or fused), Score is BaseScore multiplied by Decay.Multiplier, and Decay
// explains the adjustment.
type ScoredHit struct {
	Atom      domain.Atom
	BaseScore float64
	Score     float64
	Decay     DecayDetails
}

// ApplyFTS applies decay to FTS lane hits. Inputs are copied, never mutated.
// Results are ordered by descending final score, then ascending atom id. An
// empty input yields an empty non-nil slice.
func (s *DecayScorer) ApplyFTS(hits []Hit) []ScoredHit {
	scored := make([]ScoredHit, 0, len(hits))
	for _, hit := range hits {
		decay := s.Score(hit.Atom)
		scored = append(scored, ScoredHit{
			Atom:      hit.Atom,
			BaseScore: hit.Score,
			Score:     hit.Score * decay.Multiplier,
			Decay:     decay,
		})
	}
	sortScoredHits(scored)
	return scored
}

// Apply applies decay to fused hits. Inputs are copied, never mutated. Results
// are ordered by descending final score, then ascending atom id. An empty input
// yields an empty non-nil slice.
func (s *DecayScorer) Apply(hits []FusedHit) []ScoredHit {
	scored := make([]ScoredHit, 0, len(hits))
	for _, hit := range hits {
		decay := s.Score(hit.Atom)
		scored = append(scored, ScoredHit{
			Atom:      hit.Atom,
			BaseScore: hit.Score,
			Score:     hit.Score * decay.Multiplier,
			Decay:     decay,
		})
	}
	sortScoredHits(scored)
	return scored
}

// halfLifeDays returns the configured half-life in days, defaulting a nil or
// zero-valued scorer to the package default.
func (s *DecayScorer) halfLifeDays() float64 {
	halfLife := defaultDecayHalfLife
	if s != nil && s.HalfLife > 0 {
		halfLife = s.HalfLife
	}
	return halfLife.Hours() / 24
}

// now returns the scorer clock in UTC, falling back to time.Now for a nil or
// clock-less scorer.
func (s *DecayScorer) now() time.Time {
	if s != nil && s.Now != nil {
		return s.Now().UTC()
	}
	return time.Now().UTC()
}

// sortScoredHits orders in place: higher final score first, atom id ascending
// as the deterministic tie-break.
func sortScoredHits(hits []ScoredHit) {
	sort.Slice(hits, func(i, j int) bool {
		if hits[i].Score == hits[j].Score {
			return hits[i].Atom.ID < hits[j].Atom.ID
		}
		return hits[i].Score > hits[j].Score
	})
}
