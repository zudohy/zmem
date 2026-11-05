package daemon

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"memory-core/internal/domain"
	"memory-core/internal/store"
)

// atomAccess is the kind of access an atom operation requires.
type atomAccess int

const (
	accessRead atomAccess = iota
	accessWrite
)

// atomDecision is the authorization outcome for one atom operation.
type atomDecision int

const (
	atomAllowed atomDecision = iota
	atomNotFound
	atomForbidden
)

// activeSharesFor returns the unexpired shares granted to agentID keyed by
// atom id. Expired rows are omitted so they grant nothing.
func (s *Server) activeSharesFor(ctx context.Context, agentID string) (map[string]domain.Share, error) {
	shares, err := s.store.ListSharesForAgent(ctx, agentID)
	if err != nil {
		return nil, err
	}
	now := s.currentTime()
	grants := make(map[string]domain.Share, len(shares))
	for _, share := range shares {
		if share.ExpiresAt != nil && !share.ExpiresAt.After(now) {
			continue
		}
		grants[share.AtomID] = share
	}
	return grants, nil
}

// authorizeAtom loads atomID and decides whether the authenticated agent may
// read or write it. A cross-namespace atom the agent cannot read is reported as
// not found, preserving the existing tenant-isolation response.
func (s *Server) authorizeAtom(ctx context.Context, agent authenticatedAgent, atomID string, need atomAccess) (domain.Atom, atomDecision, string, error) {
	atom, err := s.store.GetAtom(ctx, atomID)
	if err != nil {
		if errors.Is(err, store.ErrAtomNotFound) {
			return domain.Atom{}, atomNotFound, "", nil
		}
		return domain.Atom{}, atomNotFound, "", err
	}

	grants, err := s.activeSharesFor(ctx, agent.ID)
	if err != nil {
		return domain.Atom{}, atomNotFound, "", err
	}
	sameNamespace := atom.NamespaceID == agent.NamespaceID
	readable := canReadAtom(atom, agent.ID, agent.NamespaceID, grants)
	if need == accessWrite {
		if canWriteAtom(atom, agent.ID, grants) {
			return atom, atomAllowed, "", nil
		}
		if !sameNamespace && !readable {
			return domain.Atom{}, atomNotFound, "", nil
		}
		return atom, atomForbidden, "write_grant", nil
	}
	if readable {
		return atom, atomAllowed, "", nil
	}
	if !sameNamespace {
		return domain.Atom{}, atomNotFound, "", nil
	}
	return atom, atomForbidden, "visibility", nil
}

// canReadAtom applies the three visibility rules plus an unexpired share.
func canReadAtom(atom domain.Atom, agentID, agentNamespace string, grants map[string]domain.Share) bool {
	if atom.OwnerAgent == agentID {
		return true
	}
	switch atom.Visibility {
	case domain.VisibilityGlobal:
		return true
	case domain.VisibilityNamespace:
		return atom.NamespaceID == agentNamespace
	case domain.VisibilityPrivate:
		_, shared := grants[atom.ID]
		return shared
	default:
		return false
	}
}

// canWriteAtom grants write only to the owner or an unexpired write share.
func canWriteAtom(atom domain.Atom, agentID string, grants map[string]domain.Share) bool {
	if atom.OwnerAgent == agentID {
		return true
	}
	share, shared := grants[atom.ID]
	return shared && share.Permission == domain.ShareWrite
}

// filterReadableAtoms keeps atoms the authenticated agent may read, preserving
// the caller's deterministic order.
func filterReadableAtoms(atoms []domain.Atom, agent authenticatedAgent, grants map[string]domain.Share) []domain.Atom {
	readable := make([]domain.Atom, 0, len(atoms))
	for _, atom := range atoms {
		if canReadAtom(atom, agent.ID, agent.NamespaceID, grants) {
			readable = append(readable, atom)
		}
	}
	return readable
}

// denyAtom writes the structured 403 after appending the denial audit event.
func (s *Server) denyAtom(w http.ResponseWriter, r *http.Request, agent authenticatedAgent, atom domain.Atom, reason string) {
	data := map[string]any{
		"decision": "deny",
		"reason":   reason,
		"actor":    agent.ID,
	}
	if err := s.submitWrite(r.Context(), agent.ID, func(ctx context.Context) error {
		return s.store.AppendAccessAudit(ctx, atom.ID, atom.NamespaceID, agent.ID, data)
	}); err != nil {
		writeWriterError(w, err)
		return
	}
	writeError(w, http.StatusForbidden, "forbidden", "access to this atom is forbidden")
}

// auditActorSpoof records a denied atom-scoped spoof attempt. A missing atom
// cannot own an audit event, so that case is a no-op.
func (s *Server) auditActorSpoof(ctx context.Context, agent authenticatedAgent, atomID, claimed string) error {
	atomID = strings.TrimSpace(atomID)
	if atomID == "" {
		return nil
	}
	atom, err := s.store.GetAtom(ctx, atomID)
	if err != nil {
		if errors.Is(err, store.ErrAtomNotFound) {
			return nil
		}
		return err
	}
	data := map[string]any{
		"decision": "deny",
		"reason":   "actor_spoof",
		"actor":    agent.ID,
	}
	if claimed != "" {
		data["claimed_actor"] = claimed
	}
	return s.submitWrite(ctx, agent.ID, func(taskCtx context.Context) error {
		return s.store.AppendAccessAudit(taskCtx, atom.ID, atom.NamespaceID, agent.ID, data)
	})
}

// currentTime returns the server clock in UTC.
func (s *Server) currentTime() time.Time {
	if s != nil && s.now != nil {
		return s.now().UTC()
	}
	return time.Now().UTC()
}
