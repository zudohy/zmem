package daemon

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"log"
	"strings"
	"time"

	"zmem/internal/domain"
	"zmem/internal/llm"
	"zmem/internal/store"
)

// extractionImportanceCap is the F1 wall: extraction can never write into
// core-block territory (>= 0.9). That band is reserved for the consolidation
// layer and operator tools; without the cap an LLM-assigned 0.95 would
// promote an extracted atom straight into the pinned block.
const extractionImportanceCap = 0.89

// stateImportanceCap keeps mutable state atoms below both evergreen facts
// (0.89) and verified procedures (0.92): transient claims rank by recency and
// verification, never by pinned importance.
const stateImportanceCap = 0.69

func cappedImportance(value float64) float64 {
	scored := score(value, 0.5)
	if scored > extractionImportanceCap {
		return extractionImportanceCap
	}
	return scored
}

// factClassOf normalizes the extractor's fact_class output: only an explicit
// "state" is mutable state; everything else is evergreen.
func factClassOf(raw string) domain.FactClass {
	if strings.EqualFold(strings.TrimSpace(raw), string(domain.FactClassState)) {
		return domain.FactClassState
	}
	return domain.FactClassEvergreen
}

func (s *Server) commitLLM(ctx context.Context, event domain.SourceEvent, agent authenticatedAgent, visibility domain.Visibility, result llm.Result) ([]store.AtomCommitResult, int, error) {
	entities := make(map[string]domain.EntityRef)
	for _, entity := range result.Entities {
		ref, err := s.ensureLLMEntity(ctx, agent.NamespaceID, entity.Name, entity.Type)
		if err != nil {
			return nil, 0, err
		}
		entities[strings.ToLower(strings.TrimSpace(entity.Name))] = ref
	}

	results := make([]store.AtomCommitResult, 0, len(result.Atoms))
	rejected := 0
	for index, candidate := range result.Atoms {
		span := strings.TrimSpace(candidate.SourceSpan)
		start := strings.Index(event.Content, span)
		if span != "" && start < 0 {
			span = ""
			start = -1
		}
		if span == "" && strings.TrimSpace(candidate.Operation) == "" {
			rejected++
			continue
		}
		if start < 0 {
			start = 0
		}
		subject, err := s.ensureLLMEntity(ctx, agent.NamespaceID, candidate.Subject, "")
		if err != nil {
			return nil, rejected, err
		}
		object := domain.ClaimObject{Literal: candidate.Object, LiteralType: domain.LiteralText}
		if ref, ok := entities[strings.ToLower(strings.TrimSpace(candidate.Object))]; ok {
			object = domain.ClaimObject{Entity: &ref}
		}
		kind := domain.Kind(strings.TrimSpace(candidate.Kind))
		if !kind.Valid() {
			kind = domain.KindNote
		}
		factClass := factClassOf(candidate.FactClass)
		qualifiers := map[string]string{}
		if len(candidate.Topics) > 0 {
			qualifiers["topics"] = strings.Join(candidate.Topics, ",")
		}
		atom := domain.Atom{
			ID:          "llm-atom-" + shortHash(event.ID+fmt.Sprintf("%d", index)+candidate.Text),
			RootID:      "",
			Version:     1,
			NamespaceID: agent.NamespaceID,
			OwnerAgent:  agent.ID,
			Visibility:  visibility,
			Kind:        kind,
			Text:        candidate.Text,
			Claim: domain.Claim{
				Subject:    subject,
				Predicate:  candidate.Predicate,
				Object:     object,
				Qualifiers: qualifiers,
				Polarity:   domain.PolarityPositive,
			},
			Evidence: domain.Evidence{
				SourceEventID: event.ID,
				Span:          span,
				Start:         start,
				End:           start + len(span),
			},
			Trust:      domain.TrustUser,
			Confidence: score(candidate.Confidence, 0.7),
			Importance: cappedImportance(candidate.Importance),
			Status:     domain.StatusActive,
			ValidFrom:  parseDate(candidate.ValidFrom),
			ValidTo:    parseDate(candidate.ValidTo),
			RecordedAt: event.RecordedAt,
			FactClass:  factClass,
		}
		if factClass.IsState() {
			if atom.Importance > stateImportanceCap {
				atom.Importance = stateImportanceCap
			}
			if atom.ValidFrom == nil {
				anchor := event.RecordedAt
				atom.ValidFrom = &anchor
			}
			verified := *atom.ValidFrom
			atom.VerifiedAt = &verified
		}
		atom.RootID = atom.ID
		switch strings.ToLower(strings.TrimSpace(candidate.Operation)) {
		case "delete":
			validTo := parseDate(candidate.ValidTo)
			if validTo == nil {
				fallback := s.now()
				validTo = &fallback
			}
			if err := s.store.InvalidateAtom(ctx, candidate.RefID, agent.NamespaceID, *validTo, candidate.Text); err != nil {
				rejected++
				continue
			}
			results = append(results, store.AtomCommitResult{Atom: domain.Atom{ID: candidate.RefID}})
		case "update":
			updated, err := s.store.SupersedeAtom(ctx, candidate.RefID, atom, agent.ID)
			if err != nil {
				rejected++
				continue
			}
			results = append(results, store.AtomCommitResult{Atom: updated, SupersededID: candidate.RefID})
		default:
			committed, err := s.store.CommitAtom(ctx, atom)
			if err != nil {
				return nil, rejected, err
			}
			results = append(results, committed)
			if committed.Deduped {
				s.noteIndependentCorroboration(ctx, event, agent, committed.Atom)
			}
		}
	}

	for index, edge := range result.Edges {
		source, sourceOK := entities[strings.ToLower(strings.TrimSpace(edge.Source))]
		target, targetOK := entities[strings.ToLower(strings.TrimSpace(edge.Target))]
		if !sourceOK || !targetOK {
			continue
		}
		relation := strings.TrimSpace(edge.Relation)
		if relation == "" {
			relation = "RELATED_TO"
		}
		fact := strings.TrimSpace(edge.Fact)
		if fact == "" {
			fact = source.Name + " " + relation + " " + target.Name
		}
		_, _ = s.store.InsertEdge(ctx, domain.Edge{
			ID:           "llm-edge-" + shortHash(event.ID+fmt.Sprintf("%d", index)+edge.Source+edge.Target+relation),
			NamespaceID:  agent.NamespaceID,
			FromEntityID: source.ID,
			ToEntityID:   target.ID,
			Predicate:    relation,
			Fact:         fact,
			Confidence:   score(edge.Confidence, 0.7),
			ValidFrom:    parseDate(edge.ValidFrom),
			ValidTo:      parseDate(edge.ValidTo),
			RecordedAt:   event.RecordedAt,
			Metadata:     map[string]string{"extractor": "llm", "source_event_id": event.ID},
		})
	}
	return results, rejected, nil
}

// noteIndependentCorroboration implements the S5 dual-source verification
// entry: a re-assertion that dedupes onto an existing state atom refreshes
// its verified_at only when the two assertions came from different sessions
// and the newer one is a user message, not a tool-derived echo. Same-session
// restatements verify nothing — they ride the normal access path.
func (s *Server) noteIndependentCorroboration(ctx context.Context, event domain.SourceEvent, agent authenticatedAgent, existing domain.Atom) {
	if !existing.FactClass.IsState() {
		return
	}
	sourceID := strings.TrimSpace(existing.Evidence.SourceEventID)
	if sourceID == "" || sourceID == event.ID {
		return
	}
	if event.Type != domain.SourceMessage || strings.TrimSpace(event.SessionID) == "" {
		return
	}
	origin, err := s.store.GetSourceEvent(ctx, sourceID)
	if err != nil {
		return
	}
	if strings.TrimSpace(origin.SessionID) == "" || origin.SessionID == event.SessionID {
		return
	}
	// The corroborator is session-scoped so the same agent asserting from a
	// different session still registers as an independent source.
	corroborator := event.SessionID + ":" + agent.ID
	if err := s.store.RecordVerification(ctx, existing.ID, corroborator, s.now().UTC()); err != nil {
		log.Printf("zmem: corroboration verification for atom %s failed: %v", existing.ID, err)
		return
	}
	// Repoint the evidence to the latest confirming event so the next
	// same-session restatement is recognized as non-independent.
	if err := s.store.TouchAtomEvidence(ctx, existing.ID, event.ID); err != nil {
		log.Printf("zmem: touch evidence for atom %s: %v", existing.ID, err)
	}
}

func (s *Server) ensureLLMEntity(ctx context.Context, namespaceID, name, typeName string) (domain.EntityRef, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return domain.EntityRef{}, fmt.Errorf("daemon: llm entity name is empty")
	}
	if existing, err := s.store.FindEntityByCanonicalName(ctx, namespaceID, name); err == nil {
		return domain.EntityRef{ID: existing.ID, Name: existing.Name, Type: existing.Type}, nil
	}
	entity, err := s.store.InsertEntity(ctx, domain.Entity{
		ID:          "llm-ent-" + shortHash(namespaceID+name),
		NamespaceID: namespaceID,
		Name:        name,
		Type:        entityType(typeName),
		Metadata:    map[string]string{"extractor": "llm"},
	})
	if err != nil {
		if existing, findErr := s.store.FindEntityByCanonicalName(ctx, namespaceID, name); findErr == nil {
			return domain.EntityRef{ID: existing.ID, Name: existing.Name, Type: existing.Type}, nil
		}
		return domain.EntityRef{}, err
	}
	return domain.EntityRef{ID: entity.ID, Name: entity.Name, Type: entity.Type}, nil
}

func entityType(raw string) domain.EntityType {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "person":
		return domain.EntityPerson
	case "place":
		return domain.EntityPlace
	case "organization":
		return domain.EntityOrganization
	case "project":
		return domain.EntityProject
	case "concept", "tool":
		return domain.EntityConcept
	default:
		return domain.EntityOther
	}
}

func parseDate(raw string) *time.Time {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	for _, layout := range []string{time.RFC3339, "2006-01-02", time.RFC3339Nano} {
		if parsed, err := time.Parse(layout, raw); err == nil {
			return &parsed
		}
	}
	return nil
}

func score(value, fallback float64) float64 {
	if value < 0 {
		return fallback
	}
	if value > 1 {
		return 1
	}
	if value == 0 {
		return fallback
	}
	return value
}

func shortHash(value string) string {
	sum := sha256.Sum256([]byte(value))
	return hex.EncodeToString(sum[:])[:24]
}
