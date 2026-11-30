package daemon

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/http"
	"time"

	"zmem/internal/store"
)

// Handler returns the complete HTTP handler, including authentication, actor
// checks, and JSON error handling. It is safe to mount on httptest.Server.
func (s *Server) Handler() http.Handler {
	return http.HandlerFunc(s.serveHTTP)
}

// TLSConfig returns a clone of the configured TLS state, or nil when TLS is
// disabled. The daemon keeps its own copy so callers cannot mutate it.
func (s *Server) TLSConfig() *tls.Config {
	if s == nil || s.tlsConfig == nil {
		return nil
	}
	return s.tlsConfig.Clone()
}

// Serve accepts connections from l and serves the daemon handler, wrapping the
// listener with the configured TLS state when present. It is transport-neutral
// for callers that own the listener, such as the CLI's lifecycle loop.
func (s *Server) Serve(l net.Listener) error {
	if l == nil {
		return errors.New("daemon: listener is required")
	}
	return s.serve(l, s.httpServer())
}

// serve attaches httpServer to l with or without TLS. The caller keeps the
// httpServer reference for graceful shutdown.
func (s *Server) serve(l net.Listener, httpServer *http.Server) error {
	if tlsConfig := s.TLSConfig(); tlsConfig != nil {
		httpServer.TLSConfig = tlsConfig
		return httpServer.ServeTLS(l, "", "")
	}
	return httpServer.Serve(l)
}

// Run binds the configured address and serves until ctx is cancelled or the
// listener fails. TLS is used when configured; loopback plain HTTP is
// unchanged. Shutdown is graceful with a five second deadline.
func (s *Server) Run(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	listener, err := net.Listen("tcp", s.addr)
	if err != nil {
		return fmt.Errorf("daemon: listen %s: %w", s.addr, err)
	}

	httpServer := s.httpServer()
	serveErr := make(chan error, 1)
	go func() { serveErr <- s.serve(listener, httpServer) }()

	select {
	case <-ctx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		shutdownErr := httpServer.Shutdown(shutdownCtx)
		err := <-serveErr
		if shutdownErr != nil {
			return shutdownErr
		}
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			return err
		}
		return nil
	case err := <-serveErr:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return err
	}
}

// ListenAndServe binds the configured address and blocks until the server
// stops. It is the context-free counterpart of Run and also serves TLS when
// configured.
func (s *Server) ListenAndServe() error {
	httpServer := s.httpServer()
	var err error
	if tlsConfig := s.TLSConfig(); tlsConfig != nil {
		httpServer.TLSConfig = tlsConfig
		err = httpServer.ListenAndServeTLS("", "")
	} else {
		err = httpServer.ListenAndServe()
	}
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

// Close stops the writer and releases the current store. The server must not be
// used afterward.
func (s *Server) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.extractCancel != nil {
		s.extractCancel()
	}
	s.extractWG.Wait()
	if s.writer != nil {
		s.writer.Stop()
	}
	if s.writerCancel != nil {
		s.writerCancel()
	}
	if s.store == nil {
		return nil
	}
	err := s.store.Close()
	s.store = nil
	return err
}

// httpServer builds the stdlib HTTP server around the daemon handler.
func (s *Server) httpServer() *http.Server {
	return &http.Server{
		Addr:              s.addr,
		Handler:           s.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
	}
}

// serveHTTP is the single entry point. Health is the only unauthenticated
// endpoint. Every other request holds the read lock for its whole lifetime so
// the store pointer cannot be swapped underneath it; import authenticates under
// the read lock, releases it, then takes the write lock to replace the store.
func (s *Server) serveHTTP(w http.ResponseWriter, r *http.Request) {
	s.lastRequestUnix.Store(time.Now().UTC().Unix())
	if r.Method == http.MethodGet && r.URL.Path == "/health" {
		s.handleHealth(w, r)
		return
	}

	if r.Method == http.MethodPost && r.URL.Path == "/v1/import" {
		s.mu.RLock()
		agent, ok := s.authenticate(w, r)
		s.mu.RUnlock()
		if !ok || rejectSpoof(w, r, agent.ID, "") {
			return
		}
		identity := authenticatedAgent{ID: agent.ID, NamespaceID: agent.NamespaceID}
		if !s.requireOperator(w, identity) {
			return
		}
		s.handleImport(w, r, identity)
		return
	}

	s.mu.RLock()
	defer s.mu.RUnlock()

	agent, ok := s.authenticate(w, r)
	if !ok {
		return
	}
	identity := authenticatedAgent{ID: agent.ID, NamespaceID: agent.NamespaceID}
	if requested := requestActor(r); requested != "" && requested != identity.ID {
		if err := s.auditActorSpoof(r.Context(), identity, atomIDFromRequest(r), requested); err != nil {
			writeError(w, http.StatusInternalServerError, "internal", "request could not be completed")
			return
		}
		writeError(w, http.StatusForbidden, "actor_mismatch", "actor does not match the authenticated agent")
		return
	}
	s.route(w, r, identity)
}

// route dispatches an authenticated request. Method mismatches and unknown
// paths still produce the package's structured JSON error shape.
func (s *Server) route(w http.ResponseWriter, r *http.Request, agent authenticatedAgent) {
	switch {
	case r.URL.Path == "/health":
		methodNotAllowed(w, http.MethodGet)
	case r.URL.Path == "/v1/doctor":
		if r.Method != http.MethodGet {
			methodNotAllowed(w, http.MethodGet)
			return
		}
		s.handleDoctor(w, r, agent)
	case r.URL.Path == "/v1/events":
		switch r.Method {
		case http.MethodPost:
			s.handleEventCreate(w, r, agent)
		case http.MethodGet:
			s.handleEventList(w, r, agent)
		default:
			methodNotAllowed(w, "GET, POST")
		}
	case r.URL.Path == "/v1/atoms":
		switch r.Method {
		case http.MethodGet:
			s.handleAtomList(w, r, agent)
		case http.MethodPost:
			s.handleAtomCreate(w, r, agent)
		default:
			methodNotAllowed(w, "GET, POST")
		}
	case r.URL.Path == "/v1/reextract":
		if r.Method != http.MethodPost {
			methodNotAllowed(w, http.MethodPost)
			return
		}
		s.handleReextract(w, r, agent)
	case len(r.URL.Path) > len("/v1/trace/") && r.URL.Path[:len("/v1/trace/")] == "/v1/trace/":
		if r.Method != http.MethodGet {
			methodNotAllowed(w, http.MethodGet)
			return
		}
		id := r.URL.Path[len("/v1/trace/"):]
		s.handleTrace(w, r, agent, id)
	case r.URL.Path == "/v1/prune":
		if r.Method != http.MethodPost {
			methodNotAllowed(w, http.MethodPost)
			return
		}
		s.handlePrune(w, r, agent)
	case r.URL.Path == "/v1/classify":
		if r.Method != http.MethodPost {
			methodNotAllowed(w, http.MethodPost)
			return
		}
		s.handleClassify(w, r, agent)
	case r.URL.Path == "/v1/confirm":
		if r.Method != http.MethodPost {
			methodNotAllowed(w, http.MethodPost)
			return
		}
		s.handleConfirm(w, r, agent)
	case len(r.URL.Path) > len("/v1/atoms/") && r.URL.Path[:len("/v1/atoms/")] == "/v1/atoms/":
		switch r.Method {
		case http.MethodGet:
			s.handleAtomGet(w, r, agent)
		case http.MethodPatch:
			s.handleAtomPatch(w, r, agent)
		case http.MethodDelete:
			s.handleAtomDelete(w, r, agent)
		default:
			methodNotAllowed(w, "GET, PATCH, DELETE")
		}
	case r.URL.Path == "/v1/namespaces":
		switch r.Method {
		case http.MethodGet:
			s.handleNamespaceList(w, r, agent)
		case http.MethodPost:
			s.handleNamespaceCreate(w, r, agent)
		default:
			methodNotAllowed(w, "GET, POST")
		}
	case len(r.URL.Path) > len("/v1/namespaces/") && r.URL.Path[:len("/v1/namespaces/")] == "/v1/namespaces/":
		switch r.Method {
		case http.MethodGet:
			s.handleNamespaceGet(w, r, agent)
		case http.MethodPatch:
			s.handleNamespacePatch(w, r, agent)
		case http.MethodDelete:
			s.handleNamespaceDelete(w, r, agent)
		default:
			methodNotAllowed(w, "GET, PATCH, DELETE")
		}
	case r.URL.Path == "/v1/agents":
		switch r.Method {
		case http.MethodGet:
			s.handleAgentList(w, r, agent)
		case http.MethodPost:
			s.handleAgentCreate(w, r, agent)
		default:
			methodNotAllowed(w, "GET, POST")
		}
	case len(r.URL.Path) > len("/v1/agents/") && r.URL.Path[:len("/v1/agents/")] == "/v1/agents/":
		switch r.Method {
		case http.MethodGet:
			s.handleAgentGet(w, r, agent)
		case http.MethodPatch:
			s.handleAgentPatch(w, r, agent)
		case http.MethodDelete:
			s.handleAgentDelete(w, r, agent)
		default:
			methodNotAllowed(w, "GET, PATCH, DELETE")
		}
	case r.URL.Path == "/v1/shares":
		switch r.Method {
		case http.MethodGet:
			s.handleShareList(w, r, agent)
		case http.MethodPost:
			s.handleShareCreate(w, r, agent)
		default:
			methodNotAllowed(w, "GET, POST")
		}
	case len(r.URL.Path) > len("/v1/shares/") && r.URL.Path[:len("/v1/shares/")] == "/v1/shares/":
		if r.Method != http.MethodDelete {
			methodNotAllowed(w, http.MethodDelete)
			return
		}
		s.handleShareDelete(w, r, agent)
	case len(r.URL.Path) > len("/v1/events/") && r.URL.Path[:len("/v1/events/")] == "/v1/events/":
		if r.Method != http.MethodGet {
			methodNotAllowed(w, http.MethodGet)
			return
		}
		s.handleEventGet(w, r, agent)
	case r.URL.Path == "/v1/runs":
		if r.Method != http.MethodGet {
			methodNotAllowed(w, http.MethodGet)
			return
		}
		s.handleRunList(w, r, agent)
	case len(r.URL.Path) > len("/v1/runs/") && r.URL.Path[:len("/v1/runs/")] == "/v1/runs/":
		if r.Method != http.MethodGet {
			methodNotAllowed(w, http.MethodGet)
			return
		}
		s.handleRunGet(w, r, agent)
	case len(r.URL.Path) > len("/v1/artifacts/") && r.URL.Path[:len("/v1/artifacts/")] == "/v1/artifacts/":
		if r.Method != http.MethodGet {
			methodNotAllowed(w, http.MethodGet)
			return
		}
		s.handleArtifactGet(w, r, agent)
	case r.URL.Path == "/v1/search":
		if r.Method != http.MethodPost {
			methodNotAllowed(w, http.MethodPost)
			return
		}
		s.handleSearch(w, r, agent)
	case r.URL.Path == "/v1/context":
		if r.Method != http.MethodPost {
			methodNotAllowed(w, http.MethodPost)
			return
		}
		s.handleContext(w, r, agent)
	case r.URL.Path == "/v1/tool-errors":
		if r.Method != http.MethodPost {
			methodNotAllowed(w, http.MethodPost)
			return
		}
		s.handleToolError(w, r, agent)
	case r.URL.Path == "/v1/export":
		if r.Method != http.MethodPost {
			methodNotAllowed(w, http.MethodPost)
			return
		}
		s.handleExport(w, r, agent)
	case r.URL.Path == "/v1/import":
		methodNotAllowed(w, http.MethodPost)
	default:
		writeError(w, http.StatusNotFound, "not_found", "endpoint not found")
	}
}

// reopenStore retries opening path after an import attempt. The retries make a
// transient Windows handle-release race non-fatal without sleeping; a failed
// import never leaves the server intentionally nil or closed.
func reopenStore(path string) (*store.Store, error) {
	var last error
	for attempt := 0; attempt < 3; attempt++ {
		reopened, err := store.Open(path)
		if err == nil {
			return reopened, nil
		}
		last = err
	}
	return nil, fmt.Errorf("daemon: reopen store %s: %w", path, last)
}

// authenticatedAgent is the token-derived identity passed to handlers. It is
// deliberately not constructible from any request field.
type authenticatedAgent struct {
	ID          string
	NamespaceID string
}
