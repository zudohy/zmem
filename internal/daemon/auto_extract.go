package daemon

import (
	"context"

	"memory-core/internal/domain"
)

const extractionQueueSize = 64

type extractionJob struct {
	event domain.SourceEvent
	agent authenticatedAgent
}

func (s *Server) startExtractionWorker(ctx context.Context) {
	s.extractWG.Add(1)
	go func() {
		defer s.extractWG.Done()
		for {
			select {
			case <-ctx.Done():
				return
			case job := <-s.extractQueue:
				s.extractQueuedEvent(ctx, job)
			}
		}
	}()
}

func (s *Server) enqueueExtraction(event domain.SourceEvent, agent authenticatedAgent) {
	if s == nil || s.extractQueue == nil {
		return
	}
	select {
	case s.extractQueue <- extractionJob{event: event, agent: agent}:
	default:
	}
}

func (s *Server) extractQueuedEvent(ctx context.Context, job extractionJob) {
	if s.llm == nil {
		return
	}
	extraction, err := s.llm.Extract(ctx, job.event.Content)
	if err != nil {
		return
	}
	_ = s.submitWrite(ctx, job.agent.ID, func(ctx context.Context) error {
		_, _, commitErr := s.commitLLM(ctx, job.event, job.agent, domain.VisibilityNamespace, extraction)
		return commitErr
	})
}
