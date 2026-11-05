package domain

import (
	"errors"
	"math"
	"strings"
	"testing"
	"time"
)

func timePtr(t time.Time) *time.Time { return &t }

func baseAtom() Atom {
	eventTime := time.Date(2026, 11, 5, 10, 0, 0, 0, time.UTC)
	return Atom{
		ID:          "atom-1",
		RootID:      "atom-1",
		Version:     1,
		NamespaceID: "ns-1",
		OwnerAgent:  "agent-main",
		Visibility:  VisibilityPrivate,
		Kind:        KindFact,
		Text:        "Ada lives in Zurich.",
		Claim: Claim{
			Subject:   EntityRef{ID: "ent-ada", Name: "Ada", Type: EntityPerson},
			Predicate: "lives_in",
			Object:    ClaimObject{Literal: "Zurich", LiteralType: LiteralText},
			Polarity:  PolarityPositive,
		},
		Evidence:    Evidence{SourceEventID: "src-1", Span: "Ada lives in Zurich."},
		Trust:       TrustUser,
		Confidence:  0.9,
		Importance:  0.5,
		Status:      StatusActive,
		EventTime:   &eventTime,
		RecordedAt:  eventTime,
		ContentHash: "sha256:abc",
	}
}

func TestAtomValidate(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(*Atom)
		want   error
	}{
		{
			name:   "valid atom with evidence",
			mutate: nil,
			want:   nil,
		},
		{
			name:   "explicit valid_from wins over event time",
			mutate: func(a *Atom) { a.ValidFrom = timePtr(a.EventTime.Add(time.Hour)) },
			want:   nil,
		},
		{
			name:   "no event time falls back to recorded time",
			mutate: func(a *Atom) { a.EventTime = nil },
			want:   nil,
		},
		{
			name:   "valid_to equal to derived valid_from is allowed",
			mutate: func(a *Atom) { a.ValidTo = timePtr(*a.EventTime) },
			want:   nil,
		},
		{
			name: "object may be an entity instead of a literal",
			mutate: func(a *Atom) {
				a.Claim.Object = ClaimObject{Entity: &EntityRef{ID: "ent-zurich", Name: "Zurich", Type: EntityPlace}}
			},
			want: nil,
		},
		{
			name: "scores at the inclusive bounds are allowed",
			mutate: func(a *Atom) {
				a.Confidence = 0
				a.Importance = 1
			},
			want: nil,
		},
		{
			name:   "derived trust is accepted",
			mutate: func(a *Atom) { a.Trust = TrustDerived },
			want:   nil,
		},
		{
			name:   "note kind is accepted",
			mutate: func(a *Atom) { a.Kind = KindNote },
			want:   nil,
		},
		{
			name:   "candidate status is accepted",
			mutate: func(a *Atom) { a.Status = StatusCandidate },
			want:   nil,
		},
		{
			name:   "subject may be referenced by id only",
			mutate: func(a *Atom) { a.Claim.Subject.Name = "" },
			want:   nil,
		},
		{
			name:   "missing id is rejected",
			mutate: func(a *Atom) { a.ID = "" },
			want:   ErrMissingID,
		},
		{
			name:   "blank id is rejected",
			mutate: func(a *Atom) { a.ID = "   " },
			want:   ErrMissingID,
		},
		{
			name:   "missing namespace is rejected",
			mutate: func(a *Atom) { a.NamespaceID = "" },
			want:   ErrMissingNamespace,
		},
		{
			name:   "zero recorded_at is rejected",
			mutate: func(a *Atom) { a.RecordedAt = time.Time{} },
			want:   ErrMissingRecordedAt,
		},
		{
			name:   "empty text is rejected",
			mutate: func(a *Atom) { a.Text = "" },
			want:   ErrTextTooShort,
		},
		{
			name:   "whitespace text is rejected",
			mutate: func(a *Atom) { a.Text = "   " },
			want:   ErrTextTooShort,
		},
		{
			name:   "oversized text is rejected",
			mutate: func(a *Atom) { a.Text = strings.Repeat("a", MaxTextLength+1) },
			want:   ErrTextTooLong,
		},
		{
			name:   "missing evidence span is rejected",
			mutate: func(a *Atom) { a.Evidence.Span = "" },
			want:   ErrMissingEvidence,
		},
		{
			name:   "whitespace evidence span is rejected",
			mutate: func(a *Atom) { a.Evidence.Span = "   " },
			want:   ErrMissingEvidence,
		},
		{
			name: "inverted evidence offsets are rejected",
			mutate: func(a *Atom) {
				a.Evidence.Start = 10
				a.Evidence.End = 5
			},
			want: ErrInvalidEvidence,
		},
		{
			name:   "missing subject is rejected",
			mutate: func(a *Atom) { a.Claim.Subject = EntityRef{} },
			want:   ErrMissingSubject,
		},
		{
			name:   "blank predicate is rejected",
			mutate: func(a *Atom) { a.Claim.Predicate = "   " },
			want:   ErrMissingPredicate,
		},
		{
			name:   "missing object is rejected",
			mutate: func(a *Atom) { a.Claim.Object = ClaimObject{} },
			want:   ErrMissingObject,
		},
		{
			name: "object with both entity and literal is rejected",
			mutate: func(a *Atom) {
				a.Claim.Object.Entity = &EntityRef{ID: "ent-zurich", Name: "Zurich", Type: EntityPlace}
			},
			want: ErrAmbiguousObject,
		},
		{
			name:   "unknown literal type is rejected",
			mutate: func(a *Atom) { a.Claim.Object.LiteralType = LiteralType("blob") },
			want:   ErrInvalidLiteralType,
		},
		{
			name:   "unknown kind is rejected",
			mutate: func(a *Atom) { a.Kind = Kind("opinion") },
			want:   ErrInvalidKind,
		},
		{
			name:   "empty kind is rejected",
			mutate: func(a *Atom) { a.Kind = "" },
			want:   ErrInvalidKind,
		},
		{
			name:   "unknown status is rejected",
			mutate: func(a *Atom) { a.Status = Status("zombie") },
			want:   ErrInvalidStatus,
		},
		{
			name:   "empty status is rejected",
			mutate: func(a *Atom) { a.Status = "" },
			want:   ErrInvalidStatus,
		},
		{
			name:   "trust outside the enum is rejected",
			mutate: func(a *Atom) { a.Trust = Trust("root") },
			want:   ErrInvalidTrust,
		},
		{
			name:   "uppercase trust is rejected",
			mutate: func(a *Atom) { a.Trust = Trust("USER") },
			want:   ErrInvalidTrust,
		},
		{
			name:   "unknown visibility is rejected",
			mutate: func(a *Atom) { a.Visibility = Visibility("public") },
			want:   ErrInvalidVisibility,
		},
		{
			name:   "empty visibility is rejected",
			mutate: func(a *Atom) { a.Visibility = "" },
			want:   ErrInvalidVisibility,
		},
		{
			name:   "unknown polarity is rejected",
			mutate: func(a *Atom) { a.Claim.Polarity = Polarity("neutral") },
			want:   ErrInvalidPolarity,
		},
		{
			name:   "empty polarity is rejected",
			mutate: func(a *Atom) { a.Claim.Polarity = "" },
			want:   ErrInvalidPolarity,
		},
		{
			name:   "zero version is rejected",
			mutate: func(a *Atom) { a.Version = 0 },
			want:   ErrInvalidVersion,
		},
		{
			name:   "negative version is rejected",
			mutate: func(a *Atom) { a.Version = -1 },
			want:   ErrInvalidVersion,
		},
		{
			name: "valid_to before explicit valid_from is rejected",
			mutate: func(a *Atom) {
				a.ValidFrom = timePtr(*a.EventTime)
				a.ValidTo = timePtr(a.EventTime.Add(-time.Second))
			},
			want: ErrInvalidValidity,
		},
		{
			name:   "valid_to before event time with nil valid_from is rejected",
			mutate: func(a *Atom) { a.ValidTo = timePtr(a.EventTime.Add(-time.Second)) },
			want:   ErrInvalidValidity,
		},
		{
			name: "valid_to before recorded time with no event time is rejected",
			mutate: func(a *Atom) {
				a.EventTime = nil
				a.ValidTo = timePtr(a.RecordedAt.Add(-time.Second))
			},
			want: ErrInvalidValidity,
		},
		{
			name:   "expires_at before recorded_at is rejected",
			mutate: func(a *Atom) { a.ExpiresAt = timePtr(a.RecordedAt.Add(-time.Second)) },
			want:   ErrInvalidValidity,
		},
		{
			name:   "confidence below zero is rejected",
			mutate: func(a *Atom) { a.Confidence = -0.01 },
			want:   ErrInvalidScore,
		},
		{
			name:   "confidence above one is rejected",
			mutate: func(a *Atom) { a.Confidence = 1.01 },
			want:   ErrInvalidScore,
		},
		{
			name:   "NaN confidence is rejected",
			mutate: func(a *Atom) { a.Confidence = math.NaN() },
			want:   ErrInvalidScore,
		},
		{
			name:   "importance below zero is rejected",
			mutate: func(a *Atom) { a.Importance = -0.01 },
			want:   ErrInvalidScore,
		},
		{
			name:   "importance above one is rejected",
			mutate: func(a *Atom) { a.Importance = 1.01 },
			want:   ErrInvalidScore,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			atom := baseAtom()
			if tt.mutate != nil {
				tt.mutate(&atom)
			}

			err := atom.Validate()
			if tt.want == nil {
				if err != nil {
					t.Fatalf("Validate() = %v, want nil", err)
				}
				return
			}
			if !errors.Is(err, tt.want) {
				t.Fatalf("Validate() = %v, want errors.Is(_, %v)", err, tt.want)
			}
			var validationErr *ValidationError
			if !errors.As(err, &validationErr) {
				t.Fatalf("Validate() error %T is not a *ValidationError", err)
			}
			if validationErr.Field == "" {
				t.Fatal("ValidationError.Field is empty")
			}
		})
	}
}

func TestAtomValidityDerivation(t *testing.T) {
	t.Run("event time anchors valid_from", func(t *testing.T) {
		atom := baseAtom()
		atom.ValidFrom = nil

		if got, want := atom.EffectiveValidFrom(), *atom.EventTime; !got.Equal(want) {
			t.Fatalf("EffectiveValidFrom() = %v, want %v", got, want)
		}

		atom.Normalize()
		if atom.ValidFrom == nil {
			t.Fatal("Normalize() left ValidFrom nil")
		}
		if !atom.ValidFrom.Equal(*atom.EventTime) {
			t.Fatalf("Normalize() ValidFrom = %v, want %v", *atom.ValidFrom, *atom.EventTime)
		}
	})

	t.Run("recorded time is the fallback", func(t *testing.T) {
		atom := baseAtom()
		atom.EventTime = nil
		atom.ValidFrom = nil

		if got := atom.EffectiveValidFrom(); !got.Equal(atom.RecordedAt) {
			t.Fatalf("EffectiveValidFrom() = %v, want %v", got, atom.RecordedAt)
		}

		atom.Normalize()
		if atom.ValidFrom == nil {
			t.Fatal("Normalize() left ValidFrom nil")
		}
		if !atom.ValidFrom.Equal(atom.RecordedAt) {
			t.Fatalf("Normalize() ValidFrom = %v, want %v", *atom.ValidFrom, atom.RecordedAt)
		}
	})

	t.Run("explicit valid_from is not overwritten", func(t *testing.T) {
		atom := baseAtom()
		explicit := atom.RecordedAt.Add(-24 * time.Hour)
		atom.ValidFrom = &explicit

		if got := atom.EffectiveValidFrom(); !got.Equal(explicit) {
			t.Fatalf("EffectiveValidFrom() = %v, want %v", got, explicit)
		}

		atom.Normalize()
		if atom.ValidFrom == nil || !atom.ValidFrom.Equal(explicit) {
			t.Fatalf("Normalize() ValidFrom = %v, want %v", atom.ValidFrom, explicit)
		}
	})

	t.Run("normalize fills root_id and version", func(t *testing.T) {
		atom := baseAtom()
		atom.RootID = ""
		atom.Version = 0

		atom.Normalize()
		if atom.RootID != atom.ID {
			t.Fatalf("Normalize() RootID = %q, want %q", atom.RootID, atom.ID)
		}
		if atom.Version != 1 {
			t.Fatalf("Normalize() Version = %d, want 1", atom.Version)
		}
	})
}

func TestOtherValidators(t *testing.T) {
	recordedAt := time.Date(2026, 11, 5, 10, 0, 0, 0, time.UTC)

	validNamespace := Namespace{ID: "ns-1", Name: "default"}
	validAgent := Agent{ID: "agent-1", NamespaceID: "ns-1", Name: "main"}
	validPredicate := Predicate{Name: "lives_in", Cardinality: CardinalitySingle}
	validShare := Share{
		ID:             "share-1",
		NamespaceID:    "ns-1",
		AtomID:         "atom-1",
		GrantedToAgent: "agent-2",
		Permission:     ShareRead,
	}
	validEntity := Entity{ID: "ent-1", NamespaceID: "ns-1", Name: "Ada", Type: EntityPerson}
	validEdge := Edge{
		ID:           "edge-1",
		NamespaceID:  "ns-1",
		FromEntityID: "ent-1",
		ToEntityID:   "ent-2",
		Predicate:    "knows",
		Confidence:   0.8,
		ValidFrom:    &recordedAt,
		RecordedAt:   recordedAt,
	}
	validLink := AtomLink{FromAtomID: "atom-1", ToAtomID: "atom-2", Type: LinkSupports}
	validSource := SourceEvent{
		ID:          "src-1",
		NamespaceID: "ns-1",
		Type:        SourceMessage,
		Content:     "Ada lives in Zurich.",
		Trust:       TrustUser,
		RecordedAt:  recordedAt,
	}
	validMemoryEvent := MemoryEvent{
		AtomID:      "atom-1",
		NamespaceID: "ns-1",
		Type:        MemoryEventCreated,
		RecordedAt:  recordedAt,
	}
	validJob := Job{
		ID:          "job-1",
		NamespaceID: "ns-1",
		Kind:        JobExtract,
		Status:      JobPending,
		MaxAttempts: 3,
	}

	tests := []struct {
		name     string
		validate func() error
		want     error
	}{
		{"valid namespace", validNamespace.Validate, nil},
		{"namespace missing name", func() error {
			item := validNamespace
			item.Name = ""
			return item.Validate()
		}, ErrMissingField},
		{"valid agent", validAgent.Validate, nil},
		{"agent missing name", func() error {
			item := validAgent
			item.Name = ""
			return item.Validate()
		}, ErrMissingField},
		{"valid predicate", validPredicate.Validate, nil},
		{"predicate bad cardinality", func() error {
			item := validPredicate
			item.Cardinality = Cardinality("many")
			return item.Validate()
		}, ErrInvalidCardinality},
		{"valid share", validShare.Validate, nil},
		{"share bad permission", func() error {
			item := validShare
			item.Permission = SharePermission("admin")
			return item.Validate()
		}, ErrInvalidPermission},
		{"valid entity", validEntity.Validate, nil},
		{"entity bad type", func() error {
			item := validEntity
			item.Type = EntityType("alien")
			return item.Validate()
		}, ErrInvalidEntityType},
		{"valid edge", validEdge.Validate, nil},
		{"edge inverted validity", func() error {
			item := validEdge
			item.ValidTo = timePtr(recordedAt.Add(-time.Second))
			return item.Validate()
		}, ErrInvalidValidity},
		{"valid atom link", validLink.Validate, nil},
		{"atom link to itself", func() error {
			item := validLink
			item.ToAtomID = item.FromAtomID
			return item.Validate()
		}, ErrSelfLink},
		{"valid source event", validSource.Validate, nil},
		{"source event bad trust", func() error {
			item := validSource
			item.Trust = Trust("anon")
			return item.Validate()
		}, ErrInvalidTrust},
		{"valid memory event", validMemoryEvent.Validate, nil},
		{"memory event bad type", func() error {
			item := validMemoryEvent
			item.Type = MemoryEventType("exploded")
			return item.Validate()
		}, ErrInvalidEventType},
		{"valid job", validJob.Validate, nil},
		{"job attempts exceed max", func() error {
			item := validJob
			item.Attempts = 4
			return item.Validate()
		}, ErrInvalidAttempts},
		{"valid claim", baseAtom().Claim.Validate, nil},
		{"claim missing subject", func() error {
			item := baseAtom().Claim
			item.Subject = EntityRef{}
			return item.Validate()
		}, ErrMissingSubject},
		{"claim ambiguous object", func() error {
			item := baseAtom().Claim
			item.Object.Entity = &EntityRef{ID: "ent-zurich", Name: "Zurich", Type: EntityPlace}
			return item.Validate()
		}, ErrAmbiguousObject},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := tt.validate()
			if tt.want == nil {
				if err != nil {
					t.Fatalf("Validate() = %v, want nil", err)
				}
				return
			}
			if !errors.Is(err, tt.want) {
				t.Fatalf("Validate() = %v, want errors.Is(_, %v)", err, tt.want)
			}
		})
	}
}
