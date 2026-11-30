package daemon

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"zmem/internal/domain"
)

func TestV5WatcherDualBranch(t *testing.T) {
	ctx := context.Background()
	st := openRESTStore(t)
	const ns = "ns-v5-watch"
	now := time.Now().UTC()
	if _, err := st.CreateNamespace(ctx, domain.Namespace{ID: ns, Name: ns, CreatedAt: now}); err != nil {
		t.Fatalf("create namespace: %v", err)
	}
	if _, err := st.CreateAgent(ctx, domain.Agent{
		ID:          "watch-agent",
		NamespaceID: ns,
		Name:        "watch-agent",
		TokenHash:   tokenHash("v5-watch-token"),
		CreatedAt:   now,
	}); err != nil {
		t.Fatalf("create agent: %v", err)
	}
	server, err := New(st, Config{Addr: DefaultAddr, OperatorAgent: "watch-agent"})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = server.Close() })

	target := filepath.Join(t.TempDir(), "probe-target.txt")
	if err := os.WriteFile(target, []byte("first-value"), 0o600); err != nil {
		t.Fatalf("write probe target: %v", err)
	}

	entry := WatchEntry{
		Name:      "watch-test",
		Probe:     "file-hash",
		Args:      []any{target},
		Namespace: ns,
		Predicate: "observed_value",
	}

	value, err := runWatchProbe(ctx, entry)
	if err != nil {
		t.Fatalf("probe: %v", err)
	}
	w := &watcher{server: server, period: time.Hour}

	if err := w.commitWatchValue(entry, value); err != nil {
		t.Fatalf("first commit: %v", err)
	}
	first := server.findWatchAtom(ns, entry.Name, "observed_value")
	if first == nil {
		t.Fatal("first watch atom missing")
	}
	if first.Claim.Object.Literal != value {
		t.Fatalf("first value = %q, want %q", first.Claim.Object.Literal, value)
	}
	if first.FactClass != domain.FactClassState || first.Trust != domain.TrustTool {
		t.Fatalf("first atom fact_class=%q trust=%q, want state/tool", first.FactClass, first.Trust)
	}
	if first.VerifiedAt == nil {
		t.Fatal("first atom has no verified_at")
	}

	earlier := first.VerifiedAt.Add(-time.Hour)
	if err := st.RecordVerification(ctx, first.ID, "watch:watch-test", earlier); err != nil {
		t.Fatalf("preset stale verification: %v", err)
	}
	if err := w.commitWatchValue(entry, value); err != nil {
		t.Fatalf("same-value commit: %v", err)
	}
	again := server.findWatchAtom(ns, entry.Name, "observed_value")
	if again == nil || again.ID != first.ID {
		t.Fatalf("same-value run replaced the atom instead of verifying it")
	}
	if !again.VerifiedAt.After(earlier) {
		t.Fatalf("verified_at not refreshed: %v", again.VerifiedAt)
	}
	if again.Claim.Qualifiers["corroborated_by"] != "watch:watch-test" {
		t.Fatalf("corroborated_by = %q", again.Claim.Qualifiers["corroborated_by"])
	}

	if err := os.WriteFile(target, []byte("second-value"), 0o600); err != nil {
		t.Fatalf("rewrite probe target: %v", err)
	}
	newValue, err := runWatchProbe(ctx, entry)
	if err != nil {
		t.Fatalf("reprobe: %v", err)
	}
	if newValue == value {
		t.Fatal("probe value did not change after rewrite")
	}
	if err := w.commitWatchValue(entry, newValue); err != nil {
		t.Fatalf("changed-value commit: %v", err)
	}
	retired, err := st.GetAtom(ctx, first.ID)
	if err != nil {
		t.Fatalf("reload first atom: %v", err)
	}
	if retired.Status != domain.StatusSuperseded {
		t.Fatalf("old watch atom status = %q, want superseded", retired.Status)
	}
	current := server.findWatchAtom(ns, entry.Name, "observed_value")
	if current == nil || current.Claim.Object.Literal != newValue {
		t.Fatalf("replacement value = %v, want %q", current, newValue)
	}
}

func TestV5WatchProbeValidation(t *testing.T) {
	ctx := context.Background()
	if _, err := runWatchProbe(ctx, WatchEntry{Name: "x", Probe: "exec", Args: []any{"rm -rf /"}}); err == nil {
		t.Fatal("unknown probe type accepted, want error")
	}
	if _, err := runWatchProbe(ctx, WatchEntry{Name: "x", Probe: "http-health", Args: []any{"file:///etc/passwd"}}); err == nil {
		t.Fatal("non-http URL accepted, want error")
	}
	if _, err := runWatchProbe(ctx, WatchEntry{Name: "x", Probe: "git-rev", Args: []any{}}); err == nil {
		t.Fatal("missing arg accepted, want error")
	}
}
