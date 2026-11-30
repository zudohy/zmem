package daemon

import (
	"context"
	"fmt"
	"log"
	"strings"

	"zmem/internal/domain"
	"zmem/internal/store"
)

// dedupMaxClusters caps how many semantic merges one consolidate cycle can
// process (V4.3 §3.3).
const dedupMaxClusters = 10

// dedupSimilarityThreshold is the entity-overlap Jaccard threshold for
// grouping same-kind atoms into a merge candidate (embedding-lane fallback).
const dedupSimilarityThreshold = 0.50

// runSemanticDedup scans active non-procedure atoms in one namespace, finds
// clusters with high entity overlap, and merges each cluster into a single
// summary atom. It returns the number of merges performed (V4.3 §3).
func (s *Server) runSemanticDedup(ctx context.Context, namespaceID string) (int, error) {
	atoms, err := s.store.ListAtoms(ctx, store.AtomFilter{
		NamespaceID: namespaceID,
		Status:      domain.StatusActive,
		Limit:       500,
	})
	if err != nil {
		return 0, fmt.Errorf("dedup list atoms: %w", err)
	}

	// Index atoms by kind and exclude procedures.
	byKind := make(map[string][]domain.Atom)
	for _, atom := range atoms {
		if atom.Claim.Predicate == "procedure" {
			continue
		}
		key := string(atom.Kind)
		byKind[key] = append(byKind[key], atom)
	}

	merges := 0
	for kind, group := range byKind {
		if merges >= dedupMaxClusters {
			break
		}
		// Find pairs with high entity-overlap.
		for i := 0; i < len(group) && merges < dedupMaxClusters; i++ {
			for j := i + 1; j < len(group) && merges < dedupMaxClusters; j++ {
				sim := atomJaccard(group[i], group[j])
				if sim < dedupSimilarityThreshold {
					continue
				}
				merged, err := s.mergeAtomPair(ctx, namespaceID, group[i], group[j])
				if err != nil {
					log.Printf("zmem: dedup merge %s + %s: %v", group[i].ID[:8], group[j].ID[:8], err)
					continue
				}
				if merged {
					merges++
					// Replace the second atom with the merged one in the group
					// so it doesn't participate in further pairs.
					group[j] = group[len(group)-1]
					group = group[:len(group)-1]
					j--
				}
			}
		}
		_ = kind
	}
	return merges, nil
}

// atomJaccard computes the Jaccard similarity of two atoms' entity references.
// It falls back to text-token overlap when entities are absent.
func atomJaccard(a, b domain.Atom) float64 {
	aEnts := atomEntitySet(a)
	bEnts := atomEntitySet(b)
	if len(aEnts) > 0 && len(bEnts) > 0 {
		return jaccard(aEnts, bEnts)
	}
	// Fallback: compare subject names and object literals.
	aTerms := atomTextSet(a)
	bTerms := atomTextSet(b)
	if len(aTerms) == 0 || len(bTerms) == 0 {
		return 0
	}
	return jaccard(aTerms, bTerms)
}

func atomEntitySet(a domain.Atom) map[string]struct{} {
	set := make(map[string]struct{})
	if a.Claim.Subject.ID != "" {
		set[strings.ToLower(a.Claim.Subject.ID)] = struct{}{}
	}
	if a.Claim.Subject.Name != "" {
		set[strings.ToLower(a.Claim.Subject.Name)] = struct{}{}
	}
	if a.Claim.Object.Entity != nil {
		if a.Claim.Object.Entity.ID != "" {
			set[strings.ToLower(a.Claim.Object.Entity.ID)] = struct{}{}
		}
		if a.Claim.Object.Entity.Name != "" {
			set[strings.ToLower(a.Claim.Object.Entity.Name)] = struct{}{}
		}
	}
	return set
}

func atomTextSet(a domain.Atom) map[string]struct{} {
	set := make(map[string]struct{})
	for _, field := range strings.Fields(strings.ToLower(a.Text)) {
		if len(field) >= 2 {
			set[field] = struct{}{}
		}
	}
	if a.Claim.Object.Literal != "" {
		for _, field := range strings.Fields(strings.ToLower(a.Claim.Object.Literal)) {
			if len(field) >= 2 {
				set[field] = struct{}{}
			}
		}
	}
	return set
}

func jaccard(a, b map[string]struct{}) float64 {
	inter := 0
	for k := range a {
		if _, ok := b[k]; ok {
			inter++
		}
	}
	union := len(a) + len(b) - inter
	if union == 0 {
		return 0
	}
	return float64(inter) / float64(union)
}

// mergeAtomPair merges two atoms into a summary atom via LLM, verifies the
// merge, commits it, and supersedes both originals (V4.3 §3.2).
func (s *Server) mergeAtomPair(ctx context.Context, namespaceID string, a, b domain.Atom) (bool, error) {
	prompt := fmt.Sprintf(
		"你是 zmem 的语义去重合并器。以下两条记忆高度相似，请合并为一条保留关键信息的摘要 atom。"+
			"合并后的文本必须保留两条原文的核心事实，不要丢失任何一条。\n\n"+
			"atom A (%s): %s\natom B (%s): %s",
		string(a.Kind), a.Text,
		string(b.Kind), b.Text,
	)
	result, err := s.llm.Decide(ctx, prompt, s.now().Format("2006-01-02"), nil)
	if err != nil {
		return false, fmt.Errorf("llm merge: %w", err)
	}
	if len(result.Atoms) == 0 {
		return false, nil
	}
	mergedText := strings.TrimSpace(result.Atoms[0].Text)
	if mergedText == "" {
		return false, nil
	}

	// Verify with the dedup-specific prompt (V4.3 §3.2).
	verifyPrompt := fmt.Sprintf(
		"你是 zmem 的合并验证器。请检查合并后的 atom 是否保留了所有源 atoms 的关键信息。"+
			"如果合并丢失了关键信息或引入了源中没有的内容，输出 FAIL:<原因>。否则输出 PASS。\n\n"+
			"合并后: %s\n\n源 A: %s\n源 B: %s",
		mergedText, a.Text, b.Text,
	)
	verifyResult, err := s.llm.Decide(ctx, verifyPrompt, s.now().Format("2006-01-02"), nil)
	if err != nil {
		return false, fmt.Errorf("llm verify merge: %w", err)
	}
	if len(verifyResult.Atoms) == 0 {
		return false, nil
	}
	outcome := strings.ToUpper(strings.TrimSpace(verifyResult.Atoms[0].Text))
	if !strings.HasPrefix(outcome, "PASS") {
		log.Printf("zmem: dedup verify rejected: %s → %s", outcome, mergedText[:min(40, len(mergedText))])
		return false, nil
	}

	// Commit the merged atom.
	id, err := newToolErrorAtomID()
	if err != nil {
		return false, fmt.Errorf("generate id: %w", err)
	}
	merged := domain.Atom{
		ID:          id,
		RootID:      id,
		Version:     1,
		NamespaceID: namespaceID,
		Visibility:  domain.VisibilityNamespace,
		Kind:        a.Kind,
		Text:        mergedText,
		Claim: domain.Claim{
			Subject:    a.Claim.Subject,
			Predicate:  a.Claim.Predicate,
			Object:     domain.ClaimObject{Literal: mergedText, LiteralType: domain.LiteralText},
			Qualifiers: map[string]string{},
			Polarity:   domain.PolarityPositive,
		},
		Evidence:   domain.Evidence{Span: mergedText[:min(len(mergedText), 200)]},
		Trust:      domain.TrustUser,
		Confidence: (a.Confidence + b.Confidence) / 2,
		Importance: (a.Importance + b.Importance) / 2,
		Status:     domain.StatusActive,
		RecordedAt: s.now().UTC(),
	}
	if err := merged.Validate(); err != nil {
		return false, fmt.Errorf("validate merged: %w", err)
	}
	if _, err := s.store.CommitAtom(ctx, merged); err != nil {
		return false, fmt.Errorf("commit merged: %w", err)
	}

	// Supersede both originals and link them.
	for _, orig := range []domain.Atom{a, b} {
		if err := s.store.UpdateAtomStatus(ctx, orig.ID, domain.StatusSuperseded, "system"); err != nil {
			log.Printf("zmem: dedup supersede %s: %v", orig.ID[:8], err)
		}
		if err := s.store.LinkAtoms(ctx, id, orig.ID, domain.LinkRefines); err != nil {
			log.Printf("zmem: dedup link %s → %s: %v", id[:8], orig.ID[:8], err)
		}
	}
	return true, nil
}
