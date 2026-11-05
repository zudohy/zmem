package daemon

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"memory-core/internal/store"
)

// Default writer queue limits. They are applied when the corresponding
// WriterConfig field is zero or negative.
const (
	DefaultWriteQueueSize  = 64
	DefaultWriteRateLimit  = 100
	DefaultWriteRateWindow = time.Second
)

// Writer queue errors. Every sentinel is safe to surface to a client: none of
// the messages include SQL, driver text, panic values, tokens, or paths.
var (
	// ErrWriterClosed reports a submit after Stop or after the run context
	// ended. Pending submitters observe it instead of hanging.
	ErrWriterClosed = errors.New("daemon: writer is closed")
	// ErrRateLimited reports a per-agent fixed-window rate limit rejection.
	ErrRateLimited = errors.New("daemon: write rate limit exceeded")
	// ErrWriterBusy reports SQLite lock contention observed by a task. The
	// original driver error is never returned to the caller.
	ErrWriterBusy = errors.New("daemon: writer is busy")
	// ErrWriterPanic reports a task that panicked. The panic value is
	// deliberately discarded.
	ErrWriterPanic = errors.New("daemon: writer task panicked")
)

// WriterConfig configures a WriterQueue. Zero values use the package defaults.
type WriterConfig struct {
	// QueueSize bounds the number of waiting tasks. Submitters block when the
	// queue is full instead of dropping work.
	QueueSize int
	// RateLimit is the maximum number of submissions allowed per agent in one
	// RateWindow.
	RateLimit int
	// RateWindow is the fixed rate-limit window length.
	RateWindow time.Duration
	// Now is the clock used by the rate limiter. It defaults to time.Now.
	Now func() time.Time
}

// writeTask is one queued unit of work. result is buffered so an abandoned
// submitter can never block the single writer loop.
type writeTask struct {
	ctx    context.Context
	fn     func(context.Context) error
	result chan error
}

// rateWindow is one agent's fixed-window counter.
type rateWindow struct {
	start time.Time
	count int
}

// WriterQueue serializes every daemon write through exactly one worker
// goroutine. It is the only path from an HTTP handler to a Store write method.
type WriterQueue struct {
	cfg   WriterConfig
	queue chan writeTask
	stop  chan struct{}
	done  chan struct{}

	stopOnce  sync.Once
	doneOnce  sync.Once
	startOnce sync.Once
	startMu   sync.Mutex
	started   bool
	stopped   atomic.Bool

	rateMu  sync.Mutex
	windows map[string]rateWindow
}

// NewWriterQueue applies the defaults and returns a queue that has not started
// its loop yet. Call Run exactly once to start it.
func NewWriterQueue(cfg WriterConfig) *WriterQueue {
	if cfg.QueueSize <= 0 {
		cfg.QueueSize = DefaultWriteQueueSize
	}
	if cfg.RateLimit <= 0 {
		cfg.RateLimit = DefaultWriteRateLimit
	}
	if cfg.RateWindow <= 0 {
		cfg.RateWindow = DefaultWriteRateWindow
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	return &WriterQueue{
		cfg:     cfg,
		queue:   make(chan writeTask, cfg.QueueSize),
		stop:    make(chan struct{}),
		done:    make(chan struct{}),
		windows: make(map[string]rateWindow),
	}
}

// Run starts the single writer goroutine. It is safe to call more than once;
// only the first call starts a loop. The loop exits when ctx is cancelled or
// Stop is called.
func (w *WriterQueue) Run(ctx context.Context) {
	if w == nil {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	w.startOnce.Do(func() {
		w.startMu.Lock()
		if w.stopped.Load() {
			w.startMu.Unlock()
			return
		}
		w.started = true
		w.startMu.Unlock()
		go w.loop(ctx)
	})
}

// Stop closes the queue and waits for the writer goroutine to exit. It is
// idempotent. Pending and future Submit calls observe ErrWriterClosed.
func (w *WriterQueue) Stop() {
	if w == nil {
		return
	}
	w.stopOnce.Do(func() {
		w.stopped.Store(true)
		close(w.stop)

		w.startMu.Lock()
		started := w.started
		w.startMu.Unlock()
		if !started {
			// No loop will ever run: Run checks stopped before starting.
			w.doneOnce.Do(func() { close(w.done) })
			return
		}
		<-w.done
	})
}

// Submit rate-limits agentID, enqueues fn, and waits for its result. It blocks
// while the bounded queue is full, returning ctx.Err() if the caller gives up
// and ErrWriterClosed if the queue closes first.
func (w *WriterQueue) Submit(ctx context.Context, agentID string, fn func(context.Context) error) error {
	if w == nil {
		return ErrWriterClosed
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if w.closed() {
		return ErrWriterClosed
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := w.allow(agentID); err != nil {
		return err
	}

	task := writeTask{
		ctx:    ctx,
		fn:     fn,
		result: make(chan error, 1),
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-w.done:
		return ErrWriterClosed
	case w.queue <- task:
	}

	select {
	case err := <-task.result:
		return err
	case <-ctx.Done():
		return ctx.Err()
	case <-w.done:
		select {
		case err := <-task.result:
			return err
		default:
			return ErrWriterClosed
		}
	}
}

// allow applies the per-agent fixed-window rate limit. Each agent has an
// independent counter; windows reset when the clock advances past the window
// length (or moves backwards, which is treated as a reset).
func (w *WriterQueue) allow(agentID string) error {
	now := w.cfg.Now()
	w.rateMu.Lock()
	defer w.rateMu.Unlock()

	current, ok := w.windows[agentID]
	if !ok || now.Before(current.start) || now.Sub(current.start) >= w.cfg.RateWindow {
		w.windows[agentID] = rateWindow{start: now, count: 1}
		return nil
	}
	if current.count >= w.cfg.RateLimit {
		return fmt.Errorf("%w: retry later", ErrRateLimited)
	}
	current.count++
	w.windows[agentID] = current
	return nil
}

// closed reports whether the queue's run loop has ended.
func (w *WriterQueue) closed() bool {
	if w.stopped.Load() {
		return true
	}
	select {
	case <-w.done:
		return true
	default:
		return false
	}
}

// loop is the one writer goroutine. It executes queued tasks strictly in
// order, so no two handler write transactions can overlap.
func (w *WriterQueue) loop(ctx context.Context) {
	defer w.doneOnce.Do(func() { close(w.done) })
	for {
		// Stop wins over queued work so pending submitters are released
		// promptly rather than draining an arbitrarily long backlog.
		select {
		case <-w.stop:
			return
		case <-ctx.Done():
			return
		default:
		}

		select {
		case <-w.stop:
			return
		case <-ctx.Done():
			return
		case task := <-w.queue:
			if w.stopped.Load() {
				return
			}
			task.result <- w.execute(task)
		}
	}
}

// execute runs one task, converts a panic into ErrWriterPanic, and converts
// lock contention into the sanitized ErrWriterBusy.
func (w *WriterQueue) execute(task writeTask) (err error) {
	defer func() {
		if recover() != nil {
			err = ErrWriterPanic
		}
	}()
	if task.fn == nil {
		return nil
	}
	err = task.fn(task.ctx)
	if err != nil && isWriterBusy(err) {
		return fmt.Errorf("%w: write is temporarily unavailable, retry later", ErrWriterBusy)
	}
	return err
}

// isWriterBusy reports SQLite lock contention. The store wraps every busy
// error with ErrDatabaseBusy; the message checks also cover a raw driver error
// that lost its sentinel while being wrapped by application code.
func isWriterBusy(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, store.ErrDatabaseBusy) {
		return true
	}
	message := strings.ToLower(err.Error())
	return strings.Contains(message, "database is locked") ||
		strings.Contains(message, "database table is locked") ||
		strings.Contains(message, "database schema is locked") ||
		strings.Contains(message, "sqlite_busy") ||
		strings.Contains(message, "sqlite_locked")
}

// submitWrite is the only Server path into the writer queue.
func (s *Server) submitWrite(ctx context.Context, agentID string, fn func(context.Context) error) error {
	if s == nil || s.writer == nil {
		return ErrWriterClosed
	}
	return s.writer.Submit(ctx, agentID, fn)
}

// writeWriterError maps writer-layer failures onto the daemon's stable JSON
// error shape. It reports whether the error was a writer-layer error.
func writeWriterError(w http.ResponseWriter, err error) bool {
	switch {
	case errors.Is(err, ErrRateLimited):
		writeError(w, http.StatusTooManyRequests, "rate_limited", "write rate limit exceeded; retry later")
		return true
	case errors.Is(err, ErrWriterBusy), errors.Is(err, store.ErrDatabaseBusy):
		writeError(w, http.StatusServiceUnavailable, "busy", "write could not be completed; retry later")
		return true
	case errors.Is(err, ErrWriterPanic):
		writeError(w, http.StatusInternalServerError, "internal", "write could not be completed")
		return true
	case errors.Is(err, ErrWriterClosed):
		writeError(w, http.StatusServiceUnavailable, "closed", "write service is unavailable")
		return true
	default:
		return false
	}
}
