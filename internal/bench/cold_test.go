package bench

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"testing"
	"time"

	"memory-core/internal/daemon"
	"memory-core/internal/store"
)

const (
	coldStartIterations = 20
	coldStartP95Budget  = 30 * time.Millisecond
)

// TestColdStartP95 measures the in-process cold path from a fresh store to a
// healthy daemon: twenty independent launches, each opening a new database
// (which runs the full migration set), constructing the daemon, starting an
// HTTP listener, and completing GET /health. It asserts p95 < 30 ms and logs
// p50/p95/p99/max plus hardware.
//
// The measurement is deliberately in-process: it times the daemon bootstrap
// the operator waits on, not OS process creation. A real binary launch adds
// process creation (~66 ms measured on this Windows host), which is outside the
// daemon's own startup budget and is not what IS-2 bounds.
func TestColdStartP95(t *testing.T) {
	client := &http.Client{
		Timeout:   10 * time.Second,
		Transport: &http.Transport{DisableKeepAlives: true},
	}
	t.Cleanup(client.CloseIdleConnections)

	durations := make([]time.Duration, 0, coldStartIterations)
	for iteration := 0; iteration < coldStartIterations; iteration++ {
		path := filepath.Join(t.TempDir(), "memory.db")
		elapsed, err := coldHealthProbe(client, path)
		if err != nil {
			t.Fatalf("cold start iteration %d: %v", iteration, err)
		}
		durations = append(durations, elapsed)
	}
	if len(durations) != coldStartIterations {
		t.Fatalf("measured %d launches, want %d", len(durations), coldStartIterations)
	}

	p50 := percentile(durations, 50)
	p95 := percentile(durations, 95)
	p99 := percentile(durations, 99)
	sorted := append([]time.Duration(nil), durations...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i] < sorted[j] })
	cpu := os.Getenv("PROCESSOR_IDENTIFIER")
	if cpu == "" {
		cpu = "unknown"
	}
	t.Logf("hardware: os=%s arch=%s cpus=%d cpu=%q", runtime.GOOS, runtime.GOARCH, runtime.NumCPU(), cpu)
	t.Logf("cold start: launches=%d launch=in-process p50=%s p95=%s p99=%s min=%s max=%s",
		len(durations), p50, p95, p99, sorted[0], sorted[len(sorted)-1])
	if p95 >= coldStartP95Budget {
		t.Fatalf("cold start p95 = %s, want < %s (p50=%s p99=%s max=%s)",
			p95, coldStartP95Budget, p50, p99, sorted[len(sorted)-1])
	}
}

// coldHealthProbe performs one fresh-store daemon bootstrap followed by one
// /health round trip and returns the elapsed bootstrap time. The listener is
// fully started before the request, so no sleep or polling is involved.
func coldHealthProbe(client *http.Client, path string) (time.Duration, error) {
	start := time.Now()

	st, err := store.Open(path)
	if err != nil {
		return 0, fmt.Errorf("store.Open: %w", err)
	}
	server, err := daemon.New(st, daemon.Config{Addr: "127.0.0.1:0"})
	if err != nil {
		_ = st.Close()
		return 0, fmt.Errorf("daemon.New: %w", err)
	}
	httpServer := httptest.NewServer(server.Handler())
	defer func() {
		httpServer.Close()
		_ = server.Close()
		_ = st.Close()
	}()

	resp, err := client.Get(httpServer.URL + "/health")
	if err != nil {
		return 0, fmt.Errorf("GET /health: %w", err)
	}
	body, readErr := io.ReadAll(resp.Body)
	closeErr := resp.Body.Close()
	elapsed := time.Since(start)
	if readErr != nil {
		return 0, fmt.Errorf("read /health: %w", readErr)
	}
	if closeErr != nil {
		return 0, fmt.Errorf("close /health body: %w", closeErr)
	}
	if resp.StatusCode != http.StatusOK {
		return 0, fmt.Errorf("GET /health status = %d, want 200 (body %s)", resp.StatusCode, body)
	}
	var health struct {
		Status string `json:"status"`
	}
	if err := json.Unmarshal(body, &health); err != nil {
		return 0, fmt.Errorf("decode /health: %w", err)
	}
	if health.Status != "ok" {
		return 0, fmt.Errorf("health status = %q, want ok", health.Status)
	}
	return elapsed, nil
}
