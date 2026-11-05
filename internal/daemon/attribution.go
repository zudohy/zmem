package daemon

import "context"

// Attribution markers recorded on locally resolved actors. A remote request
// always resolves through the authenticated token; these markers exist for the
// in-process path where no HTTP request body or headers are available.
const (
	// MainAgentID is the fallback local agent identity.
	MainAgentID = "main"
	// AttributionSession marks an actor resolved from session context.
	AttributionSession = "session"
	// AttributionLocal marks the fallback local actor.
	AttributionLocal = "local"
)

// Actor is a resolved identity and the source that established it.
type Actor struct {
	AgentID     string
	NamespaceID string
	Attribution string
}

type sessionActorKey struct{}

// WithSessionActor records the local session's agent and namespace on ctx.
func WithSessionActor(ctx context.Context, agentID, namespaceID string) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, sessionActorKey{}, Actor{
		AgentID:     agentID,
		NamespaceID: namespaceID,
		Attribution: AttributionSession,
	})
}

// WithSessionMetadata is the explicit-name alias for WithSessionActor used by
// callers that build context from host session metadata.
func WithSessionMetadata(ctx context.Context, agentID, namespaceID string) context.Context {
	return WithSessionActor(ctx, agentID, namespaceID)
}

// ResolveLocalActor resolves the actor for an in-process call. Session context
// wins with AttributionSession; otherwise the main agent and local attribution
// are returned. It only reads ctx, never request-derived text.
func ResolveLocalActor(ctx context.Context) Actor {
	if ctx != nil {
		if actor, ok := ctx.Value(sessionActorKey{}).(Actor); ok && actor.AgentID != "" {
			return Actor{
				AgentID:     actor.AgentID,
				NamespaceID: actor.NamespaceID,
				Attribution: AttributionSession,
			}
		}
	}
	return Actor{AgentID: MainAgentID, Attribution: AttributionLocal}
}
