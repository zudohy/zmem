package domain

// Kind classifies the semantic type of an atom.
type Kind string

const (
	// KindFact is a verifiable statement about the world.
	KindFact Kind = "fact"
	// KindPreference is a user preference.
	KindPreference Kind = "preference"
	// KindDecision is a decision that was made.
	KindDecision Kind = "decision"
	// KindTask is an obligation or follow-up.
	KindTask Kind = "task"
	// KindEvent is something that happened at a point in time.
	KindEvent Kind = "event"
	// KindNote is an unstructured fallback assertion.
	KindNote Kind = "note"
)

// Valid reports whether k is a supported kind.
func (k Kind) Valid() bool {
	switch k {
	case KindFact, KindPreference, KindDecision, KindTask, KindEvent, KindNote:
		return true
	default:
		return false
	}
}

// String returns the wire representation of k.
func (k Kind) String() string { return string(k) }

// Status is the lifecycle state of an atom.
type Status string

const (
	// StatusActive means the atom is current and retrievable.
	StatusActive Status = "active"
	// StatusSuperseded means a newer version replaced this atom.
	StatusSuperseded Status = "superseded"
	// StatusDeleted is a soft delete; the row is retained for audit.
	StatusDeleted Status = "deleted"
	// StatusExpired means the atom passed its TTL or invalid_at time.
	StatusExpired Status = "expired"
	// StatusCandidate means the atom awaits adjudication.
	StatusCandidate Status = "candidate"
)

// Valid reports whether s is a supported status.
func (s Status) Valid() bool {
	switch s {
	case StatusActive, StatusSuperseded, StatusDeleted, StatusExpired, StatusCandidate:
		return true
	default:
		return false
	}
}

// IsActive reports whether the atom participates in active queries.
func (s Status) IsActive() bool { return s == StatusActive }

// String returns the wire representation of s.
func (s Status) String() string { return string(s) }

// Trust records where an atom came from and how much it may be trusted.
type Trust string

const (
	// TrustUser means the user stated it directly.
	TrustUser Trust = "user"
	// TrustTool means a tool or command produced it.
	TrustTool Trust = "tool"
	// TrustExternal means an external or imported source produced it.
	TrustExternal Trust = "external"
	// TrustDerived means the system inferred it from other atoms.
	TrustDerived Trust = "derived"
)

// Valid reports whether t is a supported trust level.
func (t Trust) Valid() bool {
	switch t {
	case TrustUser, TrustTool, TrustExternal, TrustDerived:
		return true
	default:
		return false
	}
}

// String returns the wire representation of t.
func (t Trust) String() string { return string(t) }

// IsUntrusted reports whether t must be fenced as quoted data when injected.
func (t Trust) IsUntrusted() bool { return t == TrustTool || t == TrustExternal }

// Visibility is the sharing boundary of an atom.
type Visibility string

const (
	// VisibilityPrivate is readable only by the owning agent.
	VisibilityPrivate Visibility = "private"
	// VisibilityNamespace is readable by agents in the namespace.
	VisibilityNamespace Visibility = "namespace"
	// VisibilityGlobal is readable by every agent.
	VisibilityGlobal Visibility = "global"
)

// Valid reports whether v is a supported visibility.
func (v Visibility) Valid() bool {
	switch v {
	case VisibilityPrivate, VisibilityNamespace, VisibilityGlobal:
		return true
	default:
		return false
	}
}

// String returns the wire representation of v.
func (v Visibility) String() string { return string(v) }

// Polarity states whether a claim asserts or negates its predicate.
type Polarity string

const (
	// PolarityPositive asserts the predicate.
	PolarityPositive Polarity = "positive"
	// PolarityNegative negates the predicate.
	PolarityNegative Polarity = "negative"
)

// Valid reports whether p is a supported polarity.
func (p Polarity) Valid() bool {
	switch p {
	case PolarityPositive, PolarityNegative:
		return true
	default:
		return false
	}
}

// String returns the wire representation of p.
func (p Polarity) String() string { return string(p) }

// Cardinality controls how a predicate accumulates values.
type Cardinality string

const (
	// CardinalitySingle means a new value supersedes the previous one.
	CardinalitySingle Cardinality = "single"
	// CardinalityMulti means values accumulate until retired.
	CardinalityMulti Cardinality = "multi"
)

// Valid reports whether c is a supported cardinality.
func (c Cardinality) Valid() bool {
	switch c {
	case CardinalitySingle, CardinalityMulti:
		return true
	default:
		return false
	}
}

// String returns the wire representation of c.
func (c Cardinality) String() string { return string(c) }

// LinkType classifies a memory-to-memory link.
type LinkType string

const (
	// LinkSupports means the target atom corroborates the source atom.
	LinkSupports LinkType = "supports"
	// LinkContradicts means the target atom conflicts with the source atom.
	LinkContradicts LinkType = "contradicts"
	// LinkRefines means the target atom narrows or updates the source atom.
	LinkRefines LinkType = "refines"
	// LinkDerivedFrom means the source atom was extracted from the target atom.
	LinkDerivedFrom LinkType = "derived_from"
	// LinkMentions means the source atom mentions the target atom.
	LinkMentions LinkType = "mentions"
)

// Valid reports whether l is a supported link type.
func (l LinkType) Valid() bool {
	switch l {
	case LinkSupports, LinkContradicts, LinkRefines, LinkDerivedFrom, LinkMentions:
		return true
	default:
		return false
	}
}

// String returns the wire representation of l.
func (l LinkType) String() string { return string(l) }

// MemoryEventType classifies an append-only audit event.
type MemoryEventType string

const (
	// MemoryEventCreated records the first insertion of an atom.
	MemoryEventCreated MemoryEventType = "created"
	// MemoryEventUpdated records an access-preserving metadata change.
	MemoryEventUpdated MemoryEventType = "updated"
	// MemoryEventSuperseded records a new version replacing an atom.
	MemoryEventSuperseded MemoryEventType = "superseded"
	// MemoryEventDeleted records a soft delete.
	MemoryEventDeleted MemoryEventType = "deleted"
	// MemoryEventExpired records TTL or validity expiry.
	MemoryEventExpired MemoryEventType = "expired"
	// MemoryEventAccessed records a read of an atom.
	MemoryEventAccessed MemoryEventType = "accessed"
	// MemoryEventRestored records a restore from deleted or expired.
	MemoryEventRestored MemoryEventType = "restored"
	// MemoryEventVerified records an independent confirmation that refreshed
	// verified_at (V5.1 S4: the only write that extends a state atom's life).
	MemoryEventVerified MemoryEventType = "verified"
)

// Valid reports whether e is a supported memory event type.
func (e MemoryEventType) Valid() bool {
	switch e {
	case MemoryEventCreated, MemoryEventUpdated, MemoryEventSuperseded, MemoryEventDeleted,
		MemoryEventExpired, MemoryEventAccessed, MemoryEventRestored, MemoryEventVerified:
		return true
	default:
		return false
	}
}

// String returns the wire representation of e.
func (e MemoryEventType) String() string { return string(e) }

// FactClass splits fact atoms into mutable system state and evergreen
// knowledge. The empty value is the legacy default and behaves as evergreen.
type FactClass string

const (
	// FactClassState marks a claim about mutable system state whose validity
	// decays without re-verification.
	FactClassState FactClass = "state"
	// FactClassEvergreen marks durable knowledge with no validity horizon.
	FactClassEvergreen FactClass = "evergreen"
)

// Valid reports whether f is a supported fact class, including the legacy
// empty value.
func (f FactClass) Valid() bool {
	switch f {
	case "", FactClassState, FactClassEvergreen:
		return true
	default:
		return false
	}
}

// IsState reports whether the atom is classified as mutable state.
func (f FactClass) IsState() bool { return f == FactClassState }

// String returns the wire representation of f.
func (f FactClass) String() string { return string(f) }

// JobKind is the work a background job performs.
type JobKind string

const (
	// JobExtract runs the extraction pipeline.
	JobExtract JobKind = "extract"
	// JobDedupe finds and merges duplicates.
	JobDedupe JobKind = "dedupe"
	// JobConsolidate merges related atoms.
	JobConsolidate JobKind = "consolidate"
	// JobExpire retires atoms past their validity or TTL.
	JobExpire JobKind = "expire"
	// JobReextract rebuilds atoms from retained source events.
	JobReextract JobKind = "reextract"
	// JobBackfill populates indexes or projections.
	JobBackfill JobKind = "backfill"
	// JobProbe executes one watch.json observation probe (V5.1 S3).
	JobProbe JobKind = "probe"
)

// Valid reports whether k is a supported job kind.
func (k JobKind) Valid() bool {
	switch k {
	case JobExtract, JobDedupe, JobConsolidate, JobExpire, JobReextract, JobBackfill, JobProbe:
		return true
	default:
		return false
	}
}

// String returns the wire representation of k.
func (k JobKind) String() string { return string(k) }

// JobStatus is the lifecycle state of a background job.
type JobStatus string

const (
	// JobPending is queued and not yet leased.
	JobPending JobStatus = "pending"
	// JobRunning holds a lease and executes.
	JobRunning JobStatus = "running"
	// JobDone finished successfully.
	JobDone JobStatus = "done"
	// JobFailed exhausted its retries or hit a permanent error.
	JobFailed JobStatus = "failed"
	// JobCanceled was cancelled before completion.
	JobCanceled JobStatus = "canceled"
)

// Valid reports whether s is a supported job status.
func (s JobStatus) Valid() bool {
	switch s {
	case JobPending, JobRunning, JobDone, JobFailed, JobCanceled:
		return true
	default:
		return false
	}
}

// String returns the wire representation of s.
func (s JobStatus) String() string { return string(s) }

// SharePermission is the access a share grants.
type SharePermission string

const (
	// ShareRead grants read access.
	ShareRead SharePermission = "read"
	// ShareWrite grants read and write access.
	ShareWrite SharePermission = "write"
)

// Valid reports whether p is a supported share permission.
func (p SharePermission) Valid() bool {
	switch p {
	case ShareRead, ShareWrite:
		return true
	default:
		return false
	}
}

// String returns the wire representation of p.
func (p SharePermission) String() string { return string(p) }

// SourceType classifies the origin of a source event.
type SourceType string

const (
	// SourceMessage is a chat message.
	SourceMessage SourceType = "message"
	// SourceTool is a tool invocation or its result.
	SourceTool SourceType = "tool"
	// SourceFile is an imported file.
	SourceFile SourceType = "file"
	// SourceImport is a structured import from another memory system.
	SourceImport SourceType = "import"
	// SourceAPI is a direct API or CLI write.
	SourceAPI SourceType = "api"
)

// Valid reports whether s is a supported source type.
func (s SourceType) Valid() bool {
	switch s {
	case SourceMessage, SourceTool, SourceFile, SourceImport, SourceAPI:
		return true
	default:
		return false
	}
}

// String returns the wire representation of s.
func (s SourceType) String() string { return string(s) }

// EntityType classifies a graph entity.
type EntityType string

const (
	// EntityPerson is a human.
	EntityPerson EntityType = "person"
	// EntityPlace is a location.
	EntityPlace EntityType = "place"
	// EntityOrganization is a company or institution.
	EntityOrganization EntityType = "organization"
	// EntityProject is a project or repository.
	EntityProject EntityType = "project"
	// EntityConcept is an abstract concept.
	EntityConcept EntityType = "concept"
	// EntityOther is any other entity type.
	EntityOther EntityType = "other"
)

// Valid reports whether e is a supported entity type.
func (e EntityType) Valid() bool {
	switch e {
	case EntityPerson, EntityPlace, EntityOrganization, EntityProject, EntityConcept, EntityOther:
		return true
	default:
		return false
	}
}

// String returns the wire representation of e.
func (e EntityType) String() string { return string(e) }

// LiteralType is the value type of a literal claim object.
type LiteralType string

const (
	// LiteralText is a plain string value.
	LiteralText LiteralType = "text"
	// LiteralNumber is a numeric value.
	LiteralNumber LiteralType = "number"
	// LiteralDate is an ISO-8601 date or timestamp.
	LiteralDate LiteralType = "date"
	// LiteralBoolean is a true/false value.
	LiteralBoolean LiteralType = "boolean"
)

// Valid reports whether l is a supported literal type.
func (l LiteralType) Valid() bool {
	switch l {
	case LiteralText, LiteralNumber, LiteralDate, LiteralBoolean:
		return true
	default:
		return false
	}
}

// String returns the wire representation of l.
func (l LiteralType) String() string { return string(l) }
