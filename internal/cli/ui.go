package cli

import (
	"fmt"
	"net"
	"net/http"
	"strings"

	"memory-core/internal/ui"
)

const defaultUIAddr = "127.0.0.1:7718"

// cmdUI serves the read-only Memory Inspector. It is intentionally a local
// companion to the daemon: the browser never receives the bearer token, and
// every data request is proxied through this process.
func cmdUI(a *app, args []string) error {
	positionals, values, _, err := parseCommandArgs(args, map[string]bool{"addr": true}, nil)
	if err != nil {
		return err
	}
	if len(positionals) > 0 {
		return usagef("ui does not accept positional arguments")
	}

	addr := strings.TrimSpace(values["addr"])
	if addr == "" {
		addr = defaultUIAddr
	}
	if err := validateUIAddr(addr); err != nil {
		return err
	}

	cfg, hasRuntime, err := a.loadRuntime()
	if err != nil {
		return err
	}
	if !hasRuntime {
		return failf("daemon_not_started", "memory home is not initialized; run mem init and mem daemon start")
	}
	baseURL := runtimeBaseURL(cfg)
	if !healthy(baseURL) {
		return failf("daemon_not_started", "memory daemon is not running; run mem daemon start")
	}
	token := strings.TrimSpace(cfg.Agents[defaultAgent])
	if token == "" {
		return failf("runtime_invalid", "runtime.json has no token for agent %s; re-run mem init", defaultAgent)
	}

	handler, err := ui.NewServer(baseURL, token)
	if err != nil {
		return failf("ui_failed", "%v", err)
	}
	listener, err := net.Listen("tcp", addr)
	if err != nil {
		return failf("ui_failed", "cannot listen on %s: %v", addr, err)
	}
	fmt.Fprintf(a.stdout, "Memory Inspector: http://%s\n", listener.Addr().String())
	if err := http.Serve(listener, handler); err != nil {
		return failf("ui_failed", "%v", err)
	}
	return nil
}

func validateUIAddr(addr string) error {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return usagef("invalid --addr %q: %v", addr, err)
	}
	if strings.EqualFold(host, "localhost") {
		return nil
	}
	ip := net.ParseIP(host)
	if ip == nil || !ip.IsLoopback() {
		return usagef("--addr must bind a loopback host (127.0.0.1, ::1, or localhost)")
	}
	return nil
}
