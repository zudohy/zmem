package store

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"time"

	"memory-core/internal/domain"
)

func TestEventReplay(t *testing.T) {
	const (
		namespaceID = "ns-events"
		agentID     = "agent-events"
	)

	t.Run("lifecycle state matches live atoms", func(t *testing.T) {
		ctx := context.Background()
		s := newAtomTestStore(t)
		seedNamespace(t, s, namespaceID, agentID)

		v1 := baseAtom("event-atom-v1", namespaceID)
		v1.OwnerAgent = agentID
		v1.Text = "event replay version one"
		v1.Evidence.Span = v1.Text
		first, err := s.InsertAtom(ctx, v1)
		if err != nil {
			t.Fatalf("InsertAtom v1: %v", err)
		}

		v2 := baseAtom("event-atom-v2", namespaceID)
		v2.OwnerAgent = agentID
		v2.RecordedAt = first.RecordedAt.Add(time.Minute)
		v2.Text = "event replay version two"
		v2.Evidence.Span = v2.Text
		second, err := s.SupersedeAtom(ctx, first.ID, v2, agentID)
		if err != nil {
			t.Fatalf("SupersedeAtom v1 -> v2: %v", err)
		}

		for _, status := range []domain.Status{domain.StatusDeleted, domain.StatusActive, domain.StatusExpired} {
			if err := s.UpdateAtomStatus(ctx, second.ID, status, agentID); err != nil {
				t.Fatalf("UpdateAtomStatus %s: %v", status, err)
			}
		}

		snapshot, err := s.Replay(ctx, nil)
		if err != nil {
			t.Fatalf("Replay: %v", err)
		}

		events, err := s.ListEvents(ctx, EventFilter{})
		if err != nil {
			t.Fatalf("ListEvents: %v", err)
		}
		if len(events) == 0 {
			t.Fatal("ListEvents returned no events after the lifecycle writes")
		}
		if snapshot.ThroughSeq != events[len(events)-1].Seq {
			t.Errorf("ThroughSeq = %d, want last seq %d", snapshot.ThroughSeq, events[len(events)-1].Seq)
		}
		for i := 1; i < len(snapshot.Atoms); i++ {
			if snapshot.Atoms[i-1].AtomID >= snapshot.Atoms[i].AtomID {
				t.Fatalf("replay atoms not sorted by AtomID: %q then %q", snapshot.Atoms[i-1].AtomID, snapshot.Atoms[i].AtomID)
			}
		}

		live, err := s.ListAtoms(ctx, AtomFilter{NamespaceID: namespaceID, IncludeInactive: true})
		if err != nil {
			t.Fatalf("ListAtoms: %v", err)
		}
		if len(snapshot.Atoms) != len(live) {
			t.Fatalf("replay atom count = %d, want %d live atoms", len(snapshot.Atoms), len(live))
		}

		states := make(map[string]AtomEventState, len(snapshot.Atoms))
		for _, state := range snapshot.Atoms {
			states[state.AtomID] = state
		}
		for _, atom := range live {
			state, ok := states[atom.ID]
			if !ok {
				t.Errorf("replay is missing atom %s", atom.ID)
				continue
			}
			if state.Status != atom.Status {
				t.Errorf("%s status = %q, want %q", atom.ID, state.Status, atom.Status)
			}
			if state.Version != atom.Version {
				t.Errorf("%s version = %d, want %d", atom.ID, state.Version, atom.Version)
			}
			if state.RootID != atom.RootID {
				t.Errorf("%s root_id = %q, want %q", atom.ID, state.RootID, atom.RootID)
			}
			if state.SupersededBy != atom.SupersededBy {
				t.Errorf("%s superseded_by = %q, want %q", atom.ID, state.SupersededBy, atom.SupersededBy)
			}
			switch {
			case (state.ValidTo == nil) != (atom.ValidTo == nil):
				t.Errorf("%s valid_to presence = %v, want %v", atom.ID, state.ValidTo != nil, atom.ValidTo != nil)
			case state.ValidTo != nil && state.ValidTo.UnixMicro() != atom.ValidTo.UnixMicro():
				t.Errorf("%s valid_to = %v, want %v", atom.ID, state.ValidTo, atom.ValidTo)
			}
			if state.FirstSeq == 0 || state.LastSeq < state.FirstSeq {
				t.Errorf("%s seq range = [%d,%d], want a valid range", atom.ID, state.FirstSeq, state.LastSeq)
			}
			if state.EventCount <= 0 {
				t.Errorf("%s event count = %d, want > 0", atom.ID, state.EventCount)
			}
			if state.LastEventType == "" {
				t.Errorf("%s last event type is empty", atom.ID)
			}
		}
	})

	t.Run("list and get filters", func(t *testing.T) {
		ctx := context.Background()
		s := newAtomTestStore(t)
		seedNamespace(t, s, "ns-events-a", agentID)
		seedNamespace(t, s, "ns-events-b")

		atomA := baseAtom("event-list-a", "ns-events-a")
		atomA.OwnerAgent = agentID
		atomB := baseAtom("event-list-b", "ns-events-a")
		atomB.OwnerAgent = agentID
		atomC := baseAtom("event-list-c", "ns-events-b")

		for _, atom := range []domain.Atom{atomA, atomB, atomC} {
			if _, err := s.InsertAtom(ctx, atom); err != nil {
				t.Fatalf("InsertAtom %s: %v", atom.ID, err)
			}
		}
		accessed, err := s.AppendEvent(ctx, domain.MemoryEvent{
			AtomID:      atomA.ID,
			NamespaceID: "ns-events-a",
			Type:        domain.MemoryEventAccessed,
			ActorAgent:  agentID,
			Data:        map[string]any{"version": 1},
			RecordedAt:  time.Now().UTC(),
		})
		if err != nil {
			t.Fatalf("AppendEvent accessed: %v", err)
		}

		all, err := s.ListEvents(ctx, EventFilter{})
		if err != nil {
			t.Fatalf("ListEvents all: %v", err)
		}
		if len(all) != 4 {
			t.Fatalf("ListEvents all length = %d, want 4", len(all))
		}
		for i, event := range all {
			want := int64(i + 1)
			if event.Seq != want {
				t.Errorf("event %d seq = %d, want %d", i, event.Seq, want)
			}
			if i > 0 && all[i-1].Seq >= event.Seq {
				t.Errorf("ListEvents not ascending: %d then %d", all[i-1].Seq, event.Seq)
			}
		}

		byNamespace, err := s.ListEvents(ctx, EventFilter{NamespaceID: "ns-events-a"})
		if err != nil {
			t.Fatalf("ListEvents namespace: %v", err)
		}
		if len(byNamespace) != 3 {
			t.Fatalf("namespace events length = %d, want 3", len(byNamespace))
		}
		for _, event := range byNamespace {
			if event.NamespaceID != "ns-events-a" {
				t.Errorf("namespace filter returned event in %q", event.NamespaceID)
			}
		}

		byAtom, err := s.ListEvents(ctx, EventFilter{AtomID: atomA.ID})
		if err != nil {
			t.Fatalf("ListEvents atom: %v", err)
		}
		if len(byAtom) != 2 || byAtom[0].Type != domain.MemoryEventCreated || byAtom[1].Seq != accessed.Seq {
			t.Errorf("atom filter = %+v, want created then accessed", byAtom)
		}

		after, err := s.ListEvents(ctx, EventFilter{AfterSeq: 2})
		if err != nil {
			t.Fatalf("ListEvents after: %v", err)
		}
		if len(after) != 2 || after[0].Seq != 3 || after[1].Seq != 4 {
			t.Errorf("after seq 2 returned seqs %v, want [3 4]", eventSeqs(after))
		}

		limited, err := s.ListEvents(ctx, EventFilter{Limit: 2})
		if err != nil {
			t.Fatalf("ListEvents limit: %v", err)
		}
		if len(limited) != 2 || limited[0].Seq != 1 || limited[1].Seq != 2 {
			t.Errorf("limit 2 returned seqs %v, want [1 2]", eventSeqs(limited))
		}

		for _, limit := range []int{0, -3} {
			unlimited, err := s.ListEvents(ctx, EventFilter{Limit: limit})
			if err != nil {
				t.Fatalf("ListEvents limit %d: %v", limit, err)
			}
			if len(unlimited) != len(all) {
				t.Errorf("limit %d returned %d events, want %d", limit, len(unlimited), len(all))
			}
		}

		byType, err := s.ListEvents(ctx, EventFilter{Type: domain.MemoryEventAccessed})
		if err != nil {
			t.Fatalf("ListEvents type: %v", err)
		}
		if len(byType) != 1 || byType[0].Seq != accessed.Seq {
			t.Errorf("type filter returned %v, want accessed seq %d", eventSeqs(byType), accessed.Seq)
		}

		got, err := s.GetEvent(ctx, 2)
		if err != nil {
			t.Fatalf("GetEvent 2: %v", err)
		}
		if got.AtomID != atomB.ID || got.Type != domain.MemoryEventCreated {
			t.Errorf("GetEvent 2 = atom %q type %q, want %q created", got.AtomID, got.Type, atomB.ID)
		}
		if !reflect.DeepEqual(got, all[1]) {
			t.Errorf("GetEvent 2 = %+v, want %+v", got, all[1])
		}

		if _, err := s.GetEvent(ctx, 9999); !errors.Is(err, ErrEventNotFound) {
			t.Errorf("GetEvent missing error = %v, want ErrEventNotFound", err)
		}
	})

	t.Run("append sequence semantics", func(t *testing.T) {
		ctx := context.Background()
		s := newAtomTestStore(t)
		seedNamespace(t, s, namespaceID, agentID)

		atom := baseAtom("event-append-atom", namespaceID)
		atom.OwnerAgent = agentID
		if _, err := s.InsertAtom(ctx, atom); err != nil {
			t.Fatalf("InsertAtom: %v", err)
		}
		if count := memoryEventCount(t, s); count != 1 {
			t.Fatalf("event count after insert = %d, want 1", count)
		}

		appended, err := s.AppendEvent(ctx, domain.MemoryEvent{
			AtomID:      atom.ID,
			NamespaceID: namespaceID,
			Type:        domain.MemoryEventUpdated,
			ActorAgent:  agentID,
			Data:        map[string]any{"version": 1, "root_id": atom.ID},
			RecordedAt:  time.Now().UTC(),
		})
		if err != nil {
			t.Fatalf("AppendEvent with Seq 0: %v", err)
		}
		if appended.Seq != 2 {
			t.Errorf("AppendEvent Seq 0 assigned seq %d, want 2", appended.Seq)
		}

		duplicate, err := s.AppendEvent(ctx, appended)
		if err != nil {
			t.Fatalf("AppendEvent identical repeat: %v", err)
		}
		if duplicate.Seq != appended.Seq {
			t.Errorf("idempotent repeat seq = %d, want %d", duplicate.Seq, appended.Seq)
		}
		if count := memoryEventCount(t, s); count != 2 {
			t.Errorf("event count after idempotent repeat = %d, want 2", count)
		}

		conflicting := appended
		conflicting.Data = map[string]any{"version": 2, "root_id": atom.ID}
		if _, err := s.AppendEvent(ctx, conflicting); !errors.Is(err, ErrEventConflict) {
			t.Errorf("conflicting seq error = %v, want ErrEventConflict", err)
		}
		if count := memoryEventCount(t, s); count != 2 {
			t.Errorf("event count after conflict = %d, want 2", count)
		}

		next := domain.MemoryEvent{
			Seq:         appended.Seq + 1,
			AtomID:      atom.ID,
			NamespaceID: namespaceID,
			Type:        domain.MemoryEventAccessed,
			ActorAgent:  agentID,
			Data:        map[string]any{"version": 1},
			RecordedAt:  time.Now().UTC().Add(time.Microsecond),
		}
		inserted, err := s.AppendEvent(ctx, next)
		if err != nil {
			t.Fatalf("AppendEvent at max+1: %v", err)
		}
		if inserted.Seq != next.Seq {
			t.Errorf("max+1 append seq = %d, want %d", inserted.Seq, next.Seq)
		}

		skipped := next
		skipped.Seq = inserted.Seq + 2
		skipped.Data = map[string]any{"version": 9}
		if _, err := s.AppendEvent(ctx, skipped); !errors.Is(err, ErrEventConflict) {
			t.Errorf("skipped seq error = %v, want ErrEventConflict", err)
		}
		if count := memoryEventCount(t, s); count != 3 {
			t.Errorf("event count after skip conflict = %d, want 3", count)
		}

		last, err := s.AppendEvent(ctx, domain.MemoryEvent{
			AtomID:      atom.ID,
			NamespaceID: namespaceID,
			Type:        domain.MemoryEventAccessed,
			ActorAgent:  agentID,
			Data:        map[string]any{"version": 1},
			RecordedAt:  time.Now().UTC().Add(2 * time.Microsecond),
		})
		if err != nil {
			t.Fatalf("AppendEvent final Seq 0: %v", err)
		}
		if last.Seq != inserted.Seq+1 {
			t.Errorf("final Seq 0 assigned %d, want %d", last.Seq, inserted.Seq+1)
		}
	})

	t.Run("replay is deterministic and invokes hook", func(t *testing.T) {
		ctx := context.Background()
		s := newAtomTestStore(t)
		seedNamespace(t, s, namespaceID, agentID)

		v1 := baseAtom("event-determinism-v1", namespaceID)
		v1.OwnerAgent = agentID
		first, err := s.InsertAtom(ctx, v1)
		if err != nil {
			t.Fatalf("InsertAtom v1: %v", err)
		}
		v2 := baseAtom("event-determinism-v2", namespaceID)
		v2.OwnerAgent = agentID
		v2.RecordedAt = first.RecordedAt.Add(time.Minute)
		v2.Text = "event determinism version two"
		v2.Evidence.Span = v2.Text
		second, err := s.SupersedeAtom(ctx, first.ID, v2, agentID)
		if err != nil {
			t.Fatalf("SupersedeAtom: %v", err)
		}
		if err := s.UpdateAtomStatus(ctx, second.ID, domain.StatusDeleted, agentID); err != nil {
			t.Fatalf("UpdateAtomStatus deleted: %v", err)
		}

		var hooked []ReplaySnapshot
		hook := func(snapshot ReplaySnapshot) error {
			hooked = append(hooked, snapshot)
			return nil
		}
		firstReplay, err := s.Replay(ctx, hook)
		if err != nil {
			t.Fatalf("Replay first: %v", err)
		}
		secondReplay, err := s.Replay(ctx, hook)
		if err != nil {
			t.Fatalf("Replay second: %v", err)
		}
		if !reflect.DeepEqual(firstReplay, secondReplay) {
			t.Errorf("replay twice differs:\nfirst  = %+v\nsecond = %+v", firstReplay, secondReplay)
		}
		if len(hooked) != 2 {
			t.Fatalf("hook fired %d times, want 2", len(hooked))
		}
		if !reflect.DeepEqual(hooked[0], hooked[1]) {
			t.Errorf("hook snapshots differ: %+v vs %+v", hooked[0], hooked[1])
		}
		if !reflect.DeepEqual(firstReplay, hooked[0]) {
			t.Errorf("hook snapshot differs from returned snapshot")
		}

		mutatingHook := func(snapshot ReplaySnapshot) error {
			if len(snapshot.Atoms) > 0 {
				snapshot.Atoms[0].Status = domain.StatusDeleted
				snapshot.Atoms[0].AtomID = "mutated-by-hook"
				if snapshot.Atoms[0].ValidTo != nil {
					mutated := snapshot.Atoms[0].ValidTo.Add(time.Hour)
					snapshot.Atoms[0].ValidTo = &mutated
				}
			}
			return nil
		}
		afterMutation, err := s.Replay(ctx, mutatingHook)
		if err != nil {
			t.Fatalf("Replay with mutating hook: %v", err)
		}
		if !reflect.DeepEqual(afterMutation, firstReplay) {
			t.Errorf("mutating hook changed the returned snapshot")
		}
	})

	t.Run("truncated log is detected", func(t *testing.T) {
		ctx := context.Background()
		s := newAtomTestStore(t)
		seedNamespace(t, s, namespaceID, agentID)

		first := baseAtom("event-truncated-v1", namespaceID)
		first.OwnerAgent = agentID
		stored, err := s.InsertAtom(ctx, first)
		if err != nil {
			t.Fatalf("InsertAtom: %v", err)
		}
		second := baseAtom("event-truncated-v2", namespaceID)
		second.OwnerAgent = agentID
		second.RecordedAt = stored.RecordedAt.Add(time.Minute)
		second.Text = "event truncated version two"
		second.Evidence.Span = second.Text
		if _, err := s.SupersedeAtom(ctx, stored.ID, second, agentID); err != nil {
			t.Fatalf("SupersedeAtom: %v", err)
		}
		if count := memoryEventCount(t, s); count != 3 {
			t.Fatalf("event count before truncation = %d, want 3", count)
		}

		if _, err := s.db.ExecContext(ctx, `DELETE FROM memory_events WHERE seq = ?`, int64(2)); err != nil {
			t.Fatalf("delete middle event: %v", err)
		}

		_, err = s.Replay(ctx, nil)
		if !errors.Is(err, ErrEventLogTruncated) {
			t.Fatalf("Replay after truncation error = %v, want ErrEventLogTruncated", err)
		}
		var truncated *EventLogTruncatedError
		if !errors.As(err, &truncated) {
			t.Fatalf("Replay error type = %T, want *EventLogTruncatedError", err)
		}
		if truncated.Expected != 2 || truncated.Actual != 3 {
			t.Errorf("truncation detail = expected %d actual %d, want expected 2 actual 3", truncated.Expected, truncated.Actual)
		}
	})

	t.Run("append and replay do not remove events", func(t *testing.T) {
		ctx := context.Background()
		s := newAtomTestStore(t)
		seedNamespace(t, s, namespaceID, agentID)

		first := baseAtom("event-preserve-v1", namespaceID)
		first.OwnerAgent = agentID
		stored, err := s.InsertAtom(ctx, first)
		if err != nil {
			t.Fatalf("InsertAtom: %v", err)
		}
		second := baseAtom("event-preserve-v2", namespaceID)
		second.OwnerAgent = agentID
		second.RecordedAt = stored.RecordedAt.Add(time.Minute)
		second.Text = "event preserve version two"
		second.Evidence.Span = second.Text
		if _, err := s.SupersedeAtom(ctx, stored.ID, second, agentID); err != nil {
			t.Fatalf("SupersedeAtom: %v", err)
		}

		before := memoryEventCount(t, s)
		if _, err := s.AppendEvent(ctx, domain.MemoryEvent{
			AtomID:      second.ID,
			NamespaceID: namespaceID,
			Type:        domain.MemoryEventAccessed,
			ActorAgent:  agentID,
			Data:        map[string]any{"version": 2},
			RecordedAt:  time.Now().UTC(),
		}); err != nil {
			t.Fatalf("AppendEvent: %v", err)
		}
		afterAppend := memoryEventCount(t, s)
		if afterAppend != before+1 {
			t.Errorf("event count after append = %d, want %d", afterAppend, before+1)
		}

		if _, err := s.Replay(ctx, nil); err != nil {
			t.Fatalf("Replay: %v", err)
		}
		if count := memoryEventCount(t, s); count != afterAppend {
			t.Errorf("event count after replay = %d, want %d", count, afterAppend)
		}
		if _, err := s.Replay(ctx, nil); err != nil {
			t.Fatalf("Replay second: %v", err)
		}
		if count := memoryEventCount(t, s); count != afterAppend {
			t.Errorf("event count after second replay = %d, want %d", count, afterAppend)
		}
	})
}

func memoryEventCount(t *testing.T, s *Store) int {
	t.Helper()
	var count int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM memory_events`).Scan(&count); err != nil {
		t.Fatalf("count memory_events: %v", err)
	}
	return count
}

func eventSeqs(events []domain.MemoryEvent) []int64 {
	seqs := make([]int64, 0, len(events))
	for _, event := range events {
		seqs = append(seqs, event.Seq)
	}
	return seqs
}
