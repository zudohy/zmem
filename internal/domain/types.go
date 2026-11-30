// Package domain holds the memory model: atoms, claims, graph records,
// events, jobs, and tenancy records. It has no storage, HTTP, or LLM
// dependencies; callers pass these values across package boundaries.
package domain

import "time"

// EntityRef is a lightweight reference to a graph entity inside a claim.
type EntityRef struct {
	ID   string
	Name string
	Type EntityType
}

// IsZero reports whether the reference names no entity.
func (r EntityRef) IsZero() bool {
	return r.ID == "" && r.Name == ""
}

// ClaimObject is either an entity reference or a literal value, never both.
type ClaimObject struct {
	Entity      *EntityRef
	Literal     string
	LiteralType LiteralType
}

// IsLiteral reports whether the object carries a non-blank literal value.
func (o ClaimObject) IsLiteral() bool { return o.Literal != "" }

// IsEntity reports whether the object carries a usable entity reference.
func (o ClaimObject) IsEntity() bool { return o.Entity != nil && !o.Entity.IsZero() }

// Claim is the structured assertion carried by an atom: one subject,
// predicate, and object/value, with optional qualifiers and polarity.
type Claim struct {
	Subject    EntityRef
	Predicate  string
	Object     ClaimObject
	Qualifiers map[string]string
	Polarity   Polarity
}

// Evidence grounds an atom in its source event. Span is the substring that
// supports the claim; Start and End are optional byte offsets into the source.
type Evidence struct {
	SourceEventID string
	Span          string
	Start         int
	End           int
}

// IsZero reports whether the evidence carries no span.
func (e Evidence) IsZero() bool { return e.Span == "" }

// Atom is one immutable assertion plus its text, evidence, trust, validity,
// and version-chain metadata. Updates create a new atom version; the text of
// an existing atom is never rewritten in place.
type Atom struct {
	ID           string
	RootID       string
	Version      int
	NamespaceID  string
	OwnerAgent   string
	Visibility   Visibility
	Kind         Kind
	Text         string
	Claim        Claim
	Evidence     Evidence
	Trust        Trust
	Confidence   float64
	Importance   float64
	Status       Status
	EventTime    *time.Time
	ValidFrom    *time.Time
	ValidTo      *time.Time
	RecordedAt   time.Time
	ExpiresAt    *time.Time
	FactClass    FactClass
	VerifiedAt   *time.Time
	SupersedesID string
	SupersededBy string
	LastAccessed *time.Time
	AccessCount  int64
	ContentHash  string
	SingleSlot   string
}

// Entity is a canonical graph node.
type Entity struct {
	ID            string
	NamespaceID   string
	Name          string
	CanonicalName string
	Type          EntityType
	Aliases       []string
	Metadata      map[string]string
	CreatedAt     time.Time
	UpdatedAt     time.Time
}

// Edge is a typed, bi-temporal relation between two entities.
type Edge struct {
	ID           string
	NamespaceID  string
	FromEntityID string
	ToEntityID   string
	Predicate    string
	Fact         string
	Confidence   float64
	ValidFrom    *time.Time
	ValidTo      *time.Time
	RecordedAt   time.Time
	SupersededBy string
	Metadata     map[string]string
}

// AtomLink is a typed memory-to-memory relationship.
type AtomLink struct {
	FromAtomID string
	ToAtomID   string
	Type       LinkType
	CreatedAt  time.Time
}

// SourceEvent is the immutable raw input from which atoms are extracted.
type SourceEvent struct {
	ID              string
	NamespaceID     string
	AgentID         string
	Type            SourceType
	Content         string
	ContentHash     string
	IdempotencyKey  string
	Trust           Trust
	SessionID       string
	RunID           string
	ParentEventID   string
	Bytes           int64
	Body            string
	BodyBytes       int64
	BodyTruncated   bool
	BodyExpired     bool
	BodySHA256      string
	OccurredAt      *time.Time
	RecordedAt      time.Time
	Metadata        map[string]string
	RedactionReport map[string]string
}

// MemoryEvent is one append-only audit record in the atom event log.
type MemoryEvent struct {
	Seq         int64
	AtomID      string
	NamespaceID string
	Type        MemoryEventType
	ActorAgent  string
	Data        map[string]any
	RecordedAt  time.Time
}

// Job is durable background work with lease and retry metadata.
type Job struct {
	ID             string
	NamespaceID    string
	Kind           JobKind
	Status         JobStatus
	IdempotencyKey string
	Payload        map[string]any
	Attempts       int
	MaxAttempts    int
	RunAfter       *time.Time
	LeaseUntil     *time.Time
	LastError      string
	CreatedAt      time.Time
	UpdatedAt      time.Time
}

// Namespace is an isolation boundary for atoms, agents, and shares.
type Namespace struct {
	ID        string
	Name      string
	CreatedAt time.Time
	Metadata  map[string]string
}

// Agent is a writer or reader identity inside a namespace.
type Agent struct {
	ID             string
	NamespaceID    string
	Name           string
	TokenHash      string
	TokenExpiresAt *time.Time
	Disabled       bool
	CreatedAt      time.Time
}

// Share grants one agent access to one atom.
type Share struct {
	ID             string
	NamespaceID    string
	AtomID         string
	GrantedByAgent string
	GrantedToAgent string
	Permission     SharePermission
	CreatedAt      time.Time
	ExpiresAt      *time.Time
}

// Predicate is a registered relation name and its cardinality policy.
type Predicate struct {
	Name        string
	Cardinality Cardinality
	Description string
}
