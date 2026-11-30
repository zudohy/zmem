package daemon

import (
	"context"
	"fmt"
	"log"
	"strings"

	"zmem/internal/domain"
	"zmem/internal/store"
)

// revisionMinNewSources is how many new source atoms must appear before a
// procedure is re-evaluated (V4.3 §5.2: avoid rewriting on every event).
const revisionMinNewSources = 3

// revisionMaxTextRunes caps the conciseness dimension of PEMS (V4.3 §5.2).
const revisionMaxTextRunes = 400

// runSkillRevision re-evaluates each procedure whose source cluster gained new
// members, rewrites low-scoring rules, and supersedes the old version (V4.3 §5).
// It returns the number of revisions performed.
func (s *Server) runSkillRevision(ctx context.Context, namespaceID string) (int, error) {
	procedures, err := s.listProcedures(ctx, namespaceID, 50)
	if err != nil {
		return 0, fmt.Errorf("revision list procedures: %w", err)
	}
	if len(procedures) == 0 {
		return 0, nil
	}

	revised := 0
	for _, proc := range procedures {
		if revised >= consolidateMaxRules {
			break
		}
		// Find source atoms linked to this procedure.
		links, err := s.store.ListAtomLinks(ctx, proc.ID)
		if err != nil {
			continue
		}
		var sources []domain.Atom
		for _, link := range links {
			if link.Type != domain.LinkDerivedFrom {
				continue
			}
			atom, err := s.store.GetAtom(ctx, link.ToAtomID)
			if err != nil {
				continue
			}
			if atom.Status == domain.StatusActive || atom.Status == domain.StatusSuperseded {
				sources = append(sources, atom)
			}
		}
		// Trigger: cluster has gained new sources (≥ revisionMinNewSources).
		if len(sources) < revisionMinNewSources {
			continue
		}

		// Evaluate PEMS: conciseness (text length) and consistency.
		score := evaluatePEMS(proc, sources)
		if score >= 0.7 {
			continue
		}

		// Re-induce with the full source set.
		newRule, err := s.reInduceProcedure(ctx, proc, sources)
		if err != nil {
			log.Printf("zmem: revision re-induce %s: %v", proc.ID[:8], err)
			continue
		}
		if newRule == nil {
			continue
		}

		// Verify the revised rule.
		outcome, err := s.verifyProcedure(ctx, *newRule)
		if err != nil || outcome != "PASS" {
			continue
		}

		// Commit the revision and supersede the old version.
		if err := s.commitProcedure(ctx, namespaceID, *newRule); err != nil {
			continue
		}
		if err := s.store.UpdateAtomStatus(ctx, proc.ID, domain.StatusSuperseded, "system"); err != nil {
			log.Printf("zmem: revision supersede old %s: %v", proc.ID[:8], err)
		}
		revised++
		log.Printf("zmem: skill revision replaced procedure %s (PEMS %.2f)", proc.ID[:8], score)
	}
	return revised, nil
}

// listProcedures finds active procedure atoms in one namespace.
func (s *Server) listProcedures(ctx context.Context, namespaceID string, limit int) ([]domain.Atom, error) {
	atoms, err := s.store.ListAtoms(ctx, store.AtomFilter{
		NamespaceID: namespaceID,
		Status:      domain.StatusActive,
		Limit:       limit,
	})
	if err != nil {
		return nil, err
	}
	procedures := make([]domain.Atom, 0, len(atoms))
	for _, atom := range atoms {
		if atom.Claim.Predicate == "procedure" {
			procedures = append(procedures, atom)
		}
	}
	return procedures, nil
}

// evaluatePEMS computes a simplified Procedure Evolution Maturity Score.
// It returns 0..1 where higher means better. The two dimensions are:
// - Conciseness: text length within the revisionMaxTextRunes budget
// - Consistency: source texts don't directly contradict the procedure
func evaluatePEMS(proc domain.Atom, sources []domain.Atom) float64 {
	length := len([]rune(proc.Text))
	concise := 1.0
	if length > revisionMaxTextRunes {
		over := float64(length - revisionMaxTextRunes)
		concise = 1.0 / (1.0 + over/float64(revisionMaxTextRunes))
	}

	// Consistency: check that source texts share key terms with the procedure.
	procTerms := make(map[string]bool)
	for _, field := range strings.Fields(strings.ToLower(proc.Text)) {
		if len(field) >= 2 {
			procTerms[field] = true
		}
	}
	matches := 0
	for _, src := range sources {
		srcTerms := make(map[string]bool)
		for _, field := range strings.Fields(strings.ToLower(src.Text)) {
			if len(field) >= 2 {
				srcTerms[field] = true
			}
		}
		overlap := 0
		for k := range procTerms {
			if srcTerms[k] {
				overlap++
			}
		}
		if len(procTerms) > 0 && float64(overlap)/float64(len(procTerms)) > 0.1 {
			matches++
		}
	}
	consistency := 1.0
	if len(sources) > 0 {
		consistency = float64(matches) / float64(len(sources))
	}

	return concise * consistency
}

// reInduceProcedure re-runs the LLM induction with the full source set,
// producing a new rule that will be verified and committed as a revision.
func (s *Server) reInduceProcedure(ctx context.Context, proc domain.Atom, sources []domain.Atom) (*procedureRule, error) {
	texts := make([]string, 0, len(sources))
	ids := make([]string, 0, len(sources))
	procType := proc.Claim.Qualifiers["type"]
	tool := proc.Claim.Qualifiers["tool"]
	for _, src := range sources {
		texts = append(texts, src.Text)
		ids = append(ids, src.ID)
	}
	prompt := fmt.Sprintf(
		"你是 zmem 的程序性记忆修订器。以下是一条已有规则及其全部源记录。"+
			"请基于这些源记录重新归纳一条更准确、更精炼的规则。格式保持一致。\n\n"+
			"当前规则: %s\n\n源记录:\n%s",
		proc.Text,
		strings.Join(texts, "\n---\n"),
	)
	result, err := s.llm.Decide(ctx, prompt, s.now().Format("2006-01-02"), nil)
	if err != nil {
		return nil, fmt.Errorf("llm re-induce: %w", err)
	}
	if len(result.Atoms) == 0 {
		return nil, nil
	}
	newText := strings.TrimSpace(result.Atoms[0].Text)
	if newText == proc.Text {
		return nil, nil
	}
	return &procedureRule{
		Text:        newText,
		Type:        procType,
		Tool:        tool,
		SourceIDs:   ids,
		SourceTexts: texts,
	}, nil
}
