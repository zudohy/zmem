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
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/url"
	"os"
	"path/filepath"
	goruntime "runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"zmem/internal/llm"
	"zmem/internal/segment"
	"zmem/internal/store"
)

const (
	// DefaultAddr is the loopback listener used when no address is configured.
	DefaultAddr = "127.0.0.1:7717"
	// DefaultImportMaxBytes caps an uploaded .mem archive at 100 MiB.
	DefaultImportMaxBytes int64 = 100 << 20
)

// RuntimeConfig is the on-disk runtime.json contract. Agents maps an agent id
// to the bearer token that agent presents. Addr is the host:port listeners
// bind and clients historically used with http; URL, when present, is the
// complete public base URL (for example https://host:port) and wins over Addr.
// TLSCertFile and TLSKeyFile persist an opt-in remote TLS listener so later
// daemon starts (including plugin auto-start) keep the same transport. PID
// names the process that currently owns the daemon listener; it is
// informational and omitted while the daemon is down.
type RuntimeConfig struct {
	Version     int               `json:"version"`
	Addr        string            `json:"addr"`
	URL         string            `json:"url,omitempty"`
	TLSCertFile string            `json:"tls_cert,omitempty"`
	TLSKeyFile  string            `json:"tls_key,omitempty"`
	PID         int               `json:"pid,omitempty"`
	Agents      map[string]string `json:"agents"`
}

// BaseURL returns the client base URL advertised by runtime.json. An absolute
// http(s) url wins; an addr-only file keeps the historical http://<addr>
// behavior, and a file with TLS files but no usable url infers https.
func (c RuntimeConfig) BaseURL() string {
	if value := absoluteHTTPURL(c.URL); value != "" {
		return value
	}
	value := strings.TrimRight(strings.TrimSpace(c.Addr), "/")
	if value == "" {
		value = DefaultAddr
	}
	if explicit := absoluteHTTPURL(value); explicit != "" {
		return explicit
	}
	scheme := "http"
	if strings.TrimSpace(c.TLSCertFile) != "" && strings.TrimSpace(c.TLSKeyFile) != "" {
		scheme = "https"
	}
	return scheme + "://" + value
}

// absoluteHTTPURL returns value without a trailing slash when it is an
// absolute http or https URL with a host, and otherwise returns empty.
func absoluteHTTPURL(value string) string {
	value = strings.TrimRight(strings.TrimSpace(value), "/")
	parsed, err := url.Parse(value)
	if err != nil || parsed.Host == "" {
		return ""
	}
	if parsed.Scheme != "http" && parsed.Scheme != "https" {
		return ""
	}
	return value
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

// WriteRuntimeConfig replaces path atomically: it marshals the document to a
// 0600 temp file in the same directory, fsyncs it, then renames it over the
// destination. A reader sees either the previous complete file or the new one.
// Agents are written exactly as supplied; callers must preserve existing
// tokens when only the listener address or pid changes.
func WriteRuntimeConfig(path string, cfg RuntimeConfig) error {
	if strings.TrimSpace(path) == "" {
		return errors.New("daemon: runtime config path is empty")
	}
	data, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return fmt.Errorf("daemon: encode runtime config %s: %w", path, err)
	}
	data = append(data, '\n')

	dir := filepath.Dir(path)
	temp, err := os.CreateTemp(dir, ".runtime-*.tmp")
	if err != nil {
		return fmt.Errorf("daemon: create runtime config temp: %w", err)
	}
	tempPath := temp.Name()
	fail := func(cause error) error {
		_ = temp.Close()
		_ = os.Remove(tempPath)
		return fmt.Errorf("daemon: write runtime config %s: %w", path, cause)
	}
	if err := temp.Chmod(0o600); err != nil {
		return fail(err)
	}
	if _, err := temp.Write(data); err != nil {
		return fail(err)
	}
	if err := temp.Sync(); err != nil {
		return fail(err)
	}
	if err := temp.Close(); err != nil {
		_ = os.Remove(tempPath)
		return fmt.Errorf("daemon: close runtime config temp: %w", err)
	}
	if err := replaceRuntimeFile(tempPath, path); err != nil {
		_ = os.Remove(tempPath)
		return fmt.Errorf("daemon: replace runtime config %s: %w", path, err)
	}
	_ = os.Chmod(path, 0o600)
	if dirFile, err := os.Open(dir); err == nil {
		_ = dirFile.Sync()
		_ = dirFile.Close()
	}
	return nil
}

// replaceRuntimeFile renames over path. Windows may transiently refuse to
// replace a destination that another process has open, so on Windows only it
// removes the destination and retries once; the lock holder recreates it.
func replaceRuntimeFile(tempPath, path string) error {
	err := os.Rename(tempPath, path)
	if err == nil {
		return nil
	}
	if goruntime.GOOS != "windows" {
		return err
	}
	if removeErr := os.Remove(path); removeErr != nil && !errors.Is(removeErr, os.ErrNotExist) {
		return removeErr
	}
	return os.Rename(tempPath, path)
}

// Config configures a Server. Addr defaults to DefaultAddr, and Tokens are
// explicit agent id -> token entries that override runtime-file entries.
type Config struct {
	// Addr is the listener address. Loopback hosts are valid without TLS;
	// any other host requires TLSCertFile and TLSKeyFile. An empty value uses
	// the runtime file address when present, otherwise DefaultAddr.
	Addr string
	// RuntimePath optionally names a runtime.json file whose address, URL,
	// TLS settings, and per-agent tokens are loaded by New.
	RuntimePath string
	// TLSCertFile and TLSKeyFile enable TLS when both are set. They override
	// the runtime-file values.
	TLSCertFile string
	TLSKeyFile  string
	// Tokens maps agent id to bearer token and overrides runtime-file entries.
	Tokens map[string]string
	// OperatorAgent names the one agent identity allowed to export/import the
	// whole store, create or manage other agents, and administer any
	// namespace. The identity is matched against the token-derived agent id;
	// it is not an admin role supplied by a client. Values are trimmed and an
	// empty value uses MainAgentID ("main").
	OperatorAgent string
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
	llm   *llm.Extractor
	// llmBreaker guards the extractor's endpoint (design V3.3 §3): after 5
	// consecutive failures it opens for 60s so a dying endpoint cannot clog
	// the claim loop. Nil when no extractor is configured.
	llmBreaker *llm.Breaker

	addr           string
	tlsConfig      *tls.Config
	configured     map[string]string // agent id -> explicit/runtime token
	operatorAgent  string
	importMaxBytes int64
	now            func() time.Time

	writer       *WriterQueue
	writerCancel context.CancelFunc

	extractQueue  chan extractionRequest
	extractCancel context.CancelFunc
	extractWG     sync.WaitGroup

	// extractionDropped counts events the in-memory queue had to shed. It is
	// surfaced through doctor so silent capture loss stays observable.
	extractionDropped atomic.Int64
	// extractionRejected counts events the quality gate turned away. Like
	// extractionDropped it is surfaced through doctor so loss stays observable.
	extractionRejected atomic.Int64
	// consolidateRejected counts procedures the verifier turned away (V4.3 §2).
	consolidateRejected atomic.Int64
	// lastRequestUnix tracks when the most recent HTTP request arrived,
	// so the Sleep-time Worker knows when the daemon is idle. Atomic to
	// avoid contending with the server's RWMutex on every request.
	lastRequestUnix atomic.Int64

	// stateSettings carries the V5.1 query-time staleness knobs parsed from
	// the environment once at construction: the state horizon, the injection
	// staleness limit, and the unverified-state retention line for prune.
	stateSettings stateSettings
	// runtimePath is the runtime.json location the server was built from;
	// the watcher derives its watch.json location from it.
	runtimePath string
	// watchFailures counts probe or commit failures in the observation
	// channel so silent watcher loss stays doctor-visible.
	watchFailures atomic.Int64
}

// stateSettings holds the V5.1 fact-lifecycle tunables. Defaults match the
// design: horizon 336h, injection limit 2 horizons, retention 4320h.
type stateSettings struct {
	horizon   time.Duration
	injectLim float64
	retention time.Duration
}

// stateSettingsFromEnv reads ZMEM_STATE_HORIZON (Go duration or seconds),
// ZMEM_STALE_INJECT (float), and ZMEM_STATE_RETENTION (Go duration or
// seconds). Invalid values fall back to the design defaults, never error.
func stateSettingsFromEnv() stateSettings {
	settings := stateSettings{horizon: 336 * time.Hour, injectLim: 2, retention: 4320 * time.Hour}
	if raw := strings.TrimSpace(os.Getenv("ZMEM_STATE_HORIZON")); raw != "" {
		if parsed, ok := parseDurationOrSeconds(raw); ok && parsed > 0 {
			settings.horizon = parsed
		}
	}
	if raw := strings.TrimSpace(os.Getenv("ZMEM_STALE_INJECT")); raw != "" {
		if parsed, err := strconv.ParseFloat(raw, 64); err == nil && parsed > 0 {
			settings.injectLim = parsed
		}
	}
	if raw := strings.TrimSpace(os.Getenv("ZMEM_STATE_RETENTION")); raw != "" {
		if parsed, ok := parseDurationOrSeconds(raw); ok && parsed > 0 {
			settings.retention = parsed
		}
	}
	return settings
}

// parseDurationOrSeconds accepts "336h" style durations or a bare second
// count like "1209600".
func parseDurationOrSeconds(raw string) (time.Duration, bool) {
	if parsed, err := time.ParseDuration(raw); err == nil {
		return parsed, true
	}
	seconds, err := strconv.ParseFloat(raw, 64)
	if err != nil {
		return 0, false
	}
	return time.Duration(seconds * float64(time.Second)), true
}

// New validates the configuration and constructs a server around st. It
// rejects a non-loopback bind host and never opens a listener itself.
func New(st *store.Store, cfg Config) (*Server, error) {
	if st == nil {
		return nil, errors.New("daemon: store is required")
	}
	segment.Warm()
	// The extractor only powers optional LLM features (auto-extraction and
	// consolidation). A broken or missing OpenCode/LLM configuration must not
	// block the core daemon: degrade to "extraction disabled" and keep the real
	// cause visible in the log so the operator can fix it later.
	llmExtractor, err := llm.FromEnvironmentOrOpenCode()
	if err != nil {
		log.Printf("zmem: LLM extractor unavailable, auto-extraction disabled: %v", err)
		llmExtractor = nil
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

	stateCfg := stateSettingsFromEnv()

	certFile := strings.TrimSpace(cfg.TLSCertFile)
	if certFile == "" {
		certFile = strings.TrimSpace(runtime.TLSCertFile)
	}
	keyFile := strings.TrimSpace(cfg.TLSKeyFile)
	if keyFile == "" {
		keyFile = strings.TrimSpace(runtime.TLSKeyFile)
	}
	tlsConfig, err := loadTLSConfig(certFile, keyFile)
	if err != nil {
		return nil, err
	}
	if err := validateListenAddr(addr, tlsConfig != nil); err != nil {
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

	operatorAgent := strings.TrimSpace(cfg.OperatorAgent)
	if operatorAgent == "" {
		operatorAgent = MainAgentID
	}

	writer := NewWriterQueue(WriterConfig{
		QueueSize:  cfg.WriteQueueSize,
		RateLimit:  cfg.WriteRateLimit,
		RateWindow: cfg.WriteRateWindow,
	})
	writerCtx, writerCancel := context.WithCancel(context.Background())
	writer.Run(writerCtx)
	extractCtx, extractCancel := context.WithCancel(context.Background())

	server := &Server{
		store:          st,
		llm:            llmExtractor,
		addr:           addr,
		tlsConfig:      tlsConfig,
		configured:     tokens,
		operatorAgent:  operatorAgent,
		importMaxBytes: maxBytes,
		now:            time.Now,
		runtimePath:    strings.TrimSpace(cfg.RuntimePath),
		writer:         writer,
		writerCancel:   writerCancel,
		extractQueue:   make(chan extractionRequest, extractionQueueSize),
		extractCancel:  extractCancel,
		stateSettings:  stateCfg,
	}
	if llmExtractor != nil {
		server.llmBreaker = llm.NewBreaker(5, 60*time.Second)
	}
	server.startExtractionWorker(extractCtx)
	server.startRunSweeper(extractCtx)
	server.startPruneSweeper(extractCtx)
	server.startConsolidateWorker(extractCtx)
	server.startConsolidateSweeper(extractCtx)
	server.startWatcher(extractCtx)
	return server, nil
}

// Addr returns the validated listener address.
func (s *Server) Addr() string {
	if s == nil {
		return ""
	}
	return s.addr
}

// loadTLSConfig loads an opt-in server certificate. Both files must be
// supplied together; the minimum accepted protocol is TLS 1.2.
func loadTLSConfig(certFile, keyFile string) (*tls.Config, error) {
	if certFile == "" && keyFile == "" {
		return nil, nil
	}
	if certFile == "" || keyFile == "" {
		return nil, errors.New("daemon: TLS requires both a certificate and a key file")
	}
	certificate, err := tls.LoadX509KeyPair(certFile, keyFile)
	if err != nil {
		return nil, fmt.Errorf("daemon: load TLS certificate: %w", err)
	}
	return &tls.Config{
		Certificates: []tls.Certificate{certificate},
		MinVersion:   tls.VersionTLS12,
	}, nil
}

// validateListenAddr requires an explicit port and host. Loopback hosts are
// valid over plain HTTP; every non-loopback host requires TLS. Empty hosts
// such as ":7717" bind every interface and remain rejected.
func validateListenAddr(addr string, tlsEnabled bool) error {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return fmt.Errorf("daemon: invalid listen address %q: %w", addr, err)
	}
	if strings.TrimSpace(port) == "" {
		return fmt.Errorf("daemon: listen address %q has no port", addr)
	}
	if host == "" {
		return fmt.Errorf("daemon: listen address %q binds every interface; use a loopback host or enable TLS with an explicit host", addr)
	}
	if isLoopbackHost(host) {
		return nil
	}
	if !tlsEnabled {
		return fmt.Errorf("daemon: listen host %q is not loopback; configure TLS for a remote bind", host)
	}
	return nil
}

// isLoopbackHost accepts IPv4 127.0.0.0/8, IPv6 ::1, and the hostname
// localhost.
func isLoopbackHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}
