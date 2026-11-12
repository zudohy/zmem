package lifecycle

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"memory-core/internal/domain"
	"memory-core/internal/store"
)

type Lifecycle struct {
	Store *store.Store
}

func New(s *store.Store) (*Lifecycle, error) {
	if s == nil {
		return nil, fmt.Errorf("lifecycle: store is not open")
	}
	return &Lifecycle{Store: s}, nil
}

func (l *Lifecycle) Delete(ctx context.Context, atomID, actor string) error {
	return l.setStatus(ctx, atomID, domain.StatusDeleted, actor)
}

func (l *Lifecycle) Expire(ctx context.Context, atomID, actor string) error {
	return l.setStatus(ctx, atomID, domain.StatusExpired, actor)
}

func (l *Lifecycle) Restore(ctx context.Context, atomID, actor string) error {
	return l.setStatus(ctx, atomID, domain.StatusActive, actor)
}

func (l *Lifecycle) setStatus(ctx context.Context, atomID string, status domain.Status, actor string) error {
	if l == nil || l.Store == nil {
		return fmt.Errorf("lifecycle: store is not open")
	}
	return l.Store.UpdateAtomStatus(ctx, atomID, status, actor)
}

type AtomHistory struct {
	RootID   string
	Versions []domain.Atom
	Events   []domain.MemoryEvent
}

func (l *Lifecycle) History(ctx context.Context, rootID string) (AtomHistory, error) {
	if l == nil || l.Store == nil {
		return AtomHistory{}, fmt.Errorf("lifecycle: store is not open")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	id := strings.TrimSpace(rootID)
	if id == "" {
		return AtomHistory{}, fmt.Errorf("%w: atom.id", domain.ErrMissingID)
	}
	anchor, err := l.Store.GetAtom(ctx, id)
	if err != nil {
		return AtomHistory{}, err
	}
	actualRoot := anchor.RootID
	if actualRoot == "" {
		actualRoot = anchor.ID
	}
	all, err := l.Store.ListAtoms(ctx, store.AtomFilter{
		NamespaceID:     anchor.NamespaceID,
		IncludeInactive: true,
	})
	if err != nil {
		return AtomHistory{}, err
	}
	versions := make([]domain.Atom, 0, 2)
	for _, atom := range all {
		if atom.RootID == actualRoot {
			versions = append(versions, atom)
		}
	}
	sort.Slice(versions, func(i, j int) bool {
		if versions[i].Version != versions[j].Version {
			return versions[i].Version < versions[j].Version
		}
		return versions[i].ID < versions[j].ID
	})
	events := make([]domain.MemoryEvent, 0, len(versions)*2)
	for _, atom := range versions {
		atomEvents, err := l.Store.ListEvents(ctx, store.EventFilter{AtomID: atom.ID})
		if err != nil {
			return AtomHistory{}, err
		}
		events = append(events, atomEvents...)
	}
	sort.Slice(events, func(i, j int) bool { return events[i].Seq < events[j].Seq })
	return AtomHistory{RootID: actualRoot, Versions: versions, Events: events}, nil
}
