package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"zmem/internal/config"
	"zmem/internal/daemon"
	"zmem/internal/domain"
	"zmem/internal/export"
	"zmem/internal/pipeline"
	"zmem/internal/retrieval"
	"zmem/internal/store"
)

// cmdAdd ingests text through the full write pipeline. With a healthy daemon it
// uses POST /v1/atoms; otherwise it opens the store directly.
func cmdAdd(a *app, args []string) error {
	positionals, values, bools, err := parseCommandArgs(args, map[string]bool{"visibility": true}, map[string]bool{"llm": true})
	if err != nil {
		return err
	}
	if len(positionals) == 0 {
		return usagef("add requires text or - for stdin")
	}

	visibility := domain.VisibilityNamespace
	if raw, provided := values["visibility"]; provided {
		visibility = domain.Visibility(strings.TrimSpace(raw))
		if !visibility.Valid() {
			return usagef("--visibility must be one of private, namespace, global")
		}
	}

	var content string
	if len(positionals) == 1 && positionals[0] == "-" {
		data, readErr := io.ReadAll(a.stdin)
		if readErr != nil {
			return failf("stdin", "stdin could not be read")
		}
		content = string(data)
	} else {
		content = strings.Join(positionals, " ")
	}
	if strings.TrimSpace(content) == "" {
		return usagef("add requires non-empty text")
	}

	mode, err := a.openData()
	if err != nil {
		return err
	}
	defer mode.Close()

	if mode.http != nil {
		var response addResponse
		if err := mode.http.doJSON("POST", "/v1/atoms", struct {
			Content    string `json:"content"`
			Type       string `json:"type"`
			Visibility string `json:"visibility"`
			UseLLM     bool   `json:"use_llm"`
		}{Content: content, Type: string(domain.SourceMessage), Visibility: string(visibility), UseLLM: bools["llm"]}, &response); err != nil {
			return err
		}
		return a.respond(response, func(w io.Writer) { printAddResult(w, response) })
	}

	if bools["llm"] {
		return failf("daemon_required", "--llm requires a running daemon")
	}

	ctx := context.Background()
	admission := &pipeline.Admission{Store: mode.store}
	event, created, err := admission.Ingest(ctx, pipeline.SourceEventInput{
		NamespaceID: defaultNamespace,
		AgentID:     defaultAgent,
		Type:        domain.SourceMessage,
		Content:     content,
	})
	if err != nil {
		return admissionFailure(err)
	}
	response := addResponse{
		SourceEventID: event.ID,
		Event:         eventJSONOf(event),
		Created:       created,
		Atoms:         []atomSummaryJSON{},
		Rejected:      0,
	}
	return a.respond(response, func(w io.Writer) { printAddResult(w, response) })
}

// cmdSearch runs hybrid retrieval plus decay, or POST /v1/search when a daemon
// is healthy.
func cmdSearch(a *app, args []string) error {
	positionals, values, flags, err := parseCommandArgs(args, map[string]bool{"limit": true}, map[string]bool{"episodes": true, "failures": true, "procedures": true})
	if err != nil {
		return err
	}
	if len(positionals) == 0 {
		return usagef("search requires a query")
	}
	query := strings.TrimSpace(strings.Join(positionals, " "))
	if query == "" {
		return usagef("search requires a non-empty query")
	}
	limit, err := parseLimit(values["limit"], values["limit"] != "")
	if err != nil {
		return err
	}
	scope := ""
	if flags["failures"] {
		scope = "failures"
	} else if flags["procedures"] {
		scope = "procedures"
	}

	mode, err := a.openData()
	if err != nil {
		return err
	}
	defer mode.Close()

	if mode.http != nil {
		var response daemonSearchResponse
		if err := mode.http.doJSON("POST", "/v1/search", struct {
			Query string `json:"query"`
			Limit int    `json:"limit"`
			Scope string `json:"scope"`
		}{Query: query, Limit: limit, Scope: scope}, &response); err != nil {
			return err
		}
		hits := make([]searchHitJSON, 0, len(response.Hits))
		for _, hit := range response.Hits {
			hits = append(hits, searchHitFromDaemon(hit))
		}
		episodes := []episodeJSON(nil)
		if flags["episodes"] {
			episodes = collectEpisodes(mode, query, 2)
		}
		return a.respond(searchResponse{Hits: hits, Episodes: episodes}, func(w io.Writer) {
			printSearchResult(w, hits)
			if flags["episodes"] {
				printEpisodes(w, episodes)
			}
		})
	}

	ctx := context.Background()
	if scope == "failures" {
		notes, noteErr := mode.store.SearchFailureNotes(ctx, defaultNamespace, query, limit)
		if noteErr != nil {
			return searchFailure(noteErr)
		}
		hits := make([]searchHitJSON, 0, len(notes))
		for _, note := range notes {
			hits = append(hits, searchHitJSON{
				ID:    note.ID,
				Text:  note.Text,
				Trust: string(note.Trust),
			})
		}
		return a.respond(searchResponse{Hits: hits}, func(w io.Writer) { printSearchResult(w, hits) })
	}
	searcher := retrieval.NewHybridSearcher(mode.store)
	searcher.FTS.MaxLimit = maxCandidateLimit
	searcher.Entity.MaxLimit = maxCandidateLimit
	fused, err := searcher.Search(ctx, query, retrieval.Filter{
		NamespaceID: defaultNamespace,
		Limit:       maxCandidateLimit,
	})
	if err != nil {
		return searchFailure(err)
	}
	fusionByID := make(map[string]retrieval.FusionDetails, len(fused))
	for _, hit := range fused {
		fusionByID[hit.Atom.ID] = hit.Details
	}
	scored := retrieval.NewDecayScorer(0).Apply(fused)
	hits := make([]searchHitJSON, 0, len(scored))
	for _, hit := range scored {
		if len(hits) >= limit {
			break
		}
		hits = append(hits, searchHitJSON{
			ID:    hit.Atom.ID,
			Text:  hit.Atom.Text,
			Score: hit.Score,
			Details: searchDetailsJSON{
				BaseScore: hit.BaseScore,
				Fusion:    fusionJSONOf(fusionByID[hit.Atom.ID]),
				Decay:     decayJSONOf(hit.Decay),
			},
		})
	}
	return a.respond(searchResponse{Hits: hits}, func(w io.Writer) { printSearchResult(w, hits) })
}

// cmdGet reads one atom.
func cmdGet(a *app, args []string) error {
	positionals, _, _, err := parseCommandArgs(args, nil, nil)
	if err != nil {
		return err
	}
	if len(positionals) != 1 {
		return usagef("get requires exactly one atom id")
	}
	id := positionals[0]

	mode, err := a.openData()
	if err != nil {
		return err
	}
	defer mode.Close()

	if mode.http != nil {
		var response atomResponse
		if err := mode.http.doJSON("GET", "/v1/atoms/"+url.PathEscape(id), nil, &response); err != nil {
			return err
		}
		return a.respond(response, func(w io.Writer) { printAtom(w, response.Atom) })
	}

	atom, err := mode.store.GetAtom(context.Background(), id)
	if err != nil {
		return dataFailure(err)
	}
	if atom.NamespaceID != defaultNamespace {
		return failf("not_found", "atom not found")
	}
	return a.respond(atomResponse{Atom: atomJSONOf(atom)}, func(w io.Writer) { printAtom(w, atomJSONOf(atom)) })
}

// cmdList lists atoms in the actor namespace, optionally including inactive
// rows.
func cmdList(a *app, args []string) error {
	positionals, values, bools, err := parseCommandArgs(args,
		map[string]bool{"limit": true},
		map[string]bool{"include-inactive": true})
	if err != nil {
		return err
	}
	if len(positionals) != 0 {
		return usagef("list takes no positional arguments")
	}
	limit, err := parseLimit(values["limit"], values["limit"] != "")
	if err != nil {
		return err
	}
	includeInactive := bools["include-inactive"]

	mode, err := a.openData()
	if err != nil {
		return err
	}
	defer mode.Close()

	if mode.http != nil {
		query := url.Values{}
		query.Set("include_inactive", strconv.FormatBool(includeInactive))
		query.Set("limit", strconv.Itoa(limit))
		var response atomListResponse
		if err := mode.http.doJSON("GET", "/v1/atoms?"+query.Encode(), nil, &response); err != nil {
			return err
		}
		return a.respond(response, func(w io.Writer) { printAtomList(w, response.Atoms) })
	}

	atoms, err := mode.store.ListAtoms(context.Background(), store.AtomFilter{
		NamespaceID:     defaultNamespace,
		IncludeInactive: includeInactive,
		Limit:           limit,
	})
	if err != nil {
		return err
	}
	views := make([]atomJSON, 0, len(atoms))
	for _, atom := range atoms {
		views = append(views, atomJSONOf(atom))
	}
	return a.respond(atomListResponse{Atoms: views}, func(w io.Writer) { printAtomList(w, views) })
}

// cmdUpdate moves an atom between active, deleted, and expired.
func cmdUpdate(a *app, args []string) error {
	positionals, values, _, err := parseCommandArgs(args, map[string]bool{"status": true}, nil)
	if err != nil {
		return err
	}
	if len(positionals) != 1 {
		return usagef("update requires exactly one atom id")
	}
	statusValue := strings.TrimSpace(values["status"])
	if statusValue == "" {
		return usagef("update requires --status deleted, expired, or active")
	}
	status := domain.Status(statusValue)
	switch status {
	case domain.StatusActive, domain.StatusDeleted, domain.StatusExpired:
	default:
		return usagef("--status must be deleted, expired, or active")
	}
	id := positionals[0]

	mode, err := a.openData()
	if err != nil {
		return err
	}
	defer mode.Close()

	if mode.http != nil {
		var response atomResponse
		if err := mode.http.doJSON("PATCH", "/v1/atoms/"+url.PathEscape(id), struct {
			Status string `json:"status"`
		}{Status: statusValue}, &response); err != nil {
			return err
		}
		return a.respond(response, func(w io.Writer) {
			fmt.Fprintf(w, "updated %s (%s)\n", response.Atom.ID, response.Atom.Status)
		})
	}

	atom, err := mode.store.GetAtom(context.Background(), id)
	if err != nil {
		return dataFailure(err)
	}
	if atom.NamespaceID != defaultNamespace {
		return failf("not_found", "atom not found")
	}
	if err := mode.store.UpdateAtomStatus(context.Background(), id, status, defaultAgent); err != nil {
		return statusFailure(err)
	}
	updated, err := mode.store.GetAtom(context.Background(), id)
	if err != nil {
		return dataFailure(err)
	}
	response := atomResponse{Atom: atomJSONOf(updated)}
	return a.respond(response, func(w io.Writer) {
		fmt.Fprintf(w, "updated %s (%s)\n", updated.ID, updated.Status)
	})
}

// cmdDelete soft-deletes one atom. It never removes rows, events, or evidence.
func cmdDelete(a *app, args []string) error {
	positionals, _, _, err := parseCommandArgs(args, nil, nil)
	if err != nil {
		return err
	}
	if len(positionals) != 1 {
		return usagef("delete requires exactly one atom id")
	}
	id := positionals[0]

	mode, err := a.openData()
	if err != nil {
		return err
	}
	defer mode.Close()

	if mode.http != nil {
		var response atomResponse
		if err := mode.http.doJSON("DELETE", "/v1/atoms/"+url.PathEscape(id), nil, &response); err != nil {
			return err
		}
		return a.respond(response, func(w io.Writer) {
			fmt.Fprintf(w, "deleted %s\n", response.Atom.ID)
		})
	}

	atom, err := mode.store.GetAtom(context.Background(), id)
	if err != nil {
		return dataFailure(err)
	}
	if atom.NamespaceID != defaultNamespace {
		return failf("not_found", "atom not found")
	}
	if err := mode.store.UpdateAtomStatus(context.Background(), id, domain.StatusDeleted, defaultAgent); err != nil {
		return statusFailure(err)
	}
	updated, err := mode.store.GetAtom(context.Background(), id)
	if err != nil {
		return dataFailure(err)
	}
	response := atomResponse{Atom: atomJSONOf(updated)}
	return a.respond(response, func(w io.Writer) {
		fmt.Fprintf(w, "deleted %s\n", updated.ID)
	})
}

// cmdExport writes a .mem archive either by invoking export.Export directly or
// by downloading POST /v1/export from a healthy daemon.
func cmdExport(a *app, args []string) error {
	positionals, _, _, err := parseCommandArgs(args, nil, nil)
	if err != nil {
		return err
	}
	if len(positionals) != 1 {
		return usagef("export requires exactly one destination path")
	}
	destination := positionals[0]
	exists, statErr := pathExists(destination)
	if statErr != nil {
		return failf("export_failed", "export destination could not be inspected")
	}
	if exists {
		return failf("export_exists", "export destination already exists")
	}

	mode, err := a.openData()
	if err != nil {
		return err
	}
	defer mode.Close()

	var written int64
	if mode.http != nil {
		body, err := mode.http.doStream("POST", "/v1/export")
		if err != nil {
			return err
		}
		defer func() { _ = body.Close() }()
		file, err := os.OpenFile(destination, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err != nil {
			return failf("export_failed", "export destination could not be created")
		}
		var copyErr error
		written, copyErr = io.Copy(file, body)
		closeErr := file.Close()
		if copyErr != nil || closeErr != nil {
			_ = os.Remove(destination)
			return failf("export_failed", "export could not be written")
		}
		if written == 0 {
			_ = os.Remove(destination)
			return failf("export_failed", "export produced an empty archive")
		}
	} else {
		if err := export.Export(context.Background(), mode.store, destination, export.ExportOptions{}); err != nil {
			return err
		}
		info, err := os.Stat(destination)
		if err != nil {
			return failf("export_failed", "export could not be verified")
		}
		written = info.Size()
	}

	response := exportResponse{Path: destination, Bytes: written}
	return a.respond(response, func(w io.Writer) {
		fmt.Fprintf(w, "exported %s (%d bytes)\n", destination, written)
	})
}

// cmdImport replaces the store from a .mem archive, or merges it with
// --merge. The direct path never opens the target store before a replacement
// import; a merge import opens it because merging is additive.
func cmdImport(a *app, args []string) error {
	positionals, _, bools, err := parseCommandArgs(args, nil, map[string]bool{"force": true, "merge": true, "dry-run": true})
	if err != nil {
		return err
	}
	if len(positionals) != 1 {
		return usagef("import requires exactly one archive path")
	}
	source := positionals[0]
	force := bools["force"]
	merge := bools["merge"]
	dryRun := bools["dry-run"]

	backend, err := a.httpIfHealthy()
	if err != nil {
		return err
	}

	var response importResponse
	if backend != nil {
		file, err := os.Open(source)
		if err != nil {
			return failf("import_failed", "archive could not be opened")
		}
		defer func() { _ = file.Close() }()
		query := url.Values{}
		query.Set("force", strconv.FormatBool(force))
		query.Set("merge", strconv.FormatBool(merge))
		query.Set("dry_run", strconv.FormatBool(dryRun))
		if err := backend.doWithBody("POST", "/v1/import?"+query.Encode(), "application/zip", file, &response); err != nil {
			return err
		}
	} else if merge {
		st, err := store.Open(a.dbPath())
		if err != nil {
			return failf("store_unavailable", "memory store could not be opened: %v", err)
		}
		report, err := export.Merge(context.Background(), st, source, export.MergeOptions{DryRun: dryRun, Actor: defaultAgent})
		_ = st.Close()
		if err != nil {
			return err
		}
		response = importResponse{
			Merged:     true,
			DryRun:     report.DryRun,
			Inserted:   report.Inserted,
			Skipped:    report.Skipped,
			Superseded: report.Superseded,
			Failed:     report.Failed,
			BackupPath: report.BackupPath,
			Conflicts:  report.Conflicts,
		}
	} else {
		result, err := export.Import(context.Background(), source, a.dbPath(), export.ImportOptions{Force: force})
		if err != nil {
			return err
		}
		counts := result.Counts
		if counts == nil {
			counts = map[string]int64{}
		}
		response = importResponse{
			Imported:      true,
			SchemaVersion: result.SchemaVersion,
			Counts:        counts,
		}
	}
	if response.Counts == nil {
		response.Counts = map[string]int64{}
	}
	return a.respond(response, func(w io.Writer) {
		if response.Merged {
			fmt.Fprintf(w, "merged: inserted %d, skipped %d, superseded %d, failed %d (dry-run: %t)\n",
				response.Inserted, response.Skipped, response.Superseded, response.Failed, response.DryRun)
			if response.BackupPath != "" {
				fmt.Fprintf(w, "backup: %s\n", response.BackupPath)
			}
			return
		}
		fmt.Fprintf(w, "imported schema v%d (%s)\n", response.SchemaVersion, formatCounts(response.Counts))
	})
}

// cmdReextract re-runs extraction for one source event (diff by default) or
// replays every failed extraction job with --failed. The LLM extractor lives
// in the daemon, so a running daemon is required.
func cmdReextract(a *app, args []string) error {
	positionals, values, bools, err := parseCommandArgs(args,
		map[string]bool{"source": true}, map[string]bool{"apply": true, "failed": true})
	if err != nil {
		return err
	}
	if len(positionals) != 0 {
		return usagef("reextract takes no positional arguments")
	}
	backend, err := a.httpIfHealthy()
	if err != nil {
		return err
	}
	if backend == nil {
		return failf("daemon_required", "reextract requires a running daemon (the LLM extractor lives there)")
	}

	request := map[string]any{"apply": bools["apply"], "failed": bools["failed"]}
	if bools["failed"] {
		// No source needed: dead-letter replay resets every failed job.
	} else {
		source := strings.TrimSpace(values["source"])
		if source == "" {
			return usagef("reextract requires --source <event-id> or --failed")
		}
		request["source_event_id"] = source
	}

	var response reextractResponse
	if err := backend.doJSON("POST", "/v1/reextract", request, &response); err != nil {
		return err
	}
	return a.respond(response, func(w io.Writer) {
		if response.FailedReset > 0 || bools["failed"] {
			fmt.Fprintf(w, "reset %d failed extraction job(s) back to pending\n", response.FailedReset)
			return
		}
		fmt.Fprintf(w, "reextract %s (apply=%t): added %d, pending %d, unchanged %d, removed %d\n",
			response.SourceEventID, response.Apply,
			len(response.Added), len(response.Pending), len(response.Unchanged), len(response.Removed))
	})
}

func cmdDoctor(a *app, args []string) error {
	positionals, _, _, err := parseCommandArgs(args, nil, nil)
	if err != nil {
		return err
	}
	if len(positionals) != 0 {
		return usagef("doctor takes no positional arguments")
	}

	mode, err := a.openData()
	if err != nil {
		return err
	}
	defer mode.Close()

	if mode.http != nil {
		var response doctorResponse
		if err := mode.http.doJSON("GET", "/v1/doctor", nil, &response); err != nil {
			return err
		}
		return a.respond(response, func(w io.Writer) { printDoctorResult(w, response) })
	}

	ctx := context.Background()
	version, err := mode.store.Version(ctx)
	if err != nil {
		return err
	}
	if err := mode.store.IntegrityCheck(ctx); err != nil {
		return err
	}
	all, err := mode.store.ListAtoms(ctx, store.AtomFilter{IncludeInactive: true})
	if err != nil {
		return err
	}
	active, err := mode.store.ListAtoms(ctx, store.AtomFilter{})
	if err != nil {
		return err
	}
	events, err := mode.store.ListEvents(ctx, store.EventFilter{})
	if err != nil {
		return err
	}
	horizon := 336 * time.Hour
	if parsed, ok := parseStateHorizonFromEnv(); ok {
		horizon = parsed
	}
	now := time.Now().UTC()
	stateCount, staleCount := int64(0), int64(0)
	for _, atom := range active {
		if !atom.FactClass.IsState() {
			continue
		}
		stateCount++
		if retrieval.StateStaleness(atom, now, horizon) > 2 {
			staleCount++
		}
	}
	contradictionLinks, err := mode.store.CountContradictionLinks(ctx)
	if err != nil {
		return err
	}
	response := doctorResponse{
		Status:        "ok",
		Integrity:     "ok",
		SchemaVersion: version,
		Counts: map[string]int64{
			"atoms":                           int64(len(all)),
			"active_atoms":                    int64(len(active)),
			"memory_events":                   int64(len(events)),
			"state_atoms":                     stateCount,
			"stale_state_atoms":               staleCount,
			"cross_trust_contradiction_pairs": contradictionLinks,
		},
		Warning:          config.PlaintextAtRestWarning,
		EncryptionAtRest: false,
	}
	return a.respond(response, func(w io.Writer) { printDoctorResult(w, response) })
}

// parseStateHorizonFromEnv reads ZMEM_STATE_HORIZON for the direct-mode
// staleness report, mirroring the daemon-side setting.
func parseStateHorizonFromEnv() (time.Duration, bool) {
	raw := strings.TrimSpace(os.Getenv("ZMEM_STATE_HORIZON"))
	if raw == "" {
		return 0, false
	}
	if parsed, err := time.ParseDuration(raw); err == nil && parsed > 0 {
		return parsed, true
	}
	if seconds, err := strconv.ParseFloat(raw, 64); err == nil && seconds > 0 {
		return time.Duration(seconds * float64(time.Second)), true
	}
	return 0, false
}

// cmdClassify runs the V5.1 fact migration: regex classification of active
// fact atoms plus the verified_at backfill. Dry-run by default; --apply
// writes. Daemon mode delegates to POST /v1/classify (operator identity).
func cmdClassify(a *app, args []string) error {
	positionals, _, bools, err := parseCommandArgs(args, nil, map[string]bool{"apply": true})
	if err != nil {
		return err
	}
	if len(positionals) != 0 {
		return usagef("classify takes no positional arguments")
	}

	mode, err := a.openData()
	if err != nil {
		return err
	}
	defer mode.Close()

	apply := bools["apply"]
	if mode.http != nil {
		var response daemon.ClassifyReport
		if err := mode.http.doJSON("POST", "/v1/classify", struct {
			Apply bool `json:"apply"`
		}{Apply: apply}, &response); err != nil {
			return err
		}
		return a.respond(response, func(w io.Writer) { printClassifyResult(w, response) })
	}

	ctx := context.Background()
	atoms, err := mode.store.ListAtoms(ctx, store.AtomFilter{})
	if err != nil {
		return err
	}
	report := daemon.ClassifyReport{Applied: apply, Items: make([]daemon.ClassifyItem, 0)}
	for _, atom := range atoms {
		if atom.Kind != domain.KindFact {
			continue
		}
		item := daemon.ClassifyItem{
			ID:        atom.ID,
			Text:      atom.Text,
			FactClass: string(daemon.ClassifyFactText(atom.Text)),
		}
		verified := atom.VerifiedAt
		if verified == nil {
			anchor := atom.EffectiveValidFrom()
			if anchor.IsZero() {
				continue
			}
			verified = &anchor
			item.VerifiedAt = verified.UTC().Format(time.RFC3339)
		}
		item.Changed = apply && (atom.FactClass != domain.FactClass(item.FactClass) || atom.VerifiedAt == nil)
		report.Facts++
		if item.FactClass == string(domain.FactClassState) {
			report.States++
		}
		if item.Changed {
			if err := mode.store.SetFactClassification(ctx, atom.ID, domain.FactClass(item.FactClass), verified, defaultAgent); err != nil {
				return err
			}
		}
		report.Items = append(report.Items, item)
	}
	return a.respond(report, func(w io.Writer) { printClassifyResult(w, report) })
}

// cmdConfirm records a user verification for one atom (V5.1 S4): the
// sanctioned write that refreshes verified_at from the human channel.
func cmdConfirm(a *app, args []string) error {
	positionals, _, _, err := parseCommandArgs(args, nil, nil)
	if err != nil {
		return err
	}
	if len(positionals) != 1 {
		return usagef("confirm takes exactly one atom id")
	}
	atomID := strings.TrimSpace(positionals[0])
	if atomID == "" {
		return usagef("confirm takes exactly one atom id")
	}

	mode, err := a.openData()
	if err != nil {
		return err
	}
	defer mode.Close()

	var response struct {
		AtomID       string `json:"atom_id"`
		VerifiedAt   string `json:"verified_at"`
		Corroborated string `json:"corroborated_by,omitempty"`
	}
	if mode.http != nil {
		if err := mode.http.doJSON("POST", "/v1/confirm", struct {
			AtomID string `json:"atom_id"`
		}{AtomID: atomID}, &response); err != nil {
			return err
		}
	} else {
		verifiedAt := time.Now().UTC().Truncate(time.Microsecond)
		if err := mode.store.RecordVerification(context.Background(), atomID, defaultAgent, verifiedAt); err != nil {
			if errors.Is(err, store.ErrAtomNotFound) {
				return failf("not_found", "atom not found")
			}
			return err
		}
		response.AtomID = atomID
		response.VerifiedAt = verifiedAt.Format(time.RFC3339Nano)
	}
	return a.respond(response, func(w io.Writer) {
		fmt.Fprintf(w, "confirmed %s at %s\n", response.AtomID, response.VerifiedAt)
		if response.Corroborated != "" {
			fmt.Fprintf(w, "corroborated by %s\n", response.Corroborated)
		}
	})
}

// staleRetentionFromEnv reads ZMEM_STATE_RETENTION for direct-mode prune,
// falling back to the design default of 180 days.
func staleRetentionFromEnv() time.Duration {
	if raw := strings.TrimSpace(os.Getenv("ZMEM_STATE_RETENTION")); raw != "" {
		if parsed, err := time.ParseDuration(raw); err == nil && parsed > 0 {
			return parsed
		}
		if seconds, err := strconv.ParseFloat(raw, 64); err == nil && seconds > 0 {
			return time.Duration(seconds * float64(time.Second))
		}
	}
	return 4320 * time.Hour
}

// printClassifyResult renders the migration report for human output.
func printClassifyResult(w io.Writer, report daemon.ClassifyReport) {
	mode := "dry-run"
	if report.Applied {
		mode = "applied"
	}
	fmt.Fprintf(w, "classify %s: %d facts (%d state)\n", mode, report.Facts, report.States)
	for _, item := range report.Items {
		marker := " "
		if item.Changed {
			marker = "*"
		}
		fmt.Fprintf(w, "%s %s [%s] %s\n", marker, item.ID, item.FactClass, item.Text)
	}
}

// cmdPrune applies retention in direct or daemon mode. Events and source
// evidence are never deleted; --purge-after only scrubs the content of already
// soft-deleted atoms while keeping their rows and audit events.
func cmdPrune(a *app, args []string) error {
	positionals, values, bools, err := parseCommandArgs(args,
		map[string]bool{"days": true, "max-atoms": true, "purge-after": true},
		map[string]bool{"stale": true})
	if err != nil {
		return err
	}
	if len(positionals) != 0 {
		return usagef("prune takes no positional arguments")
	}
	days, err := parsePruneOption("days", values["days"], values["days"] != "")
	if err != nil {
		return err
	}
	maxAtoms, err := parsePruneOption("max-atoms", values["max-atoms"], values["max-atoms"] != "")
	if err != nil {
		return err
	}
	purgeAfter, err := parsePruneOption("purge-after", values["purge-after"], values["purge-after"] != "")
	if err != nil {
		return err
	}
	stale := bools["stale"]

	mode, err := a.openData()
	if err != nil {
		return err
	}
	defer mode.Close()

	request := struct {
		Days       int  `json:"days"`
		MaxAtoms   int  `json:"max_atoms"`
		PurgeAfter int  `json:"purge_after"`
		Stale      bool `json:"stale"`
	}{Days: days, MaxAtoms: maxAtoms, PurgeAfter: purgeAfter, Stale: stale}

	if mode.http != nil {
		var response pruneResponse
		if err := mode.http.doJSON("POST", "/v1/prune", request, &response); err != nil {
			return err
		}
		removed, backupErr := store.PruneBackups(filepath.Dir(a.dbPath()), databaseName, defaultBackupKeep)
		response.BackupsPruned = removed
		if backupErr != nil {
			response.BackupError = backupErr.Error()
		}
		return a.respond(response, func(w io.Writer) { printPruneResult(w, response) })
	}

	report, err := mode.store.Prune(context.Background(), store.PruneOptions{
		NamespaceID:    defaultNamespace,
		Days:           days,
		MaxAtoms:       maxAtoms,
		PurgeAfterDays: purgeAfter,
		StaleState:     stale,
		StaleRetention: staleRetentionFromEnv(),
		Actor:          defaultAgent,
	})
	if err != nil {
		return err
	}
	response := pruneResponse{
		Expired:           report.Expired,
		Atoms:             report.ExpiredAtomIDs,
		Purged:            report.Purged,
		PurgedAtoms:       report.PurgedAtomIDs,
		JobsDeleted:       report.JobsDeleted,
		EmbeddingsDeleted: report.EmbeddingsDeleted,
		DBBytesBefore:     report.DBBytesBefore,
		DBBytesAfter:      report.DBBytesAfter,
		Vacuumed:          report.Vacuumed,
		VacuumError:       report.VacuumError,
	}
	removed, backupErr := store.PruneBackups(filepath.Dir(a.dbPath()), databaseName, defaultBackupKeep)
	response.BackupsPruned = removed
	if backupErr != nil {
		response.BackupError = backupErr.Error()
	}
	return a.respond(response, func(w io.Writer) { printPruneResult(w, response) })
}

// parsePruneOption parses one positive integer retention flag. An absent flag
// yields zero, which disables that rule.
func parsePruneOption(name, value string, present bool) (int, error) {
	if !present {
		return 0, nil
	}
	parsed, err := strconv.Atoi(strings.TrimSpace(value))
	if err != nil || parsed <= 0 {
		return 0, usagef("--%s must be a positive integer", name)
	}
	return parsed, nil
}

// printPruneResult renders the human prune summary shared by direct and daemon
// mode.
func printPruneResult(w io.Writer, response pruneResponse) {
	fmt.Fprintf(w, "expired %d atoms, purged %d atoms, deleted %d jobs and %d embeddings\n",
		response.Expired, response.Purged, response.JobsDeleted, response.EmbeddingsDeleted)
	fmt.Fprintf(w, "database %d -> %d bytes (vacuumed: %t)\n",
		response.DBBytesBefore, response.DBBytesAfter, response.Vacuumed)
	if response.BackupsPruned > 0 || response.BackupError != "" {
		fmt.Fprintf(w, "backups pruned: %d\n", response.BackupsPruned)
	}
	if response.BackupError != "" {
		fmt.Fprintf(w, "backup prune error: %s\n", response.BackupError)
	}
	if response.VacuumError != "" {
		fmt.Fprintf(w, "vacuum error: %s\n", response.VacuumError)
	}
}

// ---------- failure mapping ----------

// admissionFailure maps pipeline admission sentinels to actionable messages.
func admissionFailure(err error) error {
	switch {
	case errors.Is(err, pipeline.ErrBlankContent):
		return failf("invalid_content", "content is blank")
	case errors.Is(err, pipeline.ErrTooShort):
		return failf("invalid_content", "content is too short")
	case errors.Is(err, pipeline.ErrTooLong):
		return failf("invalid_content", "content is too long")
	case errors.Is(err, pipeline.ErrNoiseContent):
		return failf("invalid_content", "content has no letters or digits")
	case errors.Is(err, pipeline.ErrInvalidSourceType):
		return failf("invalid_type", "type is not a supported source type")
	case errors.Is(err, pipeline.ErrInvalidNamespace):
		return failf("invalid_namespace", "namespace is not available; run zmem init")
	default:
		return err
	}
}

// searchFailure maps retrieval query errors.
func searchFailure(err error) error {
	switch {
	case errors.Is(err, retrieval.ErrEmptyQuery):
		return failf("empty_query", "query must not be empty")
	case errors.Is(err, retrieval.ErrInvalidQuery):
		return failf("invalid_query", "query is not valid search syntax")
	default:
		return err
	}
}

// statusFailure maps lifecycle transition errors.
func statusFailure(err error) error {
	switch {
	case errors.Is(err, store.ErrAtomNotFound):
		return failf("not_found", "atom not found")
	case errors.Is(err, store.ErrAtomStatusUnchanged):
		return failf("status_unchanged", "atom already has the requested status")
	case errors.Is(err, store.ErrInvalidStatusTransition), errors.Is(err, domain.ErrInvalidStatus):
		return failf("invalid_status", "status transition is not allowed")
	default:
		return err
	}
}

// dataFailure maps missing-record errors to the CLI's not-found shape.
func dataFailure(err error) error {
	switch {
	case errors.Is(err, store.ErrAtomNotFound):
		return failf("not_found", "atom not found")
	case errors.Is(err, store.ErrSourceEventNotFound):
		return failf("not_found", "source event not found")
	default:
		return err
	}
}

// ---------- human renderers ----------

func printAddResult(w io.Writer, response addResponse) {
	if len(response.Atoms) == 0 {
		fmt.Fprintln(w, "no atoms created")
		return
	}
	for _, atom := range response.Atoms {
		fmt.Fprintf(w, "%s\t%s\t%s\n", atom.ID, atom.Status, atom.Text)
	}
}

func printSearchResult(w io.Writer, hits []searchHitJSON) {
	if len(hits) == 0 {
		fmt.Fprintln(w, "no matches")
		return
	}
	for _, hit := range hits {
		suffix := ""
		if hit.Trust != "" {
			suffix = "\t[trust:" + hit.Trust + "]"
		}
		fmt.Fprintf(w, "%.6f\t%s\t%s%s\n", hit.Score, hit.ID, hit.Text, suffix)
	}
}

// printEpisodes renders the explicitly requested process lane.
func printEpisodes(w io.Writer, episodes []episodeJSON) {
	if len(episodes) == 0 {
		fmt.Fprintln(w, "no matching episodes")
		return
	}
	for _, episode := range episodes {
		fmt.Fprintf(w, "\nrun %s  %s  %s\n", episode.RunID, episode.Status, episode.Goal)
		for _, step := range episode.Steps {
			fmt.Fprintf(w, "  [%d] %-8s %-8s %-6s %s\n",
				step.Seq, step.Kind, step.Tool, step.Status, step.Summary)
		}
	}
}

func printAtom(w io.Writer, atom atomJSON) {
	fmt.Fprintf(w, "%s\t%s\t%s\t%s\n", atom.ID, atom.Status, atom.Kind, atom.Text)
}

func printAtomList(w io.Writer, atoms []atomJSON) {
	if len(atoms) == 0 {
		fmt.Fprintln(w, "no atoms")
		return
	}
	for _, atom := range atoms {
		printAtom(w, atom)
	}
}

func printReextractResult(w io.Writer, response reextractResponse) {
	fmt.Fprintf(w, "source %s (apply=%t)\n", response.SourceEventID, response.Apply)
	fmt.Fprintf(w, "added: %s\n", joinOrNone(response.Added))
	fmt.Fprintf(w, "removed: %s\n", joinOrNone(response.Removed))
	fmt.Fprintf(w, "unchanged: %s\n", joinOrNone(response.Unchanged))
	if len(response.Pending) > 0 {
		for _, candidate := range response.Pending {
			fmt.Fprintf(w, "pending\t%s\t%s\n", candidate.Kind, candidate.Text)
		}
	}
}

func printDoctorResult(w io.Writer, response doctorResponse) {
	fmt.Fprintf(w, "status %s; integrity %s; schema v%d\n", response.Status, response.Integrity, response.SchemaVersion)
	fmt.Fprintf(w, "%s\n", formatCounts(response.Counts))
	if response.Warning != "" {
		fmt.Fprintln(w, response.Warning)
	}
	fmt.Fprintf(w, "encryption_at_rest: %t\n", response.EncryptionAtRest)
}

func formatCounts(counts map[string]int64) string {
	keys := []string{"atoms", "active_atoms", "memory_events"}
	parts := make([]string, 0, len(keys))
	for _, key := range keys {
		if value, ok := counts[key]; ok {
			parts = append(parts, fmt.Sprintf("%s=%d", key, value))
		}
	}
	if len(parts) == 0 {
		return "counts={}"
	}
	return strings.Join(parts, " ")
}

func joinOrNone(values []string) string {
	if len(values) == 0 {
		return "none"
	}
	return strings.Join(values, ", ")
}
