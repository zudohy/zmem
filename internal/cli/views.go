package cli

import (
	"time"

	"zmem/internal/domain"
	"zmem/internal/export"
	"zmem/internal/retrieval"
)

// entityRefJSON mirrors the daemon's atom entity reference shape.
type entityRefJSON struct {
	ID   string `json:"id,omitempty"`
	Name string `json:"name,omitempty"`
	Type string `json:"type,omitempty"`
}

// claimObjectJSON mirrors the daemon's claim object shape.
type claimObjectJSON struct {
	Entity      *entityRefJSON `json:"entity,omitempty"`
	Literal     string         `json:"literal,omitempty"`
	LiteralType string         `json:"literal_type,omitempty"`
}

// claimJSON mirrors the daemon's claim shape.
type claimJSON struct {
	Subject    entityRefJSON     `json:"subject"`
	Predicate  string            `json:"predicate"`
	Object     claimObjectJSON   `json:"object"`
	Qualifiers map[string]string `json:"qualifiers"`
	Polarity   string            `json:"polarity"`
}

// evidenceJSON mirrors the daemon's evidence shape.
type evidenceJSON struct {
	SourceEventID string `json:"source_event_id,omitempty"`
	Span          string `json:"span"`
	Start         int    `json:"start"`
	End           int    `json:"end"`
}

// atomJSON is the stable atom projection shared by direct and HTTP mode.
type atomJSON struct {
	ID           string       `json:"id"`
	RootID       string       `json:"root_id"`
	Version      int          `json:"version"`
	NamespaceID  string       `json:"namespace_id"`
	OwnerAgent   string       `json:"owner_agent"`
	Visibility   string       `json:"visibility"`
	Kind         string       `json:"kind"`
	Text         string       `json:"text"`
	Claim        claimJSON    `json:"claim"`
	Evidence     evidenceJSON `json:"evidence"`
	Trust        string       `json:"trust"`
	Confidence   float64      `json:"confidence"`
	Importance   float64      `json:"importance"`
	Status       string       `json:"status"`
	EventTime    *time.Time   `json:"event_time"`
	ValidFrom    *time.Time   `json:"valid_from"`
	ValidTo      *time.Time   `json:"valid_to"`
	RecordedAt   time.Time    `json:"recorded_at"`
	ExpiresAt    *time.Time   `json:"expires_at"`
	SupersedesID string       `json:"supersedes_id,omitempty"`
	SupersededBy string       `json:"superseded_by,omitempty"`
	LastAccessed *time.Time   `json:"last_accessed"`
	AccessCount  int64        `json:"access_count"`
	ContentHash  string       `json:"content_hash"`
	SingleSlot   string       `json:"single_slot,omitempty"`
	FactClass    string       `json:"fact_class,omitempty"`
	VerifiedAt   *time.Time   `json:"verified_at,omitempty"`
}

// eventJSON mirrors the daemon's source event shape.
type eventJSON struct {
	ID              string            `json:"id"`
	NamespaceID     string            `json:"namespace_id"`
	AgentID         string            `json:"agent_id"`
	Type            string            `json:"type"`
	Content         string            `json:"content"`
	ContentHash     string            `json:"content_hash"`
	IdempotencyKey  string            `json:"idempotency_key,omitempty"`
	Trust           string            `json:"trust"`
	OccurredAt      *time.Time        `json:"occurred_at"`
	RecordedAt      time.Time         `json:"recorded_at"`
	Metadata        map[string]string `json:"metadata"`
	RedactionReport map[string]string `json:"redaction_report"`
}

// atomSummaryJSON is the compact add result atom.
type atomSummaryJSON struct {
	ID         string `json:"id"`
	Text       string `json:"text"`
	Status     string `json:"status"`
	Kind       string `json:"kind"`
	Visibility string `json:"visibility"`
}

// Response documents. Their JSON tags are intentionally identical in direct and
// HTTP mode; the HTTP client decodes the daemon's documents into these values.
type initResponse struct {
	Initialized bool   `json:"initialized"`
	Home        string `json:"home"`
	NamespaceID string `json:"namespace_id"`
	AgentID     string `json:"agent_id"`
	Addr        string `json:"addr"`
}

type addResponse struct {
	SourceEventID string            `json:"source_event_id"`
	Event         eventJSON         `json:"event"`
	Created       bool              `json:"created"`
	Atoms         []atomSummaryJSON `json:"atoms"`
	Rejected      int               `json:"rejected"`
}

type atomResponse struct {
	Atom atomJSON `json:"atom"`
}

type atomListResponse struct {
	Atoms []atomJSON `json:"atoms"`
}

type fusionJSON struct {
	FTSRank            int     `json:"fts_rank"`
	EntityRank         int     `json:"entity_rank"`
	FTSContribution    float64 `json:"fts_contribution"`
	EntityContribution float64 `json:"entity_contribution"`
}

type decayJSON struct {
	Reference    *time.Time `json:"reference"`
	Days         float64    `json:"days"`
	HalfLifeDays float64    `json:"half_life_days"`
	Multiplier   float64    `json:"multiplier"`
	Neutral      bool       `json:"neutral"`
}

type searchDetailsJSON struct {
	BaseScore float64    `json:"base_score"`
	Fusion    fusionJSON `json:"fusion"`
	Decay     decayJSON  `json:"decay"`
}

type searchHitJSON struct {
	ID      string            `json:"id"`
	Text    string            `json:"text"`
	Score   float64           `json:"score"`
	Details searchDetailsJSON `json:"details"`
	// Trust marks failure-facet hits (V3.3 §4) so callers can fence tool
	// output before rendering it.
	Trust string `json:"trust,omitempty"`
}

type searchResponse struct {
	Hits     []searchHitJSON `json:"hits"`
	Episodes []episodeJSON   `json:"episodes,omitempty"`
}

// episodeJSON is one run recalled through the process lane. It is only filled
// when the caller explicitly asks for episodes.
type episodeJSON struct {
	RunID  string     `json:"run_id"`
	Goal   string     `json:"goal"`
	Status string     `json:"status"`
	Steps  []stepJSON `json:"steps"`
}

// stepJSON is one step inside an episode.
type stepJSON struct {
	Seq     int64  `json:"seq"`
	Kind    string `json:"kind"`
	Tool    string `json:"tool,omitempty"`
	Status  string `json:"status"`
	Summary string `json:"summary"`
}

// daemonSearchHit matches the daemon's top-level search hit document before it
// is reshaped into the CLI's nested details document.
type daemonSearchHit struct {
	ID        string     `json:"id"`
	Text      string     `json:"text"`
	Score     float64    `json:"score"`
	BaseScore float64    `json:"base_score"`
	Fusion    fusionJSON `json:"fusion"`
	Decay     decayJSON  `json:"decay"`
	Trust     string     `json:"trust,omitempty"`
}

type daemonSearchResponse struct {
	Hits []daemonSearchHit `json:"hits"`
}

type exportResponse struct {
	Path  string `json:"path"`
	Bytes int64  `json:"bytes"`
}

type importResponse struct {
	Imported      bool                   `json:"imported"`
	SchemaVersion int                    `json:"schema_version"`
	Counts        map[string]int64       `json:"counts"`
	Merged        bool                   `json:"merged,omitempty"`
	DryRun        bool                   `json:"dry_run,omitempty"`
	Inserted      int                    `json:"inserted,omitempty"`
	Skipped       int                    `json:"skipped,omitempty"`
	Superseded    int                    `json:"superseded,omitempty"`
	Failed        int                    `json:"failed,omitempty"`
	BackupPath    string                 `json:"backup_path,omitempty"`
	Conflicts     []export.MergeConflict `json:"conflicts,omitempty"`
}

type pendingCandidateJSON struct {
	Text string `json:"text"`
	Kind string `json:"kind"`
}

type reextractResponse struct {
	SourceEventID string                 `json:"source_event_id"`
	Apply         bool                   `json:"apply"`
	Added         []string               `json:"added"`
	Removed       []string               `json:"removed"`
	Unchanged     []string               `json:"unchanged"`
	Pending       []pendingCandidateJSON `json:"pending"`
	FailedReset   int                    `json:"failed_reset,omitempty"`
}

type doctorResponse struct {
	Status           string           `json:"status"`
	Integrity        string           `json:"integrity"`
	SchemaVersion    int              `json:"schema_version"`
	Counts           map[string]int64 `json:"counts"`
	Warning          string           `json:"warning"`
	EncryptionAtRest bool             `json:"encryption_at_rest"`
}

type pruneResponse struct {
	Expired           int               `json:"expired"`
	Atoms             []string          `json:"atoms"`
	Purged            int               `json:"purged"`
	PurgedAtoms       []string          `json:"purged_atoms"`
	JobsDeleted       int64             `json:"jobs_deleted"`
	EmbeddingsDeleted int64             `json:"embeddings_deleted"`
	DBBytesBefore     int64             `json:"db_bytes_before"`
	DBBytesAfter      int64             `json:"db_bytes_after"`
	Vacuumed          bool              `json:"vacuumed"`
	VacuumError       string            `json:"vacuum_error,omitempty"`
	BackupsPruned     int               `json:"backups_pruned,omitempty"`
	BackupError       string            `json:"backup_error,omitempty"`
	Capture           *capturePruneJSON `json:"capture,omitempty"`
}

type daemonStatusResponse struct {
	Running     bool   `json:"running"`
	Initialized bool   `json:"initialized"`
	Addr        string `json:"addr"`
	URL         string `json:"url"`
	PID         int    `json:"pid"`
}

type daemonStartResponse struct {
	Started bool   `json:"started"`
	Running bool   `json:"running"`
	Addr    string `json:"addr"`
	URL     string `json:"url"`
	PID     int    `json:"pid"`
}

type daemonStopResponse struct {
	Stopped bool `json:"stopped"`
	PID     int  `json:"pid"`
}

// atomJSONOf converts a domain atom into the shared projection.
func atomJSONOf(atom domain.Atom) atomJSON {
	qualifiers := atom.Claim.Qualifiers
	if qualifiers == nil {
		qualifiers = map[string]string{}
	}
	view := atomJSON{
		ID:          atom.ID,
		RootID:      atom.RootID,
		Version:     atom.Version,
		NamespaceID: atom.NamespaceID,
		OwnerAgent:  atom.OwnerAgent,
		Visibility:  string(atom.Visibility),
		Kind:        string(atom.Kind),
		Text:        atom.Text,
		Claim: claimJSON{
			Subject: entityRefJSON{
				ID:   atom.Claim.Subject.ID,
				Name: atom.Claim.Subject.Name,
				Type: string(atom.Claim.Subject.Type),
			},
			Predicate:  atom.Claim.Predicate,
			Qualifiers: qualifiers,
			Polarity:   string(atom.Claim.Polarity),
		},
		Evidence: evidenceJSON{
			SourceEventID: atom.Evidence.SourceEventID,
			Span:          atom.Evidence.Span,
			Start:         atom.Evidence.Start,
			End:           atom.Evidence.End,
		},
		Trust:        string(atom.Trust),
		Confidence:   atom.Confidence,
		Importance:   atom.Importance,
		Status:       string(atom.Status),
		EventTime:    atom.EventTime,
		ValidFrom:    atom.ValidFrom,
		ValidTo:      atom.ValidTo,
		RecordedAt:   atom.RecordedAt,
		ExpiresAt:    atom.ExpiresAt,
		SupersedesID: atom.SupersedesID,
		SupersededBy: atom.SupersededBy,
		LastAccessed: atom.LastAccessed,
		AccessCount:  atom.AccessCount,
		ContentHash:  atom.ContentHash,
		SingleSlot:   atom.SingleSlot,
		FactClass:    string(atom.FactClass),
		VerifiedAt:   atom.VerifiedAt,
	}
	if atom.Claim.Object.Entity != nil {
		view.Claim.Object.Entity = &entityRefJSON{
			ID:   atom.Claim.Object.Entity.ID,
			Name: atom.Claim.Object.Entity.Name,
			Type: string(atom.Claim.Object.Entity.Type),
		}
	}
	view.Claim.Object.Literal = atom.Claim.Object.Literal
	view.Claim.Object.LiteralType = string(atom.Claim.Object.LiteralType)
	return view
}

// eventJSONOf converts a source event into the shared projection.
func eventJSONOf(event domain.SourceEvent) eventJSON {
	metadata := event.Metadata
	if metadata == nil {
		metadata = map[string]string{}
	}
	report := event.RedactionReport
	if report == nil {
		report = map[string]string{}
	}
	return eventJSON{
		ID:              event.ID,
		NamespaceID:     event.NamespaceID,
		AgentID:         event.AgentID,
		Type:            string(event.Type),
		Content:         event.Content,
		ContentHash:     event.ContentHash,
		IdempotencyKey:  event.IdempotencyKey,
		Trust:           string(event.Trust),
		OccurredAt:      event.OccurredAt,
		RecordedAt:      event.RecordedAt,
		Metadata:        metadata,
		RedactionReport: report,
	}
}

// fusionJSONOf converts retrieval fusion details.
func fusionJSONOf(details retrieval.FusionDetails) fusionJSON {
	return fusionJSON{
		FTSRank:            details.FTSRank,
		EntityRank:         details.EntityRank,
		FTSContribution:    details.FTSContribution,
		EntityContribution: details.EntityContribution,
	}
}

// decayJSONOf converts retrieval decay details.
func decayJSONOf(details retrieval.DecayDetails) decayJSON {
	view := decayJSON{
		Days:         details.Days,
		HalfLifeDays: details.HalfLifeDays,
		Multiplier:   details.Multiplier,
		Neutral:      details.Neutral,
	}
	if !details.Reference.IsZero() {
		reference := details.Reference.UTC()
		view.Reference = &reference
	}
	return view
}

// searchHitFromDaemon reshapes the daemon's flat hit into the CLI details form.
func searchHitFromDaemon(hit daemonSearchHit) searchHitJSON {
	return searchHitJSON{
		ID:    hit.ID,
		Text:  hit.Text,
		Score: hit.Score,
		Trust: hit.Trust,
		Details: searchDetailsJSON{
			BaseScore: hit.BaseScore,
			Fusion:    hit.Fusion,
			Decay:     hit.Decay,
		},
	}
}

// capturePruneJSON mirrors the daemon's process-data prune counters.
type capturePruneJSON struct {
	Messages  int64 `json:"messages"`
	Tools     int64 `json:"tools"`
	Steps     int64 `json:"steps"`
	Runs      int64 `json:"runs"`
	Artifacts int64 `json:"artifacts"`
}
