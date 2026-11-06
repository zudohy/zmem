package daemon

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"net/http"
	"strings"
	"time"

	"memory-core/internal/domain"
)

// authenticate resolves a bearer token to the agent that owns it. Configured
// runtime/Config tokens take precedence and are resolved through GetAgent; any
// other token is SHA-256 hashed and resolved through FindAgentByTokenHash,
// which already excludes disabled and expired agents. Both paths apply the
// same usability check so a configured token cannot bypass either rule.
func (s *Server) authenticate(w http.ResponseWriter, r *http.Request) (domain.Agent, bool) {
	token, ok := bearerToken(r.Header.Values("Authorization"))
	if !ok {
		writeUnauthorized(w)
		return domain.Agent{}, false
	}

	now := time.Now().UTC()
	if s.now != nil {
		now = s.now().UTC()
	}

	if agentID, matched := matchConfiguredToken(s.configured, token); matched {
		agent, err := s.store.GetAgent(r.Context(), agentID)
		if err != nil || !agentUsable(agent, now) {
			writeUnauthorized(w)
			return domain.Agent{}, false
		}
		return agent, true
	}

	agent, err := s.store.FindAgentByTokenHash(r.Context(), tokenHash(token), now)
	if err != nil || !agentUsable(agent, now) {
		writeUnauthorized(w)
		return domain.Agent{}, false
	}
	return agent, true
}

// bearerToken extracts exactly one bearer credential from the Authorization
// header. The scheme is case-insensitive and extra whitespace is tolerated.
func bearerToken(values []string) (string, bool) {
	if len(values) == 0 {
		return "", false
	}
	fields := strings.Fields(values[0])
	if len(fields) != 2 || !strings.EqualFold(fields[0], "Bearer") {
		return "", false
	}
	if fields[1] == "" {
		return "", false
	}
	return fields[1], true
}

// matchConfiguredToken returns the agent whose configured token matches the
// presented value. Comparison is constant time; if a token is configured for
// more than one agent the lexicographically smallest id wins deterministically.
func matchConfiguredToken(tokens map[string]string, presented string) (string, bool) {
	match := ""
	found := false
	for agentID, token := range tokens {
		if subtle.ConstantTimeCompare([]byte(token), []byte(presented)) != 1 {
			continue
		}
		if !found || agentID < match {
			match = agentID
			found = true
		}
	}
	return match, found
}

// tokenHash returns the lowercase hexadecimal SHA-256 digest stored in
// agents.token_hash.
func tokenHash(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

// agentUsable reports whether an authenticated agent may act: it exists in a
// namespace, is not disabled, and its token has not reached its expiry instant.
func agentUsable(agent domain.Agent, now time.Time) bool {
	if strings.TrimSpace(agent.ID) == "" || strings.TrimSpace(agent.NamespaceID) == "" {
		return false
	}
	if agent.Disabled {
		return false
	}
	if agent.TokenExpiresAt != nil && !agent.TokenExpiresAt.After(now.UTC()) {
		return false
	}
	return true
}

// isOperator reports whether the authenticated agent is the configured
// operator identity. The identity comes only from the bearer token; no request
// field can grant it.
func (s *Server) isOperator(agent authenticatedAgent) bool {
	return agent.ID != "" && agent.ID == s.operatorAgent
}

// requireOperator writes the standard 403 and reports false when the caller is
// not the configured operator.
func (s *Server) requireOperator(w http.ResponseWriter, agent authenticatedAgent) bool {
	if s.isOperator(agent) {
		return true
	}
	writeError(w, http.StatusForbidden, "forbidden", "operator identity is required for this operation")
	return false
}

// writeUnauthorized writes the single 401 response used by every authentication
// failure, with the standard bearer challenge.
func writeUnauthorized(w http.ResponseWriter) {
	w.Header().Set("WWW-Authenticate", `Bearer realm="memory-core"`)
	writeError(w, http.StatusUnauthorized, "unauthorized", "authentication required")
}

// rejectSpoof rejects any request whose body actor, ?actor=, or X-Agent-ID
// names an agent other than the authenticated one. It returns true when a
// response has already been written.
func rejectSpoof(w http.ResponseWriter, r *http.Request, authenticated, bodyActor string) bool {
	if bodyActor != "" && bodyActor != authenticated {
		writeError(w, http.StatusForbidden, "actor_mismatch", "actor does not match the authenticated agent")
		return true
	}
	if actor := requestActor(r); actor != "" && actor != authenticated {
		writeError(w, http.StatusForbidden, "actor_mismatch", "actor does not match the authenticated agent")
		return true
	}
	return false
}

// requestActor returns the first non-empty actor value supplied in the query or
// the X-Agent-ID header. These values are only ever used for spoof detection.
func requestActor(r *http.Request) string {
	for _, value := range r.URL.Query()["actor"] {
		if strings.TrimSpace(value) != "" {
			return value
		}
	}
	for _, value := range r.Header.Values("X-Agent-ID") {
		if strings.TrimSpace(value) != "" {
			return value
		}
	}
	return ""
}
