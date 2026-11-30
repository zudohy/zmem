package daemon

import (
	"context"
	"log"
	"net/http"
	"regexp"
	"strings"
	"time"

	"zmem/internal/domain"
	"zmem/internal/llm"
	"zmem/internal/store"
)

// statePattern matches the text shapes of mutable system state: versions,
// ports, addresses, paths, processes, and "褰撳墠" style present-tense claims.
// It is the regex fallback of the V5.1 fact migration; the LLM batch
// classification is deliberately not wired yet (design v5.1: regex is the
// sanctioned fallback, LLM is a later refinement).
var statePattern = regexp.MustCompile(`(?i)(当前|version|版本|schema|端口|地址|监听|PID|二进制名|分支|HEAD|提交|listening|binary)`)

// ClassifyFactText classifies one fact atom's text as mutable state or
// evergreen knowledge using the migration regex.
func ClassifyFactText(text string) domain.FactClass {
	if statePattern.MatchString(strings.TrimSpace(text)) {
		return domain.FactClassState
	}
	return domain.FactClassEvergreen
}

// ClassifyItem is one row of the classify report.
type ClassifyItem struct {
	ID         string `json:"id"`
	Text       string `json:"text"`
	FactClass  string `json:"fact_class"`
	VerifiedAt string `json:"verified_at,omitempty"`
	Changed    bool   `json:"changed"`
}

// ClassifyReport is the classify response in both dry-run and apply modes.
type ClassifyReport struct {
	Applied bool           `json:"applied"`
	Facts   int            `json:"facts"`
	States  int            `json:"states"`
	Items   []ClassifyItem `json:"items"`
}

// classifyBatchSize bounds one LLM classification call (the design's 3-4
// calls for a 141-atom legacy store).
const classifyBatchSize = 50

// classifyFactAtoms resolves the fact_class for every fact atom: the LLM
// batch classification is the primary path (V5.1 migration ruling); the
// regex is the fallback for atoms the model skipped, for callers without an
// extractor, and for any batch whose call failed.
func (s *Server) classifyFactAtoms(ctx context.Context, atoms []domain.Atom) map[string]domain.FactClass {
	verdicts := make(map[string]domain.FactClass, len(atoms))
	if s.llm != nil {
		for start := 0; start < len(atoms); start += classifyBatchSize {
			end := start + classifyBatchSize
			if end > len(atoms) {
				end = len(atoms)
			}
			batch := atoms[start:end]
			ids := make(map[string]bool, len(batch))
			items := make([]llm.FactItem, 0, len(batch))
			for _, atom := range batch {
				ids[atom.ID] = true
				items = append(items, llm.FactItem{ID: atom.ID, Text: atom.Text})
			}
			result, err := s.llm.ClassifyFacts(ctx, items)
			if err != nil {
				log.Printf("zmem: LLM fact classification failed, regex fallback covers batch %d-%d: %v", start, end, err)
				continue
			}
			for _, verdict := range result {
				if ids[verdict.ID] {
					verdicts[verdict.ID] = factClassOf(verdict.FactClass)
				}
			}
		}
	}
	for _, atom := range atoms {
		if _, ok := verdicts[atom.ID]; !ok {
			verdicts[atom.ID] = ClassifyFactText(atom.Text)
		}
	}
	return verdicts
}

// handleClassify runs the V5.1 fact migration: LLM-primary classification of
// active fact atoms (regex fallback per the design's degradation rule) plus
// the verified_at backfill (valid_from, else recorded_at). Dry-run is the
// default; apply is the operator's explicit opt-in.
func (s *Server) handleClassify(w http.ResponseWriter, r *http.Request, agent authenticatedAgent) {
	if !s.requireOperator(w, agent) {
		return
	}
	var req struct {
		Apply bool `json:"apply"`
	}
	if !decodeOptionalJSON(w, r, &req) {
		return
	}

	atoms, err := s.store.ListAtoms(r.Context(), store.AtomFilter{})
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", "request could not be completed")
		return
	}
	facts := make([]domain.Atom, 0, len(atoms))
	for _, atom := range atoms {
		if atom.Kind == domain.KindFact {
			facts = append(facts, atom)
		}
	}
	verdicts := s.classifyFactAtoms(r.Context(), facts)

	report := ClassifyReport{Applied: req.Apply, Items: make([]ClassifyItem, 0)}
	for _, atom := range facts {
		item := ClassifyItem{
			ID:        atom.ID,
			Text:      atom.Text,
			FactClass: string(verdicts[atom.ID]),
		}
		verified := atom.VerifiedAt
		if verified == nil {
			anchor := atom.EffectiveValidFrom()
			if anchor.IsZero() {
				continue
			}
			verified = &anchor
			item.VerifiedAt = verified.UTC().Format(time.RFC3339)
		}
		item.Changed = req.Apply && (atom.FactClass != domain.FactClass(item.FactClass) || atom.VerifiedAt == nil)
		if item.FactClass == string(domain.FactClassState) {
			report.States++
		}
		if item.Changed {
			if err := s.store.SetFactClassification(r.Context(), atom.ID, domain.FactClass(item.FactClass), verified, agent.ID); err != nil {
				writeError(w, http.StatusInternalServerError, "internal", "request could not be completed")
				return
			}
		}
		report.Items = append(report.Items, item)
	}
	report.Facts = len(facts)
	writeJSON(w, http.StatusOK, report)
}
