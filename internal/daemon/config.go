// Package daemon exposes the local memory store over a loopback-only HTTP API.
//
// Every endpoint except GET /health requires an agent bearer token. The actor
// and namespace used for reads and writes always come from that token; client
// supplied actor, agent, namespace, or filesystem path values are ignored or
// rejected. Errors are structured JSON objects and never carry SQL, driver
// text, tokens, or other internal details.
package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"strings"
	"sync"
	"time"

	"memory-core/internal/store"
)

const (
	// DefaultAddr is the loopback listener used when no address is configured.
	DefaultAddr = "127.0.0.1:7717"
	// DefaultImportMaxBytes caps an uploaded .mem archive at 100 MiB.
	DefaultImportMaxBytes int64 = 100 << 20
)

// RuntimeConfig is the on-disk runtime.json contract. Agents maps an agent id
// to the local bearer token that agent presents over HTTP.
type RuntimeConfig struct {
	Version int               `json:"version"`
	Addr    string            `json:"addr"`
	Agents  map[string]string `json:"agents"`
}

// LoadRuntimeConfig reads and decodes runtime.json. A nil agents object is
// normalized to an empty map so callers never need a nil check.
func LoadRuntimeConfig(path string) (RuntimeConfig, error) {
	if strings.TrimSpace(path) == "" {
		return RuntimeConfig{}, errors.New("daemon: runtime config path is empty")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return RuntimeConfig{}, fmt.Errorf("daemon: read runtime config %s: %w", path, err)
	}
	var cfg RuntimeConfig
	if err := json.Unmarshal(data, &cfg); err != nil {
		return RuntimeConfig{}, fmt.Errorf("daemon: decode runtime config %s: %w", path, err)
	}
	if cfg.Agents == nil {
		cfg.Agents = map[string]string{}
	}
	return cfg, nil
}

// Config configures a Server. Addr defaults to DefaultAddr, and Tokens are
// explicit agent id -> token entries that override runtime-file entries.
type Config struct {
	// Addr is the loopback bind address. An empty value uses the runtime file
	// address when present, otherwise DefaultAddr.
	Addr string
	// RuntimePath optionally names a runtime.json file whose address and
	// per-agent tokens are loaded by New.
	RuntimePath string
	// Tokens maps agent id to bearer token and overrides runtime-file entries.
	Tokens map[string]string
	// ImportMaxBytes caps upload size. Values <= 0 use DefaultImportMaxBytes.
	ImportMaxBytes int64
	// WriteQueueSize bounds the single-writer queue. Values <= 0 use
	// DefaultWriteQueueSize.
	WriteQueueSize int
	// WriteRateLimit caps submissions per agent per WriteRateWindow. Values
	// <= 0 use DefaultWriteRateLimit.
	WriteRateLimit int
	// WriteRateWindow is the fixed rate-limit window. Values <= 0 use
	// DefaultWriteRateWindow.
	WriteRateWindow time.Duration
}

// Server owns the HTTP API, its configuration, and the currently open store.
// mu guards the store pointer so an import can replace the store without any
// handler observing a closed database handle.
type Server struct {
	mu sync.RWMutex

	store *store.Store

	addr           string
	configured     map[string]string // agent id -> explicit/runtime token
	importMaxBytes int64
	now            func() time.Time

	writer       *WriterQueue
	writerCancel context.CancelFunc
}

// New validates the configuration and constructs a server around st. It
// rejects a non-loopback bind host and never opens a listener itself.
func New(st *store.Store, cfg Config) (*Server, error) {
	if st == nil {
		return nil, errors.New("daemon: store is required")
	}

	var runtime RuntimeConfig
	if strings.TrimSpace(cfg.RuntimePath) != "" {
		loaded, err := LoadRuntimeConfig(cfg.RuntimePath)
		if err != nil {
			return nil, err
		}
		runtime = loaded
	}

	addr := strings.TrimSpace(cfg.Addr)
	if addr == "" {
		addr = strings.TrimSpace(runtime.Addr)
	}
	if addr == "" {
		addr = DefaultAddr
	}
	if err := validateLoopbackAddr(addr); err != nil {
		return nil, err
	}

	tokens := make(map[string]string, len(runtime.Agents)+len(cfg.Tokens))
	for agentID, token := range runtime.Agents {
		if strings.TrimSpace(agentID) == "" || strings.TrimSpace(token) == "" {
			continue
		}
		tokens[agentID] = token
	}
	for agentID, token := range cfg.Tokens {
		if strings.TrimSpace(agentID) == "" || strings.TrimSpace(token) == "" {
			continue
		}
		tokens[agentID] = token
	}

	maxBytes := cfg.ImportMaxBytes
	if maxBytes <= 0 {
		maxBytes = DefaultImportMaxBytes
	}

	writer := NewWriterQueue(WriterConfig{
		QueueSize:  cfg.WriteQueueSize,
		RateLimit:  cfg.WriteRateLimit,
		RateWindow: cfg.WriteRateWindow,
	})
	writerCtx, writerCancel := context.WithCancel(context.Background())
	writer.Run(writerCtx)

	return &Server{
		store:          st,
		addr:           addr,
		configured:     tokens,
		importMaxBytes: maxBytes,
		now:            time.Now,
		writer:         writer,
		writerCancel:   writerCancel,
	}, nil
}

// Addr returns the validated listener address.
func (s *Server) Addr() string {
	if s == nil {
		return ""
	}
	return s.addr
}

// validateLoopbackAddr accepts only IPv4 127.0.0.0/8, IPv6 ::1, or the
// hostname localhost, with an explicit port. Empty hosts such as ":7717" bind
// every interface and are rejected.
func validateLoopbackAddr(addr string) error {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return fmt.Errorf("daemon: invalid listen address %q: %w", addr, err)
	}
	if strings.TrimSpace(port) == "" {
		return fmt.Errorf("daemon: listen address %q has no port", addr)
	}
	if host == "" {
		return fmt.Errorf("daemon: listen address %q binds every interface; use a loopback host", addr)
	}
	if strings.EqualFold(host, "localhost") {
		return nil
	}
	ip := net.ParseIP(host)
	if ip == nil || !ip.IsLoopback() {
		return fmt.Errorf("daemon: listen host %q is not loopback", host)
	}
	return nil
}
