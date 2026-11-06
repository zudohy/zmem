package bench

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"testing"
	"time"

	"memory-core/internal/retrieval"
	"memory-core/internal/store"
)

const (
	benchNamespace     = "bench-ns"
	benchAgent         = "bench-agent"
	benchAtomCount     = 10000
	benchEventCount    = 100000
	benchQueryPasses   = 4
	benchQueryLimit    = 20
	benchSearchP95     = 100 * time.Millisecond
	benchSeedBatch     = 500
	benchQueryFile     = "../retrieval/testdata/golden_queries.json"
	benchExpectedQuery = 50
)

// TestSearchP95 seeds exactly 10,000 active atoms and 100,000 source events,
// then measures 200 queries (the 50 golden queries four times) through the
// production FTS retrieval lane with one fixed filter set. It asserts p95 <
// 100 ms and logs p50/p95/p99 plus hardware.
func TestSearchP95(t *testing.T) {
	queries := loadBenchQueries(t)
	s := openBenchStore(t)
	seedBenchTenant(t, s)
	seedBenchAtoms(t, s, queries)
	seedBenchSourceEvents(t, s)
	if err := s.RebuildFTS(context.Background()); err != nil {
		t.Fatalf("RebuildFTS: %v", err)
	}

	assertBenchCount(t, s, `SELECT COUNT(*) FROM memory_atoms WHERE status = 'active'`, benchAtomCount)
	assertBenchCount(t, s, `SELECT COUNT(*) FROM source_events`, benchEventCount)
	assertBenchCount(t, s, `SELECT COUNT(*) FROM memory_fts`, benchAtomCount)

	ctx := context.Background()
	lane := retrieval.NewFTSLane(s)
	filter := retrieval.Filter{
		NamespaceID:     benchNamespace,
		OwnerAgent:      benchAgent,
		Limit:           benchQueryLimit,
		IncludeInactive: false,
	}
	for _, query := range queries {
		hits, err := lane.Search(ctx, query, filter)
		if err != nil {
			t.Fatalf("warm-up search %q: %v", query, err)
		}
		if len(hits) == 0 {
			t.Fatalf("warm-up search %q returned no hits; seed text is not query-relevant", query)
		}
	}

	durations := make([]time.Duration, 0, len(queries)*benchQueryPasses)
	for pass := 0; pass < benchQueryPasses; pass++ {
		for _, query := range queries {
			start := time.Now()
			hits, err := lane.Search(ctx, query, filter)
			elapsed := time.Since(start)
			if err != nil {
				t.Fatalf("measured search %q pass %d: %v", query, pass, err)
			}
			if len(hits) == 0 {
				t.Fatalf("measured search %q pass %d returned no hits", query, pass)
			}
			durations = append(durations, elapsed)
		}
	}
	if len(durations) != len(queries)*benchQueryPasses {
		t.Fatalf("measured %d queries, want %d", len(durations), len(queries)*benchQueryPasses)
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
	t.Logf("search: atoms=%d events=%d queries=%d limit=%d p50=%s p95=%s p99=%s min=%s max=%s",
		benchAtomCount, benchEventCount, len(durations), benchQueryLimit,
		p50, p95, p99, sorted[0], sorted[len(sorted)-1])
	if p95 >= benchSearchP95 {
		t.Fatalf("search p95 = %s, want < %s (p50=%s p99=%s)", p95, benchSearchP95, p50, p99)
	}
}

func openBenchStore(t *testing.T) *store.Store {
	t.Helper()
	s, err := store.Open(filepath.Join(t.TempDir(), "memory.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func loadBenchQueries(t *testing.T) []string {
	t.Helper()
	raw, err := os.ReadFile(benchQueryFile)
	if err != nil {
		t.Fatalf("read golden queries %s: %v", benchQueryFile, err)
	}
	var entries []struct {
		Query string `json:"query"`
	}
	if err := json.Unmarshal(raw, &entries); err != nil {
		t.Fatalf("decode golden queries: %v", err)
	}
	if len(entries) != benchExpectedQuery {
		t.Fatalf("golden query count = %d, want %d", len(entries), benchExpectedQuery)
	}
	queries := make([]string, 0, len(entries))
	for _, entry := range entries {
		if entry.Query == "" {
			t.Fatal("golden query is empty")
		}
		queries = append(queries, entry.Query)
	}
	return queries
}

func seedBenchTenant(t *testing.T, s *store.Store) {
	t.Helper()
	now := time.Now().UTC().UnixMicro()
	if err := s.WithWriteTx(context.Background(), func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(context.Background(),
			`INSERT INTO namespaces (id, name, created_at) VALUES (?, ?, ?)`,
			benchNamespace, benchNamespace, now); err != nil {
			return err
		}
		_, err := tx.ExecContext(context.Background(),
			`INSERT INTO agents (id, namespace_id, name, created_at) VALUES (?, ?, ?, ?)`,
			benchAgent, benchNamespace, benchAgent, now)
		return err
	}); err != nil {
		t.Fatalf("seed bench tenant: %v", err)
	}
}

func seedBenchAtoms(t *testing.T, s *store.Store, queries []string) {
	t.Helper()
	ctx := context.Background()
	now := time.Now().UTC()
	for start := 0; start < benchAtomCount; start += benchSeedBatch {
		end := start + benchSeedBatch
		if end > benchAtomCount {
			end = benchAtomCount
		}
		if err := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
			statement, err := tx.PrepareContext(ctx,
				`INSERT INTO memory_atoms (
				     id, root_id, version, namespace_id, owner_agent, visibility, kind,
				     text, subject_name, predicate, object_literal, object_literal_type,
				     qualifiers, evidence_span, trust, confidence, importance, status,
				     recorded_at, access_count, content_hash)
				 VALUES (?, ?, 1, ?, ?, 'namespace', 'fact', ?, 'BenchSubject', 'mentions', ?,
				         'text', '{}', ?, 'user', 0.9, 0.5, 'active', ?, 0, ?)`)
			if err != nil {
				return err
			}
			defer func() { _ = statement.Close() }()
			for i := start; i < end; i++ {
				query := queries[i%len(queries)]
				text := fmt.Sprintf("%s benchmark atom %05d unique%05d", query, i, i)
				id := fmt.Sprintf("bench-atom-%05d", i)
				if _, err := statement.ExecContext(ctx,
					id, id, benchNamespace, benchAgent, text, text, text,
					now.Add(-time.Duration(i%90)*24*time.Hour).UnixMicro(),
					fmt.Sprintf("bench-hash-%05d", i)); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			t.Fatalf("seed bench atoms %d-%d: %v", start, end, err)
		}
	}
}

func seedBenchSourceEvents(t *testing.T, s *store.Store) {
	t.Helper()
	ctx := context.Background()
	now := time.Now().UTC()
	for start := 0; start < benchEventCount; start += 5000 {
		end := start + 5000
		if end > benchEventCount {
			end = benchEventCount
		}
		if err := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
			statement, err := tx.PrepareContext(ctx,
				`INSERT INTO source_events (
				     id, namespace_id, agent_id, type, content, content_hash, trust, recorded_at)
				 VALUES (?, ?, ?, 'message', ?, ?, 'user', ?)`)
			if err != nil {
				return err
			}
			defer func() { _ = statement.Close() }()
			for i := start; i < end; i++ {
				id := fmt.Sprintf("bench-event-%06d", i)
				content := fmt.Sprintf("benchmark source event %06d with stable text", i)
				if _, err := statement.ExecContext(ctx,
					id, benchNamespace, benchAgent, content,
					fmt.Sprintf("bench-event-hash-%06d", i),
					now.Add(-time.Duration(i%120)*time.Hour).UnixMicro()); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			t.Fatalf("seed bench source events %d-%d: %v", start, end, err)
		}
	}
}

func assertBenchCount(t *testing.T, s *store.Store, query string, want int) {
	t.Helper()
	var got int
	if err := s.WithWriteTx(context.Background(), func(tx *sql.Tx) error {
		return tx.QueryRowContext(context.Background(), query).Scan(&got)
	}); err != nil {
		t.Fatalf("count query %q: %v", query, err)
	}
	if got != want {
		t.Fatalf("count %q = %d, want %d", query, got, want)
	}
}

func percentile(durations []time.Duration, p float64) time.Duration {
	if len(durations) == 0 {
		return 0
	}
	sorted := append([]time.Duration(nil), durations...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i] < sorted[j] })
	index := int(math.Ceil(p/100*float64(len(sorted)))) - 1
	if index < 0 {
		index = 0
	}
	if index >= len(sorted) {
		index = len(sorted) - 1
	}
	return sorted[index]
}
