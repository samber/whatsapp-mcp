package main

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Step names the stop recorder logs.
const (
	stepStreams  = "end-streams"
	stepJobsStop = "stop-jobs"
	stepFlush    = "flush"
	stepSessions = "close-sessions"
	stepStore    = "close-store"
	stepJobsDone = "jobs-done"

	// Bounds of the budget test: short, so it runs in well under a second,
	// with the reserve a fraction of the bound as in production.
	stopBudget        = 600 * time.Millisecond
	stopBudgetReserve = 100 * time.Millisecond
	// stopBudgetSlack covers scheduling on a loaded runner.
	stopBudgetSlack = 2 * time.Second
)

// stopRecorder is every component of a stop, faked, logging each step.
type stopRecorder struct {
	mu    sync.Mutex
	steps []string

	// closeBlocks makes the sessions' Close wait for its deadline, as a
	// disconnect that never returns does.
	closeBlocks bool
	// flushDeadlines and closeDeadline are what the components received.
	flushDeadlines []time.Time
	closeDeadline  time.Time
	flushErr       error
	// flushCtxErrs is ctx.Err() as each flush started: nil means a live context.
	flushCtxErrs []error
	// panicInFlush makes the first flush panic.
	panicInFlush bool
}

func (r *stopRecorder) record(step string) {
	r.mu.Lock()
	defer r.mu.Unlock()

	r.steps = append(r.steps, step)
}

func (r *stopRecorder) got() []string {
	r.mu.Lock()
	defer r.mu.Unlock()

	return slices.Clone(r.steps)
}

func (r *stopRecorder) FlushAnchors(ctx context.Context) error {
	r.record(stepFlush)

	r.mu.Lock()
	r.flushCtxErrs = append(r.flushCtxErrs, ctx.Err())
	panicNow := r.panicInFlush
	r.panicInFlush = false
	r.mu.Unlock()

	if panicNow {
		panic("fake sessions panic")
	}

	if d, ok := ctx.Deadline(); ok {
		r.mu.Lock()
		r.flushDeadlines = append(r.flushDeadlines, d)
		r.mu.Unlock()
	}

	return r.flushErr
}

func (r *stopRecorder) Close(deadline time.Time) error {
	r.record(stepSessions)

	r.mu.Lock()
	r.closeDeadline = deadline
	r.mu.Unlock()

	if r.closeBlocks {
		time.Sleep(time.Until(deadline))

		return errors.New("sessions still disconnecting at the deadline")
	}

	return nil
}

// newStopParts returns stop parts over one real listener and the recorder.
func newStopParts(t *testing.T, r *stopRecorder, timeout, reserve time.Duration) stopParts {
	t.Helper()

	ln, err := new(net.ListenConfig).Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)

	srv := &http.Server{Addr: ln.Addr().String(), Handler: http.NotFoundHandler(), ReadHeaderTimeout: time.Second}

	var bg sync.WaitGroup

	bgCtx, stopBg := context.WithCancel(t.Context())

	bg.Go(func() {
		<-bgCtx.Done()
		r.record(stepJobsDone)
	})

	_, stopRequests := context.WithCancel(t.Context())

	return stopParts{
		servers:   []*http.Server{srv},
		listeners: []net.Listener{ln},
		plan: shutdownPlan{
			timeout: timeout, reserve: reserve,
			endStreams: func() { r.record(stepStreams) }, stopRequests: stopRequests, handlers: newInFlight(),
		},
		stopBackground: func() { r.record(stepJobsStop); stopBg() },
		background:     &bg,
		sessions:       r,
		closeStore:     func() error { r.record(stepStore); return nil },
	}
}

// stopOnce runs stopServe after an already canceled context, as a signal does.
func stopOnce(t *testing.T, p stopParts) (time.Duration, error) {
	t.Helper()

	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	start := time.Now()
	err := stopServe(ctx, slog.New(slog.DiscardHandler), p)

	return time.Since(start), err
}

// TestShutdown_ClosesSessionsBeforeStore: the stop ends the streams, stops the
// jobs and waits for them, writes the pending anchors, disconnects the
// sessions, writes the anchors noted meanwhile, and only then closes the store.
func TestShutdown_ClosesSessionsBeforeStore(t *testing.T) {
	t.Parallel()

	r := &stopRecorder{}
	_, err := stopOnce(t, newStopParts(t, r, stopBudget, stopBudgetReserve))
	require.NoError(t, err)

	assert.Equal(t, []string{stepStreams, stepJobsStop, stepJobsDone, stepFlush, stepSessions, stepFlush, stepStore}, r.got())
}

// TestShutdown_FlushErrorStillClosesEverything: a failed flush is returned,
// after the sessions closed and the store closed.
func TestShutdown_FlushErrorStillClosesEverything(t *testing.T) {
	t.Parallel()

	boom := errors.New("disk full")
	r := &stopRecorder{flushErr: boom}
	_, err := stopOnce(t, newStopParts(t, r, stopBudget, stopBudgetReserve))

	require.ErrorIs(t, err, boom)
	assert.Equal(t, []string{stepStreams, stepJobsStop, stepJobsDone, stepFlush, stepSessions, stepFlush, stepStore}, r.got())
}

// TestShutdown_BudgetHoldsWhenSessionsHang: a session close that never returns
// is cut at the stop's deadline: the flushes and the close share it, the store
// still closes, and the whole stop ends within the timeout.
func TestShutdown_BudgetHoldsWhenSessionsHang(t *testing.T) {
	t.Parallel()

	r := &stopRecorder{closeBlocks: true}
	p := newStopParts(t, r, stopBudget, stopBudgetReserve)

	started := time.Now()
	elapsed, err := stopOnce(t, p)

	require.Error(t, err, "a close cut by the deadline is an error: the process exits non-zero")
	assert.LessOrEqual(t, elapsed, stopBudget+stopBudgetSlack)
	assert.Equal(t, stepStore, r.got()[len(r.got())-1], "the store closes last, even after a hang")

	r.mu.Lock()
	defer r.mu.Unlock()

	assert.WithinDuration(t, started.Add(stopBudget), r.closeDeadline, stopBudgetSlack, "close gets the stop's deadline")

	require.Len(t, r.flushDeadlines, 2, "both flushes run under the stop's deadline")

	for _, d := range r.flushDeadlines {
		assert.WithinDuration(t, r.closeDeadline, d, time.Millisecond, "the flushes share the close's deadline")
	}
}

// TestShutdown_StuckJobsDoNotBlockTheStore: jobs still running at the deadline
// are reported and the sessions and the store are still closed.
func TestShutdown_StuckJobsDoNotBlockTheStore(t *testing.T) {
	t.Parallel()

	r := &stopRecorder{}
	p := newStopParts(t, r, stopBudget, stopBudgetReserve)

	var stuck sync.WaitGroup

	stuck.Add(1)
	t.Cleanup(stuck.Done)

	p.background = &stuck

	elapsed, err := stopOnce(t, p)

	require.NoError(t, err)
	assert.LessOrEqual(t, elapsed, stopBudget+stopBudgetSlack)
	// The recorder's own job also ends; only the stuck one is waited for.
	got := slices.DeleteFunc(r.got(), func(step string) bool { return step == stepJobsDone })
	assert.Equal(t, []string{stepStreams, stepJobsStop, stepFlush, stepSessions, stepFlush, stepStore}, got)
}

const (
	// stopFlushReserve is the slice of the test stop kept for the flushes.
	stopFlushReserve = 300 * time.Millisecond
	// hungWait bounds the waits on the hung-handler fixture.
	hungWait = 5 * time.Second
)

// TestShutdown_HungHandlerLeavesFlushBudget: a handler that never returns
// holds the stop until the wait for handlers ends; the two anchor flushes still
// get a live context, and the store still closes.
func TestShutdown_HungHandlerLeavesFlushBudget(t *testing.T) {
	t.Parallel()

	r := &stopRecorder{}
	p := newStopParts(t, r, stopBudget, stopBudgetReserve)
	p.plan.flushReserve = stopFlushReserve

	entered, release := make(chan struct{}), make(chan struct{})

	t.Cleanup(func() { close(release) })

	p.servers[0].Handler = p.plan.handlers.track(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		close(entered)
		<-release // ignores the request context, like a stuck upstream call
	}))

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)

	go func() { done <- stopServe(ctx, slog.New(slog.DiscardHandler), p) }()

	go func() {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://"+p.listeners[0].Addr().String(), nil)
		if err != nil {
			return
		}

		if resp, err := http.DefaultClient.Do(req); err == nil {
			_ = resp.Body.Close()
		}
	}()

	select {
	case <-entered:
	case <-time.After(hungWait):
		t.Fatal("the handler was never reached")
	}

	cancel()

	select {
	case err := <-done:
		require.Error(t, err, "requests still running at the deadline make the stop fail")
	case <-time.After(hungWait):
		t.Fatal("the stop did not end")
	}

	r.mu.Lock()
	defer r.mu.Unlock()

	require.Len(t, r.flushCtxErrs, 2)

	for i, e := range r.flushCtxErrs {
		require.NoError(t, e, "flush %d started with a live context", i)
	}

	assert.Equal(t, stepStore, r.steps[len(r.steps)-1], "the store still closes")
}

// TestShutdown_PanicInSessionsStillClosesStore: a panic while the sessions stop
// is turned into an error, so the process exits non-zero, and the store closes.
func TestShutdown_PanicInSessionsStillClosesStore(t *testing.T) {
	t.Parallel()

	r := &stopRecorder{panicInFlush: true}
	_, err := stopOnce(t, newStopParts(t, r, stopBudget, stopBudgetReserve))

	require.Error(t, err)
	assert.Equal(t, 1, countOf(r.got(), stepStore), "the store closes exactly once")
	assert.Equal(t, stepStore, r.got()[len(r.got())-1])
}

func countOf(steps []string, step string) int {
	n := 0

	for _, s := range steps {
		if s == step {
			n++
		}
	}

	return n
}

// TestAnchorFlushReserveIsSet: the production stop keeps a real slice of its
// budget for the anchor flushes, inside the reserve after the drain.
func TestAnchorFlushReserveIsSet(t *testing.T) {
	t.Parallel()

	assert.Positive(t, anchorFlushReserve)
	assert.Less(t, anchorFlushReserve, shutdownReserve)
}
