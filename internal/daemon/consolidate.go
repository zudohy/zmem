package daemon

import (
	"context"
	"fmt"
	"log"
	"strings"
	"time"

	"zmem/internal/domain"
	"zmem/internal/store"
)

const consolidateIdleWait = 5 * time.Second
const consolidateMaxRules = 5
const consolidateMinSuccessSteps = 3
const consolidateMinDistinctTools = 2

var consolidateActionableTools = map[string]bool{
	"bash":      true,
	"edit":      true,
	"write":     true,
	"todowrite": true,
	"skill":     true,
}

// startConsolidateWorker claims consolidate jobs (V4.3 §1) and runs the
// MINE→INDUCE→VERIFY→LINK→SERVE pipeline. It shares the extraction wait
// group and respects the same circuit breaker.
func (s *Server) startConsolidateWorker(ctx context.Context) {
	s.extractWG.Add(1)
	go func() {
		defer s.extractWG.Done()
		for {
			select {
			case <-ctx.Done():
				return
			default:
			}
			if s.llmBreaker != nil && s.llmBreaker.Open() {
				s.sleepOrDone(ctx, consolidateIdleWait)
				continue
			}
			job, claimed, err := s.store.ClaimJob(ctx, s.now(), extractionJobLease, domain.JobConsolidate)
			if err != nil {
				log.Printf("zmem: claim consolidate job: %v", err)
				s.sleepOrDone(ctx, consolidateIdleWait)
				continue
			}
			if !claimed {
				s.sleepOrDone(ctx, consolidateIdleWait)
				continue
			}
			s.runConsolidateJob(ctx, job)
		}
	}()
}

func (s *Server) runConsolidateJob(ctx context.Context, job domain.Job) {
	fail := func(reason string) {
		retryAt := s.now().Add(time.Duration(job.Attempts) * extractionRetryBase)
		if err := s.store.FailJob(context.Background(), job, reason, retryAt, s.now()); err != nil {
			log.Printf("zmem: fail consolidate job %s: %v", job.ID, err)
		}
	}
	complete := func() {
		if err := s.store.CompleteJob(context.Background(), job, s.now()); err != nil {
			log.Printf("zmem: complete consolidate job %s: %v", job.ID, err)
		}
	}
	if s.llm == nil {
		fail("consolidate disabled: no LLM extractor")
		return
	}
	if s.llmBreaker != nil && !s.llmBreaker.Allow() {
		complete()
		return
	}

	rules, err := s.mineAndInduce(ctx, job.NamespaceID)
	if err != nil {
		if s.llmBreaker != nil {
			s.llmBreaker.Failure()
		}
		fail(fmt.Sprintf("mine+induce: %v", err))
		return
	}
	if s.llmBreaker != nil {
		s.llmBreaker.Success()
	}
	if len(rules) == 0 {
		complete()
		return
	}

	verified := 0
	for _, rule := range rules {
		outcome, err := s.verifyProcedure(ctx, rule)
		if err != nil {
			log.Printf("zmem: verify procedure %s: %v (skipping)", rule.Text[:min(40, len(rule.Text))], err)
			continue
		}
		if outcome != "PASS" {
			s.consolidateRejected.Add(1)
			log.Printf("zmem: verify rejected procedure: %s → %s", outcome, rule.Text[:min(40, len(rule.Text))])
			continue
		}
		if err := s.commitProcedure(ctx, job.NamespaceID, rule); err != nil {
			log.Printf("zmem: commit procedure: %v", err)
			continue
		}
		verified++
	}
	if verified > 0 {
		log.Printf("zmem: consolidate produced %d procedure(s)", verified)
	}

	// V4.3 §3: semantic dedup runs in the same consolidate cycle.
	dedupMerged, dedupErr := s.runSemanticDedup(ctx, job.NamespaceID)
	if dedupErr != nil {
		log.Printf("zmem: semantic dedup: %v", dedupErr)
	} else if dedupMerged > 0 {
		log.Printf("zmem: semantic dedup merged %d cluster(s)", dedupMerged)
	}

	// V4.3 §5: skill revision re-evaluates procedures with new sources.
	revisionCount, revErr := s.runSkillRevision(ctx, job.NamespaceID)
	if revErr != nil {
		log.Printf("zmem: skill revision: %v", revErr)
	} else if revisionCount > 0 {
		log.Printf("zmem: skill revision replaced %d procedure(s)", revisionCount)
	}

	complete()
}

type procedureRule struct {
	Text        string
	Type        string
	Tool        string
	SourceIDs   []string
	SourceTexts []string
}

func (s *Server) mineAndInduce(ctx context.Context, namespaceID string) ([]procedureRule, error) {
	var rules []procedureRule

	failures, err := s.store.ListFailureNotes(ctx, namespaceID, 20)
	if err != nil {
		return nil, fmt.Errorf("list failure notes: %w", err)
	}
	for _, note := range failures {
		count, err := s.store.OccurrenceOf(ctx, note.ID)
		if err != nil || count < 2 {
			continue
		}
		rule, err := s.induceFromFailure(ctx, note)
		if err != nil {
			log.Printf("zmem: induce from failure %s: %v", note.ID[:8], err)
			continue
		}
		if rule != nil {
			rules = append(rules, *rule)
			if len(rules) >= consolidateMaxRules {
				return rules, nil
			}
		}
	}

	chainRules, err := s.mineSuccessChains(ctx, namespaceID)
	if err != nil {
		log.Printf("zmem: mine success chains: %v", err)
	} else {
		for _, rule := range chainRules {
			if len(rules) >= consolidateMaxRules {
				return rules, nil
			}
			rules = append(rules, rule)
		}
	}
	return rules, nil
}

func (s *Server) induceFromFailure(ctx context.Context, note domain.Atom) (*procedureRule, error) {
	count, err := s.store.OccurrenceOf(ctx, note.ID)
	if err != nil {
		count = 1
	}
	prompt := fmt.Sprintf(
		"你是 zmem 的程序性记忆归纳器。以下是同一工具错误的聚合记录（出现 %d 次）。"+
			"请归纳一条避免同类错误的可执行规则，格式为：「遇到 [触发条件] 时，避免 [错误做法]，应改为 [替代做法]」。"+
			"规则必须是具体、可操作的。\n\n工具名: %s\n错误内容: %s",
		count,
		note.Claim.Qualifiers["tool"],
		note.Text,
	)
	result, err := s.llm.Decide(ctx, prompt, s.now().Format("2006-01-02"), nil)
	if err != nil {
		return nil, fmt.Errorf("llm induce: %w", err)
	}
	if len(result.Atoms) == 0 {
		return nil, nil
	}
	return &procedureRule{
		Text:        strings.TrimSpace(result.Atoms[0].Text),
		Type:        "failure-avoid",
		Tool:        note.Claim.Qualifiers["tool"],
		SourceIDs:   []string{note.ID},
		SourceTexts: []string{note.Text},
	}, nil
}

func (s *Server) mineSuccessChains(ctx context.Context, namespaceID string) ([]procedureRule, error) {
	recentRuns, err := s.store.ListRuns(ctx, store.RunFilter{Limit: 50})
	if err != nil {
		return nil, fmt.Errorf("list runs: %w", err)
	}
	var rules []procedureRule
	for _, run := range recentRuns {
		if run.Status != domain.RunDone {
			continue
		}
		steps, err := s.store.ListRunSteps(ctx, run.ID)
		if err != nil || len(steps) < consolidateMinSuccessSteps {
			continue
		}
		var chain []domain.RunStep
		distinctTools := map[string]bool{}
		for _, step := range steps {
			if step.Status == "ok" && step.Kind == domain.StepKindTool {
				chain = append(chain, step)
				if consolidateActionableTools[step.Tool] {
					distinctTools[step.Tool] = true
				}
			} else {
				if len(chain) >= consolidateMinSuccessSteps && len(distinctTools) >= consolidateMinDistinctTools {
					rule := s.tryInduceChain(ctx, run, chain)
					if rule != nil {
						rules = append(rules, *rule)
					}
				}
				chain = nil
				distinctTools = map[string]bool{}
			}
		}
		if len(chain) >= consolidateMinSuccessSteps && len(distinctTools) >= consolidateMinDistinctTools {
			rule := s.tryInduceChain(ctx, run, chain)
			if rule != nil {
				rules = append(rules, *rule)
			}
		}
	}
	return rules, nil
}

func (s *Server) tryInduceChain(ctx context.Context, run domain.Run, chain []domain.RunStep) *procedureRule {
	toolNames := make([]string, 0, len(chain))
	summaries := make([]string, 0, len(chain))
	sourceIDs := make([]string, 0, len(chain))
	for _, step := range chain {
		toolNames = append(toolNames, step.Tool)
		if step.EventID != "" {
			sourceIDs = append(sourceIDs, step.EventID)
		}
		sum := step.Summary
		if len(sum) > 60 {
			sum = sum[:60]
		}
		summaries = append(summaries, sum)
	}
	prompt := fmt.Sprintf(
		"你是 zmem 的程序性记忆归纳器。以下是 run「%s」中一段连续成功的工具链。"+
			"请归纳一条可复用的成功模式规则，格式为：「在 [条件] 下，[做法序列] 有效」。"+
			"规则必须具体且可操作。\n\n工具序列: %s\n步骤摘要:\n%s",
		run.Goal,
		strings.Join(toolNames, " → "),
		strings.Join(summaries, "\n"),
	)
	result, err := s.llm.Decide(ctx, prompt, s.now().Format("2006-01-02"), nil)
	if err != nil {
		log.Printf("zmem: induce from chain in %s: %v", run.ID[:min(12, len(run.ID))], err)
		return nil
	}
	if len(result.Atoms) == 0 {
		return nil
	}
	return &procedureRule{
		Text:        strings.TrimSpace(result.Atoms[0].Text),
		Type:        "success-pattern",
		Tool:        strings.Join(toolNames, ","),
		SourceIDs:   sourceIDs,
		SourceTexts: summaries,
	}
}

func (s *Server) verifyProcedure(ctx context.Context, rule procedureRule) (string, error) {
	prompt := fmt.Sprintf(
		"你是 zmem 的程序性记忆验证器。请独立审核以下规则的三个维度：\n"+
			"1. COVERAGE：源记录中的关键信息是否被规则覆盖？\n"+
			"2. PRESERVATION：归纳是否改变了源事实的语义？\n"+
			"3. FAITHFULNESS：规则中是否有源记录不支持的内容？\n"+
			"任一维度不合格即拒绝。输出格式：PASS 或 FAIL:<原因>。\n\n"+
			"规则: %s\n\n源记录:\n%s",
		rule.Text,
		strings.Join(rule.SourceTexts, "\n---\n"),
	)
	result, err := s.llm.Decide(ctx, prompt, s.now().Format("2006-01-02"), nil)
	if err != nil {
		return "", fmt.Errorf("llm verify: %w", err)
	}
	if len(result.Atoms) == 0 {
		return "", fmt.Errorf("llm verify: empty response")
	}
	outcome := strings.ToUpper(strings.TrimSpace(result.Atoms[0].Text))
	if strings.HasPrefix(outcome, "PASS") {
		return "PASS", nil
	}
	if strings.HasPrefix(outcome, "FAIL") {
		return outcome, nil
	}
	return "", fmt.Errorf("llm verify: unrecognized outcome")
}

func (s *Server) commitProcedure(ctx context.Context, namespaceID string, rule procedureRule) error {
	id, err := newToolErrorAtomID()
	if err != nil {
		return fmt.Errorf("generate id: %w", err)
	}
	span := rule.Text
	if len(span) > 200 {
		span = span[:200]
	}
	atom := domain.Atom{
		ID:          id,
		RootID:      id,
		Version:     1,
		NamespaceID: namespaceID,
		Visibility:  domain.VisibilityNamespace,
		Kind:        domain.KindNote,
		Text:        rule.Text,
		Claim: domain.Claim{
			Subject:   domain.EntityRef{Name: "agent"},
			Predicate: "procedure",
			Object:    domain.ClaimObject{Literal: rule.Text, LiteralType: domain.LiteralText},
			Qualifiers: map[string]string{
				"type": rule.Type,
				"tool": rule.Tool,
			},
			Polarity: domain.PolarityPositive,
		},
		Evidence:   domain.Evidence{Span: span},
		Trust:      domain.TrustUser,
		Confidence: 0.9,
		Importance: 0.92,
		Status:     domain.StatusActive,
		RecordedAt: s.now().UTC(),
	}
	if err := atom.Validate(); err != nil {
		return fmt.Errorf("validate: %w", err)
	}
	if _, err := s.store.CommitAtom(ctx, atom); err != nil {
		return fmt.Errorf("commit: %w", err)
	}
	for _, sourceID := range rule.SourceIDs {
		if err := s.store.LinkAtoms(ctx, id, sourceID, domain.LinkDerivedFrom); err != nil {
			log.Printf("zmem: link procedure %s → %s: %v", id[:8], sourceID[:8], err)
		}
	}
	return nil
}
