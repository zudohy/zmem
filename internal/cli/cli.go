// Package cli implements the zmem command surface. Run is the single entry
// point: it parses global flags, selects a command, and maps every outcome to a
// process exit code (0 success, 1 runtime error, 2 usage error).
//
// Commands are daemon-aware. Before any data command the CLI reads runtime.json
// and probes GET /health with a short timeout. A healthy daemon receives every
// operation over HTTP with the main agent token; otherwise the command opens
// <home>/zmem.db directly. The database is never opened while a healthy
// daemon is using it.
package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"

	"zmem/internal/export"
	"zmem/internal/store"
)

// Version is the build version printed by --version. cmd/zmem overrides it with
// its linker-injected value before calling Run.
var Version = "0.0.0-dev"

// Commit and Date are optional build metadata printed by --version. cmd/zmem
// overrides them with linker-injected values; they stay empty for development
// builds so the original single-line output is unchanged.
var (
	Commit = ""
	Date   = ""
)

const (
	defaultNamespace  = "default"
	defaultBackupKeep = 3
	defaultAgent      = "main"
	// defaultLimit mirrors the daemon and retrieval default search/list limit.
	defaultLimit = 20
	// maxCandidateLimit matches the daemon's candidate pool for visibility
	// filtering before the caller's requested limit is applied.
	maxCandidateLimit = 1000
)

// usage documents the complete command surface and the home layout.
const usage = `zmem - local-first memory system

Usage:
  zmem [--home <dir>] [--json] <command> [flags]

Global flags (accepted before or after the command):
  --home <dir>  Memory home directory (default: ZMEM_HOME or <user home>/.zmem)
  --json        One JSON document on stdout; errors are JSON on stderr

Home layout:
  <home>/zmem.db     SQLite store (WAL)
  <home>/runtime.json  daemon address, pid, and per-agent plaintext tokens
  <home>/zmem.lock      exclusive daemon lock
  <home>/daemon.pid    running daemon pid
  <home>/daemon.log    daemon stdout/stderr

Commands:
  init                                    Create the home, default namespace, and main agent
  add <text|-> [--visibility private|namespace|global] [--llm]
                                         Add a memory (reads stdin for -)
  search <query> [--limit N]              Search memory
  get <id>                               Read one atom
  list [--include-inactive] [--limit N]  List atoms
  update <id> --status S                  Set status: deleted, expired, active
  delete <id>                             Soft-delete an atom (alias: forget)
  export <path>                           Write a .mem archive
  import <path> [--force]                 Replace the store from a .mem archive
  reextract --source <event-id> [--apply] Diff or apply extraction for one event
  doctor                                 Check integrity and report counts
	prune                                  Soft-expire atoms whose TTL has passed
	classify [--apply]                     V5.1 fact migration: classify fact atoms, backfill verified_at
	confirm <atom-id>                      V5.1 user verification: refresh an atom's verified_at
  daemon [--addr H:P] [--tls-cert F --tls-key F]
                                         Run the foreground daemon (exclusive lock)
  daemon start [--addr H:P] [--tls-cert F --tls-key F]
  daemon stop|status                     Manage the daemon
  mcp --stdio                            Run the MCP JSON-RPC bridge over stdio
  runs list [--session ID] [--limit N]    List captured runs, newest first
  runs show <run-id>                     Show one run and its steps
  event show <event-id> [--body]         Show one source event, optionally its payload
  ui [--addr H:P]                         Serve the read-only zmem Inspector (default 127.0.0.1:7718)

Loopback binds use plain HTTP by default. A non-loopback --addr requires
--tls-cert and --tls-key. runtime.json publishes the resulting client URL.

Exit codes: 0 success, 1 runtime error, 2 usage error.
`

// app carries the parsed global options and the process streams.
type app struct {
	home   string
	json   bool
	stdout io.Writer
	stderr io.Writer
	stdin  io.Reader
}

// exitError is a classified failure. usage errors exit 2; everything else 1.
type exitError struct {
	code    string
	message string
	usage   bool
}

func (e *exitError) Error() string { return e.message }

func failf(code, format string, args ...any) error {
	return &exitError{code: code, message: fmt.Sprintf(format, args...)}
}

func usagef(format string, args ...any) error {
	return &exitError{code: "usage", message: fmt.Sprintf(format, args...), usage: true}
}

// commandFunc is the shape of every subcommand handler.
type commandFunc func(*app, []string) error

// commands is the documented command surface. "__serve" is hidden: daemon
// start spawns it in a child process.
var commands = map[string]commandFunc{
	"init":      cmdInit,
	"add":       cmdAdd,
	"search":    cmdSearch,
	"runs":      cmdRuns,
	"event":     cmdEvent,
	"get":       cmdGet,
	"list":      cmdList,
	"update":    cmdUpdate,
	"delete":    cmdDelete,
	"forget":    cmdDelete,
	"export":    cmdExport,
	"import":    cmdImport,
	"reextract": cmdReextract,
	"doctor":    cmdDoctor,
	"prune":     cmdPrune,
	"classify":  cmdClassify,
	"confirm":   cmdConfirm,
	"daemon":    cmdDaemon,
	"mcp":       cmdMCP,
	"ui":        cmdUI,
	"__serve":   cmdServe,
}

// Run parses args and executes one command. It never calls os.Exit.
func Run(args []string, stdout, stderr io.Writer) int {
	if stdout == nil {
		stdout = io.Discard
	}
	if stderr == nil {
		stderr = io.Discard
	}
	a := &app{stdout: stdout, stderr: stderr, stdin: os.Stdin}

	rest, err := a.parseGlobals(args)
	if err != nil {
		return a.report(err)
	}
	if a.home == "" {
		if envHome := firstEnv("ZMEM_HOME", "MEM_HOME", "MEMORY_HOME"); envHome != "" {
			a.home = envHome
		} else {
			home, homeErr := os.UserHomeDir()
			if homeErr != nil || strings.TrimSpace(home) == "" {
				return a.report(failf("home", "could not determine the user home directory; pass --home"))
			}
			a.home = filepath.Join(home, ".zmem")
		}
	}

	if len(rest) == 0 {
		fmt.Fprint(a.stderr, usage)
		return 2
	}

	switch rest[0] {
	case "--version", "-version", "version":
		fmt.Fprintf(a.stdout, "zmem %s (%s/%s)", Version, runtime.GOOS, runtime.GOARCH)
		if Commit != "" {
			fmt.Fprintf(a.stdout, " commit %s", Commit)
		}
		if Date != "" {
			fmt.Fprintf(a.stdout, " built %s", Date)
		}
		fmt.Fprintln(a.stdout)
		return 0
	case "help", "--help", "-h":
		fmt.Fprint(a.stdout, usage)
		return 0
	}

	handler, ok := commands[rest[0]]
	if !ok {
		if a.json {
			return a.report(usagef("unknown command %q", rest[0]))
		}
		fmt.Fprintf(a.stderr, "zmem: unknown command %q\n\n", rest[0])
		fmt.Fprint(a.stderr, usage)
		return 2
	}

	if err := handler(a, rest[1:]); err != nil {
		return a.report(err)
	}
	return 0
}

// parseGlobals removes --home and --json from any position and returns the
// remaining command arguments.
func (a *app) parseGlobals(args []string) ([]string, error) {
	rest := make([]string, 0, len(args))
	for i := 0; i < len(args); i++ {
		arg := args[i]
		switch {
		case arg == "--":
			rest = append(rest, args[i+1:]...)
			return rest, nil
		case arg == "--home":
			i++
			if i >= len(args) || strings.TrimSpace(args[i]) == "" {
				return nil, usagef("--home requires a directory")
			}
			a.home = args[i]
		case strings.HasPrefix(arg, "--home="):
			value := strings.TrimPrefix(arg, "--home=")
			if strings.TrimSpace(value) == "" {
				return nil, usagef("--home requires a directory")
			}
			a.home = value
		case arg == "--json":
			a.json = true
		case strings.HasPrefix(arg, "--json="):
			value, err := strconv.ParseBool(strings.TrimPrefix(arg, "--json="))
			if err != nil {
				return nil, usagef("--json must be true or false")
			}
			a.json = value
		default:
			rest = append(rest, arg)
		}
	}
	return rest, nil
}

// report writes one classified failure and returns its exit code.
func (a *app) report(err error) int {
	var classified *exitError
	if !errors.As(err, &classified) {
		classified = &exitError{code: "error", message: safeError(err)}
	}
	if a.json {
		_ = encodeJSON(a.stderr, errorEnvelope{Error: errorBody{
			Code:    classified.code,
			Message: classified.message,
		}})
	} else {
		fmt.Fprintf(a.stderr, "zmem: %s\n", classified.message)
	}
	if classified.usage {
		return 2
	}
	return 1
}

// respond emits the JSON document in JSON mode or calls the human renderer.
func (a *app) respond(document any, human func(io.Writer)) error {
	if a.json {
		if err := encodeJSON(a.stdout, document); err != nil {
			return failf("output", "could not write output")
		}
		return nil
	}
	if human != nil {
		human(a.stdout)
	}
	return nil
}

// encodeJSON writes one JSON value followed by a newline.
func encodeJSON(w io.Writer, value any) error {
	encoder := json.NewEncoder(w)
	encoder.SetEscapeHTML(false)
	return encoder.Encode(value)
}

// errorBody and errorEnvelope are the stable JSON error shape shared with the
// daemon. Messages never contain tokens, token hashes, or database paths.
type errorBody struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

type errorEnvelope struct {
	Error errorBody `json:"error"`
}

// safeError classifies an unclassified error without exposing storage paths,
// driver text, SQL, or token material.
func safeError(err error) string {
	switch {
	case err == nil:
		return "command failed"
	case errors.Is(err, store.ErrDatabaseBusy):
		return "memory store is busy; retry"
	case errors.Is(err, store.ErrSchemaTooNew):
		return "memory store schema is newer than this binary"
	case errors.Is(err, store.ErrCorruptDatabase):
		return "memory store is corrupt; move the home aside and run zmem init"
	case errors.Is(err, store.ErrIntegrityCheck):
		return "memory store integrity check failed; run zmem doctor"
	case errors.Is(err, store.ErrAtomNotFound):
		return "atom not found"
	case errors.Is(err, store.ErrSourceEventNotFound):
		return "source event not found"
	case errors.Is(err, export.ErrArchiveExists):
		return "export destination already exists"
	case errors.Is(err, export.ErrTargetNotEmpty):
		return "import target is not empty; pass --force"
	case errors.Is(err, export.ErrSchemaMismatch):
		return "archive schema is not supported"
	case errors.Is(err, export.ErrInvalidArchive),
		errors.Is(err, export.ErrManifestMissing),
		errors.Is(err, export.ErrUnsafePath),
		errors.Is(err, export.ErrChecksumMismatch):
		return "archive is not a valid memory export"
	case errors.Is(err, os.ErrNotExist):
		return "file not found"
	case errors.Is(err, os.ErrPermission):
		return "permission denied"
	default:
		return "command failed"
	}
}

// parseCommandArgs parses long flags anywhere among positionals. Global flags
// have already been removed. A bare "-" is a positional (stdin marker).
func parseCommandArgs(args []string, valueFlags, boolFlags map[string]bool) ([]string, map[string]string, map[string]bool, error) {
	positionals := make([]string, 0, len(args))
	values := make(map[string]string, len(valueFlags))
	bools := make(map[string]bool, len(boolFlags))

	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			positionals = append(positionals, args[i+1:]...)
			break
		}
		if strings.HasPrefix(arg, "--") {
			name, value, hasValue := strings.Cut(strings.TrimPrefix(arg, "--"), "=")
			switch {
			case valueFlags[name]:
				if !hasValue {
					i++
					if i >= len(args) {
						return nil, nil, nil, usagef("--%s requires a value", name)
					}
					value = args[i]
				}
				values[name] = value
			case boolFlags[name]:
				if hasValue {
					parsed, err := strconv.ParseBool(value)
					if err != nil {
						return nil, nil, nil, usagef("--%s must be true or false", name)
					}
					bools[name] = parsed
				} else {
					bools[name] = true
				}
			default:
				return nil, nil, nil, usagef("unknown flag --%s", name)
			}
			continue
		}
		if strings.HasPrefix(arg, "-") && arg != "-" {
			return nil, nil, nil, usagef("unknown flag %s", arg)
		}
		positionals = append(positionals, arg)
	}
	return positionals, values, bools, nil
}

// parseLimit parses a --limit value with the shared default and bounds rules.
func parseLimit(value string, present bool) (int, error) {
	if !present || strings.TrimSpace(value) == "" {
		return defaultLimit, nil
	}
	limit, err := strconv.Atoi(value)
	if err != nil || limit < 0 {
		return 0, usagef("--limit must be a non-negative integer")
	}
	if limit == 0 {
		return defaultLimit, nil
	}
	return limit, nil
}

// firstEnv returns the first non-empty environment value among names. The
// legacy pre-rename variables stay readable so existing installs keep working.
func firstEnv(names ...string) string {
	for _, name := range names {
		if value := strings.TrimSpace(os.Getenv(name)); value != "" {
			return value
		}
	}
	return ""
}
