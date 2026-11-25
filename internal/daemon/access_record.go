package daemon

import (
	"context"
	"log"
	"time"
)

// accessRecordLimit caps how many retrieval hits one request records.
const accessRecordLimit = 50

// noteAccess records retrieval hits asynchronously so a read path never waits
// on a write. A failure is logged and never surfaces to the caller.
func (s *Server) noteAccess(ids []string, actor string) {
	if len(ids) == 0 {
		return
	}
	if len(ids) > accessRecordLimit {
		ids = ids[:accessRecordLimit]
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := s.store.RecordAccess(ctx, ids, actor, s.now()); err != nil {
			log.Printf("zmem: record access: %v", err)
		}
	}()
}
