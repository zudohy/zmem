package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"zmem/internal/domain"
	"zmem/internal/store"
)

// runJSON mirrors the daemon's run view so HTTP and direct mode share one shape.
type runJSON struct {
	ID            string     `json:"id"`
	SessionID     string     `json:"session_id"`
	NamespaceID   string     `json:"namespace_id"`
	OwnerAgent    string     `json:"owner_agent"`
	Goal          string     `json:"goal"`
	Status        string     `json:"status"`
	ClosedBy      string     `json:"closed_by,omitempty"`
	TranscriptRef string     `json:"transcript_ref,omitempty"`
	VCSRef        string     `json:"vcs_ref,omitempty"`
	StartedAt     time.Time  `json:"started_at"`
	EndedAt       *time.Time `json:"ended_at,omitempty"`
	SummaryAtom   string     `json:"summary_atom,omitempty"`
}

// runStepJSON mirrors the daemon's step view.
type runStepJSON struct {
	Seq             int64     `json:"seq"`
	StartedAt       time.Time `json:"started_at"`
	CallID          string    `json:"call_id,omitempty"`
	Kind            string    `json:"kind"`
	Tool            string    `json:"tool,omitempty"`
	Status          string    `json:"status"`
	EventID         string    `json:"event_id,omitempty"`
	ArtifactID      string    `json:"artifact_id,omitempty"`
	ArtifactExpired bool      `json:"artifact_expired,omitempty"`
	Attempt         int       `json:"attempt"`
	Summary         string    `json:"summary"`
}

type runsListResponse struct {
	Runs []runJSON `json:"runs"`
}

type runsShowResponse struct {
	Run   runJSON       `json:"run"`
	Steps []runStepJSON `json:"steps"`
}

// cmdRuns implements `zmem runs list|show`.
func cmdRuns(a *app, args []string) error {
	if len(args) == 0 {
		return usagef("runs requires a subcommand: list or show")
	}
	switch args[0] {
	case "list":
		return cmdRunsList(a, args[1:])
	case "show":
		return cmdRunsShow(a, args[1:])
	default:
		return usagef("unknown runs subcommand %q", args[0])
	}
}

func cmdRunsList(a *app, args []string) error {
	positionals, values, _, err := parseCommandArgs(args, map[string]bool{"session": true, "limit": true}, nil)
	if err != nil {
		return err
	}
	if len(positionals) != 0 {
		return usagef("runs list takes no positional arguments")
	}
	limit, err := parseLimit(values["limit"], values["limit"] != "")
	if err != nil {
		return err
	}
	session := strings.TrimSpace(values["session"])

	mode, err := a.openData()
	if err != nil {
		return err
	}
	defer mode.Close()

	if mode.http != nil {
		path := "/v1/runs?limit=" + fmt.Sprint(limit)
		if session != "" {
			path += "&session_id=" + session
		}
		var response runsListResponse
		if err := mode.http.doJSON("GET", path, nil, &response); err != nil {
			return err
		}
		return a.respond(response, func(w io.Writer) { printRuns(w, response.Runs) })
	}

	runs, err := mode.store.ListRuns(context.Background(), store.RunFilter{
		SessionID: session,
		Limit:     limit,
	})
	if err != nil {
		return failf("list_failed", "%v", err)
	}
	converted := make([]runJSON, 0, len(runs))
	for _, run := range runs {
		converted = append(converted, runJSONOf(run))
	}
	response := runsListResponse{Runs: converted}
	return a.respond(response, func(w io.Writer) { printRuns(w, converted) })
}

func cmdRunsShow(a *app, args []string) error {
	positionals, _, _, err := parseCommandArgs(args, nil, nil)
	if err != nil {
		return err
	}
	if len(positionals) != 1 || strings.TrimSpace(positionals[0]) == "" {
		return usagef("runs show requires a run id")
	}
	id := strings.TrimSpace(positionals[0])

	mode, err := a.openData()
	if err != nil {
		return err
	}
	defer mode.Close()

	if mode.http != nil {
		var response runsShowResponse
		if err := mode.http.doJSON("GET", "/v1/runs/"+id, nil, &response); err != nil {
			return err
		}
		return a.respond(response, func(w io.Writer) { printRun(w, response.Run, response.Steps) })
	}

	run, err := mode.store.GetRun(context.Background(), id)
	if errors.Is(err, store.ErrRunNotFound) {
		return failf("not_found", "run %s does not exist", id)
	}
	if err != nil {
		return failf("lookup_failed", "%v", err)
	}
	steps, err := mode.store.ListRunSteps(context.Background(), run.ID)
	if err != nil {
		return failf("lookup_failed", "%v", err)
	}
	converted := make([]runStepJSON, 0, len(steps))
	for _, step := range steps {
		converted = append(converted, runStepJSONOf(step))
	}
	response := runsShowResponse{Run: runJSONOf(run), Steps: converted}
	return a.respond(response, func(w io.Writer) { printRun(w, response.Run, converted) })
}

// collectEpisodes is the explicit process lane: it scans recent runs for goals
// that share a query term and returns at most limit of them with their steps.
// Ordinary search never reaches this path.
func collectEpisodes(mode *dataMode, query string, limit int) []episodeJSON {
	ctx := context.Background()
	terms := make([]string, 0, 4)
	for _, field := range strings.Fields(strings.ToLower(query)) {
		if len(field) > 2 {
			terms = append(terms, field)
		}
	}
	if len(terms) == 0 {
		return nil
	}
	matches := func(goal string) bool {
		lower := strings.ToLower(goal)
		for _, term := range terms {
			if strings.Contains(lower, term) {
				return true
			}
		}
		return false
	}

	var (
		runs    []runJSON
		stepsOf func(string) []runStepJSON
	)
	if mode.http != nil {
		var list runsListResponse
		if err := mode.http.doJSON("GET", "/v1/runs?limit=20", nil, &list); err != nil {
			return nil
		}
		runs = list.Runs
		stepsOf = func(id string) []runStepJSON {
			var detail runsShowResponse
			if err := mode.http.doJSON("GET", "/v1/runs/"+id, nil, &detail); err != nil {
				return nil
			}
			return detail.Steps
		}
	} else {
		stored, err := mode.store.ListRuns(ctx, store.RunFilter{Limit: 20})
		if err != nil {
			return nil
		}
		for _, run := range stored {
			runs = append(runs, runJSONOf(run))
		}
		stepsOf = func(id string) []runStepJSON {
			steps, err := mode.store.ListRunSteps(ctx, id)
			if err != nil {
				return nil
			}
			out := make([]runStepJSON, 0, len(steps))
			for _, step := range steps {
				out = append(out, runStepJSONOf(step))
			}
			return out
		}
	}

	episodes := make([]episodeJSON, 0, limit)
	for _, run := range runs {
		if !matches(run.Goal) {
			continue
		}
		episode := episodeJSON{RunID: run.ID, Goal: run.Goal, Status: run.Status}
		for _, step := range stepsOf(run.ID) {
			episode.Steps = append(episode.Steps, stepJSON{
				Seq: step.Seq, Kind: step.Kind, Tool: step.Tool, Status: step.Status, Summary: step.Summary,
			})
		}
		episodes = append(episodes, episode)
		if len(episodes) >= limit {
			break
		}
	}
	return episodes
}

func runJSONOf(run domain.Run) runJSON {
	return runJSON{
		ID:            run.ID,
		SessionID:     run.SessionID,
		NamespaceID:   run.NamespaceID,
		OwnerAgent:    run.OwnerAgent,
		Goal:          run.Goal,
		Status:        string(run.Status),
		ClosedBy:      string(run.ClosedBy),
		TranscriptRef: run.TranscriptRef,
		VCSRef:        run.VCSRef,
		StartedAt:     run.StartedAt,
		EndedAt:       run.EndedAt,
		SummaryAtom:   run.SummaryAtom,
	}
}

func runStepJSONOf(step domain.RunStep) runStepJSON {
	return runStepJSON{
		Seq:             step.Seq,
		StartedAt:       step.StartedAt,
		CallID:          step.CallID,
		Kind:            string(step.Kind),
		Tool:            step.Tool,
		Status:          string(step.Status),
		EventID:         step.EventID,
		ArtifactID:      step.ArtifactID,
		ArtifactExpired: step.ArtifactExpired,
		Attempt:         step.Attempt,
		Summary:         step.Summary,
	}
}

func printRuns(w io.Writer, runs []runJSON) {
	if len(runs) == 0 {
		fmt.Fprintln(w, "no runs")
		return
	}
	for _, run := range runs {
		closed := run.ClosedBy
		if closed == "" {
			closed = "-"
		}
		vcs := run.VCSRef
		if vcs == "" {
			vcs = "-"
		}
		fmt.Fprintf(w, "%s  %-9s  %-11s  %s\n", run.ID, run.Status, closed, vcs)
		fmt.Fprintf(w, "    %s\n", run.Goal)
	}
}

func printRun(w io.Writer, run runJSON, steps []runStepJSON) {
	closed := run.ClosedBy
	if closed == "" {
		closed = "-"
	}
	fmt.Fprintf(w, "run %s status=%s closed_by=%s vcs=%s\n", run.ID, run.Status, closed, run.VCSRef)
	fmt.Fprintf(w, "goal: %s\n", run.Goal)
	fmt.Fprintf(w, "steps: %d\n", len(steps))
	for _, step := range steps {
		fmt.Fprintf(w, "  [%d] %-8s %-8s %-6s attempt=%d %s\n",
			step.Seq, step.Kind, step.Tool, step.Status, step.Attempt, step.Summary)
	}
}
