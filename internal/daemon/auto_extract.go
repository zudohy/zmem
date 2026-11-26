package daemon

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"log"
	"os"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"zmem/internal/domain"
	"zmem/internal/llm"
	"zmem/internal/retrieval"
)

// extractionQueueSize bounds the in-memory hot buffer only; every event is
// pumped into the durable jobs table before it can be lost.
const extractionQueueSize = 64

const (
	extractionJobLease  = 2 * time.Minute
	extractionRetryBase = 30 * time.Second
	extractionIdleWait  = time.Second
	// minExtractRunes is the cost gate (N1): shorter prompts cost an LLM call
	// they rarely repay, and the raw event is stored regardless.
	minExtractRunes = 30
)

type extractionRequest struct {
	eventID     string
	agentID     string
	namespaceID string
}

func (s *Server) startExtractionWorker(ctx context.Context) {
	s.extractWG.Add(1)
	go func() {
		defer s.extractWG.Done()
		for {
			select {
			case <-ctx.Done():
				return
			case req := <-s.extractQueue:
				s.enqueueExtractionJob(req)
			}
		}
	}()

	// V3.3 §3: a small pool of claim workers shares the queue; the job lease
	// already serializes execution, so a slow LLM call can no longer block
	// every other extraction behind it.
	for i := 0; i < extractionWorkerCount(); i++ {
		s.extractWG.Add(1)
		go s.claimLoop(ctx)
	}
}

func extractionWorkerCount() int {
	if raw := strings.TrimSpace(os.Getenv("MEMORY_EXTRACT_WORKERS")); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n > 0 && n <= 16 {
			return n
		}
	}
	return 3
}

// claimLoop leases extraction jobs until the context ends. It only claims
// the extract kind (future consolidate workers get their own loop) and
// idles while the endpoint breaker is open, without burning attempts.
func (s *Server) claimLoop(ctx context.Context) {
	defer s.extractWG.Done()
	for {
		select {
		case <-ctx.Done():
			return
		default:
		}
		if s.llmBreaker != nil && s.llmBreaker.Open() {
			s.sleepOrDone(ctx, 15*time.Second)
			continue
		}
		job, claimed, err := s.store.ClaimJob(ctx, s.now(), extractionJobLease, domain.JobExtract)
		if err != nil {
			log.Printf("zmem: claim extraction job: %v", err)
			s.sleepOrDone(ctx, extractionIdleWait)
			continue
		}
		if !claimed {
			s.sleepOrDone(ctx, extractionIdleWait)
			continue
		}
		s.runExtractionJob(ctx, job)
	}
}

func (s *Server) sleepOrDone(ctx context.Context, d time.Duration) {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
	case <-timer.C:
	}
}

// enqueueExtraction hands the event to the hot buffer; the pump persists it.
func (s *Server) enqueueExtraction(event domain.SourceEvent, agent authenticatedAgent) {
	if s == nil || s.extractQueue == nil {
		return
	}
	select {
	case s.extractQueue <- extractionRequest{eventID: event.ID, agentID: agent.ID, namespaceID: agent.NamespaceID}:
	default:
		s.extractionDropped.Add(1)
		log.Printf("zmem: extraction queue full, dropped event %s", event.ID)
	}
}

func (s *Server) enqueueExtractionJob(req extractionRequest) {
	raw := make([]byte, 8)
	if _, err := rand.Read(raw); err != nil {
		log.Printf("zmem: generate extraction job id: %v", err)
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, err := s.store.EnqueueJob(ctx, domain.Job{
		ID:             "job_" + hex.EncodeToString(raw),
		NamespaceID:    req.namespaceID,
		Kind:           domain.JobExtract,
		IdempotencyKey: "extract:" + req.eventID,
		Payload:        map[string]any{"event_id": req.eventID, "agent_id": req.agentID},
	}, s.now())
	if err != nil {
		log.Printf("zmem: persist extraction for event %s: %v", req.eventID, err)
	}
}

// runExtractionJob executes one claimed extraction job. Any failure routes
// through FailJob so attempts, backoff, and the final failed state stay
// visible in the jobs table.
func (s *Server) runExtractionJob(ctx context.Context, job domain.Job) {
	fail := func(reason string) {
		retryAt := s.now().Add(time.Duration(job.Attempts) * extractionRetryBase)
		if err := s.store.FailJob(context.Background(), job, reason, retryAt, s.now()); err != nil {
			log.Printf("zmem: fail extraction job %s: %v", job.ID, err)
		}
	}
	complete := func() {
		if err := s.store.CompleteJob(context.Background(), job, s.now()); err != nil {
			log.Printf("zmem: complete extraction job %s: %v", job.ID, err)
		}
	}

	if s.llm == nil {
		fail("extraction disabled: no LLM extractor")
		return
	}
	eventID, _ := job.Payload["event_id"].(string)
	if eventID == "" {
		fail("extract job missing event_id")
		return
	}
	event, err := s.store.GetSourceEvent(ctx, eventID)
	if err != nil {
		fail(fmt.Sprintf("load source event: %v", err))
		return
	}
	// Quality gate (C3): the raw event stays stored, but decode noise and
	// error templates must not become memories. Rejection is permanent, so it
	// completes the job instead of failing it into a retry loop.
	if ok, reason := extractionQualityGate(event.Content); !ok {
		s.extractionRejected.Add(1)
		log.Printf("zmem: extraction quality gate rejected event %s (%s)", event.ID, reason)
		complete()
		return
	}
	if s.llmBreaker != nil && !s.llmBreaker.Allow() {
		// Half-open slot lost to another worker; finish cleanly and let the
		// claim loop pick up the next job when the breaker closes.
		complete()
		return
	}
	candidates := s.extractionCandidates(ctx, event)
	extraction, err := s.llm.Decide(ctx, event.Content, s.now().Format("2006-01-02"), candidates)
	if err != nil {
		if s.llmBreaker != nil {
			s.llmBreaker.Failure()
		}
		fail(fmt.Sprintf("llm extract: %v", err))
		return
	}
	if s.llmBreaker != nil {
		s.llmBreaker.Success()
	}
	agentID, _ := job.Payload["agent_id"].(string)
	if agentID == "" {
		agentID = job.NamespaceID
	}
	agent := authenticatedAgent{ID: agentID, NamespaceID: job.NamespaceID}
	// Commit directly through the store, not the interactive writer queue:
	// pool-parallel extraction commits would otherwise pile up ahead of
	// user-facing writes and starve them (found by TestRemoteContract after
	// the V3.3 pool landed). WithWriteTx still serializes every commit.
	commitCtx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	_, _, commitErr := s.commitLLM(commitCtx, event, agent, domain.VisibilityNamespace, extraction)
	if commitErr != nil {
		fail(fmt.Sprintf("commit extraction: %v", commitErr))
		return
	}
	complete()
}

// extractionQualityGate rejects candidates that are decode noise or match
// known error templates, so a failed command output never becomes a memory.
func extractionQualityGate(content string) (bool, string) {
	runes := utf8.RuneCountInString(content)
	if bad := strings.Count(content, "�"); bad > 0 && bad*50 > runes {
		return false, "mojibake"
	}
	for _, pattern := range extractionErrorPatterns {
		if strings.Contains(content, pattern) {
			return false, "error template"
		}
	}
	return true, ""
}

var extractionErrorPatterns = []string{
	"ParserError",
	"CommandNotFoundException",
	"CategoryInfo",
	"FullyQualifiedErrorId",
	"不是内部或外部命令",
	"无法将“",
	"Error Record",
}

// extractionCandidates recalls the closest existing memories so the decision
// pass can refine or retire them instead of always inserting parallel facts.
// The recall stays inside the event's namespace: extraction decisions must
// never reach across tenant lines.
func (s *Server) extractionCandidates(ctx context.Context, event domain.SourceEvent) []llm.Candidate {
	searcher := retrieval.NewHybridSearcher(s.store)
	searcher.FTS.MaxLimit = 5
	searcher.Entity.MaxLimit = 5
	hits, err := searcher.Search(ctx, event.Content, retrieval.Filter{Limit: 5, NamespaceID: event.NamespaceID})
	if err != nil {
		return nil
	}
	out := make([]llm.Candidate, 0, len(hits))
	for _, hit := range hits {
		out = append(out, llm.Candidate{
			ID:        hit.Atom.ID,
			Text:      hit.Atom.Text,
			Predicate: hit.Atom.Claim.Predicate,
		})
	}
	return out
}
