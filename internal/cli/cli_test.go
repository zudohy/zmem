package cli

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"zmem/internal/daemon"
	"zmem/internal/domain"
	"zmem/internal/store"
)

type cliResult struct {
	code   int
	stdout string
	stderr string
}

func runCLI(args ...string) cliResult {
	var stdout, stderr bytes.Buffer
	code := Run(args, &stdout, &stderr)
	return cliResult{code: code, stdout: stdout.String(), stderr: stderr.String()}
}

func decodeAs[T any](t *testing.T, raw string) T {
	t.Helper()
	var value T
	if err := json.Unmarshal([]byte(raw), &value); err != nil {
		t.Fatalf("decode JSON %q: %v", raw, err)
	}
	return value
}

func TestCLIHomePrecedence(t *testing.T) {
	envHome := filepath.Join(t.TempDir(), "env-home")
	t.Setenv("ZMEM_HOME", envHome)

	// ZMEM_HOME supplies the home when --home is absent.
	envRun := runCLI("init", "--json")
	if envRun.code != 0 {
		t.Fatalf("init with ZMEM_HOME exit = %d, stderr = %s", envRun.code, envRun.stderr)
	}
	if _, err := os.Stat(filepath.Join(envHome, databaseName)); err != nil {
		t.Fatalf("ZMEM_HOME database missing: %v", err)
	}

	// An explicit --home wins over ZMEM_HOME.
	explicitHome := filepath.Join(t.TempDir(), "explicit-home")
	explicitRun := runCLI("--home", explicitHome, "init", "--json")
	if explicitRun.code != 0 {
		t.Fatalf("init with --home exit = %d, stderr = %s", explicitRun.code, explicitRun.stderr)
	}
	if _, err := os.Stat(filepath.Join(explicitHome, databaseName)); err != nil {
		t.Fatalf("explicit --home database missing: %v", err)
	}
	if got := decodeAs[initResponse](t, explicitRun.stdout); got.Home != explicitHome {
		t.Fatalf("init home = %q, want %q", got.Home, explicitHome)
	}
}

func TestCLI(t *testing.T) {
	home := filepath.Join(t.TempDir(), "home")

	// init
	initRun := runCLI("--home", home, "--json", "init")
	if initRun.code != 0 {
		t.Fatalf("init exit = %d, stderr = %s", initRun.code, initRun.stderr)
	}
	initDoc := decodeAs[initResponse](t, initRun.stdout)
	if !initDoc.Initialized || initDoc.NamespaceID != defaultNamespace || initDoc.AgentID != defaultAgent {
		t.Fatalf("init document = %#v", initDoc)
	}
	for _, name := range []string{runtimeFileName, databaseName} {
		if _, err := os.Stat(filepath.Join(home, name)); err != nil {
			t.Fatalf("%s missing after init: %v", name, err)
		}
	}

	runtimeCfg, err := daemon.LoadRuntimeConfig(filepath.Join(home, runtimeFileName))
	if err != nil {
		t.Fatalf("LoadRuntimeConfig: %v", err)
	}
	token := runtimeCfg.Agents[defaultAgent]
	if strings.TrimSpace(token) == "" {
		t.Fatal("runtime token is empty")
	}
	rawToken, err := hex.DecodeString(token)
	if err != nil || len(rawToken) != 32 {
		t.Fatalf("runtime token = %q, want 32 random bytes hex", token)
	}

	st, err := store.Open(filepath.Join(home, databaseName))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	agent, err := st.GetAgent(context.Background(), defaultAgent)
	if err != nil {
		t.Fatalf("GetAgent: %v", err)
	}
	_ = st.Close()
	expectedHash := sha256.Sum256([]byte(token))
	if agent.TokenHash != hex.EncodeToString(expectedHash[:]) {
		t.Fatal("main agent token hash does not match the runtime token")
	}

	// second init is refused actionably
	secondInit := runCLI("--json", "init", "--home", home)
	if secondInit.code == 0 {
		t.Fatal("second init succeeded")
	}
	initErr := decodeAs[errorEnvelope](t, secondInit.stderr)
	if initErr.Error.Code != "already_initialized" || !strings.Contains(initErr.Error.Message, "already initialized") {
		t.Fatalf("second init error = %#v", initErr.Error)
	}

	// Keep every data command in direct mode even if something happens to
	// listen on the default port on this machine.
	runtimeCfg.Addr = "127.0.0.1:1"
	rewritten, err := json.Marshal(runtimeCfg)
	if err != nil {
		t.Fatalf("marshal runtime: %v", err)
	}
	if err := os.WriteFile(filepath.Join(home, runtimeFileName), rewritten, 0o600); err != nil {
		t.Fatalf("rewrite runtime: %v", err)
	}

	// add
	addRun := runCLI("--home", home, "add", "Alice prefers dark mode.", "--json")
	if addRun.code != 0 {
		t.Fatalf("add exit = %d, stderr = %s", addRun.code, addRun.stderr)
	}
	addDoc := decodeAs[addResponse](t, addRun.stdout)
	if len(addDoc.Atoms) != 0 || addDoc.SourceEventID == "" {
		t.Fatalf("direct add without LLM = %#v, want 0 atoms and a source event", addDoc)
	}
	atomID := seedDirectAtom(t, filepath.Join(home, databaseName), "atom-cli-1", "Alice prefers dark mode.", addDoc.SourceEventID)

	// search
	searchRun := runCLI("--json", "--home", home, "search", "dark", "--limit", "5")
	if searchRun.code != 0 {
		t.Fatalf("search exit = %d, stderr = %s", searchRun.code, searchRun.stderr)
	}
	searchDoc := decodeAs[searchResponse](t, searchRun.stdout)
	if !containsHit(searchDoc.Hits, atomID) {
		t.Fatalf("search hits = %#v, want %s", searchDoc.Hits, atomID)
	}

	// get and list
	getRun := runCLI("--home", home, "--json", "get", atomID)
	if getRun.code != 0 {
		t.Fatalf("get exit = %d, stderr = %s", getRun.code, getRun.stderr)
	}
	if got := decodeAs[atomResponse](t, getRun.stdout); got.Atom.ID != atomID || !strings.Contains(got.Atom.Text, "dark") {
		t.Fatalf("get atom = %#v", got.Atom)
	}
	listRun := runCLI("--home", home, "--json", "list")
	if listRun.code != 0 {
		t.Fatalf("list exit = %d, stderr = %s", listRun.code, listRun.stderr)
	}
	if !containsAtom(decodeAs[atomListResponse](t, listRun.stdout).Atoms, atomID) {
		t.Fatalf("default list does not contain %s", atomID)
	}

	// export while the atom is active
	archive := filepath.Join(t.TempDir(), "snapshot.mem")
	exportRun := runCLI("--home", home, "--json", "export", archive)
	if exportRun.code != 0 {
		t.Fatalf("export exit = %d, stderr = %s", exportRun.code, exportRun.stderr)
	}
	exportDoc := decodeAs[exportResponse](t, exportRun.stdout)
	if exportDoc.Bytes <= 0 {
		t.Fatalf("export bytes = %d", exportDoc.Bytes)
	}
	if info, err := os.Stat(archive); err != nil || info.Size() == 0 {
		t.Fatalf("archive missing or empty: info=%v err=%v", info, err)
	}

	// update expired then active, then soft delete
	for _, status := range []string{"expired", "active"} {
		updateRun := runCLI("--home", home, "update", atomID, "--status", status, "--json")
		if updateRun.code != 0 {
			t.Fatalf("update %s exit = %d, stderr = %s", status, updateRun.code, updateRun.stderr)
		}
		if got := decodeAs[atomResponse](t, updateRun.stdout); got.Atom.Status != status {
			t.Fatalf("update %s returned status %q", status, got.Atom.Status)
		}
	}
	deleteRun := runCLI("--home", home, "--json", "delete", atomID)
	if deleteRun.code != 0 {
		t.Fatalf("delete exit = %d, stderr = %s", deleteRun.code, deleteRun.stderr)
	}
	if got := decodeAs[atomResponse](t, deleteRun.stdout); got.Atom.Status != string(domain.StatusDeleted) {
		t.Fatalf("delete returned status %q", got.Atom.Status)
	}
	afterDelete := runCLI("--home", home, "--json", "list")
	if afterDelete.code != 0 {
		t.Fatalf("list after delete exit = %d, stderr = %s", afterDelete.code, afterDelete.stderr)
	}
	if containsAtom(decodeAs[atomListResponse](t, afterDelete.stdout).Atoms, atomID) {
		t.Fatal("deleted atom still appears in the default list")
	}
	inactiveList := runCLI("--home", home, "--json", "list", "--include-inactive")
	if inactiveList.code != 0 {
		t.Fatalf("inactive list exit = %d, stderr = %s", inactiveList.code, inactiveList.stderr)
	}
	if !containsAtom(decodeAs[atomListResponse](t, inactiveList.stdout).Atoms, atomID) {
		t.Fatal("inactive list does not include the soft-deleted atom")
	}

	// doctor
	doctorRun := runCLI("--home", home, "--json", "doctor")
	if doctorRun.code != 0 {
		t.Fatalf("doctor exit = %d, stderr = %s", doctorRun.code, doctorRun.stderr)
	}
	doctorDoc := decodeAs[doctorResponse](t, doctorRun.stdout)
	if doctorDoc.Status != "ok" || doctorDoc.Integrity != "ok" || doctorDoc.Counts["atoms"] < 1 {
		t.Fatalf("doctor document = %#v", doctorDoc)
	}
	if !strings.Contains(doctorDoc.Warning, "plaintext") || doctorDoc.EncryptionAtRest {
		t.Fatalf("doctor warning/encryption = %q/%t, want plaintext warning and false", doctorDoc.Warning, doctorDoc.EncryptionAtRest)
	}

	// import --force restores the exported snapshot
	importRun := runCLI("--home", home, "--json", "import", archive, "--force")
	if importRun.code != 0 {
		t.Fatalf("import exit = %d, stderr = %s", importRun.code, importRun.stderr)
	}
	if imported := decodeAs[importResponse](t, importRun.stdout); !imported.Imported || imported.SchemaVersion <= 0 {
		t.Fatalf("import document = %#v", imported)
	}
	restored := runCLI("--home", home, "--json", "get", atomID)
	if restored.code != 0 {
		t.Fatalf("get after import exit = %d, stderr = %s", restored.code, restored.stderr)
	}
	if got := decodeAs[atomResponse](t, restored.stdout); got.Atom.Status != string(domain.StatusActive) {
		t.Fatalf("imported atom status = %q, want active", got.Atom.Status)
	}

	reextractRun := runCLI("--home", home, "--json", "reextract", "--source", addDoc.SourceEventID)
	if reextractRun.code == 0 {
		t.Fatalf("reextract succeeded without a daemon: %s", reextractRun.stdout)
	}
	if reextractErr := decodeAs[errorEnvelope](t, reextractRun.stderr); reextractErr.Error.Code != "daemon_required" {
		t.Fatalf("reextract error = %#v", reextractErr.Error)
	}

	// prune soft-expires a due atom but keeps every event
	pruneID := insertExpiredTestAtom(t, filepath.Join(home, databaseName))
	beforeEvents := listEventSeqs(t, filepath.Join(home, databaseName))
	pruneRun := runCLI("--home", home, "--json", "prune")
	if pruneRun.code != 0 {
		t.Fatalf("prune exit = %d, stderr = %s", pruneRun.code, pruneRun.stderr)
	}
	pruneDoc := decodeAs[pruneResponse](t, pruneRun.stdout)
	if pruneDoc.Expired != 1 || !containsString(pruneDoc.Atoms, pruneID) {
		t.Fatalf("prune document = %#v", pruneDoc)
	}
	afterStore, err := store.Open(filepath.Join(home, databaseName))
	if err != nil {
		t.Fatalf("reopen store after prune: %v", err)
	}
	prunedAtom, err := afterStore.GetAtom(context.Background(), pruneID)
	if err != nil {
		t.Fatalf("GetAtom after prune: %v", err)
	}
	if prunedAtom.Status != domain.StatusExpired {
		t.Fatalf("pruned atom status = %q, want expired", prunedAtom.Status)
	}
	if _, err := afterStore.GetSourceEvent(context.Background(), addDoc.SourceEventID); err != nil {
		t.Fatalf("source event removed by prune: %v", err)
	}
	afterEvents, err := afterStore.ListEvents(context.Background(), store.EventFilter{})
	if err != nil {
		t.Fatalf("ListEvents after prune: %v", err)
	}
	_ = afterStore.Close()
	for seq := range beforeEvents {
		if !containsInt64(eventSeqs(afterEvents), seq) {
			t.Fatalf("prune removed memory event %d", seq)
		}
	}

	// daemon status on an untouched home
	freshHome := filepath.Join(t.TempDir(), "fresh")
	statusRun := runCLI("--home", freshHome, "--json", "daemon", "status")
	if statusRun.code != 0 {
		t.Fatalf("status exit = %d, stderr = %s", statusRun.code, statusRun.stderr)
	}
	statusDoc := decodeAs[daemonStatusResponse](t, statusRun.stdout)
	if statusDoc.Running || statusDoc.Initialized || statusDoc.PID != 0 {
		t.Fatalf("fresh status = %#v", statusDoc)
	}

	// daemon stop when down is a non-zero, actionable error
	stopRun := runCLI("--home", freshHome, "daemon", "stop", "--json")
	if stopRun.code == 0 {
		t.Fatal("daemon stop succeeded while down")
	}
	stopErr := decodeAs[errorEnvelope](t, stopRun.stderr)
	if stopErr.Error.Code != "not_running" || !strings.Contains(stopErr.Error.Message, "zmem daemon start") {
		t.Fatalf("stop error = %#v", stopErr.Error)
	}

	t.Run("daemon-aware search uses HTTP", func(t *testing.T) {
		serverHome := filepath.Join(t.TempDir(), "server-home")
		if err := os.MkdirAll(serverHome, 0o700); err != nil {
			t.Fatalf("MkdirAll: %v", err)
		}
		token := "cli-proof-token-3f9c"
		otherStore := seedHTTPProofStore(t, token)
		server, err := daemon.New(otherStore, daemon.Config{Tokens: map[string]string{defaultAgent: token}})
		if err != nil {
			t.Fatalf("daemon.New: %v", err)
		}
		ts := httptest.NewServer(server.Handler())
		t.Cleanup(func() { _ = server.Close() })
		t.Cleanup(ts.Close)

		cfg := daemon.RuntimeConfig{
			Version: 1,
			Addr:    strings.TrimPrefix(ts.URL, "http://"),
			Agents:  map[string]string{defaultAgent: token},
		}
		raw, err := json.Marshal(cfg)
		if err != nil {
			t.Fatalf("marshal runtime: %v", err)
		}
		if err := os.WriteFile(filepath.Join(serverHome, runtimeFileName), raw, 0o600); err != nil {
			t.Fatalf("write runtime: %v", err)
		}
		if _, err := os.Stat(filepath.Join(serverHome, databaseName)); !os.IsNotExist(err) {
			t.Fatalf("proof home unexpectedly has a database: %v", err)
		}

		proofRun := runCLI("--home", serverHome, "--json", "search", "cobalt")
		if proofRun.code != 0 {
			t.Fatalf("HTTP search exit = %d, stderr = %s", proofRun.code, proofRun.stderr)
		}
		proofDoc := decodeAs[searchResponse](t, proofRun.stdout)
		if !containsHit(proofDoc.Hits, "server-atom-1") {
			t.Fatalf("HTTP search hits = %#v", proofDoc.Hits)
		}
	})
}

func TestCLIAddVisibility(t *testing.T) {
	t.Run("direct mode", func(t *testing.T) {
		home := filepath.Join(t.TempDir(), "home")
		if initRun := runCLI("--home", home, "--json", "init"); initRun.code != 0 {
			t.Fatalf("init exit = %d, stderr = %s", initRun.code, initRun.stderr)
		}

		cfg, err := daemon.LoadRuntimeConfig(filepath.Join(home, runtimeFileName))
		if err != nil {
			t.Fatalf("LoadRuntimeConfig: %v", err)
		}
		cfg.Addr = "127.0.0.1:1"
		raw, err := json.Marshal(cfg)
		if err != nil {
			t.Fatalf("marshal runtime: %v", err)
		}
		if err := os.WriteFile(filepath.Join(home, runtimeFileName), raw, 0o600); err != nil {
			t.Fatalf("rewrite runtime: %v", err)
		}

		privateRun := runCLI("--home", home, "--json", "add",
			"Alice prefers private notes.", "--visibility", "private")
		if privateRun.code != 0 {
			t.Fatalf("private add exit = %d, stderr = %s", privateRun.code, privateRun.stderr)
		}
		privateDoc := decodeAs[addResponse](t, privateRun.stdout)
		if len(privateDoc.Atoms) != 0 || privateDoc.SourceEventID == "" {
			t.Fatalf("private direct add = %#v, want 0 atoms and a source event", privateDoc)
		}

		defaultRun := runCLI("--home", home, "--json", "add", "Alice prefers default notes.")
		if defaultRun.code != 0 {
			t.Fatalf("default add exit = %d, stderr = %s", defaultRun.code, defaultRun.stderr)
		}
		defaultDoc := decodeAs[addResponse](t, defaultRun.stdout)
		if len(defaultDoc.Atoms) != 0 || defaultDoc.SourceEventID == "" {
			t.Fatalf("default direct add = %#v, want 0 atoms and a source event", defaultDoc)
		}

		invalidRun := runCLI("--home", home, "--json", "add",
			"Alice prefers invalid notes.", "--visibility", "secret")
		if invalidRun.code != 2 {
			t.Fatalf("invalid visibility exit = %d, want 2 (stderr %s)", invalidRun.code, invalidRun.stderr)
		}
		if !strings.Contains(invalidRun.stderr, "--visibility must be one of") {
			t.Fatalf("invalid visibility stderr = %s", invalidRun.stderr)
		}
	})

	t.Run("http mode sends visibility", func(t *testing.T) {
		home := t.TempDir()
		var gotMethod, gotPath, gotAuthorization string
		var gotBody map[string]any

		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/health" {
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"status":"ok"}`)
				return
			}
			gotMethod = r.Method
			gotPath = r.URL.Path
			gotAuthorization = r.Header.Get("Authorization")
			raw, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(raw, &gotBody)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusCreated)
			_, _ = io.WriteString(w, `{"source_event_id":"event-http","created":true,`+
				`"atoms":[{"id":"atom-http","text":"hello","status":"active","kind":"note","visibility":"private"}],`+
				`"rejected":0}`)
		}))
		t.Cleanup(server.Close)

		cfg := daemon.RuntimeConfig{
			Version: 1,
			Addr:    strings.TrimPrefix(server.URL, "http://"),
			Agents:  map[string]string{defaultAgent: "token-http"},
		}
		raw, err := json.Marshal(cfg)
		if err != nil {
			t.Fatalf("marshal runtime: %v", err)
		}
		if err := os.WriteFile(filepath.Join(home, runtimeFileName), raw, 0o600); err != nil {
			t.Fatalf("write runtime: %v", err)
		}

		run := runCLI("--home", home, "--json", "add", "hello", "--visibility", "private")
		if run.code != 0 {
			t.Fatalf("HTTP add exit = %d, stderr = %s", run.code, run.stderr)
		}
		if doc := decodeAs[addResponse](t, run.stdout); len(doc.Atoms) != 1 ||
			doc.Atoms[0].Visibility != string(domain.VisibilityPrivate) {
			t.Fatalf("HTTP add atoms = %#v", doc.Atoms)
		}
		if gotMethod != http.MethodPost || gotPath != "/v1/atoms" {
			t.Fatalf("HTTP add request = %s %s, want POST /v1/atoms", gotMethod, gotPath)
		}
		if gotAuthorization != "Bearer token-http" {
			t.Fatalf("HTTP add authorization = %q", gotAuthorization)
		}
		if gotBody["content"] != "hello" || gotBody["visibility"] != "private" || gotBody["type"] != "message" {
			t.Fatalf("HTTP add body = %#v", gotBody)
		}
	})
}

func containsHit(hits []searchHitJSON, id string) bool {
	for _, hit := range hits {
		if hit.ID == id {
			return true
		}
	}
	return false
}

func containsAtom(atoms []atomJSON, id string) bool {
	for _, atom := range atoms {
		if atom.ID == id {
			return true
		}
	}
	return false
}

func containsString(values []string, want string) bool {
	for _, value := range values {
		if value == want {
			return true
		}
	}
	return false
}

func containsInt64(values []int64, want int64) bool {
	for _, value := range values {
		if value == want {
			return true
		}
	}
	return false
}

func listEventSeqs(t *testing.T, dbPath string) map[int64]struct{} {
	t.Helper()
	st, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	events, err := st.ListEvents(context.Background(), store.EventFilter{})
	if err != nil {
		_ = st.Close()
		t.Fatalf("ListEvents: %v", err)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("store.Close: %v", err)
	}
	seqs := make(map[int64]struct{}, len(events))
	for _, event := range events {
		seqs[event.Seq] = struct{}{}
	}
	return seqs
}

func eventSeqs(events []domain.MemoryEvent) []int64 {
	seqs := make([]int64, 0, len(events))
	for _, event := range events {
		seqs = append(seqs, event.Seq)
	}
	return seqs
}

// TestPruneFlags exercises the direct-mode --days/--max-atoms/--purge-after
// flags, their JSON report, and option validation.
func TestPruneFlags(t *testing.T) {
	home := filepath.Join(t.TempDir(), "home")
	if initRun := runCLI("--home", home, "init"); initRun.code != 0 {
		t.Fatalf("init exit = %d, stderr = %s", initRun.code, initRun.stderr)
	}
	// init advertises the default addr; a developer machine may already have a
	// live daemon answering /health there, which routes this direct-mode test
	// into an authenticated HTTP call whose fresh token that daemon rejects.
	// Point the home at an unbound port so prune stays in direct mode.
	runtimePath := filepath.Join(home, runtimeFileName)
	runtimeCfg, err := daemon.LoadRuntimeConfig(runtimePath)
	if err != nil {
		t.Fatalf("load runtime: %v", err)
	}
	runtimeCfg.Addr = "127.0.0.1:1"
	if err := daemon.WriteRuntimeConfig(runtimePath, runtimeCfg); err != nil {
		t.Fatalf("rewrite runtime addr: %v", err)
	}
	dbPath := filepath.Join(home, databaseName)
	now := time.Now().UTC()

	st, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	aged := []struct {
		id  string
		age time.Duration
	}{
		{"prune-flag-old-40", 40 * 24 * time.Hour},
		{"prune-flag-old-35", 35 * 24 * time.Hour},
		{"prune-flag-mid-20", 20 * 24 * time.Hour},
		{"prune-flag-new-1", 24 * time.Hour},
	}
	for _, atom := range aged {
		insertPruneFlagAtom(t, st, atom.id, "ordinary "+atom.id, now.Add(-atom.age))
	}
	insertPruneFlagAtom(t, st, "prune-flag-deleted", "SENSITIVE-TOKEN deleted content", now.Add(-40*24*time.Hour))
	if err := st.UpdateAtomStatus(context.Background(), "prune-flag-deleted", domain.StatusDeleted, defaultAgent); err != nil {
		t.Fatalf("soft delete prune fixture: %v", err)
	}
	if err := st.WithWriteTx(context.Background(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(context.Background(),
			`UPDATE memory_atoms SET updated_at = ? WHERE id = ?`,
			now.Add(-10*24*time.Hour).UnixMicro(), "prune-flag-deleted")
		return err
	}); err != nil {
		t.Fatalf("age deleted prune fixture: %v", err)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("close prune fixture store: %v", err)
	}

	run := runCLI("--home", home, "--json", "prune",
		"--days", "30", "--max-atoms", "1", "--purge-after", "5")
	if run.code != 0 {
		t.Fatalf("prune flags exit = %d, stderr = %s", run.code, run.stderr)
	}
	document := decodeAs[pruneResponse](t, run.stdout)
	if document.Expired != 3 || len(document.Atoms) != 3 {
		t.Fatalf("expired = %d atoms=%v, want 3", document.Expired, document.Atoms)
	}
	if document.Purged != 1 || len(document.PurgedAtoms) != 1 || document.PurgedAtoms[0] != "prune-flag-deleted" {
		t.Fatalf("purged = %d atoms=%v, want prune-flag-deleted", document.Purged, document.PurgedAtoms)
	}
	if !document.Vacuumed || document.VacuumError != "" {
		t.Fatalf("vacuum = (%t, %q), want (true, \"\")", document.Vacuumed, document.VacuumError)
	}
	if document.DBBytesBefore <= 0 || document.DBBytesAfter <= 0 {
		t.Fatalf("database bytes = %d -> %d, want positive sizes",
			document.DBBytesBefore, document.DBBytesAfter)
	}

	after, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("reopen store after prune: %v", err)
	}
	active, err := after.ListAtoms(context.Background(), store.AtomFilter{NamespaceID: defaultNamespace})
	if err != nil {
		t.Fatalf("ListAtoms after prune: %v", err)
	}
	purgedAtom, err := after.GetAtom(context.Background(), "prune-flag-deleted")
	if err != nil {
		t.Fatalf("GetAtom purged fixture: %v", err)
	}
	if err := after.Close(); err != nil {
		t.Fatalf("close store after prune: %v", err)
	}
	if len(active) != 1 || active[0].ID != "prune-flag-new-1" {
		t.Fatalf("active atoms after prune = %v, want only prune-flag-new-1", atomIDsOf(active))
	}
	if purgedAtom.Status != domain.StatusDeleted || strings.Contains(purgedAtom.Text, "SENSITIVE-TOKEN") {
		t.Fatalf("purged atom status=%s text=%q", purgedAtom.Status, purgedAtom.Text)
	}

	invalid := runCLI("--home", home, "prune", "--days", "0")
	if invalid.code != 2 {
		t.Fatalf("prune --days 0 exit = %d, want 2 (stderr %s)", invalid.code, invalid.stderr)
	}
}

func insertPruneFlagAtom(t *testing.T, st *store.Store, id, text string, recordedAt time.Time) {
	t.Helper()
	atom := domain.Atom{
		ID:          id,
		RootID:      id,
		Version:     1,
		NamespaceID: defaultNamespace,
		OwnerAgent:  defaultAgent,
		Visibility:  domain.VisibilityNamespace,
		Kind:        domain.KindNote,
		Text:        text,
		Claim: domain.Claim{
			Subject:    domain.EntityRef{Name: "user"},
			Predicate:  "note",
			Object:     domain.ClaimObject{Literal: text, LiteralType: domain.LiteralText},
			Qualifiers: map[string]string{},
			Polarity:   domain.PolarityPositive,
		},
		Evidence:   domain.Evidence{Span: text},
		Trust:      domain.TrustUser,
		Confidence: 0.3,
		Importance: 0.2,
		Status:     domain.StatusActive,
		RecordedAt: recordedAt.UTC(),
	}
	if _, err := st.InsertAtom(context.Background(), atom); err != nil {
		t.Fatalf("InsertAtom(%s): %v", id, err)
	}
}

func atomIDsOf(atoms []domain.Atom) []string {
	ids := make([]string, 0, len(atoms))
	for _, atom := range atoms {
		ids = append(ids, atom.ID)
	}
	return ids
}

func seedDirectAtom(t *testing.T, dbPath, id, text, sourceEventID string) string {
	t.Helper()
	st, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	now := time.Now().UTC()
	atom := domain.Atom{
		ID:          id,
		RootID:      id,
		Version:     1,
		NamespaceID: defaultNamespace,
		OwnerAgent:  defaultAgent,
		Visibility:  domain.VisibilityNamespace,
		Kind:        domain.KindPreference,
		Text:        text,
		Claim: domain.Claim{
			Subject:   domain.EntityRef{Name: "Alice"},
			Predicate: "prefers",
			Object:    domain.ClaimObject{Literal: "dark mode", LiteralType: domain.LiteralText},
			Polarity:  domain.PolarityPositive,
		},
		Evidence:   domain.Evidence{SourceEventID: sourceEventID, Span: text},
		Trust:      domain.TrustUser,
		Confidence: 0.8,
		Importance: 0.5,
		Status:     domain.StatusActive,
		RecordedAt: now,
	}
	if _, err := st.InsertAtom(context.Background(), atom); err != nil {
		_ = st.Close()
		t.Fatalf("InsertAtom: %v", err)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("store.Close: %v", err)
	}
	return id
}

func insertExpiredTestAtom(t *testing.T, dbPath string) string {
	t.Helper()
	st, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	id := "prune-atom-1"
	text := "This temporary note expires."
	now := time.Now().UTC()
	recordedAt := now.Add(-2 * time.Hour)
	expires := now.Add(-time.Hour)
	atom := domain.Atom{
		ID:          id,
		RootID:      id,
		Version:     1,
		NamespaceID: defaultNamespace,
		OwnerAgent:  defaultAgent,
		Visibility:  domain.VisibilityNamespace,
		Kind:        domain.KindNote,
		Text:        text,
		Claim: domain.Claim{
			Subject:    domain.EntityRef{Name: "user"},
			Predicate:  "note",
			Object:     domain.ClaimObject{Literal: text, LiteralType: domain.LiteralText},
			Qualifiers: map[string]string{},
			Polarity:   domain.PolarityPositive,
		},
		Evidence:   domain.Evidence{Span: text},
		Trust:      domain.TrustUser,
		Confidence: 0.3,
		Importance: 0.2,
		Status:     domain.StatusActive,
		RecordedAt: recordedAt,
		ExpiresAt:  &expires,
	}
	if _, err := st.InsertAtom(context.Background(), atom); err != nil {
		_ = st.Close()
		t.Fatalf("InsertAtom: %v", err)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("store.Close: %v", err)
	}
	return id
}

func seedHTTPProofStore(t *testing.T, token string) *store.Store {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "zmem.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	ctx := context.Background()
	if _, err := st.CreateNamespace(ctx, domain.Namespace{ID: defaultNamespace, Name: defaultNamespace}); err != nil {
		_ = st.Close()
		t.Fatalf("CreateNamespace: %v", err)
	}
	hash := sha256.Sum256([]byte(token))
	if _, err := st.CreateAgent(ctx, domain.Agent{
		ID:          defaultAgent,
		NamespaceID: defaultNamespace,
		Name:        defaultAgent,
		TokenHash:   hex.EncodeToString(hash[:]),
	}); err != nil {
		_ = st.Close()
		t.Fatalf("CreateAgent: %v", err)
	}
	text := "Server side cobalt lantern."
	atom := domain.Atom{
		ID:          "server-atom-1",
		RootID:      "server-atom-1",
		Version:     1,
		NamespaceID: defaultNamespace,
		OwnerAgent:  defaultAgent,
		Visibility:  domain.VisibilityNamespace,
		Kind:        domain.KindNote,
		Text:        text,
		Claim: domain.Claim{
			Subject:    domain.EntityRef{Name: "user"},
			Predicate:  "note",
			Object:     domain.ClaimObject{Literal: text, LiteralType: domain.LiteralText},
			Qualifiers: map[string]string{},
			Polarity:   domain.PolarityPositive,
		},
		Evidence:   domain.Evidence{Span: text},
		Trust:      domain.TrustUser,
		Confidence: 0.3,
		Importance: 0.2,
		Status:     domain.StatusActive,
		RecordedAt: time.Now().UTC(),
	}
	if _, err := st.InsertAtom(ctx, atom); err != nil {
		_ = st.Close()
		t.Fatalf("InsertAtom: %v", err)
	}
	return st
}
