package security

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// TestDepsAllowlist proves the committed allowlist is byte-for-byte equivalent
// to the actual module graph. It only reads deps.allow: the checker never
// regenerates or rewrites the file it audits.
func TestDepsAllowlist(t *testing.T) {
	root := repoRoot(t)
	allowPath := filepath.Join(root, "deps.allow")
	raw, err := os.ReadFile(allowPath)
	if err != nil {
		t.Fatalf("read deps.allow: %v", err)
	}
	if bytes.Contains(raw, []byte("\r")) {
		t.Fatal("deps.allow must use LF line endings")
	}
	if !bytes.HasSuffix(raw, []byte("\n")) {
		t.Fatal("deps.allow must end with a newline")
	}
	expected := strings.Split(strings.TrimSuffix(string(raw), "\n"), "\n")
	if len(expected) == 0 || expected[0] == "" {
		t.Fatal("deps.allow is empty")
	}

	cmd := exec.Command(resolveGo(t), "list", "-m", "all")
	cmd.Dir = root
	cmd.Env = os.Environ()
	output, err := cmd.Output()
	if err != nil {
		if exitErr, ok := err.(*exec.ExitError); ok {
			t.Fatalf("go list -m all failed: %v\n%s", err, exitErr.Stderr)
		}
		t.Fatalf("go list -m all failed: %v", err)
	}
	actual := normalizeModuleList(string(output))

	if strings.Join(expected, "\n") != strings.Join(actual, "\n") {
		t.Fatalf("deps.allow does not match `go list -m all`\n%s", allowlistDiff(expected, actual))
	}
}

// repoRoot walks up from the package working directory until it finds go.mod.
func repoRoot(t *testing.T) string {
	t.Helper()

	dir, err := os.Getwd()
	if err != nil {
		t.Fatalf("get working directory: %v", err)
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			break
		}
		dir = parent
	}
	t.Fatalf("could not find go.mod above %s", dir)
	return ""
}

// resolveGo prefers PATH but falls back to the GOROOT that built this test
// binary, so the audit works on a shell that has not exported Go.
func resolveGo(t *testing.T) string {
	t.Helper()

	if path, err := exec.LookPath("go"); err == nil {
		return path
	}
	name := "go"
	if runtime.GOOS == "windows" {
		name = "go.exe"
	}
	if root := runtime.GOROOT(); root != "" {
		candidate := filepath.Join(root, "bin", name)
		if info, err := os.Stat(candidate); err == nil && !info.IsDir() {
			return candidate
		}
	}
	t.Fatal("go executable not found; put go on PATH or set GOROOT")
	return ""
}

// normalizeModuleList converts `go list -m all` lines into module@version,
// preserving order. The main module has no version and stays bare.
func normalizeModuleList(raw string) []string {
	lines := make([]string, 0, 32)
	for _, line := range strings.Split(strings.ReplaceAll(raw, "\r\n", "\n"), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) >= 2 {
			lines = append(lines, fields[0]+"@"+fields[1])
			continue
		}
		lines = append(lines, fields[0])
	}
	return lines
}

// allowlistDiff prints the first differing lines in a stable, readable form.
func allowlistDiff(expected, actual []string) string {
	var report strings.Builder
	limit := len(expected)
	if len(actual) > limit {
		limit = len(actual)
	}
	differences := 0
	for i := 0; i < limit; i++ {
		var want, got string
		if i < len(expected) {
			want = expected[i]
		}
		if i < len(actual) {
			got = actual[i]
		}
		if want == got {
			continue
		}
		fmt.Fprintf(&report, "line %d:\n  deps.allow: %q\n  go list:    %q\n", i+1, want, got)
		differences++
		if differences == 10 {
			report.WriteString("... more differences omitted\n")
			break
		}
	}
	return report.String()
}
