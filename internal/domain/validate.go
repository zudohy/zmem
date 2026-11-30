package domain

import (
	"math"
	"strings"
	"time"
	"unicode/utf8"
)

// Text length bounds for an atom. The lower bound rejects blank assertions; the
// upper bound keeps a single atom small enough to inject without one record
// consuming the whole context budget.
const (
	MinTextLength = 1
	MaxTextLength = 8000
)

// Validate checks the atom invariants: identity and timestamps, text bounds,
// claim completeness, grounded evidence, enum membership, score ranges, and
// bi-temporal coherence.
func (a Atom) Validate() error {
	if strings.TrimSpace(a.ID) == "" {
		return invalid("atom.id", ErrMissingID)
	}
	if strings.TrimSpace(a.NamespaceID) == "" {
		return invalid("atom.namespace_id", ErrMissingNamespace)
	}
	if a.RecordedAt.IsZero() {
		return invalid("atom.recorded_at", ErrMissingRecordedAt)
	}

	textLen := utf8.RuneCountInString(strings.TrimSpace(a.Text))
	switch {
	case textLen < MinTextLength:
		return invalid("atom.text", ErrTextTooShort)
	case textLen > MaxTextLength:
		return invalid("atom.text", ErrTextTooLong)
	}

	if err := a.Claim.Validate(); err != nil {
		return err
	}

	if strings.TrimSpace(a.Evidence.Span) == "" {
		return invalid("atom.evidence", ErrMissingEvidence)
	}
	if a.Evidence.End != 0 && a.Evidence.End < a.Evidence.Start {
		return invalid("atom.evidence", ErrInvalidEvidence)
	}

	if !a.Kind.Valid() {
		return invalid("atom.kind", ErrInvalidKind)
	}
	if !a.Status.Valid() {
		return invalid("atom.status", ErrInvalidStatus)
	}
	if !a.Trust.Valid() {
		return invalid("atom.trust", ErrInvalidTrust)
	}
	if !a.FactClass.Valid() {
		return invalid("atom.fact_class", ErrInvalidFactClass)
	}
	if !a.Visibility.Valid() {
		return invalid("atom.visibility", ErrInvalidVisibility)
	}
	if a.Version < 1 {
		return invalid("atom.version", ErrInvalidVersion)
	}
	if !validScore(a.Confidence) {
		return invalid("atom.confidence", ErrInvalidScore)
	}
	if !validScore(a.Importance) {
		return invalid("atom.importance", ErrInvalidScore)
	}

	validFrom := a.EffectiveValidFrom()
	if a.ValidTo != nil && a.ValidTo.Before(validFrom) {
		return invalid("atom.valid_to", ErrInvalidValidity)
	}
	if a.ExpiresAt != nil && a.ExpiresAt.Before(a.RecordedAt) {
		return invalid("atom.expires_at", ErrInvalidValidity)
	}

	return nil
}

// EffectiveValidFrom returns the start of the validity window. An explicit
// valid_from wins; otherwise the event time anchors validity, and when there is
// no event time the recorded time is used.
func (a Atom) EffectiveValidFrom() time.Time {
	if a.ValidFrom != nil {
		return *a.ValidFrom
	}
	if a.EventTime != nil {
		return *a.EventTime
	}
	return a.RecordedAt
}

// Normalize fills derived fields in place: root_id defaults to id, version
// defaults to 1, and valid_from is derived from the event time when present,
// otherwise from the recorded time.
func (a *Atom) Normalize() {
	if a == nil {
		return
	}
	if a.RootID == "" {
		a.RootID = a.ID
	}
	if a.Version == 0 {
		a.Version = 1
	}
	a.FactClass = FactClass(strings.TrimSpace(string(a.FactClass)))
	if a.ValidFrom == nil {
		switch {
		case a.EventTime != nil:
			validFrom := *a.EventTime
			a.ValidFrom = &validFrom
		case !a.RecordedAt.IsZero():
			validFrom := a.RecordedAt
			a.ValidFrom = &validFrom
		}
	}
}

// Validate checks claim completeness and enum membership.
func (c Claim) Validate() error {
	if strings.TrimSpace(c.Subject.ID) == "" && strings.TrimSpace(c.Subject.Name) == "" {
		return invalid("claim.subject", ErrMissingSubject)
	}
	if strings.TrimSpace(c.Predicate) == "" {
		return invalid("claim.predicate", ErrMissingPredicate)
	}
	if err := c.Object.Validate(); err != nil {
		return err
	}
	if !c.Polarity.Valid() {
		return invalid("claim.polarity", ErrInvalidPolarity)
	}
	return nil
}

// Validate checks that exactly one object representation is present.
func (o ClaimObject) Validate() error {
	hasLiteral := strings.TrimSpace(o.Literal) != ""
	hasEntity := o.IsEntity()
	switch {
	case !hasLiteral && !hasEntity:
		return invalid("claim.object", ErrMissingObject)
	case hasLiteral && hasEntity:
		return invalid("claim.object", ErrAmbiguousObject)
	}
	if hasLiteral && o.LiteralType != "" && !o.LiteralType.Valid() {
		return invalid("claim.object.literal_type", ErrInvalidLiteralType)
	}
	return nil
}

// Validate checks entity identity and enum membership.
func (e Entity) Validate() error {
	if strings.TrimSpace(e.ID) == "" {
		return invalid("entity.id", ErrMissingID)
	}
	if strings.TrimSpace(e.NamespaceID) == "" {
		return invalid("entity.namespace_id", ErrMissingNamespace)
	}
	if strings.TrimSpace(e.Name) == "" {
		return invalid("entity.name", ErrMissingField)
	}
	if !e.Type.Valid() {
		return invalid("entity.type", ErrInvalidEntityType)
	}
	return nil
}

// Validate checks edge endpoints, enum membership, confidence, and validity.
func (e Edge) Validate() error {
	if strings.TrimSpace(e.ID) == "" {
		return invalid("edge.id", ErrMissingID)
	}
	if strings.TrimSpace(e.NamespaceID) == "" {
		return invalid("edge.namespace_id", ErrMissingNamespace)
	}
	if strings.TrimSpace(e.FromEntityID) == "" || strings.TrimSpace(e.ToEntityID) == "" {
		return invalid("edge.endpoints", ErrMissingField)
	}
	if strings.TrimSpace(e.Predicate) == "" {
		return invalid("edge.predicate", ErrMissingPredicate)
	}
	if e.RecordedAt.IsZero() {
		return invalid("edge.recorded_at", ErrMissingRecordedAt)
	}
	if !validScore(e.Confidence) {
		return invalid("edge.confidence", ErrInvalidScore)
	}
	validFrom := e.RecordedAt
	if e.ValidFrom != nil {
		validFrom = *e.ValidFrom
	}
	if e.ValidTo != nil && e.ValidTo.Before(validFrom) {
		return invalid("edge.valid_to", ErrInvalidValidity)
	}
	return nil
}

// Validate checks link endpoints and enum membership.
func (l AtomLink) Validate() error {
	if strings.TrimSpace(l.FromAtomID) == "" || strings.TrimSpace(l.ToAtomID) == "" {
		return invalid("atom_link.endpoints", ErrMissingField)
	}
	if l.FromAtomID == l.ToAtomID {
		return invalid("atom_link.to_atom_id", ErrSelfLink)
	}
	if !l.Type.Valid() {
		return invalid("atom_link.type", ErrInvalidLinkType)
	}
	return nil
}

// Validate checks source event identity, content, trust, and timestamps.
func (s SourceEvent) Validate() error {
	if strings.TrimSpace(s.ID) == "" {
		return invalid("source_event.id", ErrMissingID)
	}
	if strings.TrimSpace(s.NamespaceID) == "" {
		return invalid("source_event.namespace_id", ErrMissingNamespace)
	}
	if strings.TrimSpace(s.Content) == "" {
		return invalid("source_event.content", ErrTextTooShort)
	}
	if s.RecordedAt.IsZero() {
		return invalid("source_event.recorded_at", ErrMissingRecordedAt)
	}
	if s.Type != "" && !s.Type.Valid() {
		return invalid("source_event.type", ErrInvalidSourceType)
	}
	if !s.Trust.Valid() {
		return invalid("source_event.trust", ErrInvalidTrust)
	}
	return nil
}

// Validate checks memory event identity, type, and timestamp.
func (m MemoryEvent) Validate() error {
	if strings.TrimSpace(m.AtomID) == "" {
		return invalid("memory_event.atom_id", ErrMissingField)
	}
	if strings.TrimSpace(m.NamespaceID) == "" {
		return invalid("memory_event.namespace_id", ErrMissingNamespace)
	}
	if !m.Type.Valid() {
		return invalid("memory_event.type", ErrInvalidEventType)
	}
	if m.RecordedAt.IsZero() {
		return invalid("memory_event.recorded_at", ErrMissingRecordedAt)
	}
	return nil
}

// Validate checks job identity, enums, and attempt bounds.
func (j Job) Validate() error {
	if strings.TrimSpace(j.ID) == "" {
		return invalid("job.id", ErrMissingID)
	}
	if strings.TrimSpace(j.NamespaceID) == "" {
		return invalid("job.namespace_id", ErrMissingNamespace)
	}
	if !j.Kind.Valid() {
		return invalid("job.kind", ErrInvalidJobKind)
	}
	if !j.Status.Valid() {
		return invalid("job.status", ErrInvalidJobStatus)
	}
	if j.Attempts < 0 || j.MaxAttempts < 0 || (j.MaxAttempts > 0 && j.Attempts > j.MaxAttempts) {
		return invalid("job.attempts", ErrInvalidAttempts)
	}
	return nil
}

// Validate checks namespace identity.
func (n Namespace) Validate() error {
	if strings.TrimSpace(n.ID) == "" {
		return invalid("namespace.id", ErrMissingID)
	}
	if strings.TrimSpace(n.Name) == "" {
		return invalid("namespace.name", ErrMissingField)
	}
	return nil
}

// Validate checks agent identity and namespace membership.
func (a Agent) Validate() error {
	if strings.TrimSpace(a.ID) == "" {
		return invalid("agent.id", ErrMissingID)
	}
	if strings.TrimSpace(a.NamespaceID) == "" {
		return invalid("agent.namespace_id", ErrMissingNamespace)
	}
	if strings.TrimSpace(a.Name) == "" {
		return invalid("agent.name", ErrMissingField)
	}
	return nil
}

// Validate checks share identity, endpoints, and permission.
func (s Share) Validate() error {
	if strings.TrimSpace(s.ID) == "" {
		return invalid("share.id", ErrMissingID)
	}
	if strings.TrimSpace(s.NamespaceID) == "" {
		return invalid("share.namespace_id", ErrMissingNamespace)
	}
	if strings.TrimSpace(s.AtomID) == "" {
		return invalid("share.atom_id", ErrMissingField)
	}
	if strings.TrimSpace(s.GrantedToAgent) == "" {
		return invalid("share.granted_to_agent", ErrMissingField)
	}
	if !s.Permission.Valid() {
		return invalid("share.permission", ErrInvalidPermission)
	}
	return nil
}

// Validate checks predicate identity and cardinality.
func (p Predicate) Validate() error {
	if strings.TrimSpace(p.Name) == "" {
		return invalid("predicate.name", ErrMissingField)
	}
	if !p.Cardinality.Valid() {
		return invalid("predicate.cardinality", ErrInvalidCardinality)
	}
	return nil
}

func validScore(v float64) bool {
	return !math.IsNaN(v) && !math.IsInf(v, 0) && v >= 0 && v <= 1
}
