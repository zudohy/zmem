// Package lifecycle owns atom lifecycle transitions and re-extraction from
// immutable source events. It never physically deletes atoms, events, or
// evidence: delete and expiry are status transitions, and re-extraction only
// soft-retires stale active atoms and inserts fresh versions.
package lifecycle

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	"memory-core/internal/domain"
	"memory-core/internal/pipeline"
	"memory-core/internal/store"
)

// Lifecycle wires the store and the deterministic extraction stages used by
// re-extraction. Now defaults to time.Now and drives admission-free timestamps
// for normalizers, validators, and built atoms.
type Lifecycle struct {
	Store      *store.Store
	Atomizer   *pipeline.Atomizer
	Normalizer *pipeline.Normalizer
	Validator  *pipeline.Validator
	Committer  *pipeline.Committer
	Now        func() time.Time
}

// New returns a Lifecycle backed by s and loads the registered predicate
// policies so normalization and single-cardinality behavior match the store.
func New(s *store.Store) (*Lifecycle, error) {
	if s == nil {
		return nil, fmt.Errorf("lifecycle: store is not open")
	}
	policies, err := pipeline.LoadPredicatePolicies(context.Background(), s)
	if err != nil {
		return nil, err
	}

	l := &Lifecycle{
		Store:    s,
		Atomizer: pipeline.NewAtomizer(),
		Now:      time.Now,
	}
	l.Normalizer = &pipeline.Normalizer{
		Policies: policies,
		Now:      func() time.Time { return l.nowUTC() },
	}
	l.Validator = &pipeline.Validator{
		Now: func() time.Time { return l.nowUTC() },
	}
	l.Committer = &pipeline.Committer{
		Store: s,
		Now:   func() time.Time { return l.nowUTC() },
	}
	return l, nil
}

// Delete soft-deletes an atom and clears its single-cardinality slot.
func (l *Lifecycle) Delete(ctx context.Context, atomID, actor string) error {
	return l.setStatus(ctx, atomID, domain.StatusDeleted, actor)
}

// Expire marks an atom expired and clears its single-cardinality slot.
func (l *Lifecycle) Expire(ctx context.Context, atomID, actor string) error {
	return l.setStatus(ctx, atomID, domain.StatusExpired, actor)
}

// Restore returns a deleted or expired atom to active and re-derives its
// single-cardinality slot.
func (l *Lifecycle) Restore(ctx context.Context, atomID, actor string) error {
	return l.setStatus(ctx, atomID, domain.StatusActive, actor)
}

// setStatus delegates one lifecycle transition to Store.UpdateAtomStatus so
// slot, FTS, and memory-event handling stay in one place.
func (l *Lifecycle) setStatus(ctx context.Context, atomID string, status domain.Status, actor string) error {
	if l == nil || l.Store == nil {
		return fmt.Errorf("lifecycle: store is not open")
	}
	return l.Store.UpdateAtomStatus(ctx, atomID, status, actor)
}

// AtomHistory is one version chain plus every audit event recorded for its
// atoms, both in deterministic order.
type AtomHistory struct {
	RootID   string
	Versions []domain.Atom
	Events   []domain.MemoryEvent
}

// History returns every version in a root chain ordered by version, and every
// memory event for those atoms ordered by sequence. It is read-only.
func (l *Lifecycle) History(ctx context.Context, rootID string) (AtomHistory, error) {
	if l == nil || l.Store == nil {
		return AtomHistory{}, fmt.Errorf("lifecycle: store is not open")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	id := strings.TrimSpace(rootID)
	if id == "" {
		return AtomHistory{}, fmt.Errorf("%w: atom.id", domain.ErrMissingID)
	}

	anchor, err := l.Store.GetAtom(ctx, id)
	if err != nil {
		return AtomHistory{}, err
	}
	actualRoot := anchor.RootID
	if actualRoot == "" {
		actualRoot = anchor.ID
	}

	all, err := l.Store.ListAtoms(ctx, store.AtomFilter{
		NamespaceID:     anchor.NamespaceID,
		IncludeInactive: true,
	})
	if err != nil {
		return AtomHistory{}, err
	}
	versions := make([]domain.Atom, 0, 2)
	for _, atom := range all {
		if atom.RootID == actualRoot {
			versions = append(versions, atom)
		}
	}
	sort.Slice(versions, func(i, j int) bool {
		if versions[i].Version != versions[j].Version {
			return versions[i].Version < versions[j].Version
		}
		return versions[i].ID < versions[j].ID
	})

	events := make([]domain.MemoryEvent, 0, len(versions)*2)
	for _, atom := range versions {
		atomEvents, err := l.Store.ListEvents(ctx, store.EventFilter{AtomID: atom.ID})
		if err != nil {
			return AtomHistory{}, err
		}
		events = append(events, atomEvents...)
	}
	sort.Slice(events, func(i, j int) bool { return events[i].Seq < events[j].Seq })

	return AtomHistory{RootID: actualRoot, Versions: versions, Events: events}, nil
}

// ReextractDiff is the read-only comparison between one source event's current
// extraction and the active atoms derived from it.
type ReextractDiff struct {
	SourceEventID string
	Added         []pipeline.NormalizedCandidate
	Removed       []domain.Atom
	Unchanged     []domain.Atom
}

// ReextractResult reports the atom IDs affected by an applied diff.
type ReextractResult struct {
	AddedAtomIDs     []string
	RemovedAtomIDs   []string
	UnchangedAtomIDs []string
}

// Diff re-runs the deterministic extraction stages for one stored source event
// and compares the accepted candidates with its active atoms by canonical claim
// key. It performs no writes.
func (l *Lifecycle) Diff(ctx context.Context, sourceEventID string) (ReextractDiff, error) {
	_, diff, err := l.computeDiff(ctx, sourceEventID)
	return diff, err
}

// computeDiff shares the sourced diff between Diff and Apply so both observe the
// same extraction output.
func (l *Lifecycle) computeDiff(ctx context.Context, sourceEventID string) (domain.SourceEvent, ReextractDiff, error) {
	if err := l.requirePipeline(); err != nil {
		return domain.SourceEvent{}, ReextractDiff{}, err
	}
	if ctx == nil {
		ctx = context.Background()
	}

	source, err := l.Store.GetSourceEvent(ctx, sourceEventID)
	if err != nil {
		return domain.SourceEvent{}, ReextractDiff{}, err
	}

	candidates := l.Atomizer.AtomizeSource(source)
	normalized := l.Normalizer.NormalizeAll(candidates)
	report := l.Validator.Validate(source, normalized)

	active, err := l.Store.ListAtoms(ctx, store.AtomFilter{NamespaceID: source.NamespaceID})
	if err != nil {
		return domain.SourceEvent{}, ReextractDiff{}, err
	}
	recorded := make([]domain.Atom, 0, len(active))
	for _, atom := range active {
		if atom.Evidence.SourceEventID == source.ID {
			recorded = append(recorded, atom)
		}
	}
	sort.Slice(recorded, func(i, j int) bool { return recorded[i].ID < recorded[j].ID })

	byKey := make(map[claimKey][]domain.Atom, len(recorded))
	for _, atom := range recorded {
		key := canonicalClaimKey(atom.Claim)
		byKey[key] = append(byKey[key], atom)
	}

	added := make([]pipeline.NormalizedCandidate, 0, len(report.Accepted))
	used := make(map[string]struct{}, len(recorded))
	for _, candidate := range report.Accepted {
		matched := ""
		for _, atom := range byKey[canonicalClaimKey(candidate.Claim)] {
			if _, taken := used[atom.ID]; taken {
				continue
			}
			matched = atom.ID
			break
		}
		if matched == "" {
			added = append(added, candidate)
			continue
		}
		used[matched] = struct{}{}
	}

	removed := make([]domain.Atom, 0)
	unchanged := make([]domain.Atom, 0)
	for _, atom := range recorded {
		if _, matched := used[atom.ID]; matched {
			unchanged = append(unchanged, atom)
		} else {
			removed = append(removed, atom)
		}
	}

	return source, ReextractDiff{
		SourceEventID: source.ID,
		Added:         added,
		Removed:       removed,
		Unchanged:     unchanged,
	}, nil
}

// Apply rebuilds the added atoms, soft-deletes the removed ones, and commits
// both sets in one store transaction. An unchanged source performs no writes.
func (l *Lifecycle) Apply(ctx context.Context, sourceEventID, actor string) (ReextractResult, error) {
	if err := l.requirePipeline(); err != nil {
		return ReextractResult{}, err
	}
	if ctx == nil {
		ctx = context.Background()
	}

	source, diff, err := l.computeDiff(ctx, sourceEventID)
	if err != nil {
		return ReextractResult{}, err
	}

	result := ReextractResult{
		AddedAtomIDs:     make([]string, 0, len(diff.Added)),
		RemovedAtomIDs:   make([]string, 0, len(diff.Removed)),
		UnchangedAtomIDs: make([]string, 0, len(diff.Unchanged)),
	}
	for _, atom := range diff.Unchanged {
		result.UnchangedAtomIDs = append(result.UnchangedAtomIDs, atom.ID)
	}
	if len(diff.Added) == 0 && len(diff.Removed) == 0 {
		return result, nil
	}

	addAtoms := make([]domain.Atom, 0, len(diff.Added))
	committer := *l.Committer
	if visibility, found := sourceEventVisibility(diff.Unchanged, diff.Removed); found {
		committer.Visibility = visibility
	}
	for _, candidate := range diff.Added {
		atom, err := committer.BuildAtom(source, candidate)
		if err != nil {
			return ReextractResult{}, err
		}
		addAtoms = append(addAtoms, atom)
	}
	removeIDs := make([]string, 0, len(diff.Removed))
	for _, atom := range diff.Removed {
		removeIDs = append(removeIDs, atom.ID)
	}

	committed, err := l.Store.CommitAtomBatch(ctx, addAtoms, removeIDs, actor)
	if err != nil {
		return ReextractResult{}, err
	}
	for _, commit := range committed {
		result.AddedAtomIDs = append(result.AddedAtomIDs, commit.Atom.ID)
	}
	result.RemovedAtomIDs = append(result.RemovedAtomIDs, removeIDs...)
	return result, nil
}

// sourceEventVisibility returns the visibility shared by every existing atom
// derived from one source event. A missing set reports false so the caller's
// configured default applies; atoms created through the public write paths
// share one visibility, so replacements keep it, while an invalid or mixed set
// falls back to the namespace default.
func sourceEventVisibility(groups ...[]domain.Atom) (domain.Visibility, bool) {
	shared := domain.Visibility("")
	found := false
	for _, atoms := range groups {
		for _, atom := range atoms {
			if !atom.Visibility.Valid() {
				return domain.VisibilityNamespace, true
			}
			if !found {
				shared = atom.Visibility
				found = true
				continue
			}
			if shared != atom.Visibility {
				return domain.VisibilityNamespace, true
			}
		}
	}
	if !found {
		return "", false
	}
	return shared, true
}

// requirePipeline reports whether the extraction stages and clock are wired.
func (l *Lifecycle) requirePipeline() error {
	if l == nil || l.Store == nil {
		return fmt.Errorf("lifecycle: store is not open")
	}
	if l.Atomizer == nil || l.Normalizer == nil || l.Validator == nil || l.Committer == nil {
		return fmt.Errorf("lifecycle: pipeline is not configured")
	}
	return nil
}

// nowUTC resolves the configured clock and normalizes it to UTC.
func (l *Lifecycle) nowUTC() time.Time {
	if l != nil && l.Now != nil {
		return l.Now().UTC()
	}
	return time.Now().UTC()
}

// claimKey is the deterministic equality key used to compare candidates with
// stored atoms. It mirrors the store's canonical-claim dedup: subject and object
// prefer entity IDs, names and literals are normalized, qualifiers use JSON with
// sorted keys, and polarity is part of the key.
type claimKey struct {
	subject    string
	predicate  string
	object     string
	polarity   domain.Polarity
	qualifiers string
}

// canonicalClaimKey derives the canonical key for one claim.
func canonicalClaimKey(claim domain.Claim) claimKey {
	return claimKey{
		subject:    canonicalSubject(claim.Subject),
		predicate:  canonicalName(claim.Predicate),
		object:     canonicalObject(claim.Object),
		polarity:   claim.Polarity,
		qualifiers: canonicalQualifiers(claim.Qualifiers),
	}
}

// canonicalSubject keys a subject by entity ID when present, otherwise by
// normalized name.
func canonicalSubject(subject domain.EntityRef) string {
	if id := strings.TrimSpace(subject.ID); id != "" {
		return "id:" + id
	}
	return "name:" + canonicalName(subject.Name)
}

// canonicalObject keys an object by entity ID when present, otherwise by
// normalized literal.
func canonicalObject(object domain.ClaimObject) string {
	if object.IsEntity() {
		return "id:" + strings.TrimSpace(object.Entity.ID)
	}
	return "literal:" + canonicalName(object.Literal)
}

// canonicalName trims, collapses internal whitespace, and lowercases a name or
// literal so keys are stable across formatting differences.
func canonicalName(value string) string {
	return strings.ToLower(strings.Join(strings.Fields(value), " "))
}

// canonicalQualifiers encodes the qualifier map with sorted keys; an empty map
// becomes "{}" rather than a JSON null.
func canonicalQualifiers(qualifiers map[string]string) string {
	if len(qualifiers) == 0 {
		return "{}"
	}
	encoded, err := json.Marshal(qualifiers)
	if err != nil {
		return "{}"
	}
	return string(encoded)
}
