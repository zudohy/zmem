package pipeline

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"time"

	"memory-core/internal/domain"
	"memory-core/internal/store"
)

// Committer persists one validated, normalized candidate as an atom through
// Store.CommitAtom. All dedup, cardinality, supersede, and contradiction work
// happens in that single store transaction; this stage never writes source
// events and never calls InsertAtom or SupersedeAtom itself.
type Committer struct {
	Store *store.Store
	Now   func() time.Time
	// Visibility is applied to every atom BuildAtom creates when it is a
	// supported value. An unset or invalid value keeps the historical
	// namespace-visible default.
	Visibility domain.Visibility
}

// NewCommitter returns a Committer backed by s. Now defaults to time.Now.
func NewCommitter(s *store.Store) *Committer {
	return &Committer{Store: s}
}

// Commit builds a fresh active atom from source and candidate and delegates to
// Store.CommitAtom. See BuildAtom for the constructed fields.
func (c *Committer) Commit(ctx context.Context, source domain.SourceEvent, candidate NormalizedCandidate) (store.AtomCommitResult, error) {
	if c == nil || c.Store == nil {
		return store.AtomCommitResult{}, fmt.Errorf("pipeline: store is not open")
	}
	if ctx == nil {
		ctx = context.Background()
	}

	atom, err := c.BuildAtom(source, candidate)
	if err != nil {
		return store.AtomCommitResult{}, err
	}
	return c.Store.CommitAtom(ctx, atom)
}

// BuildAtom constructs the atom a commit would persist for one normalized
// candidate without touching the store. The atom starts a new version chain
// (root_id=id, version=1, status=active), takes namespace and owner from the
// source event, uses the committer's visibility (namespace by default), and
// copies the candidate's claim, text, evidence, trust, scores, and validity
// window. EventTime comes from the source occurrence time; RecordedAt comes
// from the source when non-zero, otherwise from Now.
func (c *Committer) BuildAtom(source domain.SourceEvent, candidate NormalizedCandidate) (domain.Atom, error) {
	id, err := newCommitAtomID()
	if err != nil {
		return domain.Atom{}, err
	}

	recordedAt := source.RecordedAt
	if recordedAt.IsZero() {
		recordedAt = c.nowUTC()
	}

	visibility := domain.VisibilityNamespace
	if c != nil && c.Visibility.Valid() {
		visibility = c.Visibility
	}

	return domain.Atom{
		ID:          id,
		RootID:      id,
		Version:     1,
		NamespaceID: source.NamespaceID,
		OwnerAgent:  source.AgentID,
		Visibility:  visibility,
		Kind:        candidate.Kind,
		Text:        candidate.Text,
		Claim:       candidate.Claim,
		Evidence:    candidate.Evidence,
		Trust:       candidate.Trust,
		Confidence:  candidate.Confidence,
		Importance:  candidate.Importance,
		Status:      domain.StatusActive,
		EventTime:   copyCommitTime(source.OccurredAt),
		ValidFrom:   copyCommitTime(candidate.ValidFrom),
		ValidTo:     copyCommitTime(candidate.ValidTo),
		RecordedAt:  recordedAt.UTC(),
	}, nil
}

// newCommitAtomID returns 128 random bits as lowercase hex.
func newCommitAtomID() (string, error) {
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", fmt.Errorf("pipeline: generate atom id: %w", err)
	}
	return hex.EncodeToString(raw[:]), nil
}

// copyCommitTime copies a time pointer so the atom never aliases the caller's
// candidate or source event.
func copyCommitTime(value *time.Time) *time.Time {
	if value == nil {
		return nil
	}
	copied := *value
	return &copied
}

// nowUTC resolves the configured clock and normalizes it to UTC.
func (c *Committer) nowUTC() time.Time {
	if c != nil && c.Now != nil {
		return c.Now().UTC()
	}
	return time.Now().UTC()
}
