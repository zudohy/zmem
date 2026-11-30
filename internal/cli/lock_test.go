package cli

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	goruntime "runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"zmem/internal/daemon"
	"zmem/internal/domain"
	"zmem/internal/store"
)

const (
	daemonHelperEnv     = "MEM_CLI_DAEMON_HELPER"
	daemonHelperHomeEnv = "MEM_CLI_DAEMON_HOME"

	daemonTestToken     = "lock-lifecycle-main-token-7c1e"
	daemonObserverToken = "lock-lifecycle-observer-token-9d2f"

	lockLifecycleTimeout = 30 * time.Second
	lockPollInterval     = 10 * time.Millisecond
)

// TestDaemonCLIHelper is not a unit test. It is the child half of
// TestDaemonLockLifecycle: when MEM_CLI_DAEMON_HELPER=1 it enters the real CLI
// path as `zmem --home <home> daemon`, so a winner serves and a loser attaches.
func TestDaemonCLIHelper(t *testing.T) {
	if os.Getenv(daemonHelperEnv) != "1" {
		return
	}
	home := strings.TrimSpace(os.Getenv(daemonHelperHomeEnv))
	if home == "" {
		fmt.Fprintln(os.Stderr, "daemon-helper: home is empty")
		os.Exit(2)
	}
	os.Exit(Run([]string{"--home", home, "daemon"}, os.Stdout, os.Stderr))
}

func TestDaemonLockLifecycle(t *testing.T) {
	t.Run("exclusive lock lifecycle", testExclusiveLockLifecycle)
	t.Run("runtime atomic write preserves tokens", testRuntimeAtomicWrite)
	t.Run("five parallel daemons elect one listener", testFiveParallelDaemons)
}

func testExclusiveLockLifecycle(t *testing.T) {
	home := t.TempDir()
	path := filepath.Join(home, lockFileName)

	first, err := acquireDaemonLock(path)
	if err != nil {
		t.Fatalf("first acquire: %v", err)
	}
	_, secondErr := acquireDaemonLock(path)
	if !errors.Is(secondErr, ErrDaemonLockBusy) {
		t.Fatalf("second acquire error = %v, want ErrDaemonLockBusy", secondErr)
	}
	var busy *DaemonLockBusyError
	if !errors.As(secondErr, &busy) {
		t.Fatalf("second acquire error = %T, want *DaemonLockBusyError", secondErr)
	}
	if err := first.Close(); err != nil {
		t.Fatalf("first close: %v", err)
	}
	if err := first.Close(); err != nil {
		t.Fatalf("idempotent close: %v", err)
	}

	second, err := acquireDaemonLock(path)
	if err != nil {
		t.Fatalf("reacquire after release: %v", err)
	}
	if err := second.Close(); err != nil {
		t.Fatalf("second close: %v", err)
	}

	staleContent := "stale lock left by a dead process\n"
	if err := os.WriteFile(path, []byte(staleContent), 0o600); err != nil {
		t.Fatalf("write stale lock: %v", err)
	}
	stale, err := acquireDaemonLock(path)
	if err != nil {
		t.Fatalf("acquire stale lock file: %v", err)
	}
	if err := stale.Close(); err != nil {
		t.Fatalf("close stale lock: %v", err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read lock after close: %v", err)
	}
	if string(data) != staleContent {
		t.Fatalf("lock file content = %q, want it untouched at %q", data, staleContent)
	}
}

func testRuntimeAtomicWrite(t *testing.T) {
	home := t.TempDir()
	path := filepath.Join(home, runtimeFileName)
	agents := map[string]string{
		defaultAgent: daemonTestToken,
		"observer":   daemonObserverToken,
	}

	first := daemon.RuntimeConfig{
		Version: 1,
		Addr:    "127.0.0.1:7717",
		PID:     111,
		Agents:  agents,
	}
	if err := daemon.WriteRuntimeConfig(path, first); err != nil {
		t.Fatalf("first write: %v", err)
	}
	loaded, err := daemon.LoadRuntimeConfig(path)
	if err != nil {
		t.Fatalf("load first: %v", err)
	}
	if !reflect.DeepEqual(loaded.Agents, agents) {
		t.Fatalf("agents after first write = %#v, want %#v", loaded.Agents, agents)
	}
	if loaded.PID != 111 || loaded.Addr != first.Addr {
		t.Fatalf("first runtime = %#v, want pid 111 and addr %s", loaded, first.Addr)
	}

	second := first
	second.Addr = "127.0.0.1:45871"
	second.PID = 222
	if err := daemon.WriteRuntimeConfig(path, second); err != nil {
		t.Fatalf("second write: %v", err)
	}
	updated, err := daemon.LoadRuntimeConfig(path)
	if err != nil {
		t.Fatalf("load second: %v", err)
	}
	if !reflect.DeepEqual(updated.Agents, agents) {
		t.Fatalf("agents after rewrite = %#v, want preserved %#v", updated.Agents, agents)
	}
	if updated.PID != 222 || updated.Addr != second.Addr {
		t.Fatalf("second runtime = %#v, want pid 222 and addr %s", updated, second.Addr)
	}

	entries, err := os.ReadDir(home)
	if err != nil {
		t.Fatalf("read home: %v", err)
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".runtime-") {
			t.Fatalf("temporary runtime file was not cleaned up: %s", entry.Name())
		}
	}
	if goruntime.GOOS != "windows" {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatalf("stat runtime: %v", err)
		}
		if perm := info.Mode().Perm(); perm != 0o600 {
			t.Fatalf("runtime mode = %o, want 0600", perm)
		}
	}
}

type daemonChild struct {
	cmd    *exec.Cmd
	stderr *syncBuffer
	done   chan struct{}
	err    error
}

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func startDaemonChild(t *testing.T, executable, home string) *daemonChild {
	t.Helper()

	cmd := exec.Command(executable, "-test.run=TestDaemonCLIHelper")
	cmd.Env = append(os.Environ(),
		daemonHelperEnv+"=1",
		daemonHelperHomeEnv+"="+home,
	)
	stderr := &syncBuffer{}
	cmd.Stdout = stderr
	cmd.Stderr = stderr
	cmd.Stdin = nil
	if err := cmd.Start(); err != nil {
		t.Fatalf("start daemon child: %v", err)
	}

	child := &daemonChild{cmd: cmd, stderr: stderr, done: make(chan struct{})}
	go func() {
		child.err = cmd.Wait()
		close(child.done)
	}()
	t.Cleanup(child.cleanup)
	return child
}

func (c *daemonChild) exited() bool {
	select {
	case <-c.done:
		return true
	default:
		return false
	}
}

func (c *daemonChild) waitExit(t *testing.T, what string) {
	t.Helper()
	select {
	case <-c.done:
	case <-time.After(lockLifecycleTimeout):
		t.Fatalf("%s did not exit within %s (stderr %q)", what, lockLifecycleTimeout, c.stderr.String())
	}
}

func (c *daemonChild) forceKill(t *testing.T) {
	t.Helper()
	select {
	case <-c.done:
		return
	default:
	}
	if c.cmd.Process != nil {
		_ = c.cmd.Process.Kill()
	}
	c.waitExit(t, "daemon child after force kill")
}

func (c *daemonChild) cleanup() {
	if c.exited() {
		return
	}
	if c.cmd.Process != nil {
		_ = c.cmd.Process.Kill()
	}
	select {
	case <-c.done:
	case <-time.After(lockLifecycleTimeout):
	}
}

// stubLLMEnv points spawned daemons at a local LLM stub so the write path is
// exercised hermetically. The OpenCode config fallback (always-on by default)
// otherwise wires every spawned daemon to the real gateway, and a stalled
// gateway blocks the single writer queue inside llm.Decide until the test
// client times out. Child processes inherit the env vars set here.
func stubLLMEnv(t *testing.T) {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			Messages []struct {
				Role    string `json:"role"`
				Content string `json:"content"`
			} `json:"messages"`
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		content := ""
		for _, message := range request.Messages {
			if idx := strings.LastIndex(message.Content, "SOURCE:\n"); idx >= 0 {
				content = strings.TrimRight(message.Content[idx+len("SOURCE:\n"):], "\r\n")
			}
		}
		extraction := map[string]any{
			"entities": []any{},
			"edges":    []any{},
			"atoms": []any{map[string]any{
				"text":        content,
				"kind":        "note",
				"subject":     "user",
				"predicate":   "records",
				"object":      content,
				"source_span": content,
				"confidence":  0.8,
				"importance":  0.6,
			}},
		}
		payload, _ := json.Marshal(extraction)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []any{map[string]any{
				"message": map[string]string{"role": "assistant", "content": string(payload)},
			}},
		})
	}))
	t.Cleanup(server.Close)
	t.Setenv("MEMORY_LLM_BASE_URL", server.URL)
	t.Setenv("MEMORY_LLM_API_KEY", "stub-key")
	t.Setenv("MEMORY_LLM_MODEL", "stub-model")
	t.Setenv("MEMORY_LLM_ALWAYS", "true")
	t.Setenv("MEMORY_LLM_TIMEOUT_SECONDS", "10")
}

func testFiveParallelDaemons(t *testing.T) {
	stubLLMEnv(t)
	home := seedDaemonHome(t)
	runtimePath := filepath.Join(home, runtimeFileName)
	agents := map[string]string{
		defaultAgent: daemonTestToken,
		"observer":   daemonObserverToken,
	}
	seedDaemonRuntime(t, runtimePath, agents)

	executable, err := os.Executable()
	if err != nil {
		t.Fatalf("locate test executable: %v", err)
	}

	const launches = 5
	children := make([]*daemonChild, 0, launches+1)
	for i := 0; i < launches; i++ {
		children = append(children, startDaemonChild(t, executable, home))
	}

	waitForCondition(t, lockLifecycleTimeout, "a healthy daemon listener", func() (bool, string) {
		cfg, err := daemon.LoadRuntimeConfig(runtimePath)
		if err != nil {
			return false, err.Error()
		}
		if cfg.PID <= 0 {
			return false, "runtime pid has not been published"
		}
		if !healthy(runtimeAddr(cfg)) {
			return false, "health check failed at " + runtimeAddr(cfg)
		}
		return true, ""
	})

	waitForCondition(t, lockLifecycleTimeout, "four losing daemons to attach and exit", func() (bool, string) {
		exited := 0
		for _, child := range children {
			if child.exited() {
				exited++
			}
		}
		return exited >= launches-1, fmt.Sprintf("%d/%d exited", exited, launches-1)
	})

	alive := 0
	var winner *daemonChild
	for _, child := range children {
		if child.exited() {
			continue
		}
		alive++
		winner = child
	}
	if alive != 1 {
		t.Fatalf("alive daemons = %d, want exactly one listener", alive)
	}
	for _, child := range children {
		if child == winner {
			continue
		}
		child.waitExit(t, "losing daemon")
		if child.err != nil {
			t.Fatalf("losing daemon exit = %v, want 0 (stderr %q)", child.err, child.stderr.String())
		}
	}

	cfg, err := daemon.LoadRuntimeConfig(runtimePath)
	if err != nil {
		t.Fatalf("load runtime after election: %v", err)
	}
	if cfg.PID != winner.cmd.Process.Pid {
		t.Fatalf("runtime pid = %d, want winner pid %d", cfg.PID, winner.cmd.Process.Pid)
	}
	if !reflect.DeepEqual(cfg.Agents, agents) {
		t.Fatalf("agents after election = %#v, want %#v", cfg.Agents, agents)
	}
	addr := runtimeAddr(cfg)

	if extra, err := net.Listen("tcp", addr); err == nil {
		_ = extra.Close()
		t.Fatalf("a second listener on %s unexpectedly succeeded", addr)
	}

	statusRun := runCLI("--home", home, "--json", "daemon", "status")
	if statusRun.code != 0 {
		t.Fatalf("daemon status exit = %d, stderr = %s", statusRun.code, statusRun.stderr)
	}
	statusDoc := decodeAs[daemonStatusResponse](t, statusRun.stdout)
	if !statusDoc.Running || statusDoc.PID != cfg.PID || statusDoc.Addr != addr {
		t.Fatalf("daemon status = %#v, want running pid %d at %s", statusDoc, cfg.PID, addr)
	}

	assertParallelClients(t, addr, agents[defaultAgent], launches)

	atomID := postAtom(t, addr, agents[defaultAgent], "Parallel daemons share one writer.", "lock-lifecycle-atom")
	if atomID == "" {
		t.Fatal("created atom id is empty")
	}

	firstPID := cfg.PID
	winner.forceKill(t)

	restarted := startDaemonChild(t, executable, home)
	children = append(children, restarted)

	waitForCondition(t, lockLifecycleTimeout, "restarted daemon to become healthy", func() (bool, string) {
		current, err := daemon.LoadRuntimeConfig(runtimePath)
		if err != nil {
			return false, err.Error()
		}
		if current.PID <= 0 || current.PID == firstPID {
			return false, fmt.Sprintf("runtime pid = %d, want a new pid after %d", current.PID, firstPID)
		}
		if !healthy(current.Addr) {
			return false, "health check failed at " + current.Addr
		}
		return true, ""
	})

	recovered, err := daemon.LoadRuntimeConfig(runtimePath)
	if err != nil {
		t.Fatalf("load runtime after restart: %v", err)
	}
	if !reflect.DeepEqual(recovered.Agents, agents) {
		t.Fatalf("agents after restart = %#v, want unchanged %#v", recovered.Agents, agents)
	}
	if recovered.PID == firstPID {
		t.Fatalf("runtime pid %d was not refreshed after restart", recovered.PID)
	}
	if !healthy(runtimeAddr(recovered)) {
		t.Fatalf("restarted daemon at %s is not healthy", runtimeAddr(recovered))
	}
	if !listContainsAtom(t, runtimeAddr(recovered), agents[defaultAgent], atomID) {
		t.Fatalf("atom %q did not survive the forced restart", atomID)
	}

	stopRun := runCLI("--home", home, "--json", "daemon", "stop")
	if stopRun.code != 0 {
		t.Fatalf("daemon stop exit = %d, stderr = %s", stopRun.code, stopRun.stderr)
	}
	stopDoc := decodeAs[daemonStopResponse](t, stopRun.stdout)
	if !stopDoc.Stopped || stopDoc.PID != recovered.PID {
		t.Fatalf("daemon stop = %#v, want stopped pid %d", stopDoc, recovered.PID)
	}
	restarted.waitExit(t, "stopped daemon")
	if _, err := os.Stat(filepath.Join(home, pidFileName)); !os.IsNotExist(err) {
		t.Fatalf("daemon.pid still exists after stop: %v", err)
	}

	finalCfg, err := daemon.LoadRuntimeConfig(runtimePath)
	if err != nil {
		t.Fatalf("load runtime after stop: %v", err)
	}
	if !reflect.DeepEqual(finalCfg.Agents, agents) {
		t.Fatalf("agents after stop = %#v, want unchanged %#v", finalCfg.Agents, agents)
	}
}

func seedDaemonHome(t *testing.T) string {
	t.Helper()

	home := t.TempDir()
	st, err := store.Open(filepath.Join(home, databaseName))
	if err != nil {
		t.Fatalf("open seed store: %v", err)
	}
	if _, err := st.CreateNamespace(t.Context(), domain.Namespace{
		ID:   defaultNamespace,
		Name: defaultNamespace,
	}); err != nil {
		_ = st.Close()
		t.Fatalf("seed namespace: %v", err)
	}
	hash := sha256.Sum256([]byte(daemonTestToken))
	if _, err := st.CreateAgent(t.Context(), domain.Agent{
		ID:          defaultAgent,
		NamespaceID: defaultNamespace,
		Name:        defaultAgent,
		TokenHash:   hex.EncodeToString(hash[:]),
	}); err != nil {
		_ = st.Close()
		t.Fatalf("seed agent: %v", err)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("close seed store: %v", err)
	}
	return home
}

func seedDaemonRuntime(t *testing.T, path string, agents map[string]string) {
	t.Helper()
	cfg := daemon.RuntimeConfig{
		Version: 1,
		Addr:    "127.0.0.1:0",
		Agents:  agents,
	}
	if err := daemon.WriteRuntimeConfig(path, cfg); err != nil {
		t.Fatalf("seed runtime: %v", err)
	}
}

func waitForCondition(t *testing.T, timeout time.Duration, what string, check func() (bool, string)) {
	t.Helper()

	deadline := time.Now().Add(timeout)
	last := ""
	for {
		ok, detail := check()
		if ok {
			return
		}
		last = detail
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s within %s: %s", what, timeout, last)
		}
		timer := time.NewTimer(lockPollInterval)
		<-timer.C
	}
}

func assertParallelClients(t *testing.T, addr, token string, clients int) {
	t.Helper()

	var wg sync.WaitGroup
	failures := make(chan error, clients)
	for i := 0; i < clients; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := probeDaemon(addr, token); err != nil {
				failures <- err
			}
		}()
	}
	wg.Wait()
	close(failures)
	for err := range failures {
		t.Fatalf("parallel client: %v", err)
	}
}

func probeDaemon(addr, token string) error {
	client := &http.Client{Timeout: 10 * time.Second}

	healthResponse, err := client.Get("http://" + addr + "/health")
	if err != nil {
		return fmt.Errorf("GET /health: %w", err)
	}
	_, _ = io.Copy(io.Discard, healthResponse.Body)
	_ = healthResponse.Body.Close()
	if healthResponse.StatusCode != http.StatusOK {
		return fmt.Errorf("GET /health status = %d, want 200", healthResponse.StatusCode)
	}

	request, err := http.NewRequest(http.MethodGet, "http://"+addr+"/v1/atoms?limit=10", nil)
	if err != nil {
		return err
	}
	request.Header.Set("Authorization", "Bearer "+token)
	response, err := client.Do(request)
	if err != nil {
		return fmt.Errorf("GET /v1/atoms: %w", err)
	}
	_, _ = io.Copy(io.Discard, response.Body)
	_ = response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return fmt.Errorf("GET /v1/atoms status = %d, want 200", response.StatusCode)
	}
	return nil
}

func postAtom(t *testing.T, addr, token, content, key string) string {
	t.Helper()

	payload, err := json.Marshal(map[string]string{
		"content":         content,
		"idempotency_key": key,
	})
	if err != nil {
		t.Fatalf("marshal atom payload: %v", err)
	}
	request, err := http.NewRequest(http.MethodPost, "http://"+addr+"/v1/atoms", bytes.NewReader(payload))
	if err != nil {
		t.Fatalf("build atom request: %v", err)
	}
	request.Header.Set("Authorization", "Bearer "+token)
	request.Header.Set("Content-Type", "application/json")
	response, err := (&http.Client{Timeout: 10 * time.Second}).Do(request)
	if err != nil {
		t.Fatalf("POST /v1/atoms: %v", err)
	}
	defer func() { _ = response.Body.Close() }()
	body, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatalf("read atom response: %v", err)
	}
	if response.StatusCode != http.StatusCreated {
		t.Fatalf("POST /v1/atoms status = %d, want 201 (body %s)", response.StatusCode, body)
	}
	var document struct {
		Atoms []struct {
			ID string `json:"id"`
		} `json:"atoms"`
	}
	if err := json.Unmarshal(body, &document); err != nil {
		t.Fatalf("decode atom response %q: %v", body, err)
	}
	if len(document.Atoms) == 0 {
		t.Fatalf("POST /v1/atoms returned no atoms: %s", body)
	}
	return document.Atoms[0].ID
}

func listContainsAtom(t *testing.T, addr, token, atomID string) bool {
	t.Helper()

	request, err := http.NewRequest(http.MethodGet, "http://"+addr+"/v1/atoms?include_inactive=true&limit=100", nil)
	if err != nil {
		t.Fatalf("build atom list request: %v", err)
	}
	request.Header.Set("Authorization", "Bearer "+token)
	response, err := (&http.Client{Timeout: 10 * time.Second}).Do(request)
	if err != nil {
		t.Fatalf("GET /v1/atoms: %v", err)
	}
	defer func() { _ = response.Body.Close() }()
	body, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatalf("read atom list: %v", err)
	}
	if response.StatusCode != http.StatusOK {
		t.Fatalf("GET /v1/atoms status = %d, want 200 (body %s)", response.StatusCode, body)
	}
	var document struct {
		Atoms []struct {
			ID string `json:"id"`
		} `json:"atoms"`
	}
	if err := json.Unmarshal(body, &document); err != nil {
		t.Fatalf("decode atom list %q: %v", body, err)
	}
	for _, atom := range document.Atoms {
		if atom.ID == atomID {
			return true
		}
	}
	return false
}
