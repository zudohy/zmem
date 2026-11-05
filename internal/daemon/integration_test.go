package daemon

import (
	"bufio"
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"memory-core/internal/domain"
	"memory-core/internal/store"
)

// Integration test environment. TestDaemonProcess is the child process that
// hosts a real listener; the parent only ever reaches a daemon through this
// helper, so every subtest exercises the real process boundary.
const (
	integrationHelperEnv     = "MEM_DAEMON_HELPER"
	integrationHelperHomeEnv = "MEM_DAEMON_HOME"

	integrationNamespace  = "default"
	integrationAdminAgent = "main"
	integrationAdminToken = "integration-admin-token-4f1c2b7d"
	integrationTokenB     = "integration-agent-b-token-9a8e6c30"
	integrationTokenC     = "integration-agent-c-token-1d2e3f40"

	integrationReadyPrefix = "READY "

	integrationReadyTimeout   = 30 * time.Second
	integrationProcessTimeout = 20 * time.Second
	integrationHTTPTimeout    = 30 * time.Second
)

// TestDaemonProcess is not a unit test. It is the child half of TestIntegration:
// when MEM_DAEMON_HELPER=1 it opens the store named by MEM_DAEMON_HOME, builds a
// real daemon, binds an ephemeral loopback port, prints one READY line, and
// serves until it is force-killed. Without the environment variable it returns
// immediately so an ordinary package test run never serves anything.
func TestDaemonProcess(t *testing.T) {
	if os.Getenv(integrationHelperEnv) != "1" {
		return
	}
	if err := runDaemonHelper(); err != nil {
		fmt.Fprintf(os.Stderr, "daemon-helper: %s\n", classifyHelperFailure(err))
		os.Exit(1)
	}
}

// runDaemonHelper is the child process body. Failures stay short and classified
// because the parent asserts on stderr instead of parsing a stack trace.
func runDaemonHelper() error {
	home := strings.TrimSpace(os.Getenv(integrationHelperHomeEnv))
	if home == "" {
		return errors.New("MEM_DAEMON_HOME is empty")
	}

	st, err := store.Open(filepath.Join(home, "memory.db"))
	if err != nil {
		return err
	}
	server, err := New(st, Config{RuntimePath: filepath.Join(home, "runtime.json")})
	if err != nil {
		_ = st.Close()
		return err
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		_ = server.Close()
		return err
	}

	fmt.Printf("%s%s\n", integrationReadyPrefix, listener.Addr().String())

	httpServer := &http.Server{
		Handler:           server.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
	}
	serveErr := httpServer.Serve(listener)
	_ = server.Close()
	if errors.Is(serveErr, http.ErrServerClosed) {
		return nil
	}
	return serveErr
}

// classifyHelperFailure maps startup errors to short, stable classes. It never
// carries SQL text, driver details, or token material.
func classifyHelperFailure(err error) string {
	switch {
	case errors.Is(err, store.ErrCorruptDatabase):
		return "store_corrupt: database is corrupt or unreadable"
	case errors.Is(err, store.ErrSchemaTooNew):
		return "store_schema_too_new: database schema is newer than this binary"
	case errors.Is(err, store.ErrDatabaseBusy):
		return "store_busy: database is locked by another writer"
	case errors.Is(err, store.ErrEmptyDatabasePath):
		return "store_path: database path is empty"
	default:
		return "startup_failed: " + err.Error()
	}
}

// TestIntegration drives real daemon subprocesses over loopback HTTP:
//
//   - five independent clients write and read concurrently with no SQLite lock
//     errors and a gapless memory_events sequence;
//   - a force-killed daemon restarts on the same home with durable atoms,
//     source events, and sequence state, including a crash during a write;
//   - an external write transaction makes the daemon answer 503 busy instead of
//     leaking a raw SQLite error, then succeed once the lock is released;
//   - corrupt databases and newer-than-binary schemas fail the child process
//     quickly with classified stderr;
//   - token rotation takes effect without restarting the daemon and never
//     exposes a stored token hash.
func TestIntegration(t *testing.T) {
	t.Run("five concurrent clients", testIntegrationConcurrentClients)
	t.Run("restart recovery", testIntegrationRestartRecovery)
	t.Run("lock contention", testIntegrationLockContention)
	t.Run("corrupt database", testIntegrationCorruptDatabase)
	t.Run("failed migration", testIntegrationFailedMigration)
	t.Run("token rotation", testIntegrationTokenRotation)
}

// ---------- child process management ----------

// runningDaemon owns one force-killable daemon subprocess. cmd.Wait runs in a
// goroutine for the lifetime of the child, so Kill followed by waiting on done
// is the Wait half of the force-kill sequence.
type runningDaemon struct {
	t       *testing.T
	cmd     *exec.Cmd
	stderr  *lockedBuffer
	addr    string
	done    chan struct{}
	waitErr error
}

// startDaemon spawns the current test binary as TestDaemonProcess with an
// ephemeral loopback port and waits for its READY line. The child is always
// killed and reaped by a cleanup, even when a later assertion fails.
func startDaemon(t *testing.T, home string) *runningDaemon {
	t.Helper()

	executable, err := os.Executable()
	if err != nil {
		t.Fatalf("locate test executable: %v", err)
	}
	cmd := exec.Command(executable, "-test.run=TestDaemonProcess")
	cmd.Env = append(os.Environ(),
		integrationHelperEnv+"=1",
		integrationHelperHomeEnv+"="+home,
	)
	stderr := &lockedBuffer{}
	cmd.Stderr = stderr
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatalf("daemon stdout pipe: %v", err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatalf("start daemon helper: %v", err)
	}

	d := &runningDaemon{
		t:      t,
		cmd:    cmd,
		stderr: stderr,
		done:   make(chan struct{}),
	}
	go func() {
		d.waitErr = cmd.Wait()
		close(d.done)
	}()
	t.Cleanup(d.stop)

	ready := make(chan string, 1)
	readErr := make(chan error, 1)
	go func() {
		sentReady := false
		scanner := bufio.NewScanner(stdout)
		for scanner.Scan() {
			line := strings.TrimSpace(scanner.Text())
			if sentReady {
				continue
			}
			if addr, ok := strings.CutPrefix(line, integrationReadyPrefix); ok {
				sentReady = true
				ready <- addr
			}
		}
		if sentReady {
			return
		}
		if err := scanner.Err(); err != nil {
			readErr <- err
			return
		}
		readErr <- io.ErrUnexpectedEOF
	}()

	select {
	case addr := <-ready:
		d.addr = addr
	case err := <-readErr:
		d.stop()
		t.Fatalf("daemon exited before READY: %v (stderr %q)", err, stderr.String())
	case <-d.done:
		t.Fatalf("daemon exited before READY: %v (stderr %q)", d.waitErr, stderr.String())
	case <-time.After(integrationReadyTimeout):
		d.stop()
		t.Fatalf("daemon did not report READY within %s (stderr %q)", integrationReadyTimeout, stderr.String())
	}
	return d
}

// baseURL returns the loopback URL of the running daemon.
func (d *runningDaemon) baseURL() string {
	return "http://" + d.addr
}

// forceKill terminates the child with Process.Kill (TerminateProcess on Windows)
// and waits for cmd.Wait to observe the exit. An already-exited process is not
// an error: the kill target simply no longer exists.
func (d *runningDaemon) forceKill() {
	d.t.Helper()
	select {
	case <-d.done:
		return
	default:
	}
	if d.cmd.Process != nil {
		_ = d.cmd.Process.Kill()
	}
	select {
	case <-d.done:
	case <-time.After(integrationProcessTimeout):
		d.t.Fatalf("daemon did not exit within %s after force kill", integrationProcessTimeout)
	}
}

// stop is the cleanup path: kill a live child and always reap it.
func (d *runningDaemon) stop() {
	if d == nil {
		return
	}
	select {
	case <-d.done:
		return
	default:
	}
	if d.cmd.Process != nil {
		_ = d.cmd.Process.Kill()
	}
	select {
	case <-d.done:
	case <-time.After(integrationProcessTimeout):
		d.t.Errorf("daemon process did not exit within %s after cleanup kill", integrationProcessTimeout)
	}
}

// lockedBuffer is an io.Writer safe to read while the child is still flushing
// stderr. It keeps the test free of data races on a bytes.Buffer.
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// helperResult is the complete observable outcome of a short-lived helper run.
type helperResult struct {
	code     int
	stdout   string
	stderr   string
	timedOut bool
	err      error
}

// runHelperToExit starts a helper that is expected to fail before serving and
// waits for its exit. A deadline guarantees a corrupt database or bad migration
// can never hang the test.
func runHelperToExit(t *testing.T, home string) helperResult {
	t.Helper()

	ctx, cancel := context.WithTimeout(context.Background(), integrationReadyTimeout)
	defer cancel()

	executable, err := os.Executable()
	if err != nil {
		t.Fatalf("locate test executable: %v", err)
	}
	cmd := exec.CommandContext(ctx, executable, "-test.run=TestDaemonProcess")
	cmd.Env = append(os.Environ(),
		integrationHelperEnv+"=1",
		integrationHelperHomeEnv+"="+home,
	)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	err = cmd.Run()
	result := helperResult{
		stdout:   stdout.String(),
		stderr:   stderr.String(),
		timedOut: errors.Is(ctx.Err(), context.DeadlineExceeded),
		err:      err,
	}
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			result.code = exitErr.ExitCode()
		} else {
			result.code = -1
		}
	}
	return result
}

// ---------- fixtures ----------

// seedHome creates a home directory with the default namespace, the main agent,
// and a runtime.json token map, matching the layout mem init produces.
func seedHome(t *testing.T) string {
	t.Helper()

	home := t.TempDir()
	ctx := context.Background()
	st, err := store.Open(filepath.Join(home, "memory.db"))
	if err != nil {
		t.Fatalf("open seed store: %v", err)
	}
	if _, err := st.CreateNamespace(ctx, domain.Namespace{
		ID:   integrationNamespace,
		Name: integrationNamespace,
	}); err != nil {
		_ = st.Close()
		t.Fatalf("seed namespace: %v", err)
	}
	if _, err := st.CreateAgent(ctx, domain.Agent{
		ID:          integrationAdminAgent,
		NamespaceID: integrationNamespace,
		Name:        integrationAdminAgent,
		TokenHash:   tokenHash(integrationAdminToken),
	}); err != nil {
		_ = st.Close()
		t.Fatalf("seed admin agent: %v", err)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("close seed store: %v", err)
	}

	writeRuntimeFile(t, home, map[string]string{
		integrationAdminAgent: integrationAdminToken,
	})
	return home
}

// writeRuntimeFile writes the helper's runtime.json token map.
func writeRuntimeFile(t *testing.T, home string, agents map[string]string) {
	t.Helper()

	data, err := json.Marshal(RuntimeConfig{
		Version: 1,
		Addr:    "127.0.0.1:0",
		Agents:  agents,
	})
	if err != nil {
		t.Fatalf("marshal runtime config: %v", err)
	}
	if err := os.WriteFile(filepath.Join(home, "runtime.json"), data, 0o600); err != nil {
		t.Fatalf("write runtime.json: %v", err)
	}
}

// ---------- HTTP helpers ----------

// integrationRequest performs one request without touching *testing.T so it is
// safe inside goroutines.
func integrationRequest(ctx context.Context, client *http.Client, method, target, token string, payload any) (int, []byte, error) {
	var body io.Reader
	if payload != nil {
		encoded, err := json.Marshal(payload)
		if err != nil {
			return 0, nil, err
		}
		body = bytes.NewReader(encoded)
	}
	request, err := http.NewRequestWithContext(ctx, method, target, body)
	if err != nil {
		return 0, nil, err
	}
	if token != "" {
		request.Header.Set("Authorization", "Bearer "+token)
	}
	if payload != nil {
		request.Header.Set("Content-Type", "application/json")
	}
	response, err := client.Do(request)
	if err != nil {
		return 0, nil, err
	}
	defer func() { _ = response.Body.Close() }()
	data, err := io.ReadAll(response.Body)
	if err != nil {
		return response.StatusCode, nil, err
	}
	return response.StatusCode, data, nil
}

// mustRequest performs a request and fails the test on a transport error.
func mustRequest(t *testing.T, client *http.Client, method, target, token string, payload any) (int, []byte) {
	t.Helper()
	status, body, err := integrationRequest(context.Background(), client, method, target, token, payload)
	if err != nil {
		t.Fatalf("%s %s: %v", method, target, err)
	}
	return status, body
}

// decodeIntegrationBody decodes a JSON response body and fails the test with the
// raw body when it is malformed.
func decodeIntegrationBody[T any](t *testing.T, body []byte) T {
	t.Helper()
	var value T
	if err := json.Unmarshal(body, &value); err != nil {
		t.Fatalf("decode response %q: %v", body, err)
	}
	return value
}

// waitForStatus is a bounded status wait. It is used only to observe listener
// readiness; the timer between attempts is a retry interval, not a fixed sleep.
func waitForStatus(t *testing.T, client *http.Client, target string, want int, timeout time.Duration) {
	t.Helper()

	deadline := time.Now().Add(timeout)
	var (
		lastStatus int
		lastBody   []byte
		lastErr    error
	)
	for {
		status, body, err := integrationRequest(context.Background(), client, http.MethodGet, target, "", nil)
		if err == nil && status == want {
			return
		}
		lastStatus, lastBody, lastErr = status, body, err
		if time.Now().After(deadline) {
			t.Fatalf("GET %s did not reach status %d within %s (last status %d, error %v, body %q)",
				target, want, timeout, lastStatus, lastErr, lastBody)
		}
		timer := time.NewTimer(20 * time.Millisecond)
		<-timer.C
	}
}

// assertNoSQLiteLockText rejects any response that leaks driver lock wording.
func assertNoSQLiteLockText(t *testing.T, label string, body []byte) {
	t.Helper()
	lowered := strings.ToLower(string(body))
	for _, banned := range []string{"database is locked", "database table is locked", "sqlite_busy", "sqlite_locked"} {
		if strings.Contains(lowered, banned) {
			t.Fatalf("%s leaked SQLite lock text %q: %s", label, banned, body)
		}
	}
}

// assertNoTokenHash rejects any response carrying a stored token hash.
func assertNoTokenHash(t *testing.T, label string, body []byte, tokens ...string) {
	t.Helper()
	text := string(body)
	for _, token := range tokens {
		if strings.Contains(text, tokenHash(token)) {
			t.Fatalf("%s exposed the token hash for %q: %s", label, token, body)
		}
	}
}

// countDatabaseRows runs one read-only query against the database file. It is
// used after the daemon is dead to inspect commit-or-rollback outcomes.
func countDatabaseRows(t *testing.T, dbPath, query string, args ...any) int64 {
	t.Helper()

	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("open %s for inspection: %v", dbPath, err)
	}
	defer func() { _ = db.Close() }()

	var count int64
	if err := db.QueryRow(query, args...).Scan(&count); err != nil {
		t.Fatalf("inspect %s: %v", dbPath, err)
	}
	return count
}

// ---------- response shapes ----------

type integrationEventResponse struct {
	Event struct {
		ID          string `json:"id"`
		NamespaceID string `json:"namespace_id"`
		AgentID     string `json:"agent_id"`
	} `json:"event"`
}

type integrationMemoryEvent struct {
	Seq         int64  `json:"seq"`
	AtomID      string `json:"atom_id"`
	NamespaceID string `json:"namespace_id"`
	ActorAgent  string `json:"actor_agent"`
}

type integrationEventsResponse struct {
	Events []integrationMemoryEvent `json:"events"`
}

type integrationAtomSummary struct {
	ID     string `json:"id"`
	Text   string `json:"text"`
	Status string `json:"status"`
}

type integrationAtomCreateResponse struct {
	SourceEventID string                   `json:"source_event_id"`
	Created       bool                     `json:"created"`
	Atoms         []integrationAtomSummary `json:"atoms"`
}

type integrationAtomsResponse struct {
	Atoms []integrationAtomSummary `json:"atoms"`
}

type integrationDoctorResponse struct {
	Status    string `json:"status"`
	Integrity string `json:"integrity"`
}

type integrationAPIError struct {
	Error struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

type integrationAgentEnvelope struct {
	Agent struct {
		ID          string `json:"id"`
		NamespaceID string `json:"namespace_id"`
		Name        string `json:"name"`
	} `json:"agent"`
	Token string `json:"token"`
}

// ---------- subtests ----------

// testIntegrationConcurrentClients proves five independent HTTP clients can
// write through the single writer and read back without SQLite lock errors or a
// broken memory_events sequence.
func testIntegrationConcurrentClients(t *testing.T) {
	home := seedHome(t)
	d := startDaemon(t, home)

	host, _, err := net.SplitHostPort(d.addr)
	if err != nil {
		t.Fatalf("READY address %q: %v", d.addr, err)
	}
	if host != "127.0.0.1" {
		t.Fatalf("daemon bound %q, want loopback 127.0.0.1", host)
	}

	const clients = 5
	results := make([]concurrentClientResult, clients)
	var wg sync.WaitGroup
	for i := 0; i < clients; i++ {
		i := i
		wg.Add(1)
		go func() {
			defer wg.Done()
			client := &http.Client{Timeout: integrationHTTPTimeout}

			// Each client has its own idempotency keys, so every event and atom
			// is a genuine write rather than an idempotent replay.
			eventStatus, eventBody, eventErr := integrationRequest(context.Background(), client,
				http.MethodPost, d.baseURL()+"/v1/events", integrationAdminToken, map[string]any{
					"content":         fmt.Sprintf("Client %d recorded a concurrent source event.", i),
					"type":            "message",
					"idempotency_key": fmt.Sprintf("concurrent-event-%d", i),
				})
			atomStatus, atomBody, atomErr := integrationRequest(context.Background(), client,
				http.MethodPost, d.baseURL()+"/v1/atoms", integrationAdminToken, map[string]any{
					"content":         fmt.Sprintf("I need to buy %d monitors tomorrow", i+10),
					"idempotency_key": fmt.Sprintf("concurrent-atom-%d", i),
				})
			readStatus, readBody, readErr := integrationRequest(context.Background(), client,
				http.MethodGet, d.baseURL()+"/v1/events?limit=1000", integrationAdminToken, nil)

			results[i] = concurrentClientResult{
				eventStatus: eventStatus,
				eventBody:   eventBody,
				eventErr:    eventErr,
				atomStatus:  atomStatus,
				atomBody:    atomBody,
				atomErr:     atomErr,
				readStatus:  readStatus,
				readBody:    readBody,
				readErr:     readErr,
			}
		}()
	}
	wg.Wait()

	for i, result := range results {
		if result.eventErr != nil {
			t.Fatalf("client %d POST /v1/events: %v", i, result.eventErr)
		}
		if result.atomErr != nil {
			t.Fatalf("client %d POST /v1/atoms: %v", i, result.atomErr)
		}
		if result.readErr != nil {
			t.Fatalf("client %d GET /v1/events: %v", i, result.readErr)
		}
		if result.eventStatus != http.StatusCreated {
			t.Fatalf("client %d POST /v1/events status = %d, want 201 (body %s)", i, result.eventStatus, result.eventBody)
		}
		if result.atomStatus != http.StatusCreated {
			t.Fatalf("client %d POST /v1/atoms status = %d, want 201 (body %s)", i, result.atomStatus, result.atomBody)
		}
		if result.readStatus != http.StatusOK {
			t.Fatalf("client %d GET /v1/events status = %d, want 200 (body %s)", i, result.readStatus, result.readBody)
		}
		assertNoSQLiteLockText(t, fmt.Sprintf("client %d event write", i), result.eventBody)
		assertNoSQLiteLockText(t, fmt.Sprintf("client %d atom write", i), result.atomBody)
		assertNoSQLiteLockText(t, fmt.Sprintf("client %d event read", i), result.readBody)
	}

	// One final read after every goroutine joined sees the complete sequence.
	status, body := mustRequest(t, &http.Client{Timeout: integrationHTTPTimeout},
		http.MethodGet, d.baseURL()+"/v1/events?limit=1000", integrationAdminToken, nil)
	if status != http.StatusOK {
		t.Fatalf("GET /v1/events status = %d, want 200 (body %s)", status, body)
	}
	events := decodeIntegrationBody[integrationEventsResponse](t, body).Events
	if len(events) < clients {
		t.Fatalf("memory_events rows = %d, want at least %d", len(events), clients)
	}

	seqs := make([]int64, 0, len(events))
	seen := make(map[int64]bool, len(events))
	for _, event := range events {
		if seen[event.Seq] {
			t.Fatalf("memory_events contains duplicate seq %d: %#v", event.Seq, events)
		}
		seen[event.Seq] = true
		seqs = append(seqs, event.Seq)
	}
	sort.Slice(seqs, func(i, j int) bool { return seqs[i] < seqs[j] })
	for i := 1; i < len(seqs); i++ {
		if seqs[i] <= seqs[i-1] {
			t.Fatalf("memory_events seqs are not strictly increasing: %v", seqs)
		}
	}
	for i, seq := range seqs {
		if seq != int64(i+1) {
			t.Fatalf("memory_events seqs have a gap: %v", seqs)
		}
	}
}

type concurrentClientResult struct {
	eventStatus int
	eventBody   []byte
	eventErr    error
	atomStatus  int
	atomBody    []byte
	atomErr     error
	readStatus  int
	readBody    []byte
	readErr     error
}

// testIntegrationRestartRecovery force-kills a daemon, verifies the on-disk
// database is internally consistent, restarts on a new ephemeral loopback port
// with the same home, and proves prior state survived the crash.
func testIntegrationRestartRecovery(t *testing.T) {
	home := seedHome(t)
	d := startDaemon(t, home)
	client := &http.Client{Timeout: integrationHTTPTimeout}
	base := d.baseURL()

	// Durable atom.
	status, body := mustRequest(t, client, http.MethodPost, base+"/v1/atoms", integrationAdminToken, map[string]any{
		"content":         "I need to submit the quarterly report",
		"idempotency_key": "restart-atom",
	})
	if status != http.StatusCreated {
		t.Fatalf("POST /v1/atoms status = %d, want 201 (body %s)", status, body)
	}
	created := decodeIntegrationBody[integrationAtomCreateResponse](t, body)
	if len(created.Atoms) != 1 || created.Atoms[0].ID == "" {
		t.Fatalf("created atoms = %#v, want exactly one atom", created.Atoms)
	}
	durableAtomID := created.Atoms[0].ID

	// Durable source event.
	status, body = mustRequest(t, client, http.MethodPost, base+"/v1/events", integrationAdminToken, map[string]any{
		"content":         "Restart recovery keeps this source event",
		"idempotency_key": "restart-event",
	})
	if status != http.StatusCreated {
		t.Fatalf("POST /v1/events status = %d, want 201 (body %s)", status, body)
	}
	durableEventID := decodeIntegrationBody[integrationEventResponse](t, body).Event.ID
	if durableEventID == "" {
		t.Fatal("durable source event id is empty")
	}

	// Record the exact sequence state before the crash.
	status, body = mustRequest(t, client, http.MethodGet, base+"/v1/events?limit=1000", integrationAdminToken, nil)
	if status != http.StatusOK {
		t.Fatalf("GET /v1/events before crash status = %d, want 200 (body %s)", status, body)
	}
	before := make(map[int64]bool)
	for _, event := range decodeIntegrationBody[integrationEventsResponse](t, body).Events {
		before[event.Seq] = true
	}

	// Start one more write and force-kill it once the request has reached the
	// wire. The request may commit or roll back, but it must not leave a partial
	// row or sequence gap.
	inflightContent := "I need to review the inflight restart notes"
	inflightWritten := make(chan struct{})
	inflightDone := make(chan error, 1)
	go func() {
		trace := &httptrace.ClientTrace{
			WroteRequest: func(httptrace.WroteRequestInfo) { close(inflightWritten) },
		}
		ctx := httptrace.WithClientTrace(context.Background(), trace)
		_, _, err := integrationRequest(ctx, &http.Client{Timeout: 5 * time.Second},
			http.MethodPost, base+"/v1/atoms", integrationAdminToken, map[string]any{
				"content":         inflightContent,
				"idempotency_key": "restart-inflight",
			})
		inflightDone <- err
	}()
	select {
	case <-inflightWritten:
	case <-inflightDone:
		// The request completed before its write trace was observed; the crash
		// consistency check below still covers the commit-or-rollback outcome.
	}
	d.forceKill()

	select {
	case <-inflightDone:
	case <-time.After(integrationProcessTimeout):
		t.Fatal("in-flight request did not finish after the daemon was force-killed")
	}

	// Inspect the database directly before restarting: SQLite must roll back any
	// interrupted transaction and Replay must find a gapless event log.
	verifyRecoveredDatabase(t, home, durableAtomID, durableEventID, inflightContent)

	// Restart on a fresh ephemeral loopback listener with the same home.
	restarted := startDaemon(t, home)
	restartedClient := &http.Client{Timeout: integrationHTTPTimeout}
	waitForStatus(t, restartedClient, restarted.baseURL()+"/health", http.StatusOK, integrationReadyTimeout)

	status, body = mustRequest(t, restartedClient, http.MethodGet,
		restarted.baseURL()+"/v1/atoms?include_inactive=true&limit=100", integrationAdminToken, nil)
	if status != http.StatusOK {
		t.Fatalf("GET /v1/atoms after restart status = %d, want 200 (body %s)", status, body)
	}
	foundDurableAtom := false
	inflightAtoms := 0
	for _, atom := range decodeIntegrationBody[integrationAtomsResponse](t, body).Atoms {
		if atom.ID == durableAtomID {
			foundDurableAtom = true
		}
		if atom.Text == inflightContent {
			inflightAtoms++
		}
	}
	if !foundDurableAtom {
		t.Fatalf("durable atom %q is missing after restart", durableAtomID)
	}
	if inflightAtoms > 1 {
		t.Fatalf("in-flight atom exists %d times after restart, want at most one", inflightAtoms)
	}

	status, body = mustRequest(t, restartedClient, http.MethodGet, restarted.baseURL()+"/v1/doctor", integrationAdminToken, nil)
	if status != http.StatusOK {
		t.Fatalf("GET /v1/doctor after restart status = %d, want 200 (body %s)", status, body)
	}
	doctor := decodeIntegrationBody[integrationDoctorResponse](t, body)
	if doctor.Status != "ok" || doctor.Integrity != "ok" {
		t.Fatalf("doctor after restart = %#v, want status/integrity ok", doctor)
	}

	status, body = mustRequest(t, restartedClient, http.MethodGet,
		restarted.baseURL()+"/v1/events?limit=1000", integrationAdminToken, nil)
	if status != http.StatusOK {
		t.Fatalf("GET /v1/events after restart status = %d, want 200 (body %s)", status, body)
	}
	after := make(map[int64]bool)
	for _, event := range decodeIntegrationBody[integrationEventsResponse](t, body).Events {
		after[event.Seq] = true
	}
	for seq := range before {
		if !after[seq] {
			t.Fatalf("memory_events seq %d from before the crash is missing after restart", seq)
		}
	}
}

// verifyRecoveredDatabase opens the database while the daemon is dead, proves
// integrity and event-log continuity, and checks the crash-write invariant: the
// in-flight source event and atom are each fully present zero or one time.
func verifyRecoveredDatabase(t *testing.T, home, durableAtomID, durableEventID, inflightContent string) {
	t.Helper()

	ctx := context.Background()
	dbPath := filepath.Join(home, "memory.db")
	st, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("reopen store after force kill: %v", err)
	}
	defer func() {
		if err := st.Close(); err != nil {
			t.Errorf("close recovered store: %v", err)
		}
	}()

	if err := st.IntegrityCheck(ctx); err != nil {
		t.Fatalf("integrity check after force kill: %v", err)
	}
	snapshot, err := st.Replay(ctx, nil)
	if err != nil {
		t.Fatalf("event replay after force kill: %v", err)
	}
	if _, err := st.GetAtom(ctx, durableAtomID); err != nil {
		t.Fatalf("durable atom %q missing after force kill: %v", durableAtomID, err)
	}
	if _, err := st.GetSourceEvent(ctx, durableEventID); err != nil {
		t.Fatalf("durable source event %q missing after force kill: %v", durableEventID, err)
	}

	// A unique (namespace, idempotency_key) row means the interrupted write is
	// either fully committed or absent, never duplicated.
	inflightSources := countDatabaseRows(t, dbPath,
		`SELECT COUNT(*) FROM source_events WHERE namespace_id = ? AND idempotency_key = ?`,
		integrationNamespace, "restart-inflight")
	if inflightSources > 1 {
		t.Fatalf("in-flight source event rows = %d, want at most one", inflightSources)
	}

	atoms, err := st.ListAtoms(ctx, store.AtomFilter{IncludeInactive: true})
	if err != nil {
		t.Fatalf("list atoms after force kill: %v", err)
	}
	inflightAtomID := ""
	inflightAtoms := 0
	for _, atom := range atoms {
		if atom.Text == inflightContent {
			inflightAtomID = atom.ID
			inflightAtoms++
		}
	}
	if inflightAtoms > 1 {
		t.Fatalf("in-flight atom rows = %d, want at most one", inflightAtoms)
	}
	if inflightAtoms == 1 {
		events, err := st.ListEvents(ctx, store.EventFilter{})
		if err != nil {
			t.Fatalf("list events after force kill: %v", err)
		}
		hasCreatedEvent := false
		for _, event := range events {
			if event.AtomID == inflightAtomID && event.Type == domain.MemoryEventCreated {
				hasCreatedEvent = true
				break
			}
		}
		if !hasCreatedEvent {
			t.Fatalf("in-flight atom %q exists without a created event", inflightAtomID)
		}
	}

	t.Logf("recovered database: through_seq=%d atoms=%d inflight_source_events=%d inflight_atoms=%d",
		snapshot.ThroughSeq, len(atoms), inflightSources, inflightAtoms)
}

// testIntegrationLockContention holds a write transaction in the parent process
// so the daemon's writer hits SQLite's busy timeout. The API must answer 503
// busy with sanitized text, and the next write must succeed after release.
func testIntegrationLockContention(t *testing.T) {
	home := seedHome(t)
	d := startDaemon(t, home)
	base := d.baseURL()
	ctx := context.Background()

	parent, err := store.Open(filepath.Join(home, "memory.db"))
	if err != nil {
		t.Fatalf("open parent store: %v", err)
	}
	t.Cleanup(func() { _ = parent.Close() })

	lockHeld := make(chan struct{})
	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseLock := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(releaseLock)

	lockErr := make(chan error, 1)
	go func() {
		lockErr <- parent.WithWriteTx(ctx, func(*sql.Tx) error {
			close(lockHeld)
			<-release
			return nil
		})
	}()
	<-lockHeld

	status, body, err := integrationRequest(ctx, &http.Client{Timeout: integrationHTTPTimeout},
		http.MethodPost, base+"/v1/events", integrationAdminToken, map[string]any{
			"content":         "Lock contention source event",
			"idempotency_key": "lock-contention-1",
		})
	if err != nil {
		releaseLock()
		t.Fatalf("POST /v1/events under contention: %v", err)
	}
	if status != http.StatusServiceUnavailable {
		releaseLock()
		t.Fatalf("POST /v1/events under contention status = %d, want 503 (body %s)", status, body)
	}
	envelope := decodeIntegrationBody[integrationAPIError](t, body)
	if envelope.Error.Code != "busy" {
		releaseLock()
		t.Fatalf("contention error code = %q, want busy (body %s)", envelope.Error.Code, body)
	}
	if strings.TrimSpace(envelope.Error.Message) == "" {
		releaseLock()
		t.Fatal("busy error message is empty")
	}
	assertNoSQLiteLockText(t, "busy response", body)

	releaseLock()
	if err := <-lockErr; err != nil {
		t.Fatalf("parent write transaction: %v", err)
	}

	status, body = mustRequest(t, &http.Client{Timeout: integrationHTTPTimeout},
		http.MethodPost, base+"/v1/events", integrationAdminToken, map[string]any{
			"content":         "Write after contention release",
			"idempotency_key": "lock-contention-2",
		})
	if status != http.StatusCreated {
		t.Fatalf("POST /v1/events after release status = %d, want 201 (body %s)", status, body)
	}
}

// testIntegrationCorruptDatabase proves a garbage memory.db fails the child
// process quickly with a classified, actionable error instead of hanging.
func testIntegrationCorruptDatabase(t *testing.T) {
	home := t.TempDir()
	if err := os.WriteFile(filepath.Join(home, "memory.db"),
		[]byte("this file is not a SQLite database"), 0o600); err != nil {
		t.Fatalf("write corrupt database: %v", err)
	}

	result := runHelperToExit(t, home)
	if result.timedOut {
		t.Fatal("daemon helper hung on a corrupt database")
	}
	if result.code == 0 {
		t.Fatalf("daemon helper exited 0 on a corrupt database (stdout %q, stderr %q)", result.stdout, result.stderr)
	}
	if !strings.Contains(result.stderr, "store_corrupt") {
		t.Fatalf("stderr does not classify the corrupt database: %q", result.stderr)
	}
	if strings.Contains(result.stderr, "goroutine ") || strings.Contains(result.stderr, "panic:") {
		t.Fatalf("stderr contains a stack trace: %q", result.stderr)
	}
	if strings.TrimSpace(result.stdout) != "" {
		t.Fatalf("corrupt-database helper wrote stdout %q, want none", result.stdout)
	}
}

// testIntegrationFailedMigration proves a schema newer than this binary is
// refused with a schema-too-new classification and a non-zero exit.
func testIntegrationFailedMigration(t *testing.T) {
	home := t.TempDir()
	ctx := context.Background()

	st, err := store.Open(filepath.Join(home, "memory.db"))
	if err != nil {
		t.Fatalf("create valid database: %v", err)
	}
	if err := st.WithWriteTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, "PRAGMA user_version = 999")
		return err
	}); err != nil {
		_ = st.Close()
		t.Fatalf("set user_version: %v", err)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("close valid database: %v", err)
	}

	result := runHelperToExit(t, home)
	if result.timedOut {
		t.Fatal("daemon helper hung on a newer schema")
	}
	if result.code == 0 {
		t.Fatalf("daemon helper exited 0 on a newer schema (stdout %q, stderr %q)", result.stdout, result.stderr)
	}
	if !strings.Contains(result.stderr, "store_schema_too_new") {
		t.Fatalf("stderr does not classify the newer schema: %q", result.stderr)
	}
	if !strings.Contains(strings.ToLower(result.stderr), "schema") {
		t.Fatalf("stderr does not mention the schema: %q", result.stderr)
	}
}

// testIntegrationTokenRotation creates agent B with the admin token, rotates B's
// token to C through PATCH, and proves old B is rejected while new C works
// without restarting the daemon. No response may contain a stored token hash.
func testIntegrationTokenRotation(t *testing.T) {
	home := seedHome(t)
	d := startDaemon(t, home)
	base := d.baseURL()
	client := &http.Client{Timeout: integrationHTTPTimeout}

	status, body := mustRequest(t, client, http.MethodPost, base+"/v1/agents", integrationAdminToken, map[string]any{
		"id":    "agent-b",
		"name":  "agent-b",
		"token": integrationTokenB,
	})
	if status != http.StatusCreated {
		t.Fatalf("POST /v1/agents status = %d, want 201 (body %s)", status, body)
	}
	createdAgent := decodeIntegrationBody[integrationAgentEnvelope](t, body)
	if createdAgent.Agent.ID != "agent-b" {
		t.Fatalf("created agent id = %q, want agent-b (body %s)", createdAgent.Agent.ID, body)
	}
	assertNoTokenHash(t, "agent create", body, integrationTokenB, integrationTokenC)

	status, body = mustRequest(t, client, http.MethodPost, base+"/v1/events", integrationTokenB, map[string]any{
		"content":         "Agent B writes before rotation",
		"idempotency_key": "agent-b-before",
	})
	if status != http.StatusCreated {
		t.Fatalf("agent B POST /v1/events status = %d, want 201 (body %s)", status, body)
	}

	status, body = mustRequest(t, client, http.MethodGet, base+"/v1/agents", integrationAdminToken, nil)
	if status != http.StatusOK {
		t.Fatalf("GET /v1/agents status = %d, want 200 (body %s)", status, body)
	}
	assertNoTokenHash(t, "agent list", body, integrationTokenB, integrationTokenC)

	status, body = mustRequest(t, client, http.MethodPatch, base+"/v1/agents/agent-b", integrationAdminToken, map[string]any{
		"token": integrationTokenC,
	})
	if status != http.StatusOK {
		t.Fatalf("PATCH /v1/agents/agent-b status = %d, want 200 (body %s)", status, body)
	}
	rotated := decodeIntegrationBody[integrationAgentEnvelope](t, body)
	if rotated.Token != integrationTokenC {
		t.Fatalf("rotated token = %q, want the new token", rotated.Token)
	}
	assertNoTokenHash(t, "agent rotation", body, integrationTokenB, integrationTokenC)

	status, body = mustRequest(t, client, http.MethodGet, base+"/v1/events", integrationTokenB, nil)
	if status != http.StatusUnauthorized {
		t.Fatalf("old token after rotation status = %d, want 401 (body %s)", status, body)
	}
	oldEnvelope := decodeIntegrationBody[integrationAPIError](t, body)
	if oldEnvelope.Error.Code != "unauthorized" {
		t.Fatalf("old token error code = %q, want unauthorized (body %s)", oldEnvelope.Error.Code, body)
	}
	assertNoTokenHash(t, "old token rejection", body, integrationTokenB, integrationTokenC)

	status, body = mustRequest(t, client, http.MethodPost, base+"/v1/events", integrationTokenC, map[string]any{
		"content":         "Agent C writes after rotation",
		"idempotency_key": "agent-c-after",
	})
	if status != http.StatusCreated {
		t.Fatalf("new token after rotation status = %d, want 201 (body %s)", status, body)
	}
}
