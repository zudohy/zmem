package cli

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"memory-core/internal/daemon"
	"memory-core/internal/domain"
	"memory-core/internal/store"
)

// home file names. RuntimeConfig, memory.db, daemon.pid, and daemon.log are the
// whole on-disk contract.
const (
	runtimeFileName = "runtime.json"
	databaseName    = "memory.db"
	pidFileName     = "daemon.pid"
	logFileName     = "daemon.log"
)

func (a *app) runtimePath() string { return filepath.Join(a.home, runtimeFileName) }
func (a *app) dbPath() string      { return filepath.Join(a.home, databaseName) }
func (a *app) pidPath() string     { return filepath.Join(a.home, pidFileName) }
func (a *app) logPath() string     { return filepath.Join(a.home, logFileName) }

// cmdInit creates the home, migrates the store, provisions the default
// namespace and main agent, and writes runtime.json. It refuses to overwrite an
// existing initialized home.
func cmdInit(a *app, args []string) error {
	if len(args) > 0 {
		return usagef("init takes no arguments")
	}

	homeExisted, err := pathExists(a.home)
	if err != nil {
		return failf("home", "memory home could not be inspected")
	}
	for _, path := range []string{a.runtimePath(), a.dbPath()} {
		exists, statErr := pathExists(path)
		if statErr != nil {
			return failf("home", "memory home could not be inspected")
		}
		if exists {
			return failf("already_initialized",
				"memory home is already initialized at %s; choose another --home or remove it", a.home)
		}
	}

	if err := os.MkdirAll(a.home, 0o700); err != nil {
		return failf("home", "memory home could not be created")
	}
	if err := os.Chmod(a.home, 0o700); err != nil {
		return failf("home", "memory home permissions could not be set")
	}

	cleanup := func() {
		for _, path := range []string{a.dbPath(), a.dbPath() + "-wal", a.dbPath() + "-shm", a.runtimePath()} {
			_ = os.Remove(path)
		}
		if !homeExisted {
			_ = os.Remove(a.home)
		}
	}

	st, err := store.Open(a.dbPath())
	if err != nil {
		cleanup()
		return failf("store_unavailable", "memory store could not be initialized")
	}

	if _, err := st.CreateNamespace(context.Background(), domain.Namespace{
		ID:   defaultNamespace,
		Name: defaultNamespace,
	}); err != nil {
		_ = st.Close()
		cleanup()
		return failf("store_unavailable", "default namespace could not be created")
	}

	token, err := randomHex(32)
	if err != nil {
		_ = st.Close()
		cleanup()
		return failf("init_failed", "a token could not be generated")
	}
	hash := sha256.Sum256([]byte(token))
	if _, err := st.CreateAgent(context.Background(), domain.Agent{
		ID:          defaultAgent,
		NamespaceID: defaultNamespace,
		Name:        defaultAgent,
		TokenHash:   hex.EncodeToString(hash[:]),
	}); err != nil {
		_ = st.Close()
		cleanup()
		return failf("store_unavailable", "main agent could not be created")
	}

	if err := st.Close(); err != nil {
		cleanup()
		return failf("store_unavailable", "memory store could not be closed cleanly")
	}
	for _, path := range []string{a.dbPath(), a.dbPath() + "-wal", a.dbPath() + "-shm"} {
		_ = chmodIfExists(path, 0o600)
	}

	cfg := daemon.RuntimeConfig{
		Version: 1,
		Addr:    daemon.DefaultAddr,
		Agents:  map[string]string{defaultAgent: token},
	}
	if err := writeRuntimeConfig(a.runtimePath(), cfg); err != nil {
		cleanup()
		return failf("init_failed", "runtime.json could not be written")
	}
	_ = chmodIfExists(a.runtimePath(), 0o600)

	document := initResponse{
		Initialized: true,
		Home:        a.home,
		NamespaceID: defaultNamespace,
		AgentID:     defaultAgent,
		Addr:        cfg.Addr,
	}
	return a.respond(document, func(w io.Writer) {
		fmt.Fprintf(w, "initialized %s (namespace %s, agent %s)\n", a.home, defaultNamespace, defaultAgent)
	})
}

// loadRuntime reads runtime.json. missing is true only when the file does not
// exist; an unreadable or malformed file is an actionable error because the CLI
// cannot safely decide between direct and HTTP mode without it.
func (a *app) loadRuntime() (daemon.RuntimeConfig, bool, error) {
	cfg, err := daemon.LoadRuntimeConfig(a.runtimePath())
	if err == nil {
		return cfg, true, nil
	}
	if errors.Is(err, os.ErrNotExist) {
		return daemon.RuntimeConfig{}, false, nil
	}
	return daemon.RuntimeConfig{}, false,
		failf("runtime_invalid", "runtime.json is invalid; re-run mem init or remove it")
}

// runtimeAddr resolves the configured address with the daemon default.
func runtimeAddr(cfg daemon.RuntimeConfig) string {
	if addr := strings.TrimSpace(cfg.Addr); addr != "" {
		return addr
	}
	return daemon.DefaultAddr
}

// dataMode is an open direct store or an HTTP client. Exactly one field is set.
type dataMode struct {
	http  *httpBackend
	store *store.Store
}

// httpIfHealthy returns an HTTP client when runtime.json names a healthy
// daemon. It never opens the store, so callers such as import can decide between
// modes without touching the database file.
func (a *app) httpIfHealthy() (*httpBackend, error) {
	cfg, hasRuntime, err := a.loadRuntime()
	if err != nil {
		return nil, err
	}
	if !hasRuntime {
		return nil, nil
	}
	addr := runtimeAddr(cfg)
	if !healthy(addr) {
		return nil, nil
	}
	token := strings.TrimSpace(cfg.Agents[defaultAgent])
	if token == "" {
		return nil, failf("runtime_invalid", "runtime.json has no token for agent %s; re-run mem init", defaultAgent)
	}
	return newHTTPBackend(addr, token), nil
}

// openData selects HTTP when a healthy daemon is listening and direct SQLite
// otherwise. The store is never opened while the daemon is healthy.
func (a *app) openData() (*dataMode, error) {
	backend, err := a.httpIfHealthy()
	if err != nil {
		return nil, err
	}
	if backend != nil {
		return &dataMode{http: backend}, nil
	}

	exists, err := pathExists(a.dbPath())
	if err != nil {
		return nil, failf("store_unavailable", "memory store could not be inspected")
	}
	if !exists {
		return nil, failf("not_initialized", "memory home is not initialized; run mem init")
	}
	st, err := store.Open(a.dbPath())
	if err != nil {
		return nil, failf("store_unavailable", "memory store could not be opened; run mem doctor")
	}
	return &dataMode{store: st}, nil
}

// Close releases a direct store. HTTP mode owns only stateless clients.
func (m *dataMode) Close() {
	if m != nil && m.store != nil {
		_ = m.store.Close()
	}
}

// healthy probes GET /health with a short timeout. Only the daemon's explicit
// {"status":"ok"} document counts as healthy.
func healthy(addr string) bool {
	addr = strings.TrimSpace(addr)
	if addr == "" {
		return false
	}
	client := &http.Client{Timeout: 500 * time.Millisecond}
	resp, err := client.Get("http://" + addr + "/health")
	if err != nil {
		return false
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return false
	}
	var payload struct {
		Status string `json:"status"`
	}
	if err := decodeJSONBody(io.LimitReader(resp.Body, 4096), &payload); err != nil {
		return false
	}
	return payload.Status == "ok"
}

// cmdDaemon dispatches the daemon lifecycle subcommands.
func cmdDaemon(a *app, args []string) error {
	if len(args) == 0 {
		return usagef("daemon requires start, stop, or status")
	}
	sub := args[0]
	rest := args[1:]
	switch sub {
	case "start":
		return cmdDaemonStart(a, rest)
	case "stop":
		return cmdDaemonStop(a, rest)
	case "status":
		return cmdDaemonStatus(a, rest)
	default:
		return usagef("unknown daemon command %q (want start, stop, or status)", sub)
	}
}

// cmdDaemonStatus always exits 0 when the status itself can be read, including
// when the daemon is down.
func cmdDaemonStatus(a *app, args []string) error {
	if len(args) > 0 {
		return usagef("daemon status takes no arguments")
	}
	cfg, hasRuntime, err := a.loadRuntime()
	if err != nil {
		return err
	}
	dbExists, _ := pathExists(a.dbPath())
	initialized := hasRuntime || dbExists
	addr := runtimeAddr(cfg)
	running := initialized && hasRuntime && healthy(addr)
	pid := 0
	if running {
		if value, pidErr := readPID(a.pidPath()); pidErr == nil {
			pid = value
		}
	}

	document := daemonStatusResponse{
		Running:     running,
		Initialized: initialized,
		Addr:        addr,
		PID:         pid,
	}
	return a.respond(document, func(w io.Writer) {
		if running {
			fmt.Fprintf(w, "daemon running at %s (pid %d)\n", addr, pid)
			return
		}
		if initialized {
			fmt.Fprintf(w, "daemon not running (addr %s)\n", addr)
			return
		}
		fmt.Fprintln(w, "daemon not running (memory home is not initialized)")
	})
}

// cmdDaemonStart spawns the current executable as a hidden __serve child and
// waits for its health endpoint before reporting success.
func cmdDaemonStart(a *app, args []string) error {
	if len(args) > 0 {
		return usagef("daemon start takes no arguments")
	}
	cfg, hasRuntime, err := a.loadRuntime()
	if err != nil {
		return err
	}
	if !hasRuntime {
		return failf("not_initialized", "memory home is not initialized; run mem init")
	}
	addr := runtimeAddr(cfg)
	if healthy(addr) {
		pid, _ := readPID(a.pidPath())
		return a.respond(daemonStartResponse{Started: false, Running: true, Addr: addr, PID: pid}, func(w io.Writer) {
			fmt.Fprintf(w, "daemon already running at %s (pid %d)\n", addr, pid)
		})
	}

	executable, err := os.Executable()
	if err != nil {
		return failf("start_failed", "mem executable could not be located")
	}
	logFile, err := os.OpenFile(a.logPath(), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return failf("start_failed", "daemon.log could not be opened")
	}
	_ = chmodIfExists(a.logPath(), 0o600)

	command := exec.Command(executable, "__serve", "--home", a.home)
	command.Stdout = logFile
	command.Stderr = logFile
	command.Stdin = nil
	if err := command.Start(); err != nil {
		_ = logFile.Close()
		return failf("start_failed", "daemon could not be started")
	}
	_ = logFile.Close()

	pid := command.Process.Pid
	if err := writePID(a.pidPath(), pid); err != nil {
		_ = command.Process.Kill()
		_ = command.Wait()
		return failf("start_failed", "daemon.pid could not be written")
	}

	deadline := time.Now().Add(5 * time.Second)
	for !healthy(addr) {
		if time.Now().After(deadline) {
			_ = command.Process.Kill()
			_ = command.Wait()
			_ = os.Remove(a.pidPath())
			return failf("start_failed", "daemon did not become healthy; check daemon.log for details")
		}
		time.Sleep(50 * time.Millisecond)
	}
	_ = command.Process.Release()

	return a.respond(daemonStartResponse{Started: true, Running: true, Addr: addr, PID: pid}, func(w io.Writer) {
		fmt.Fprintf(w, "daemon started at %s (pid %d)\n", addr, pid)
	})
}

// cmdDaemonStop kills the pid recorded in daemon.pid. A stale or missing pid
// produces an actionable non-zero error.
func cmdDaemonStop(a *app, args []string) error {
	if len(args) > 0 {
		return usagef("daemon stop takes no arguments")
	}
	pid, err := readPID(a.pidPath())
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			if cfg, hasRuntime, loadErr := a.loadRuntime(); loadErr == nil && hasRuntime && healthy(runtimeAddr(cfg)) {
				return failf("stop_failed", "daemon is running but daemon.pid is missing; stop it manually")
			}
			return failf("not_running", "daemon is not running; start it with mem daemon start")
		}
		return failf("stop_failed", "daemon.pid is invalid; remove it and retry")
	}

	process, err := os.FindProcess(pid)
	if err != nil {
		_ = os.Remove(a.pidPath())
		return failf("not_running", "daemon is not running (stale pid %d); start it with mem daemon start", pid)
	}
	if err := process.Kill(); err != nil {
		_ = os.Remove(a.pidPath())
		return failf("not_running", "daemon is not running (stale pid %d); start it with mem daemon start", pid)
	}
	_ = os.Remove(a.pidPath())

	return a.respond(daemonStopResponse{Stopped: true, PID: pid}, func(w io.Writer) {
		fmt.Fprintf(w, "daemon stopped (pid %d)\n", pid)
	})
}

// cmdServe is the hidden child process: it opens the store, runs the daemon,
// and shuts down cleanly on SIGINT or SIGTERM.
func cmdServe(a *app, args []string) error {
	positionals, _, _, err := parseCommandArgs(args, nil, nil)
	if err != nil {
		return err
	}
	if len(positionals) > 0 {
		return usagef("__serve takes no positional arguments")
	}
	if _, hasRuntime, err := a.loadRuntime(); err != nil {
		return err
	} else if !hasRuntime {
		return failf("not_initialized", "memory home is not initialized; run mem init")
	}

	st, err := store.Open(a.dbPath())
	if err != nil {
		return failf("store_unavailable", "memory store could not be opened")
	}
	server, err := daemon.New(st, daemon.Config{RuntimePath: a.runtimePath()})
	if err != nil {
		_ = st.Close()
		return failf("daemon_failed", "daemon could not start")
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	runErr := server.Run(ctx)
	closeErr := server.Close()
	removeOwnPID(a)
	if runErr != nil {
		return failf("daemon_failed", "daemon stopped with an error")
	}
	if closeErr != nil {
		return failf("daemon_failed", "memory store could not be closed")
	}
	return nil
}

// removeOwnPID removes daemon.pid only when it still names this process.
func removeOwnPID(a *app) {
	data, err := os.ReadFile(a.pidPath())
	if err != nil {
		return
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil || pid != os.Getpid() {
		return
	}
	_ = os.Remove(a.pidPath())
}

// writeRuntimeConfig writes runtime.json through a temp file and rename.
func writeRuntimeConfig(path string, cfg daemon.RuntimeConfig) error {
	data, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	temp := path + ".tmp"
	if err := os.WriteFile(temp, data, 0o600); err != nil {
		return err
	}
	if err := os.Rename(temp, path); err != nil {
		_ = os.Remove(temp)
		return err
	}
	return nil
}

// readPID parses daemon.pid. A missing file returns os.ErrNotExist.
func readPID(path string) (int, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return 0, err
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil || pid <= 0 {
		return 0, fmt.Errorf("invalid pid")
	}
	return pid, nil
}

// writePID records pid in daemon.pid with owner-only permissions.
func writePID(path string, pid int) error {
	return os.WriteFile(path, []byte(strconv.Itoa(pid)+"\n"), 0o600)
}

// randomHex returns size cryptographically random bytes as lowercase hex.
func randomHex(size int) (string, error) {
	buffer := make([]byte, size)
	if _, err := rand.Read(buffer); err != nil {
		return "", err
	}
	return hex.EncodeToString(buffer), nil
}

// pathExists reports whether path exists, distinguishing a missing path from
// an inspection failure.
func pathExists(path string) (bool, error) {
	_, err := os.Stat(path)
	if err == nil {
		return true, nil
	}
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	return false, err
}

// chmodIfExists applies mode and ignores a missing path.
func chmodIfExists(path string, mode os.FileMode) error {
	err := os.Chmod(path, mode)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}
