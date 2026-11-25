package cli

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"zmem/internal/daemon"
	"zmem/internal/domain"
	"zmem/internal/store"
)

// home file names. RuntimeConfig, zmem.db, zmem.lock, daemon.pid, and
// daemon.log are the whole on-disk contract.
const (
	runtimeFileName = "runtime.json"
	databaseName    = "zmem.db"
	pidFileName     = "daemon.pid"
	logFileName     = "daemon.log"
	lockFileName    = "zmem.lock"

	// attachTimeout bounds how long a daemon that lost the lock race waits for
	// the winner to publish a healthy runtime.json.
	attachTimeout = 10 * time.Second
	// daemonStartTimeout bounds how long `daemon start` waits for a spawned or
	// already-starting daemon to become healthy.
	daemonStartTimeout = 10 * time.Second
)

func (a *app) runtimePath() string { return filepath.Join(a.home, runtimeFileName) }
func (a *app) dbPath() string      { return filepath.Join(a.home, databaseName) }
func (a *app) pidPath() string     { return filepath.Join(a.home, pidFileName) }
func (a *app) logPath() string     { return filepath.Join(a.home, logFileName) }
func (a *app) lockPath() string    { return filepath.Join(a.home, lockFileName) }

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
	if err := daemon.WriteRuntimeConfig(a.runtimePath(), cfg); err != nil {
		cleanup()
		return failf("init_failed", "runtime.json could not be written")
	}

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
		failf("runtime_invalid", "runtime.json is invalid; re-run zmem init or remove it")
}

// runtimeAddr resolves the configured address with the daemon default.
func runtimeAddr(cfg daemon.RuntimeConfig) string {
	if addr := strings.TrimSpace(cfg.Addr); addr != "" {
		return addr
	}
	return daemon.DefaultAddr
}

// runtimeBaseURL resolves runtime.json's advertised base URL. An explicit url
// wins; an addr-only file keeps http://<addr>.
func runtimeBaseURL(cfg daemon.RuntimeConfig) string {
	return normalizeBaseURL(cfg.BaseURL())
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
	baseURL := runtimeBaseURL(cfg)
	if !healthy(baseURL) {
		return nil, nil
	}
	token := strings.TrimSpace(cfg.Agents[defaultAgent])
	if token == "" {
		return nil, failf("runtime_invalid", "runtime.json has no token for agent %s; re-run zmem init", defaultAgent)
	}
	return newHTTPBackend(baseURL, token), nil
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
		return nil, failf("not_initialized", "memory home is not initialized; run zmem init")
	}
	st, err := store.Open(a.dbPath())
	if err != nil {
		return nil, failf("store_unavailable", "memory store could not be opened; run zmem doctor")
	}
	return &dataMode{store: st}, nil
}

// Close releases a direct store. HTTP mode owns only stateless clients.
func (m *dataMode) Close() {
	if m != nil && m.store != nil {
		_ = m.store.Close()
	}
}

// healthy probes GET /health with a short timeout using the same base URL and
// scheme a data command would use. Only the daemon's explicit {"status":"ok"}
// document counts as healthy.
func healthy(baseURL string) bool {
	return healthyWithClient(newHTTPClient(500*time.Millisecond), baseURL)
}

// healthyWithClient is the testable probe body. It accepts an absolute
// http(s) URL or a historical host:port address.
func healthyWithClient(client *http.Client, baseURL string) bool {
	baseURL = normalizeBaseURL(baseURL)
	if baseURL == "" || client == nil {
		return false
	}
	resp, err := client.Get(baseURL + "/health")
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

// daemonOptions are the optional transport flags accepted by the foreground
// daemon and by daemon start. Empty values defer to runtime.json.
type daemonOptions struct {
	Addr        string
	TLSCertFile string
	TLSKeyFile  string
}

// parseDaemonOptions parses --addr, --tls-cert, and --tls-key. The TLS pair is
// all-or-nothing so a half-configured remote bind cannot start.
func parseDaemonOptions(args []string) (daemonOptions, error) {
	positionals, values, _, err := parseCommandArgs(args, map[string]bool{
		"addr":     true,
		"tls-cert": true,
		"tls-key":  true,
	}, nil)
	if err != nil {
		return daemonOptions{}, err
	}
	if len(positionals) != 0 {
		return daemonOptions{}, usagef("daemon takes no positional arguments")
	}
	options := daemonOptions{
		Addr:        strings.TrimSpace(values["addr"]),
		TLSCertFile: strings.TrimSpace(values["tls-cert"]),
		TLSKeyFile:  strings.TrimSpace(values["tls-key"]),
	}
	if (options.TLSCertFile == "") != (options.TLSKeyFile == "") {
		return daemonOptions{}, usagef("--tls-cert and --tls-key must be provided together")
	}
	return options, nil
}

// cmdDaemon dispatches the daemon lifecycle. With no subcommand, or with only
// transport flags, the current process becomes the foreground daemon and owns
// the exclusive lock.
func cmdDaemon(a *app, args []string) error {
	if len(args) == 0 || strings.HasPrefix(args[0], "-") {
		options, err := parseDaemonOptions(args)
		if err != nil {
			return err
		}
		return runDaemonForeground(a, options)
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
		return usagef("unknown daemon command %q (want no subcommand, start, stop, or status)", sub)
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
	baseURL := runtimeBaseURL(cfg)
	running := initialized && hasRuntime && healthy(baseURL)
	pid := 0
	if hasRuntime {
		pid = cfg.PID
	}
	if pid <= 0 {
		if value, pidErr := readPID(a.pidPath()); pidErr == nil {
			pid = value
		}
	}

	document := daemonStatusResponse{
		Running:     running,
		Initialized: initialized,
		Addr:        addr,
		URL:         baseURL,
		PID:         pid,
	}
	return a.respond(document, func(w io.Writer) {
		if running {
			fmt.Fprintf(w, "daemon running at %s (pid %d)\n", baseURL, pid)
			return
		}
		if initialized {
			fmt.Fprintf(w, "daemon not running (base URL %s)\n", baseURL)
			return
		}
		fmt.Fprintln(w, "daemon not running (memory home is not initialized)")
	})
}

// cmdDaemonStart spawns the current executable as a detached foreground daemon
// and waits until a healthy runtime.json is observable. The child owns the
// lock and publishes the actual listener address, which may be ephemeral.
func cmdDaemonStart(a *app, args []string) error {
	options, err := parseDaemonOptions(args)
	if err != nil {
		return err
	}
	cfg, hasRuntime, err := a.loadRuntime()
	if err != nil {
		return err
	}
	if !hasRuntime {
		return failf("not_initialized", "memory home is not initialized; run zmem init")
	}
	baseURL := runtimeBaseURL(cfg)
	if healthy(baseURL) {
		pid := cfg.PID
		if pid <= 0 {
			pid, _ = readPID(a.pidPath())
		}
		return a.respond(daemonStartResponse{Started: false, Running: true, Addr: runtimeAddr(cfg), URL: baseURL, PID: pid}, func(w io.Writer) {
			fmt.Fprintf(w, "daemon already running at %s (pid %d)\n", baseURL, pid)
		})
	}

	executable, err := os.Executable()
	if err != nil {
		return failf("start_failed", "zmem executable could not be located")
	}
	logFile, err := os.OpenFile(a.logPath(), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return failf("start_failed", "daemon.log could not be opened")
	}
	_ = chmodIfExists(a.logPath(), 0o600)

	childArgs := []string{"--home", a.home, "daemon"}
	if options.Addr != "" {
		childArgs = append(childArgs, "--addr", options.Addr)
	}
	if options.TLSCertFile != "" {
		childArgs = append(childArgs, "--tls-cert", options.TLSCertFile, "--tls-key", options.TLSKeyFile)
	}
	command := exec.Command(executable, childArgs...)
	detachProcess(command)
	command.Stdout = logFile
	command.Stderr = logFile
	command.Stdin = nil
	if err := command.Start(); err != nil {
		_ = logFile.Close()
		return failf("start_failed", "daemon could not be started")
	}
	_ = logFile.Close()

	deadline := time.Now().Add(daemonStartTimeout)
	for {
		current, loaded, loadErr := a.loadRuntime()
		if loadErr == nil && loaded {
			addr := runtimeAddr(current)
			baseURL := runtimeBaseURL(current)
			if healthy(baseURL) {
				pid := current.PID
				if pid <= 0 {
					pid = command.Process.Pid
				}
				_ = command.Process.Release()
				return a.respond(daemonStartResponse{Started: true, Running: true, Addr: addr, URL: baseURL, PID: pid}, func(w io.Writer) {
					fmt.Fprintf(w, "daemon started at %s (pid %d)\n", baseURL, pid)
				})
			}
		}
		if time.Now().After(deadline) {
			_ = command.Process.Kill()
			_ = command.Wait()
			return failf("start_failed", "daemon did not become healthy; check daemon.log for details")
		}
		timer := time.NewTimer(50 * time.Millisecond)
		<-timer.C
	}
}

// cmdDaemonStop force-kills the pid recorded in runtime.json, falling back to
// daemon.pid. Tokens in runtime.json are left untouched.
func cmdDaemonStop(a *app, args []string) error {
	if len(args) > 0 {
		return usagef("daemon stop takes no arguments")
	}

	cfg, hasRuntime, loadErr := a.loadRuntime()
	if loadErr != nil {
		return loadErr
	}
	pid := 0
	if hasRuntime {
		pid = cfg.PID
	}
	if pid <= 0 {
		if value, err := readPID(a.pidPath()); err == nil {
			pid = value
		}
	}
	if pid <= 0 {
		if hasRuntime && healthy(runtimeBaseURL(cfg)) {
			return failf("stop_failed", "daemon is running but its pid is unknown; stop it manually")
		}
		return failf("not_running", "daemon is not running; start it with zmem daemon start")
	}

	process, err := os.FindProcess(pid)
	if err != nil {
		_ = os.Remove(a.pidPath())
		return failf("not_running", "daemon is not running (stale pid %d); start it with zmem daemon start", pid)
	}
	if err := process.Kill(); err != nil {
		_ = os.Remove(a.pidPath())
		return failf("not_running", "daemon is not running (stale pid %d); start it with zmem daemon start", pid)
	}
	_ = os.Remove(a.pidPath())

	return a.respond(daemonStopResponse{Stopped: true, PID: pid}, func(w io.Writer) {
		fmt.Fprintf(w, "daemon stopped (pid %d)\n", pid)
	})
}

// cmdServe is the hidden compatibility entry point. It routes to the same
// lock-guarded foreground path so `daemon start` cannot bypass the lock.
func cmdServe(a *app, args []string) error {
	positionals, _, _, err := parseCommandArgs(args, nil, nil)
	if err != nil {
		return err
	}
	if len(positionals) > 0 {
		return usagef("__serve takes no positional arguments")
	}
	return runDaemonForeground(a, daemonOptions{})
}

// runDaemonForeground is the only code that may create a listener. It takes
// the exclusive home lock first; a loser waits for the winner's runtime.json to
// become healthy and exits as an attach, never opening a second listener.
func runDaemonForeground(a *app, options daemonOptions) error {
	cfg, hasRuntime, err := a.loadRuntime()
	if err != nil {
		return err
	}
	if !hasRuntime {
		return failf("not_initialized", "memory home is not initialized; run zmem init")
	}
	if !hasAgentToken(cfg.Agents) {
		return failf("runtime_invalid", "runtime.json has no agent token; re-run zmem init")
	}

	certFile := options.TLSCertFile
	if certFile == "" {
		certFile = strings.TrimSpace(cfg.TLSCertFile)
	}
	keyFile := options.TLSKeyFile
	if keyFile == "" {
		keyFile = strings.TrimSpace(cfg.TLSKeyFile)
	}

	lock, err := acquireDaemonLock(a.lockPath())
	if err != nil {
		if errors.Is(err, ErrDaemonLockBusy) {
			return a.waitForExistingDaemon(attachTimeout)
		}
		return failf("daemon_failed", "daemon lock could not be acquired; check permissions on %s", a.lockPath())
	}
	defer func() { _ = lock.Close() }()

	st, err := store.Open(a.dbPath())
	if err != nil {
		return failf("store_unavailable", "memory store could not be opened: %v", err)
	}
	server, err := daemon.New(st, daemon.Config{
		RuntimePath: a.runtimePath(),
		Addr:        options.Addr,
		TLSCertFile: certFile,
		TLSKeyFile:  keyFile,
	})
	if err != nil {
		_ = st.Close()
		return failf("daemon_failed", "daemon could not start: %v", err)
	}

	listener, err := net.Listen("tcp", server.Addr())
	if err != nil {
		listener, err = net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			_ = server.Close()
			return failf("daemon_failed", "daemon could not bind a loopback address: %v", err)
		}
	}

	httpServer := &http.Server{
		Handler:           server.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
	}
	tlsConfig := server.TLSConfig()
	serveErr := make(chan error, 1)
	if tlsConfig != nil {
		httpServer.TLSConfig = tlsConfig
		go func() { serveErr <- httpServer.ServeTLS(listener, "", "") }()
	} else {
		go func() { serveErr <- httpServer.Serve(listener) }()
	}

	next := cfg
	if next.Version <= 0 {
		next.Version = 1
	}
	next.Addr = listener.Addr().String()
	next.URL = strings.TrimSpace(cfg.URL)
	if tlsConfig != nil && next.URL == "" {
		next.URL = "https://" + listener.Addr().String()
	}
	next.TLSCertFile = certFile
	next.TLSKeyFile = keyFile
	next.PID = os.Getpid()
	if next.Agents == nil {
		next.Agents = map[string]string{}
	}
	if err := daemon.WriteRuntimeConfig(a.runtimePath(), next); err != nil {
		_ = listener.Close()
		_ = server.Close()
		return failf("daemon_failed", "runtime.json could not be written")
	}
	if err := writePID(a.pidPath(), os.Getpid()); err != nil {
		_ = listener.Close()
		_ = server.Close()
		return failf("daemon_failed", "daemon.pid could not be written: %v", err)
	}
	log.Printf("zmem: daemon listening on %s (pid %d)", listener.Addr(), os.Getpid())

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	var runErr error
	select {
	case <-ctx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		shutdownErr := httpServer.Shutdown(shutdownCtx)
		cancel()
		serveResult := <-serveErr
		if shutdownErr != nil {
			runErr = shutdownErr
		} else if serveResult != nil && !errors.Is(serveResult, http.ErrServerClosed) {
			runErr = serveResult
		}
	case serveResult := <-serveErr:
		if serveResult != nil && !errors.Is(serveResult, http.ErrServerClosed) {
			runErr = serveResult
		}
	}

	_ = httpServer.Close()
	closeErr := server.Close()
	removeOwnPID(a)
	if runErr != nil {
		return failf("daemon_failed", "daemon stopped with an error")
	}
	if closeErr != nil {
		return failf("daemon_failed", "memory store could not be closed: %v", closeErr)
	}
	log.Printf("zmem: daemon stopped (pid %d)", os.Getpid())
	return nil
}

func hasAgentToken(agents map[string]string) bool {
	for agentID, token := range agents {
		if strings.TrimSpace(agentID) != "" && strings.TrimSpace(token) != "" {
			return true
		}
	}
	return false
}

// waitForExistingDaemon is the loser path: poll the shared runtime.json until
// the lock owner publishes a healthy listener, or fail with an actionable lock
// error. It never opens a store or a listener.
func (a *app) waitForExistingDaemon(timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for {
		cfg, hasRuntime, err := a.loadRuntime()
		if err == nil && hasRuntime && cfg.PID > 0 && healthy(runtimeBaseURL(cfg)) {
			return nil
		}
		if time.Now().After(deadline) {
			return failf("daemon_locked",
				"another memory daemon holds %s but did not become healthy; check %s or stop it and retry",
				a.lockPath(), a.logPath())
		}
		timer := time.NewTimer(50 * time.Millisecond)
		<-timer.C
	}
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
