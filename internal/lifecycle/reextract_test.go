package lifecycle

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"memory-core/internal/domain"
	"memory-core/internal/pipeline"
	"memory-core/internal/store"
)

const (
	lifecycleNamespaceID = "ns-lifecycle"
	lifecycleAgentID     = "agent-lifecycle"
	lifecycleActor       = "agent-lifecycle"
	lifecycleContent     = "I prefer dark mode. I decided to use SQLite."
)

var lifecycleNow = time.Date(2026, 11, 5, 12, 0, 0, 0, time.UTC)

// lifecycleFixture is one fresh store with a seeded namespace, agent, and the
// real lifecycle pipeline.
type lifecycleFixture struct {
	t         *testing.T
	ctx       context.Context
	store     *store.Store
	lifecycle *Lifecycle
}

// TestReextractDiff covers re-extraction diffs, one-transaction apply,
// lifecycle transitions, version history, replay consistency, and rollback.
func TestReextractDiff(t *testing.T) {
	t.Run("baseline apply then no-op diff", func(t *testing.T) {
		f := newLifecycleFixture(t)
		source := f.ingest(lifecycleContent)

		diff, err := f.lifecycle.Diff(f.ctx, source.ID)
		if err != nil {
			t.Fatalf("Diff: %v", err)
		}
		if diff.SourceEventID != source.ID {
			t.Fatalf("diff source event = %q, want %q", diff.SourceEventID, source.ID)
		}
		if len(diff.Added) != 2 || len(diff.Removed) != 0 || len(diff.Unchanged) != 0 {
			t.Fatalf("initial diff = added %d removed %d unchanged %d, want 2/0/0",
				len(diff.Added), len(diff.Removed), len(diff.Unchanged))
		}
		for _, candidate := range diff.Added {
			if candidate.Evidence.SourceEventID != source.ID {
				t.Fatalf("added candidate source event = %q, want %q", candidate.Evidence.SourceEventID, source.ID)
			}
		}

		result := f.apply(source.ID)
		if len(result.AddedAtomIDs) != 2 || len(result.RemovedAtomIDs) != 0 || len(result.UnchangedAtomIDs) != 0 {
			t.Fatalf("apply result = added %d removed %d unchanged %d, want 2/0/0",
				len(result.AddedAtomIDs), len(result.RemovedAtomIDs), len(result.UnchangedAtomIDs))
		}
		assertActiveCount(t, f, 2)

		atomsBefore := f.count(`SELECT COUNT(*) FROM memory_atoms`)
		eventsBefore := f.count(`SELECT COUNT(*) FROM memory_events`)
		ftsBefore := f.count(`SELECT COUNT(*) FROM memory_fts`)

		second, err := f.lifecycle.Diff(f.ctx, source.ID)
		if err != nil {
			t.Fatalf("second Diff: %v", err)
		}
		if len(second.Added) != 0 || len(second.Removed) != 0 || len(second.Unchanged) != 2 {
			t.Fatalf("second diff = added %d removed %d unchanged %d, want 0/0/2",
				len(second.Added), len(second.Removed), len(second.Unchanged))
		}
		if got := f.count(`SELECT COUNT(*) FROM memory_atoms`); got != atomsBefore {
			t.Fatalf("memory_atoms after read-only diff = %d, want %d", got, atomsBefore)
		}
		if got := f.count(`SELECT COUNT(*) FROM memory_events`); got != eventsBefore {
			t.Fatalf("memory_events after read-only diff = %d, want %d", got, eventsBefore)
		}
		if got := f.count(`SELECT COUNT(*) FROM memory_fts`); got != ftsBefore {
			t.Fatalf("memory_fts after read-only diff = %d, want %d", got, ftsBefore)
		}

		noop, err := f.lifecycle.Apply(f.ctx, source.ID, lifecycleActor)
		if err != nil {
			t.Fatalf("second Apply: %v", err)
		}
		if len(noop.AddedAtomIDs) != 0 || len(noop.RemovedAtomIDs) != 0 || len(noop.UnchangedAtomIDs) != 2 {
			t.Fatalf("second apply = added %d removed %d unchanged %d, want 0/0/2",
				len(noop.AddedAtomIDs), len(noop.RemovedAtomIDs), len(noop.UnchangedAtomIDs))
		}
		if got := f.count(`SELECT COUNT(*) FROM memory_atoms`); got != atomsBefore {
			t.Fatalf("memory_atoms after no-op apply = %d, want %d", got, atomsBefore)
		}
		if got := f.count(`SELECT COUNT(*) FROM memory_events`); got != eventsBefore {
			t.Fatalf("memory_events after no-op apply = %d, want %d", got, eventsBefore)
		}
	})

	t.Run("soft delete is re-extracted as an add", func(t *testing.T) {
		f := newLifecycleFixture(t)
		source := f.ingest(lifecycleContent)
		f.apply(source.ID)

		target := f.atomByPredicate("prefers")
		if err := f.lifecycle.Delete(f.ctx, target.ID, lifecycleActor); err != nil {
			t.Fatalf("Delete: %v", err)
		}
		assertActiveCount(t, f, 1)

		diff, err := f.lifecycle.Diff(f.ctx, source.ID)
		if err != nil {
			t.Fatalf("Diff after delete: %v", err)
		}
		if len(diff.Added) != 1 || len(diff.Removed) != 0 || len(diff.Unchanged) != 1 {
			t.Fatalf("diff after delete = added %d removed %d unchanged %d, want 1/0/1",
				len(diff.Added), len(diff.Removed), len(diff.Unchanged))
		}
		if got, want := canonicalClaimKey(diff.Added[0].Claim), canonicalClaimKey(target.Claim); got != want {
			t.Fatalf("re-added claim key = %+v, want %+v", got, want)
		}

		result := f.apply(source.ID)
		if len(result.AddedAtomIDs) != 1 || len(result.RemovedAtomIDs) != 0 || len(result.UnchangedAtomIDs) != 1 {
			t.Fatalf("apply after delete = added %d removed %d unchanged %d, want 1/0/1",
				len(result.AddedAtomIDs), len(result.RemovedAtomIDs), len(result.UnchangedAtomIDs))
		}
		assertActiveCount(t, f, 2)

		deleted, err := f.store.GetAtom(f.ctx, target.ID)
		if err != nil {
			t.Fatalf("GetAtom deleted: %v", err)
		}
		if deleted.Status != domain.StatusDeleted {
			t.Fatalf("deleted atom status = %q, want %q", deleted.Status, domain.StatusDeleted)
		}
		if deleted.SingleSlot != "" {
			t.Fatalf("deleted atom single_slot = %q, want empty", deleted.SingleSlot)
		}
		if deleted.Evidence.SourceEventID != source.ID || deleted.Evidence.Span == "" {
			t.Fatalf("deleted atom evidence = source %q span %q, want source %q and non-empty span",
				deleted.Evidence.SourceEventID, deleted.Evidence.Span, source.ID)
		}
		status, slotNull := f.rawStatusAndSlot(target.ID)
		if status != string(domain.StatusDeleted) || !slotNull {
			t.Fatalf("deleted row = status %q slot null %v, want deleted/true", status, slotNull)
		}
		if got := f.count(`SELECT COUNT(*) FROM memory_atoms WHERE id = ?`, target.ID); got != 1 {
			t.Fatalf("deleted atom physical rows = %d, want 1", got)
		}
		if events := f.eventsFor(target.ID); len(events) < 2 {
			t.Fatalf("deleted atom events = %d, want at least created+deleted", len(events))
		}
		if got := f.count(`SELECT COUNT(*) FROM source_events WHERE id = ?`, source.ID); got != 1 {
			t.Fatalf("source event rows = %d, want 1", got)
		}
	})

	t.Run("re-extraction preserves source event visibility", func(t *testing.T) {
		f := newLifecycleFixture(t)
		f.lifecycle.Committer.Visibility = domain.VisibilityPrivate
		source := f.ingest(lifecycleContent)
		f.apply(source.ID)

		for _, atom := range f.activeAtoms() {
			if atom.Visibility != domain.VisibilityPrivate {
				t.Fatalf("initial atom %s visibility = %q, want private", atom.ID, atom.Visibility)
			}
		}

		target := f.atomByPredicate("prefers")
		if err := f.lifecycle.Delete(f.ctx, target.ID, lifecycleActor); err != nil {
			t.Fatalf("Delete: %v", err)
		}

		// The committer's own value must not decide: Apply derives visibility
		// from the atoms already tied to this source event.
		f.lifecycle.Committer.Visibility = domain.VisibilityNamespace
		result := f.apply(source.ID)
		if len(result.AddedAtomIDs) != 1 {
			t.Fatalf("re-added atoms = %v, want exactly one", result.AddedAtomIDs)
		}
		added, err := f.store.GetAtom(f.ctx, result.AddedAtomIDs[0])
		if err != nil {
			t.Fatalf("GetAtom re-added: %v", err)
		}
		if added.Visibility != domain.VisibilityPrivate {
			t.Fatalf("re-added atom visibility = %q, want private", added.Visibility)
		}
	})

	t.Run("stale extracted atom is removed", func(t *testing.T) {
		f := newLifecycleFixture(t)
		source := f.ingest(lifecycleContent)
		f.apply(source.ID)

		span := "I decided to use SQLite"
		start := strings.Index(lifecycleContent, span)
		extra := f.commitAtom(domain.Atom{
			ID:   "lifecycle-extra-atom",
			Text: "user uses Vim",
			Kind: domain.KindFact,
			Claim: domain.Claim{
				Subject:   domain.EntityRef{Name: "user"},
				Predicate: "uses",
				Object:    domain.ClaimObject{Literal: "Vim", LiteralType: domain.LiteralText},
				Polarity:  domain.PolarityPositive,
			},
			Evidence: domain.Evidence{
				SourceEventID: source.ID,
				Span:          span,
				Start:         start,
				End:           start + len(span),
			},
		})

		diff, err := f.lifecycle.Diff(f.ctx, source.ID)
		if err != nil {
			t.Fatalf("Diff with stale atom: %v", err)
		}
		if len(diff.Added) != 0 || len(diff.Removed) != 1 || len(diff.Unchanged) != 2 {
			t.Fatalf("diff with stale atom = added %d removed %d unchanged %d, want 0/1/2",
				len(diff.Added), len(diff.Removed), len(diff.Unchanged))
		}
		if diff.Removed[0].ID != extra.ID {
			t.Fatalf("removed atom = %q, want %q", diff.Removed[0].ID, extra.ID)
		}

		result := f.apply(source.ID)
		if len(result.AddedAtomIDs) != 0 || len(result.RemovedAtomIDs) != 1 || len(result.UnchangedAtomIDs) != 2 {
			t.Fatalf("apply with stale atom = added %d removed %d unchanged %d, want 0/1/2",
				len(result.AddedAtomIDs), len(result.RemovedAtomIDs), len(result.UnchangedAtomIDs))
		}
		if result.RemovedAtomIDs[0] != extra.ID {
			t.Fatalf("applied removal = %q, want %q", result.RemovedAtomIDs[0], extra.ID)
		}
		removed, err := f.store.GetAtom(f.ctx, extra.ID)
		if err != nil {
			t.Fatalf("GetAtom removed: %v", err)
		}
		if removed.Status != domain.StatusDeleted {
			t.Fatalf("removed atom status = %q, want %q", removed.Status, domain.StatusDeleted)
		}
		if got := f.count(`SELECT COUNT(*) FROM memory_atoms WHERE id = ?`, extra.ID); got != 1 {
			t.Fatalf("removed atom physical rows = %d, want 1", got)
		}
		if events := f.eventsFor(extra.ID); len(events) < 2 {
			t.Fatalf("removed atom events = %d, want at least created+deleted", len(events))
		}
		assertActiveCount(t, f, 2)
		if got := f.count(`SELECT COUNT(*) FROM source_events WHERE id = ?`, source.ID); got != 1 {
			t.Fatalf("source event rows = %d, want 1", got)
		}
	})

	t.Run("delete and expire release the single slot", func(t *testing.T) {
		f := newLifecycleFixture(t)
		f.seedEntity("ent-alice", "Alice")

		first := f.commitAtom(f.newSingleAtom("lifecycle-lives-1", "Paris", ""))
		if first.SingleSlot != "ent-alice|lives_in" {
			t.Fatalf("first single_slot = %q, want ent-alice|lives_in", first.SingleSlot)
		}
		if err := f.lifecycle.Delete(f.ctx, first.ID, lifecycleActor); err != nil {
			t.Fatalf("Delete single atom: %v", err)
		}
		if status, slotNull := f.rawStatusAndSlot(first.ID); status != string(domain.StatusDeleted) || !slotNull {
			t.Fatalf("deleted single row = status %q slot null %v, want deleted/true", status, slotNull)
		}

		second := f.commitAtom(f.newSingleAtom("lifecycle-lives-2", "Berlin", ""))
		if second.SingleSlot != "ent-alice|lives_in" {
			t.Fatalf("second single_slot = %q, want ent-alice|lives_in", second.SingleSlot)
		}
		assertActiveCount(t, f, 1)

		if err := f.lifecycle.Expire(f.ctx, second.ID, lifecycleActor); err != nil {
			t.Fatalf("Expire single atom: %v", err)
		}
		if status, slotNull := f.rawStatusAndSlot(second.ID); status != string(domain.StatusExpired) || !slotNull {
			t.Fatalf("expired single row = status %q slot null %v, want expired/true", status, slotNull)
		}

		if err := f.lifecycle.Restore(f.ctx, second.ID, lifecycleActor); err != nil {
			t.Fatalf("Restore expired atom: %v", err)
		}
		restored, err := f.store.GetAtom(f.ctx, second.ID)
		if err != nil {
			t.Fatalf("GetAtom restored: %v", err)
		}
		if restored.Status != domain.StatusActive || restored.SingleSlot != "ent-alice|lives_in" {
			t.Fatalf("restored atom = status %q slot %q, want active/ent-alice|lives_in",
				restored.Status, restored.SingleSlot)
		}
		if err := f.lifecycle.Expire(f.ctx, second.ID, lifecycleActor); err != nil {
			t.Fatalf("Expire restored atom: %v", err)
		}

		third := f.commitAtom(f.newSingleAtom("lifecycle-lives-3", "Rome", ""))
		assertActiveCount(t, f, 1)
		if got := f.activeAtoms()[0].ID; got != third.ID {
			t.Fatalf("active single atom = %q, want %q", got, third.ID)
		}
		if third.SingleSlot != "ent-alice|lives_in" {
			t.Fatalf("third single_slot = %q, want ent-alice|lives_in", third.SingleSlot)
		}
		if got := f.count(`SELECT COUNT(*) FROM memory_atoms WHERE subject_entity_id = ? AND predicate = 'lives_in'`, "ent-alice"); got != 3 {
			t.Fatalf("lives_in rows = %d, want 3 (deleted, expired, active)", got)
		}
		if got := f.count(`SELECT COUNT(*) FROM memory_atoms WHERE status = 'deleted'`); got != 1 {
			t.Fatalf("deleted lives_in rows = %d, want 1", got)
		}
		if got := f.count(`SELECT COUNT(*) FROM memory_atoms WHERE status = 'expired'`); got != 1 {
			t.Fatalf("expired lives_in rows = %d, want 1", got)
		}
	})

	t.Run("history preserves the version chain", func(t *testing.T) {
		f := newLifecycleFixture(t)
		source := f.ingest("I prefer dark mode.")
		f.apply(source.ID)

		old := f.atomByPredicate("prefers")
		next := domain.Atom{
			ID:          "lifecycle-version-2",
			Text:        old.Text,
			Kind:        old.Kind,
			Claim:       old.Claim,
			Evidence:    old.Evidence,
			Trust:       old.Trust,
			Confidence:  old.Confidence,
			Importance:  old.Importance,
			NamespaceID: old.NamespaceID,
			OwnerAgent:  old.OwnerAgent,
			Visibility:  old.Visibility,
			RecordedAt:  lifecycleNow,
		}
		stored, err := f.store.SupersedeAtom(f.ctx, old.ID, next, lifecycleActor)
		if err != nil {
			t.Fatalf("SupersedeAtom: %v", err)
		}
		if stored.Version != 2 || stored.RootID != old.RootID {
			t.Fatalf("superseding version = %d root %q, want 2/%q", stored.Version, stored.RootID, old.RootID)
		}

		history, err := f.lifecycle.History(f.ctx, old.RootID)
		if err != nil {
			t.Fatalf("History: %v", err)
		}
		if history.RootID != old.RootID {
			t.Fatalf("history root = %q, want %q", history.RootID, old.RootID)
		}
		if len(history.Versions) != 2 {
			t.Fatalf("history versions = %d, want 2", len(history.Versions))
		}
		if history.Versions[0].ID != old.ID || history.Versions[0].Version != 1 {
			t.Fatalf("version[0] = id %q version %d, want %q/1",
				history.Versions[0].ID, history.Versions[0].Version, old.ID)
		}
		if history.Versions[1].ID != stored.ID || history.Versions[1].Version != 2 {
			t.Fatalf("version[1] = id %q version %d, want %q/2",
				history.Versions[1].ID, history.Versions[1].Version, stored.ID)
		}
		if len(history.Events) != 3 {
			t.Fatalf("history events = %d, want 3", len(history.Events))
		}
		for i := 1; i < len(history.Events); i++ {
			if history.Events[i-1].Seq >= history.Events[i].Seq {
				t.Fatalf("history events are not ordered by seq: %d then %d",
					history.Events[i-1].Seq, history.Events[i].Seq)
			}
		}
		wantTypes := []domain.MemoryEventType{
			domain.MemoryEventCreated,
			domain.MemoryEventSuperseded,
			domain.MemoryEventCreated,
		}
		for i, want := range wantTypes {
			if history.Events[i].Type != want {
				t.Fatalf("event[%d] type = %q, want %q", i, history.Events[i].Type, want)
			}
		}

		oldRow, err := f.store.GetAtom(f.ctx, old.ID)
		if err != nil {
			t.Fatalf("GetAtom old version: %v", err)
		}
		if oldRow.Status != domain.StatusSuperseded {
			t.Fatalf("old version status = %q, want %q", oldRow.Status, domain.StatusSuperseded)
		}
		if got := f.count(`SELECT COUNT(*) FROM memory_atoms WHERE root_id = ?`, old.RootID); got != 2 {
			t.Fatalf("physical versions = %d, want 2", got)
		}
	})

	t.Run("replay matches live lifecycle state", func(t *testing.T) {
		f := newLifecycleFixture(t)
		source := f.ingest(lifecycleContent)
		f.apply(source.ID)

		atoms := f.activeAtoms()
		if len(atoms) != 2 {
			t.Fatalf("active atoms = %d, want 2", len(atoms))
		}
		if err := f.lifecycle.Delete(f.ctx, atoms[0].ID, lifecycleActor); err != nil {
			t.Fatalf("Delete: %v", err)
		}
		next := domain.Atom{
			ID:          "lifecycle-replay-version-2",
			Text:        atoms[1].Text,
			Kind:        atoms[1].Kind,
			Claim:       atoms[1].Claim,
			Evidence:    atoms[1].Evidence,
			Trust:       atoms[1].Trust,
			Confidence:  atoms[1].Confidence,
			Importance:  atoms[1].Importance,
			NamespaceID: atoms[1].NamespaceID,
			OwnerAgent:  atoms[1].OwnerAgent,
			Visibility:  atoms[1].Visibility,
			RecordedAt:  lifecycleNow,
		}
		if _, err := f.store.SupersedeAtom(f.ctx, atoms[1].ID, next, lifecycleActor); err != nil {
			t.Fatalf("SupersedeAtom: %v", err)
		}

		f.seedEntity("ent-alice", "Alice")
		expired := f.commitAtom(f.newSingleAtom("lifecycle-replay-single", "Oslo", ""))
		if err := f.lifecycle.Expire(f.ctx, expired.ID, lifecycleActor); err != nil {
			t.Fatalf("Expire: %v", err)
		}

		first, err := f.store.Replay(f.ctx, nil)
		if err != nil {
			t.Fatalf("first Replay: %v", err)
		}
		second, err := f.store.Replay(f.ctx, nil)
		if err != nil {
			t.Fatalf("second Replay: %v", err)
		}
		if !reflect.DeepEqual(first, second) {
			t.Fatalf("replay snapshots differ:\nfirst  = %+v\nsecond = %+v", first, second)
		}

		live, err := f.store.ListAtoms(f.ctx, store.AtomFilter{
			NamespaceID:     lifecycleNamespaceID,
			IncludeInactive: true,
		})
		if err != nil {
			t.Fatalf("ListAtoms: %v", err)
		}
		if len(first.Atoms) != len(live) {
			t.Fatalf("replay atoms = %d, live atoms = %d", len(first.Atoms), len(live))
		}
		states := make(map[string]store.AtomEventState, len(first.Atoms))
		for _, state := range first.Atoms {
			states[state.AtomID] = state
		}
		for _, atom := range live {
			state, ok := states[atom.ID]
			if !ok {
				t.Fatalf("replay is missing atom %q", atom.ID)
			}
			if state.Status != atom.Status {
				t.Fatalf("atom %q replay status = %q, live = %q", atom.ID, state.Status, atom.Status)
			}
			if state.Version != atom.Version {
				t.Fatalf("atom %q replay version = %d, live = %d", atom.ID, state.Version, atom.Version)
			}
			if state.RootID != atom.RootID {
				t.Fatalf("atom %q replay root = %q, live = %q", atom.ID, state.RootID, atom.RootID)
			}
			if state.SupersededBy != atom.SupersededBy {
				t.Fatalf("atom %q replay superseded_by = %q, live = %q",
					atom.ID, state.SupersededBy, atom.SupersededBy)
			}
			if !sameInstant(state.ValidTo, atom.ValidTo) {
				t.Fatalf("atom %q replay valid_to = %v, live = %v", atom.ID, state.ValidTo, atom.ValidTo)
			}
			delete(states, atom.ID)
		}
		if len(states) != 0 {
			t.Fatalf("replay has %d atoms with no live row", len(states))
		}
	})

	t.Run("partial batch failure rolls back", func(t *testing.T) {
		f := newLifecycleFixture(t)
		source := f.ingest(lifecycleContent)
		f.apply(source.ID)

		removal := f.atomByPredicate("prefers")
		span := "I decided to use SQLite"
		start := strings.Index(lifecycleContent, span)
		valid := domain.Atom{
			ID:   "lifecycle-batch-valid",
			Text: "user uses Baz",
			Kind: domain.KindFact,
			Claim: domain.Claim{
				Subject:   domain.EntityRef{Name: "user"},
				Predicate: "uses",
				Object:    domain.ClaimObject{Literal: "Baz", LiteralType: domain.LiteralText},
				Polarity:  domain.PolarityPositive,
			},
			Evidence:    domain.Evidence{SourceEventID: source.ID, Span: span, Start: start, End: start + len(span)},
			NamespaceID: lifecycleNamespaceID,
			OwnerAgent:  lifecycleAgentID,
			Visibility:  domain.VisibilityNamespace,
			Trust:       domain.TrustUser,
			Confidence:  0.9,
			Importance:  0.5,
			RecordedAt:  lifecycleNow,
		}
		invalid := valid
		invalid.ID = "lifecycle-batch-invalid"
		invalid.Claim.Subject = domain.EntityRef{}

		eventsBefore := f.count(`SELECT COUNT(*) FROM memory_events`)
		results, err := f.store.CommitAtomBatch(f.ctx, []domain.Atom{valid, invalid}, []string{removal.ID}, lifecycleActor)
		if err == nil {
			t.Fatalf("CommitAtomBatch succeeded with an invalid add: %+v", results)
		}

		kept, err := f.store.GetAtom(f.ctx, removal.ID)
		if err != nil {
			t.Fatalf("GetAtom after rollback: %v", err)
		}
		if kept.Status != domain.StatusActive {
			t.Fatalf("removal atom status = %q, want %q after rollback", kept.Status, domain.StatusActive)
		}
		if _, err := f.store.GetAtom(f.ctx, valid.ID); !errors.Is(err, store.ErrAtomNotFound) {
			t.Fatalf("valid add after rollback = %v, want ErrAtomNotFound", err)
		}
		if got := f.count(`SELECT COUNT(*) FROM memory_atoms WHERE id = ?`, valid.ID); got != 0 {
			t.Fatalf("valid add rows after rollback = %d, want 0", got)
		}
		if got := f.count(`SELECT COUNT(*) FROM memory_events`); got != eventsBefore {
			t.Fatalf("memory_events after rollback = %d, want %d", got, eventsBefore)
		}
		assertActiveCount(t, f, 2)
	})
}

// newLifecycleFixture opens a real store, seeds one tenant, and builds the
// lifecycle pipeline on a fixed clock.
func newLifecycleFixture(t *testing.T) *lifecycleFixture {
	t.Helper()
	ctx := context.Background()
	s, err := store.Open(filepath.Join(t.TempDir(), "memory.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Errorf("close store: %v", err)
		}
	})

	now := lifecycleNow.UnixMicro()
	if err := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO namespaces (id, name, created_at) VALUES (?, ?, ?)`,
			lifecycleNamespaceID, lifecycleNamespaceID, now); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx,
			`INSERT INTO agents (id, namespace_id, name, created_at) VALUES (?, ?, ?, ?)`,
			lifecycleAgentID, lifecycleNamespaceID, lifecycleAgentID, now)
		return err
	}); err != nil {
		t.Fatalf("seed tenant: %v", err)
	}

	l, err := New(s)
	if err != nil {
		t.Fatalf("lifecycle.New: %v", err)
	}
	l.Now = func() time.Time { return lifecycleNow }
	return &lifecycleFixture{t: t, ctx: ctx, store: s, lifecycle: l}
}

// ingest admits one source event through the real admission stage.
func (f *lifecycleFixture) ingest(content string) domain.SourceEvent {
	f.t.Helper()
	occurred := lifecycleNow
	source, created, err := (&pipeline.Admission{
		Store: f.store,
		Now:   func() time.Time { return lifecycleNow },
	}).Ingest(f.ctx, pipeline.SourceEventInput{
		NamespaceID: lifecycleNamespaceID,
		AgentID:     lifecycleAgentID,
		Type:        domain.SourceMessage,
		Content:     content,
		OccurredAt:  &occurred,
	})
	if err != nil {
		f.t.Fatalf("Admission.Ingest: %v", err)
	}
	if !created {
		f.t.Fatal("Admission.Ingest created = false, want true")
	}
	return source
}

// apply runs re-extraction against a source event and fails the test on error.
func (f *lifecycleFixture) apply(sourceEventID string) ReextractResult {
	f.t.Helper()
	result, err := f.lifecycle.Apply(f.ctx, sourceEventID, lifecycleActor)
	if err != nil {
		f.t.Fatalf("Apply: %v", err)
	}
	return result
}

// activeAtoms returns every active atom in the fixture namespace.
func (f *lifecycleFixture) activeAtoms() []domain.Atom {
	f.t.Helper()
	atoms, err := f.store.ListAtoms(f.ctx, store.AtomFilter{NamespaceID: lifecycleNamespaceID})
	if err != nil {
		f.t.Fatalf("ListAtoms: %v", err)
	}
	return atoms
}

// atomByPredicate returns the single active atom carrying predicate.
func (f *lifecycleFixture) atomByPredicate(predicate string) domain.Atom {
	f.t.Helper()
	for _, atom := range f.activeAtoms() {
		if atom.Claim.Predicate == predicate {
			return atom
		}
	}
	f.t.Fatalf("no active atom with predicate %q", predicate)
	return domain.Atom{}
}

// count runs one aggregate through a write transaction because the store has no
// generic read query API.
func (f *lifecycleFixture) count(query string, args ...any) int {
	f.t.Helper()
	var value int
	if err := f.store.WithWriteTx(f.ctx, func(tx *sql.Tx) error {
		return tx.QueryRowContext(f.ctx, query, args...).Scan(&value)
	}); err != nil {
		f.t.Fatalf("count query %q: %v", query, err)
	}
	return value
}

// rawStatusAndSlot reads the status column and whether single_slot is NULL.
func (f *lifecycleFixture) rawStatusAndSlot(id string) (string, bool) {
	f.t.Helper()
	var (
		status string
		slot   sql.NullString
	)
	if err := f.store.WithWriteTx(f.ctx, func(tx *sql.Tx) error {
		return tx.QueryRowContext(f.ctx,
			`SELECT status, single_slot FROM memory_atoms WHERE id = ?`, id).Scan(&status, &slot)
	}); err != nil {
		f.t.Fatalf("read atom %s status: %v", id, err)
	}
	return status, !slot.Valid
}

// eventsFor returns the memory events for one atom ordered by sequence.
func (f *lifecycleFixture) eventsFor(atomID string) []domain.MemoryEvent {
	f.t.Helper()
	events, err := f.store.ListEvents(f.ctx, store.EventFilter{AtomID: atomID})
	if err != nil {
		f.t.Fatalf("ListEvents(%s): %v", atomID, err)
	}
	return events
}

// commitAtom persists one manually built atom through the real commit path.
func (f *lifecycleFixture) commitAtom(atom domain.Atom) domain.Atom {
	f.t.Helper()
	if atom.NamespaceID == "" {
		atom.NamespaceID = lifecycleNamespaceID
	}
	if atom.OwnerAgent == "" {
		atom.OwnerAgent = lifecycleAgentID
	}
	if atom.Visibility == "" {
		atom.Visibility = domain.VisibilityNamespace
	}
	if atom.Kind == "" {
		atom.Kind = domain.KindFact
	}
	if atom.Trust == "" {
		atom.Trust = domain.TrustUser
	}
	if atom.Confidence == 0 {
		atom.Confidence = 0.9
	}
	if atom.Importance == 0 {
		atom.Importance = 0.5
	}
	if atom.RecordedAt.IsZero() {
		atom.RecordedAt = lifecycleNow
	}
	result, err := f.store.CommitAtom(f.ctx, atom)
	if err != nil {
		f.t.Fatalf("CommitAtom(%s): %v", atom.ID, err)
	}
	return result.Atom
}

// seedEntity inserts the entity a single-cardinality claim needs.
func (f *lifecycleFixture) seedEntity(id, name string) {
	f.t.Helper()
	now := lifecycleNow.UnixMicro()
	if err := f.store.WithWriteTx(f.ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(f.ctx,
			`INSERT INTO entities (id, namespace_id, name, canonical_name, type, aliases, metadata, created_at, updated_at)
			 VALUES (?, ?, ?, ?, 'person', '[]', '{}', ?, ?)`,
			id, lifecycleNamespaceID, name, strings.ToLower(name), now, now)
		return err
	}); err != nil {
		f.t.Fatalf("seed entity %s: %v", id, err)
	}
}

// newSingleAtom builds a lives_in assertion whose subject is an entity.
func (f *lifecycleFixture) newSingleAtom(id, object, sourceEventID string) domain.Atom {
	text := "Alice lives in " + object
	return domain.Atom{
		ID:   id,
		Text: text,
		Kind: domain.KindFact,
		Claim: domain.Claim{
			Subject: domain.EntityRef{
				ID:   "ent-alice",
				Name: "Alice",
				Type: domain.EntityPerson,
			},
			Predicate: "lives_in",
			Object: domain.ClaimObject{
				Literal:     object,
				LiteralType: domain.LiteralText,
			},
			Polarity: domain.PolarityPositive,
		},
		Evidence: domain.Evidence{
			SourceEventID: sourceEventID,
			Span:          text,
			Start:         0,
			End:           len(text),
		},
	}
}

// assertActiveCount fails unless the namespace has exactly want active atoms.
func assertActiveCount(t *testing.T, f *lifecycleFixture, want int) {
	t.Helper()
	if got := len(f.activeAtoms()); got != want {
		t.Fatalf("active atoms = %d, want %d", got, want)
	}
}

// sameInstant compares two optional timestamps at microsecond precision.
func sameInstant(a, b *time.Time) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return a.UnixMicro() == b.UnixMicro()
}
