package daemon

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"memory-core/internal/domain"
	"memory-core/internal/store"
)

// TestConcurrentWriters proves the daemon serializes handler writes, keeps
// memory_events sequences contiguous, recovers from panics, sanitizes busy
// errors, enforces per-agent rate limits, and applies backpressure instead of
// dropping work.
func TestConcurrentWriters(t *testing.T) {
	t.Run("serializes 50 atom commits", testWriterSerializesAtomCommits)
	t.Run("serializes concurrent HTTP writes", testWriterSerializesHTTPWrites)
	t.Run("per-agent fixed window rate limit", testWriterRateLimit)
	t.Run("panic recovers and loop continues", testWriterPanicRecovery)
	t.Run("busy errors are sanitized", testWriterBusySanitization)
	t.Run("bounded queue applies backpressure", testWriterBackpressure)
}

func testWriterSerializesAtomCommits(t *testing.T) {
	t.Helper()
	ctx := context.Background()
	st := openRESTStore(t)
	if _, err := st.CreateNamespace(ctx, domain.Namespace{
		ID:        "ns-writer",
		Name:      "writer serialization",
		CreatedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatalf("create writer namespace: %v", err)
	}
	if _, err := st.CreateAgent(ctx, domain.Agent{
		ID:          "agent-writer",
		NamespaceID: "ns-writer",
		Name:        "agent-writer",
		TokenHash:   tokenHash("writer-test-token"),
		CreatedAt:   time.Now().UTC(),
	}); err != nil {
		t.Fatalf("create writer agent: %v", err)
	}

	queue := NewWriterQueue(WriterConfig{QueueSize: 64, RateLimit: 1000})
	queue.Run(ctx)
	defer queue.Stop()

	const writers = 50
	var active, peak int32
	errs := make(chan error, writers)
	var wg sync.WaitGroup
	for i := 0; i < writers; i++ {
		i := i
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs <- queue.Submit(ctx, "agent-writer", func(taskCtx context.Context) error {
				current := atomic.AddInt32(&active, 1)
				for {
					observed := atomic.LoadInt32(&peak)
					if current <= observed || atomic.CompareAndSwapInt32(&peak, observed, current) {
						break
					}
				}
				defer atomic.AddInt32(&active, -1)
				_, err := st.CommitAtom(taskCtx, serializedAtom(i))
				return err
			})
		}()
	}
	wg.Wait()
	close(errs)

	for err := range errs {
		if err != nil {
			if strings.Contains(strings.ToLower(err.Error()), "database is locked") {
				t.Fatalf("concurrent commit hit a locked database: %v", err)
			}
			t.Fatalf("concurrent commit: %v", err)
		}
	}
	if got := atomic.LoadInt32(&peak); got != 1 {
		t.Fatalf("max concurrent task execution = %d, want 1", got)
	}

	events, err := st.ListEvents(ctx, store.EventFilter{})
	if err != nil {
		t.Fatalf("list memory events: %v", err)
	}
	if len(events) != writers {
		t.Fatalf("memory_events rows = %d, want %d", len(events), writers)
	}
	for i, event := range events {
		if event.Seq != int64(i+1) {
			t.Fatalf("memory_events seq at %d = %d, want %d", i, event.Seq, i+1)
		}
	}
}

func testWriterSerializesHTTPWrites(t *testing.T) {
	t.Helper()
	ctx := context.Background()
	st := openRESTStore(t)
	seedRESTTenants(t, st)

	const writes = 50
	for i := 0; i < writes; i++ {
		insertRESTAtom(t, st, fmt.Sprintf("http-atom-%03d", i), "ns-a", "agent-a",
			fmt.Sprintf("HTTP serialized atom number %03d", i))
	}

	server, err := New(st, Config{
		Addr:           DefaultAddr,
		Tokens:         map[string]string{"agent-a": testTokenA},
		WriteQueueSize: 64,
		WriteRateLimit: 1000,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ts := httptest.NewServer(server.Handler())
	t.Cleanup(ts.Close)
	t.Cleanup(func() { _ = server.Close() })
	client := &http.Client{Timeout: 30 * time.Second}

	posts := runConcurrentHTTP(ctx, writes, func(i int) (int, []byte, error) {
		return doJSONRequest(ctx, client, http.MethodPost, ts.URL+"/v1/events", testTokenA, map[string]any{
			"content":         fmt.Sprintf("Concurrent HTTP source event number %03d", i),
			"type":            "message",
			"idempotency_key": fmt.Sprintf("http-event-%03d", i),
		})
	})
	eventIDs := make(map[string]struct{}, writes)
	for i, result := range posts {
		if result.err != nil {
			t.Fatalf("POST /v1/events %d: %v", i, result.err)
		}
		if result.status != http.StatusCreated {
			t.Fatalf("POST /v1/events %d status = %d, want 201 (body %s)", i, result.status, result.body)
		}
		if strings.Contains(strings.ToLower(string(result.body)), "database is locked") {
			t.Fatalf("POST /v1/events %d leaked a locked-database error: %s", i, result.body)
		}
		event := decodeBody[eventEnvelope](t, result.body)
		if event.Event.ID == "" {
			t.Fatalf("POST /v1/events %d returned an empty event id", i)
		}
		if _, duplicate := eventIDs[event.Event.ID]; duplicate {
			t.Fatalf("POST /v1/events returned duplicate event id %q", event.Event.ID)
		}
		eventIDs[event.Event.ID] = struct{}{}
	}

	patches := runConcurrentHTTP(ctx, writes, func(i int) (int, []byte, error) {
		return doJSONRequest(ctx, client, http.MethodPatch,
			fmt.Sprintf("%s/v1/atoms/http-atom-%03d", ts.URL, i), testTokenA,
			map[string]any{"status": "deleted"})
	})
	for i, result := range patches {
		if result.err != nil {
			t.Fatalf("PATCH atom %d: %v", i, result.err)
		}
		if result.status != http.StatusOK {
			t.Fatalf("PATCH atom %d status = %d, want 200 (body %s)", i, result.status, result.body)
		}
		if strings.Contains(strings.ToLower(string(result.body)), "database is locked") {
			t.Fatalf("PATCH atom %d leaked a locked-database error: %s", i, result.body)
		}
	}

	rest := &restClient{t: t, base: ts.URL, http: client}
	status, _, body := rest.do(http.MethodGet, "/v1/events?limit=200", requestOptions{token: testTokenA})
	if status != http.StatusOK {
		t.Fatalf("GET /v1/events status = %d, want 200 (body %s)", status, body)
	}
	events := decodeBody[eventsEnvelope](t, body).Events
	if len(events) != writes*2 {
		t.Fatalf("memory_events after HTTP writes = %d, want %d", len(events), writes*2)
	}
	for i, event := range events {
		if event.Seq != int64(i+1) {
			t.Fatalf("HTTP memory_events seq at %d = %d, want %d", i, event.Seq, i+1)
		}
	}
}

func testWriterRateLimit(t *testing.T) {
	t.Helper()
	ctx := context.Background()
	var clockMu sync.Mutex
	now := time.Date(2026, 11, 5, 12, 0, 0, 0, time.UTC)
	queue := NewWriterQueue(WriterConfig{
		QueueSize:  8,
		RateLimit:  3,
		RateWindow: time.Minute,
		Now: func() time.Time {
			clockMu.Lock()
			defer clockMu.Unlock()
			return now
		},
	})
	queue.Run(ctx)
	defer queue.Stop()

	noop := func(context.Context) error { return nil }
	for i := 0; i < 3; i++ {
		if err := queue.Submit(ctx, "agent-rate", noop); err != nil {
			t.Fatalf("allowed submit %d: %v", i, err)
		}
	}
	if err := queue.Submit(ctx, "agent-rate", noop); !errors.Is(err, ErrRateLimited) {
		t.Fatalf("fourth submit error = %v, want ErrRateLimited", err)
	}
	if err := queue.Submit(ctx, "agent-other", noop); err != nil {
		t.Fatalf("different agent submit: %v", err)
	}

	clockMu.Lock()
	now = now.Add(time.Minute)
	clockMu.Unlock()
	if err := queue.Submit(ctx, "agent-rate", noop); err != nil {
		t.Fatalf("submit after window reset: %v", err)
	}
}

func testWriterPanicRecovery(t *testing.T) {
	t.Helper()
	ctx := context.Background()
	queue := NewWriterQueue(WriterConfig{QueueSize: 4, RateLimit: 100})
	queue.Run(ctx)
	defer queue.Stop()

	err := queue.Submit(ctx, "agent-panic", func(context.Context) error {
		panic("writer-secret-panic-payload")
	})
	if !errors.Is(err, ErrWriterPanic) {
		t.Fatalf("panic submit error = %v, want ErrWriterPanic", err)
	}
	if strings.Contains(err.Error(), "writer-secret-panic-payload") {
		t.Fatalf("panic error leaked the panic value: %v", err)
	}

	ran := false
	if err := queue.Submit(ctx, "agent-panic", func(context.Context) error {
		ran = true
		return nil
	}); err != nil {
		t.Fatalf("submit after panic: %v", err)
	}
	if !ran {
		t.Fatal("queue did not process work after a panic")
	}
}

func testWriterBusySanitization(t *testing.T) {
	t.Helper()
	ctx := context.Background()
	queue := NewWriterQueue(WriterConfig{QueueSize: 4, RateLimit: 100})
	queue.Run(ctx)
	defer queue.Stop()

	err := queue.Submit(ctx, "agent-busy", func(context.Context) error {
		return fmt.Errorf("commit atom: %w", store.ErrDatabaseBusy)
	})
	if !errors.Is(err, ErrWriterBusy) {
		t.Fatalf("busy submit error = %v, want ErrWriterBusy", err)
	}
	assertSanitizedWriterError(t, err)

	err = queue.Submit(ctx, "agent-busy", func(context.Context) error {
		return errors.New("database is locked (5) (SQLITE_BUSY): select * from memory_events")
	})
	if !errors.Is(err, ErrWriterBusy) {
		t.Fatalf("raw locked submit error = %v, want ErrWriterBusy", err)
	}
	assertSanitizedWriterError(t, err)
}

func testWriterBackpressure(t *testing.T) {
	t.Helper()
	ctx := context.Background()
	queue := NewWriterQueue(WriterConfig{QueueSize: 1, RateLimit: 1000})
	queue.Run(ctx)
	defer queue.Stop()

	release := make(chan struct{})
	started := make(chan struct{})
	gateErr := make(chan error, 1)
	go func() {
		gateErr <- queue.Submit(ctx, "agent-gate", func(context.Context) error {
			close(started)
			<-release
			return nil
		})
	}()
	<-started

	const submitters = 12
	var executed int32
	var attempting int32
	start := make(chan struct{})
	errs := make(chan error, submitters)
	var wg sync.WaitGroup
	for i := 0; i < submitters; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			atomic.AddInt32(&attempting, 1)
			errs <- queue.Submit(ctx, "agent-backpressure", func(context.Context) error {
				atomic.AddInt32(&executed, 1)
				return nil
			})
		}()
	}
	close(start)

	full := false
	for attempt := 0; attempt < 1_000_000; attempt++ {
		if len(queue.queue) == 1 && atomic.LoadInt32(&attempting) == submitters {
			full = true
			break
		}
		runtime.Gosched()
	}
	if !full {
		t.Fatalf("queue did not fill: queued=%d attempting=%d", len(queue.queue), atomic.LoadInt32(&attempting))
	}
	close(release)
	wg.Wait()
	close(errs)

	for err := range errs {
		if err != nil {
			t.Fatalf("backpressure submit: %v", err)
		}
	}
	if got := atomic.LoadInt32(&executed); got != submitters {
		t.Fatalf("executed tasks = %d, want %d (dropped work)", got, submitters)
	}
	if err := <-gateErr; err != nil {
		t.Fatalf("gate task: %v", err)
	}
}

func serializedAtom(i int) domain.Atom {
	text := fmt.Sprintf("Serialized writer fact number %03d", i)
	return domain.Atom{
		ID:          fmt.Sprintf("writer-atom-%03d", i),
		NamespaceID: "ns-writer",
		OwnerAgent:  "agent-writer",
		Visibility:  domain.VisibilityPrivate,
		Kind:        domain.KindFact,
		Text:        text,
		Claim: domain.Claim{
			Subject:    domain.EntityRef{Name: fmt.Sprintf("writer-subject-%03d", i)},
			Predicate:  "likes",
			Object:     domain.ClaimObject{Literal: fmt.Sprintf("writer-object-%03d", i), LiteralType: domain.LiteralText},
			Qualifiers: map[string]string{},
			Polarity:   domain.PolarityPositive,
		},
		Evidence:   domain.Evidence{Span: text},
		Trust:      domain.TrustUser,
		Confidence: 0.5,
		Importance: 0.5,
		Status:     domain.StatusActive,
		RecordedAt: time.Now().UTC(),
	}
}

func assertSanitizedWriterError(t *testing.T, err error) {
	t.Helper()
	lowered := strings.ToLower(err.Error())
	for _, banned := range []string{
		"database is locked",
		"database table is locked",
		"sqlite",
		"select ",
		"insert ",
		"update ",
		"pragma",
		"memory_events",
	} {
		if strings.Contains(lowered, banned) {
			t.Fatalf("writer error leaks %q: %q", banned, err.Error())
		}
	}
}

type concurrentHTTPResult struct {
	status int
	body   []byte
	err    error
}

func runConcurrentHTTP(ctx context.Context, count int, fn func(int) (int, []byte, error)) []concurrentHTTPResult {
	results := make([]concurrentHTTPResult, count)
	var wg sync.WaitGroup
	for i := 0; i < count; i++ {
		i := i
		wg.Add(1)
		go func() {
			defer wg.Done()
			status, body, err := fn(i)
			results[i] = concurrentHTTPResult{status: status, body: body, err: err}
		}()
	}
	wg.Wait()
	return results
}

func doJSONRequest(ctx context.Context, client *http.Client, method, target, token string, payload any) (int, []byte, error) {
	var reader io.Reader
	if payload != nil {
		encoded, err := json.Marshal(payload)
		if err != nil {
			return 0, nil, err
		}
		reader = bytes.NewReader(encoded)
	}
	request, err := http.NewRequestWithContext(ctx, method, target, reader)
	if err != nil {
		return 0, nil, err
	}
	request.Header.Set("Authorization", "Bearer "+token)
	if payload != nil {
		request.Header.Set("Content-Type", "application/json")
	}
	response, err := client.Do(request)
	if err != nil {
		return 0, nil, err
	}
	defer func() { _ = response.Body.Close() }()
	body, err := io.ReadAll(response.Body)
	if err != nil {
		return response.StatusCode, nil, err
	}
	return response.StatusCode, body, nil
}
