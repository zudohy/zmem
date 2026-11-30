package daemon

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"zmem/internal/domain"
	"zmem/internal/pipeline"
	"zmem/internal/store"
)

// WatchEntry is one row of the watch.json observation channel (V5.1 S3). The
// probe field is a closed enum, never a free-form command: the daemon executes
// only these four probe shapes with operator-supplied arguments, so a
// tampered watch.json cannot turn the daemon into an arbitrary executor.
type WatchEntry struct {
	Name      string `json:"name"`
	Probe     string `json:"probe"`
	Args      []any  `json:"args"`
	Namespace string `json:"namespace"`
	Predicate string `json:"predicate"`
	Every     string `json:"every"`
}

// watcher executes the watch.json probes on their cadence through the jobs
// queue, borrowing the V4.3 consolidate skeleton: a scheduler enqueues probe
// jobs when an entry is due, a claim loop executes them with a hard timeout,
// and failures land in the jobs table with retry semantics plus the doctor
// counter. Each run produces one value; the dual branch turns a repeated
// value into a verification event (verified_at refresh) and a changed value
// into a replacement state atom. Probes commit through the store's own
// serialized transactions, never the writer queue.
type watcher struct {
	server  *Server
	entries []WatchEntry
	period  time.Duration
}

// watchIdleWindow is how long the daemon must have seen no HTTP requests
// before probes run (the sleep-time window borrowed from the consolidate
// worker's posture: background work yields to user-facing traffic).
const watchIdleWindow = 2 * time.Minute

// watchConfigPath returns <home>/watch.json. The home is derived from the
// runtime path the server was constructed with; without one (tests) the
// watcher stays disabled.
func (s *Server) watchConfigPath() string {
	if s == nil || s.runtimePath == "" {
		return ""
	}
	return filepath.Join(filepath.Dir(s.runtimePath), "watch.json")
}

// startWatcher loads watch.json and runs the probe scheduler plus the probe
// job claim loop when the observation channel is enabled. ZMEM_WATCH gates
// the whole subsystem and defaults to off, so a stock daemon never spawns
// probe processes.
func (s *Server) startWatcher(ctx context.Context) {
	raw := strings.TrimSpace(os.Getenv("ZMEM_WATCH"))
	if raw == "" || strings.EqualFold(raw, "off") || strings.EqualFold(raw, "false") {
		return
	}
	path := s.watchConfigPath()
	if path == "" {
		return
	}
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return
		}
		log.Printf("zmem: watcher disabled, watch.json unreadable: %v", err)
		return
	}
	var entries []WatchEntry
	if err := json.Unmarshal(data, &entries); err != nil {
		log.Printf("zmem: watcher disabled, watch.json invalid: %v", err)
		return
	}
	if len(entries) == 0 {
		return
	}
	w := &watcher{server: s, entries: entries, period: 15 * time.Minute}
	go w.scheduleLoop(ctx)
	go w.claimLoop(ctx)
	log.Printf("zmem: watcher started with %d probe entries", len(entries))
}

// scheduleLoop enqueues a probe job for every entry whose cadence is due and
// the daemon has been idle, mirroring the consolidate sweeper's shape.
func (w *watcher) scheduleLoop(ctx context.Context) {
	due := make(map[string]time.Time, len(w.entries))
	now := time.Now().UTC()
	for _, entry := range w.entries {
		due[entry.Name] = now
	}
	for {
		w.server.sleepOrDone(ctx, w.period)
		if ctx.Err() != nil {
			return
		}
		if !w.server.idleFor(watchIdleWindow) {
			continue
		}
		now = time.Now().UTC()
		for _, entry := range w.entries {
			next, ok := due[entry.Name]
			if !ok || now.Before(next) {
				continue
			}
			cadence := parseWatchEvery(entry.Every)
			due[entry.Name] = now.Add(cadence)
			w.enqueueProbeJob(entry)
		}
	}
}

// idleFor reports whether the daemon has seen no HTTP requests within the
// given window (the sleep-time posture).
func (s *Server) idleFor(window time.Duration) bool {
	last := s.lastRequestUnix.Load()
	if last == 0 {
		return true
	}
	return time.Now().UTC().Sub(time.Unix(last, 0)) >= window
}

// enqueueProbeJob persists one durable probe job; the claim loop picks it up.
func (w *watcher) enqueueProbeJob(entry WatchEntry) {
	raw := make([]byte, 8)
	if _, err := rand.Read(raw); err != nil {
		log.Printf("zmem: generate probe job id: %v", err)
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, err := w.server.store.EnqueueJob(ctx, domain.Job{
		ID:          "job_" + hex.EncodeToString(raw),
		NamespaceID: watchJobNamespace(entry),
		Kind:        domain.JobProbe,
		Payload: map[string]any{
			"watch_entry": map[string]any{
				"name":      entry.Name,
				"probe":     entry.Probe,
				"args":      entry.Args,
				"namespace": entry.Namespace,
				"predicate": entry.Predicate,
				"every":     entry.Every,
			},
		},
	}, w.server.now())
	if err != nil {
		log.Printf("zmem: persist probe job for %s: %v", entry.Name, err)
	}
}

func watchJobNamespace(entry WatchEntry) string {
	namespace := strings.TrimSpace(entry.Namespace)
	if namespace == "" {
		return defaultWatchNamespace
	}
	return namespace
}

// claimLoop claims probe jobs and executes them, mirroring the consolidate
// worker: lease, hard timeout, done/failed transitions, and retry backoff.
func (w *watcher) claimLoop(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		default:
		}
		job, claimed, err := w.server.store.ClaimJob(ctx, w.server.now(), extractionJobLease, domain.JobProbe)
		if err != nil {
			log.Printf("zmem: claim probe job: %v", err)
			w.server.sleepOrDone(ctx, extractionRetryBase)
			continue
		}
		if !claimed {
			w.server.sleepOrDone(ctx, w.period)
			continue
		}
		w.runProbeJob(ctx, job)
	}
}

// runProbeJob executes one claimed probe job through the dual branch.
func (w *watcher) runProbeJob(ctx context.Context, job domain.Job) {
	s := w.server
	fail := func(reason string) {
		s.watchFailures.Add(1)
		retryAt := s.now().Add(time.Duration(job.Attempts) * extractionRetryBase)
		if err := s.store.FailJob(context.Background(), job, reason, retryAt, s.now()); err != nil {
			log.Printf("zmem: fail probe job %s: %v", job.ID, err)
		}
	}
	entryValue, _ := job.Payload["watch_entry"].(map[string]any)
	if entryValue == nil {
		fail("probe job missing watch_entry")
		return
	}
	entry := watchEntryFromPayload(entryValue)

	probeCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	value, err := runWatchProbe(probeCtx, entry)
	if err != nil {
		fail(fmt.Sprintf("probe %s: %v", entry.Name, err))
		return
	}
	if err := w.commitWatchValue(entry, value); err != nil {
		fail(fmt.Sprintf("watch commit %s: %v", entry.Name, err))
		return
	}
	if err := s.store.CompleteJob(context.Background(), job, s.now()); err != nil {
		log.Printf("zmem: complete probe job %s: %v", job.ID, err)
	}
}

// watchEntryFromPayload rebuilds the entry from its persisted job payload.
func watchEntryFromPayload(value map[string]any) WatchEntry {
	entry := WatchEntry{
		Name:      stringOf(value["name"]),
		Probe:     stringOf(value["probe"]),
		Namespace: stringOf(value["namespace"]),
		Predicate: stringOf(value["predicate"]),
		Every:     stringOf(value["every"]),
	}
	if args, ok := value["args"].([]any); ok {
		entry.Args = args
	}
	return entry
}

func stringOf(value any) string {
	if text, ok := value.(string); ok {
		return text
	}
	return ""
}

// parseWatchEvery parses one entry cadence, defaulting to one day.
func parseWatchEvery(raw string) time.Duration {
	if parsed, err := time.ParseDuration(strings.TrimSpace(raw)); err == nil && parsed > 0 {
		return parsed
	}
	return 24 * time.Hour
}

// runWatchProbe executes one typed probe. Args are file paths, URLs, or a
// single command word — never an arbitrary command line.
func runWatchProbe(ctx context.Context, entry WatchEntry) (string, error) {
	switch strings.ToLower(strings.TrimSpace(entry.Probe)) {
	case "git-rev":
		if len(entry.Args) != 1 {
			return "", fmt.Errorf("git-rev takes exactly one repo path")
		}
		out, err := exec.CommandContext(ctx, "git", "-C", fmt.Sprint(entry.Args[0]), "rev-parse", "HEAD").Output()
		if err != nil {
			return "", fmt.Errorf("git rev-parse: %w", err)
		}
		return strings.TrimSpace(string(out)), nil
	case "file-hash":
		if len(entry.Args) != 1 {
			return "", fmt.Errorf("file-hash takes exactly one file path")
		}
		data, err := os.ReadFile(fmt.Sprint(entry.Args[0]))
		if err != nil {
			return "", fmt.Errorf("read file: %w", err)
		}
		sum := sha256.Sum256(data)
		return hex.EncodeToString(sum[:8]), nil
	case "cli-version":
		if len(entry.Args) != 1 {
			return "", fmt.Errorf("cli-version takes exactly one executable path")
		}
		out, err := exec.CommandContext(ctx, fmt.Sprint(entry.Args[0]), "--version").Output()
		if err != nil {
			return "", fmt.Errorf("run --version: %w", err)
		}
		return strings.TrimSpace(strings.SplitN(string(out), "\n", 2)[0]), nil
	case "http-health":
		if len(entry.Args) != 1 {
			return "", fmt.Errorf("http-health takes exactly one URL")
		}
		parsed, err := url.Parse(fmt.Sprint(entry.Args[0]))
		if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") {
			return "", fmt.Errorf("http-health requires an http(s) URL")
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, parsed.String(), nil)
		if err != nil {
			return "", err
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return "", fmt.Errorf("probe url: %w", err)
		}
		defer func() { _ = resp.Body.Close() }()
		return fmt.Sprintf("status_%d", resp.StatusCode), nil
	default:
		return "", fmt.Errorf("unknown probe type %q", entry.Probe)
	}
}

// commitWatchValue applies the V5.1 S3 dual branch for one observed value:
// an unchanged value refreshes verified_at (a pure verification event); a
// changed value retires the previous same-trust claim through SupersedeAtom,
// while a cross-trust conflict (the slot's current claim is user-asserted)
// coexists with an explicit contradiction link instead of retiring it.
func (w *watcher) commitWatchValue(entry WatchEntry, value string) error {
	s := w.server
	ctx := context.Background()
	namespace := strings.TrimSpace(entry.Namespace)
	if namespace == "" {
		namespace = defaultWatchNamespace
	}
	predicate := strings.TrimSpace(entry.Predicate)
	if predicate == "" {
		predicate = "observed_value"
	}

	existing := s.findWatchAtom(namespace, entry.Name, predicate)
	if existing != nil && existing.Claim.Object.Literal == value {
		return s.store.RecordVerification(ctx, existing.ID, "watch:"+entry.Name, s.now().UTC())
	}

	content := fmt.Sprintf("%s %s = %s", entry.Name, predicate, value)
	admission := &pipeline.Admission{Store: s.store}
	event, _, err := admission.Ingest(ctx, pipeline.SourceEventInput{
		NamespaceID: namespace,
		AgentID:     s.operatorAgent,
		Type:        domain.SourceAPI,
		Content:     content,
		Metadata:    map[string]string{"watch": entry.Name, "probe": entry.Probe},
	})
	if err != nil {
		return fmt.Errorf("ingest probe event: %w", err)
	}

	atom := domain.Atom{
		NamespaceID: namespace,
		OwnerAgent:  s.operatorAgent,
		Visibility:  domain.VisibilityNamespace,
		Kind:        domain.KindFact,
		Text:        content,
		Claim: domain.Claim{
			Subject:    domain.EntityRef{Name: entry.Name},
			Predicate:  predicate,
			Object:     domain.ClaimObject{Literal: value, LiteralType: domain.LiteralText},
			Polarity:   domain.PolarityPositive,
			Qualifiers: map[string]string{"watch": entry.Name},
		},
		Evidence: domain.Evidence{
			SourceEventID: event.ID,
			Span:          value,
		},
		Trust:      domain.TrustTool,
		Confidence: 0.9,
		Importance: 0.5,
		Status:     domain.StatusActive,
		RecordedAt: event.RecordedAt,
		FactClass:  domain.FactClassState,
	}
	anchor := event.RecordedAt
	atom.ValidFrom = &anchor
	atom.VerifiedAt = &anchor
	atom.ID = "watch-atom-" + shortHash(namespace+entry.Name+predicate+value)
	atom.Normalize()

	if existing != nil {
		if existing.Trust == atom.Trust {
			if _, err := s.store.SupersedeAtom(ctx, existing.ID, atom, s.operatorAgent); err != nil {
				return fmt.Errorf("supersede watch atom: %w", err)
			}
			return nil
		}
		if _, err := s.store.CommitAtom(ctx, atom); err != nil {
			return fmt.Errorf("commit cross-trust watch atom: %w", err)
		}
		if err := s.store.LinkAtoms(ctx, atom.ID, existing.ID, domain.LinkContradicts); err != nil {
			return fmt.Errorf("link cross-trust contradiction: %w", err)
		}
		return nil
	}
	if _, err := s.store.CommitAtom(ctx, atom); err != nil {
		return fmt.Errorf("commit probe atom: %w", err)
	}
	return nil
}

// findWatchAtom returns the active state atom currently holding the watch
// entry's claim (name-only subject, matching predicate), or nil.
func (s *Server) findWatchAtom(namespace, subjectName, predicate string) *domain.Atom {
	atoms, err := s.store.ListAtoms(context.Background(), store.AtomFilter{NamespaceID: namespace})
	if err != nil {
		return nil
	}
	for _, atom := range atoms {
		if atom.Status.IsActive() &&
			atom.Claim.Predicate == predicate &&
			atom.Claim.Subject.Name == subjectName &&
			atom.Claim.Subject.ID == "" {
			return &atom
		}
	}
	return nil
}

const defaultWatchNamespace = "default"
