package daemon

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"net/http"
	"sort"
	"strings"
	"time"

	"memory-core/internal/domain"
	"memory-core/internal/store"
)

// ---------- response views ----------

type namespaceView struct {
	ID        string            `json:"id"`
	Name      string            `json:"name"`
	CreatedAt time.Time         `json:"created_at"`
	Metadata  map[string]string `json:"metadata"`
}

type agentView struct {
	ID             string     `json:"id"`
	NamespaceID    string     `json:"namespace_id"`
	Name           string     `json:"name"`
	TokenExpiresAt *time.Time `json:"token_expires_at"`
	Disabled       bool       `json:"disabled"`
	CreatedAt      time.Time  `json:"created_at"`
}

type shareView struct {
	ID             string     `json:"id"`
	NamespaceID    string     `json:"namespace_id"`
	AtomID         string     `json:"atom_id"`
	GrantedByAgent string     `json:"granted_by_agent"`
	GrantedToAgent string     `json:"granted_to_agent"`
	Permission     string     `json:"permission"`
	CreatedAt      time.Time  `json:"created_at"`
	ExpiresAt      *time.Time `json:"expires_at"`
}

// ---------- request bodies ----------

type namespaceCreateRequest struct {
	ID       string            `json:"id"`
	Name     string            `json:"name"`
	Metadata map[string]string `json:"metadata"`
	Actor    string            `json:"actor"`
}

type namespacePatchRequest struct {
	Name     *string           `json:"name"`
	Metadata map[string]string `json:"metadata"`
	Actor    string            `json:"actor"`
}

type agentCreateRequest struct {
	ID             string     `json:"id"`
	NamespaceID    string     `json:"namespace_id"`
	Name           string     `json:"name"`
	Token          string     `json:"token"`
	TokenExpiresAt *time.Time `json:"token_expires_at"`
	Actor          string     `json:"actor"`
}

type agentPatchRequest struct {
	Name             *string    `json:"name"`
	Disabled         *bool      `json:"disabled"`
	Token            *string    `json:"token"`
	TokenExpiresAt   *time.Time `json:"token_expires_at"`
	ClearTokenExpiry bool       `json:"clear_token_expiry"`
	Actor            string     `json:"actor"`
}

type shareCreateRequest struct {
	AtomID         string     `json:"atom_id"`
	GrantedToAgent string     `json:"granted_to_agent"`
	Permission     string     `json:"permission"`
	ExpiresAt      *time.Time `json:"expires_at"`
	Actor          string     `json:"actor"`
}

// ---------- namespaces ----------

func (s *Server) handleNamespaceList(w http.ResponseWriter, r *http.Request, agent authenticatedAgent) {
	namespaces, err := s.store.ListNamespaces(r.Context())
	if err != nil {
		writeTenancyError(w, err)
		return
	}
	operator := s.isOperator(agent)
	views := make([]namespaceView, 0, len(namespaces))
	for _, namespace := range namespaces {
		if !operator && namespace.ID != agent.NamespaceID {
			continue
		}
		views = append(views, namespaceViewOf(namespace))
	}
	writeJSON(w, http.StatusOK, struct {
		Namespaces []namespaceView `json:"namespaces"`
	}{Namespaces: views})
}

func (s *Server) handleNamespaceCreate(w http.ResponseWriter, r *http.Request, agent authenticatedAgent) {
	if !s.requireOperator(w, agent) {
		return
	}
	var req namespaceCreateRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	if rejectSpoof(w, r, agent.ID, req.Actor) {
		return
	}
	name := strings.TrimSpace(req.Name)
	if name == "" {
		writeError(w, http.StatusBadRequest, "invalid_request", "name is required")
		return
	}
	id := strings.TrimSpace(req.ID)
	if id == "" {
		generated, err := randomHex(16)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "internal", "request could not be completed")
			return
		}
		id = generated
	}
	var namespace domain.Namespace
	err := s.submitWrite(r.Context(), agent.ID, func(ctx context.Context) error {
		var createErr error
		namespace, createErr = s.store.CreateNamespace(ctx, domain.Namespace{
			ID:       id,
			Name:     name,
			Metadata: req.Metadata,
		})
		return createErr
	})
	if err != nil {
		writeTenancyError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, struct {
		Namespace namespaceView `json:"namespace"`
	}{Namespace: namespaceViewOf(namespace)})
}

func (s *Server) handleNamespaceGet(w http.ResponseWriter, r *http.Request, agent authenticatedAgent) {
	id := pathID(r, "/v1/namespaces/")
	if id == "" {
		writeError(w, http.StatusNotFound, "not_found", "namespace not found")
		return
	}
	if !s.namespaceAdminAllowed(agent, id) {
		writeError(w, http.StatusNotFound, "not_found", "namespace not found")
		return
	}
	namespace, err := s.store.GetNamespace(r.Context(), id)
	if err != nil {
		writeTenancyError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, struct {
		Namespace namespaceView `json:"namespace"`
	}{Namespace: namespaceViewOf(namespace)})
}

func (s *Server) handleNamespacePatch(w http.ResponseWriter, r *http.Request, agent authenticatedAgent) {
	id := pathID(r, "/v1/namespaces/")
	if id == "" {
		writeError(w, http.StatusNotFound, "not_found", "namespace not found")
		return
	}
	if !s.namespaceAdminAllowed(agent, id) {
		writeError(w, http.StatusNotFound, "not_found", "namespace not found")
		return
	}
	var req namespacePatchRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	if rejectSpoof(w, r, agent.ID, req.Actor) {
		return
	}

	namespace, err := s.store.GetNamespace(r.Context(), id)
	if err != nil {
		writeTenancyError(w, err)
		return
	}
	if req.Name != nil {
		namespace.Name = strings.TrimSpace(*req.Name)
	}
	if req.Metadata != nil {
		namespace.Metadata = req.Metadata
	}
	var updated domain.Namespace
	err = s.submitWrite(r.Context(), agent.ID, func(ctx context.Context) error {
		var updateErr error
		updated, updateErr = s.store.UpdateNamespace(ctx, namespace)
		return updateErr
	})
	if err != nil {
		writeTenancyError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, struct {
		Namespace namespaceView `json:"namespace"`
	}{Namespace: namespaceViewOf(updated)})
}

func (s *Server) handleNamespaceDelete(w http.ResponseWriter, r *http.Request, agent authenticatedAgent) {
	id := pathID(r, "/v1/namespaces/")
	if id == "" {
		writeError(w, http.StatusNotFound, "not_found", "namespace not found")
		return
	}
	if !s.namespaceAdminAllowed(agent, id) {
		writeError(w, http.StatusNotFound, "not_found", "namespace not found")
		return
	}
	if err := s.submitWrite(r.Context(), agent.ID, func(ctx context.Context) error {
		return s.store.DeleteNamespace(ctx, id)
	}); err != nil {
		writeTenancyError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, struct {
		Deleted bool   `json:"deleted"`
		ID      string `json:"id"`
	}{Deleted: true, ID: id})
}

// ---------- agents ----------

func (s *Server) handleAgentList(w http.ResponseWriter, r *http.Request, agent authenticatedAgent) {
	agents, err := s.store.ListAgents(r.Context(), agent.NamespaceID)
	if err != nil {
		writeTenancyError(w, err)
		return
	}
	views := make([]agentView, 0, len(agents))
	for _, listed := range agents {
		views = append(views, agentViewOf(listed))
	}
	writeJSON(w, http.StatusOK, struct {
		Agents []agentView `json:"agents"`
	}{Agents: views})
}

func (s *Server) handleAgentCreate(w http.ResponseWriter, r *http.Request, agent authenticatedAgent) {
	if !s.requireOperator(w, agent) {
		return
	}
	var req agentCreateRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	if rejectSpoof(w, r, agent.ID, req.Actor) {
		return
	}
	if strings.TrimSpace(req.NamespaceID) != "" && req.NamespaceID != agent.NamespaceID {
		writeError(w, http.StatusForbidden, "namespace_mismatch", "agents can only be created in the authenticated namespace")
		return
	}
	name := strings.TrimSpace(req.Name)
	if name == "" {
		writeError(w, http.StatusBadRequest, "invalid_request", "name is required")
		return
	}
	id := strings.TrimSpace(req.ID)
	if id == "" {
		generated, err := randomHex(16)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "internal", "request could not be completed")
			return
		}
		id = generated
	}
	token := req.Token
	if token == "" {
		generated, err := randomHex(32)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "internal", "request could not be completed")
			return
		}
		token = generated
	}

	var created domain.Agent
	err := s.submitWrite(r.Context(), agent.ID, func(ctx context.Context) error {
		var createErr error
		created, createErr = s.store.CreateAgent(ctx, domain.Agent{
			ID:             id,
			NamespaceID:    agent.NamespaceID,
			Name:           name,
			TokenHash:      tokenHash(token),
			TokenExpiresAt: req.TokenExpiresAt,
		})
		return createErr
	})
	if err != nil {
		writeTenancyError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, struct {
		Agent agentView `json:"agent"`
		Token string    `json:"token"`
	}{Agent: agentViewOf(created), Token: token})
}

func (s *Server) handleAgentGet(w http.ResponseWriter, r *http.Request, agent authenticatedAgent) {
	id := pathID(r, "/v1/agents/")
	if id == "" {
		writeError(w, http.StatusNotFound, "not_found", "agent not found")
		return
	}
	listed, err := s.store.GetAgent(r.Context(), id)
	if err != nil {
		writeTenancyError(w, err)
		return
	}
	if listed.NamespaceID != agent.NamespaceID {
		writeError(w, http.StatusNotFound, "not_found", "agent not found")
		return
	}
	writeJSON(w, http.StatusOK, struct {
		Agent agentView `json:"agent"`
	}{Agent: agentViewOf(listed)})
}

func (s *Server) handleAgentPatch(w http.ResponseWriter, r *http.Request, agent authenticatedAgent) {
	id := pathID(r, "/v1/agents/")
	if id == "" {
		writeError(w, http.StatusNotFound, "not_found", "agent not found")
		return
	}
	if id != agent.ID && !s.isOperator(agent) {
		writeError(w, http.StatusForbidden, "forbidden", "only the operator may manage another agent")
		return
	}
	var req agentPatchRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	if rejectSpoof(w, r, agent.ID, req.Actor) {
		return
	}

	current, err := s.store.GetAgent(r.Context(), id)
	if err != nil {
		writeTenancyError(w, err)
		return
	}
	if current.NamespaceID != agent.NamespaceID {
		writeError(w, http.StatusNotFound, "not_found", "agent not found")
		return
	}
	if req.Name != nil {
		name := strings.TrimSpace(*req.Name)
		if name == "" {
			writeError(w, http.StatusBadRequest, "invalid_request", "name must not be empty")
			return
		}
		current.Name = name
	}
	if req.Disabled != nil {
		current.Disabled = *req.Disabled
	}
	issuedToken := ""
	if req.Token != nil {
		if strings.TrimSpace(*req.Token) == "" {
			writeError(w, http.StatusBadRequest, "invalid_request", "token must not be empty")
			return
		}
		issuedToken = *req.Token
		current.TokenHash = tokenHash(issuedToken)
	}
	switch {
	case req.ClearTokenExpiry:
		current.TokenExpiresAt = nil
	case req.TokenExpiresAt != nil:
		current.TokenExpiresAt = req.TokenExpiresAt
	}

	var updated domain.Agent
	err = s.submitWrite(r.Context(), agent.ID, func(ctx context.Context) error {
		var updateErr error
		updated, updateErr = s.store.UpdateAgent(ctx, current)
		return updateErr
	})
	if err != nil {
		writeTenancyError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, struct {
		Agent agentView `json:"agent"`
		Token string    `json:"token,omitempty"`
	}{Agent: agentViewOf(updated), Token: issuedToken})
}

func (s *Server) handleAgentDelete(w http.ResponseWriter, r *http.Request, agent authenticatedAgent) {
	id := pathID(r, "/v1/agents/")
	if id == "" {
		writeError(w, http.StatusNotFound, "not_found", "agent not found")
		return
	}
	if id != agent.ID && !s.isOperator(agent) {
		writeError(w, http.StatusForbidden, "forbidden", "only the operator may delete another agent")
		return
	}
	current, err := s.store.GetAgent(r.Context(), id)
	if err != nil {
		writeTenancyError(w, err)
		return
	}
	if current.NamespaceID != agent.NamespaceID {
		writeError(w, http.StatusNotFound, "not_found", "agent not found")
		return
	}
	if err := s.submitWrite(r.Context(), agent.ID, func(ctx context.Context) error {
		return s.store.DeleteAgent(ctx, id)
	}); err != nil {
		writeTenancyError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, struct {
		Deleted bool   `json:"deleted"`
		ID      string `json:"id"`
	}{Deleted: true, ID: id})
}

// ---------- shares ----------

func (s *Server) handleShareCreate(w http.ResponseWriter, r *http.Request, agent authenticatedAgent) {
	var req shareCreateRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	if req.Actor != "" && req.Actor != agent.ID {
		if err := s.auditActorSpoof(r.Context(), agent, req.AtomID, req.Actor); err != nil {
			writeError(w, http.StatusInternalServerError, "internal", "request could not be completed")
			return
		}
		writeError(w, http.StatusForbidden, "actor_mismatch", "actor does not match the authenticated agent")
		return
	}
	if rejectSpoof(w, r, agent.ID, "") {
		return
	}

	atomID := strings.TrimSpace(req.AtomID)
	if atomID == "" {
		writeError(w, http.StatusBadRequest, "invalid_request", "atom_id is required")
		return
	}
	grantee := strings.TrimSpace(req.GrantedToAgent)
	if grantee == "" {
		writeError(w, http.StatusBadRequest, "invalid_request", "granted_to_agent is required")
		return
	}
	permission := domain.SharePermission(strings.TrimSpace(req.Permission))
	if !permission.Valid() {
		writeError(w, http.StatusBadRequest, "invalid_permission", "permission must be read or write")
		return
	}

	atom, decision, reason, err := s.authorizeAtom(r.Context(), agent, atomID, accessWrite)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", "request could not be completed")
		return
	}
	switch decision {
	case atomNotFound:
		writeError(w, http.StatusNotFound, "not_found", "atom not found")
		return
	case atomForbidden:
		s.denyAtom(w, r, agent, atom, reason)
		return
	}

	id, err := randomHex(16)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", "request could not be completed")
		return
	}
	var share domain.Share
	err = s.submitWrite(r.Context(), agent.ID, func(ctx context.Context) error {
		var createErr error
		share, createErr = s.store.CreateShare(ctx, domain.Share{
			ID:             id,
			NamespaceID:    atom.NamespaceID,
			AtomID:         atom.ID,
			GrantedByAgent: agent.ID,
			GrantedToAgent: grantee,
			Permission:     permission,
			ExpiresAt:      req.ExpiresAt,
		})
		return createErr
	})
	if err != nil {
		writeTenancyError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, struct {
		Share shareView `json:"share"`
	}{Share: shareViewOf(share)})
}

func (s *Server) handleShareList(w http.ResponseWriter, r *http.Request, agent authenticatedAgent) {
	atomID := strings.TrimSpace(r.URL.Query().Get("atom_id"))
	var shares []domain.Share
	if atomID != "" {
		all, listErr := s.store.ListSharesForAtom(r.Context(), atomID)
		if listErr != nil {
			writeTenancyError(w, listErr)
			return
		}
		for _, share := range all {
			if share.GrantedByAgent == agent.ID || share.GrantedToAgent == agent.ID {
				shares = append(shares, share)
			}
		}
	} else {
		grantedTo, listErr := s.store.ListSharesForAgent(r.Context(), agent.ID)
		if listErr != nil {
			writeTenancyError(w, listErr)
			return
		}
		grantedBy, listErr := s.store.ListSharesGrantedBy(r.Context(), agent.ID)
		if listErr != nil {
			writeTenancyError(w, listErr)
			return
		}
		shares = mergeShares(grantedTo, grantedBy)
	}
	sort.Slice(shares, func(i, j int) bool {
		if shares[i].CreatedAt.Equal(shares[j].CreatedAt) {
			return shares[i].ID < shares[j].ID
		}
		return shares[i].CreatedAt.Before(shares[j].CreatedAt)
	})

	views := make([]shareView, 0, len(shares))
	for _, share := range shares {
		views = append(views, shareViewOf(share))
	}
	writeJSON(w, http.StatusOK, struct {
		Shares []shareView `json:"shares"`
	}{Shares: views})
}

func (s *Server) handleShareDelete(w http.ResponseWriter, r *http.Request, agent authenticatedAgent) {
	id := pathID(r, "/v1/shares/")
	if id == "" {
		writeError(w, http.StatusNotFound, "not_found", "share not found")
		return
	}
	share, err := s.store.GetShare(r.Context(), id)
	if err != nil {
		writeTenancyError(w, err)
		return
	}
	atom, err := s.store.GetAtom(r.Context(), share.AtomID)
	if err != nil {
		writeTenancyError(w, err)
		return
	}
	if share.GrantedByAgent != agent.ID && atom.OwnerAgent != agent.ID {
		writeError(w, http.StatusForbidden, "forbidden", "only the granter or atom owner may revoke a share")
		return
	}
	if err := s.submitWrite(r.Context(), agent.ID, func(ctx context.Context) error {
		return s.store.RevokeShare(ctx, share.ID)
	}); err != nil {
		writeTenancyError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, struct {
		Revoked bool   `json:"revoked"`
		ID      string `json:"id"`
	}{Revoked: true, ID: share.ID})
}

// ---------- helpers ----------

// namespaceAdminAllowed reports whether the caller may get, patch, or delete
// namespace id. The operator may administer every namespace; any other agent
// may act only on its own namespace.
func (s *Server) namespaceAdminAllowed(agent authenticatedAgent, id string) bool {
	return s.isOperator(agent) || id == agent.NamespaceID
}

func namespaceViewOf(namespace domain.Namespace) namespaceView {
	metadata := namespace.Metadata
	if metadata == nil {
		metadata = map[string]string{}
	}
	return namespaceView{
		ID:        namespace.ID,
		Name:      namespace.Name,
		CreatedAt: namespace.CreatedAt,
		Metadata:  metadata,
	}
}

func agentViewOf(agent domain.Agent) agentView {
	return agentView{
		ID:             agent.ID,
		NamespaceID:    agent.NamespaceID,
		Name:           agent.Name,
		TokenExpiresAt: agent.TokenExpiresAt,
		Disabled:       agent.Disabled,
		CreatedAt:      agent.CreatedAt,
	}
}

func shareViewOf(share domain.Share) shareView {
	return shareView{
		ID:             share.ID,
		NamespaceID:    share.NamespaceID,
		AtomID:         share.AtomID,
		GrantedByAgent: share.GrantedByAgent,
		GrantedToAgent: share.GrantedToAgent,
		Permission:     string(share.Permission),
		CreatedAt:      share.CreatedAt,
		ExpiresAt:      share.ExpiresAt,
	}
}

// mergeShares de-duplicates two share slices by id while preserving input order.
func mergeShares(a, b []domain.Share) []domain.Share {
	seen := make(map[string]struct{}, len(a)+len(b))
	merged := make([]domain.Share, 0, len(a)+len(b))
	for _, shares := range [][]domain.Share{a, b} {
		for _, share := range shares {
			if _, exists := seen[share.ID]; exists {
				continue
			}
			seen[share.ID] = struct{}{}
			merged = append(merged, share)
		}
	}
	return merged
}

func pathID(r *http.Request, prefix string) string {
	if !strings.HasPrefix(r.URL.Path, prefix) {
		return ""
	}
	id := strings.TrimPrefix(r.URL.Path, prefix)
	if id == "" || strings.Contains(id, "/") {
		return ""
	}
	return id
}

func randomHex(size int) (string, error) {
	buffer := make([]byte, size)
	if _, err := rand.Read(buffer); err != nil {
		return "", err
	}
	return hex.EncodeToString(buffer), nil
}

func writeTenancyError(w http.ResponseWriter, err error) {
	if writeWriterError(w, err) {
		return
	}
	var validation *domain.ValidationError
	switch {
	case errors.Is(err, store.ErrNamespaceNotEmpty):
		writeError(w, http.StatusConflict, "namespace_not_empty", "namespace still has agents or atoms")
	case errors.Is(err, store.ErrNamespaceConflict):
		writeError(w, http.StatusConflict, "namespace_conflict", "namespace id or name already exists")
	case errors.Is(err, store.ErrAgentConflict):
		writeError(w, http.StatusConflict, "agent_conflict", "agent id, name, or token already exists")
	case errors.Is(err, store.ErrShareConflict):
		writeError(w, http.StatusConflict, "share_conflict", "atom is already shared with that agent")
	case errors.Is(err, store.ErrNamespaceNotFound),
		errors.Is(err, store.ErrAgentNotFound),
		errors.Is(err, store.ErrShareNotFound),
		errors.Is(err, store.ErrAtomNotFound):
		writeError(w, http.StatusNotFound, "not_found", "requested record not found")
	case errors.As(err, &validation),
		errors.Is(err, domain.ErrMissingID),
		errors.Is(err, domain.ErrMissingField),
		errors.Is(err, domain.ErrMissingNamespace),
		errors.Is(err, domain.ErrInvalidPermission),
		errors.Is(err, domain.ErrInvalidVisibility),
		errors.Is(err, domain.ErrInvalidStatus):
		writeError(w, http.StatusBadRequest, "invalid_request", "request values are not valid")
	default:
		writeError(w, http.StatusInternalServerError, "internal", "request could not be completed")
	}
}
