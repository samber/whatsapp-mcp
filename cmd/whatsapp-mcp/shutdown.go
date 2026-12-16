package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"
)

const (
	// shutdownTimeout bounds the whole stop after SIGINT or SIGTERM, so an
	// orchestrator's usual grace period before a forced kill covers it.
	shutdownTimeout = time.Minute
	// shutdownReserve is the end of shutdownTimeout kept after the drain: the
	// requests still running then are canceled and their handlers return,
	// background work ends and the store closes, never under a running
	// request.
	shutdownReserve = 5 * time.Second
	// anchorFlushReserve is the end of the stop kept for the two chat-anchor
	// flushes (one SQLite transaction each, well under a second): the wait for
	// handlers that ignore cancellation ends that long before the deadline, so
	// they cannot leave the flushes an expired context.
	anchorFlushReserve = 2 * time.Second
)

// shutdownPlan bounds a stop and holds what it cancels.
type shutdownPlan struct {
	// timeout bounds the whole stop; reserve is its end, kept for what
	// follows the drain.
	timeout, reserve time.Duration
	// endStreams ends the long-lived MCP streams (subscriptions/listen) when
	// the stop starts: they never end on their own.
	endStreams func()
	// stopRequests cancels the base context of every request, at the drain
	// deadline.
	stopRequests context.CancelFunc
	// handlers counts the requests whose handler has not returned.
	handlers *inFlight
	// flushReserve is the end of the stop kept for the anchor flushes: the
	// wait for canceled handlers stops that long before the deadline, so a
	// handler that never returns cannot starve them.
	flushReserve time.Duration
}

// newDraining returns the channel tools.Deps.Draining watches and the func
// that closes it, safe to call more than once.
func newDraining() (<-chan struct{}, func()) {
	draining := make(chan struct{})

	return draining, sync.OnceFunc(func() { close(draining) })
}

// inFlight counts running handlers. http.Server.Close does not wait for
// them, so the stop waits here for canceled requests to return.
type inFlight struct {
	mu sync.Mutex
	n  int
	// idle is closed while n is 0.
	idle chan struct{}
}

func newInFlight() *inFlight {
	idle := make(chan struct{})
	close(idle)

	return &inFlight{idle: idle}
}

// track counts h's requests while their handler runs.
func (f *inFlight) track(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.begin()
		defer f.end()

		h.ServeHTTP(w, r)
	})
}

func (f *inFlight) begin() {
	f.mu.Lock()
	defer f.mu.Unlock()

	if f.n == 0 {
		f.idle = make(chan struct{})
	}

	f.n++
}

func (f *inFlight) end() {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.n--
	if f.n == 0 {
		close(f.idle)
	}
}

// count returns the number of running handlers.
func (f *inFlight) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()

	return f.n
}

// wait returns true once no handler runs, false when ctx ends first.
func (f *inFlight) wait(ctx context.Context) bool {
	f.mu.Lock()
	idle := f.idle
	f.mu.Unlock()

	select {
	case <-idle:
		return true
	case <-ctx.Done():
		return false
	}
}

// serveUntilDone serves every listener until ctx is done or one server
// fails, then stops within plan.timeout:
//  1. It ends the long-lived streams and shuts the servers down: no new
//     connection, requests in flight run to their end.
//  2. At the drain deadline (timeout minus reserve), it cancels the requests
//     still running, drops their connections and waits, until the stop's
//     deadline, for their handlers to return.
//
// It returns the stop's deadline, for the work that follows (background
// jobs, store), with the serve failure and the shutdown errors. A drain cut
// short by its deadline is one: the process then exits with a failure.
func serveUntilDone(ctx context.Context, log *slog.Logger, servers []*http.Server, listeners []net.Listener, plan shutdownPlan) (time.Time, error) {
	serveErr := make(chan error, len(servers))

	for i, srv := range servers {
		log.InfoContext(ctx, "listening", slog.String("addr", listeners[i].Addr().String()))
		go func() {
			if err := srv.Serve(listeners[i]); !errors.Is(err, http.ErrServerClosed) {
				serveErr <- fmt.Errorf("serve %s: %w", srv.Addr, err)
			}
		}()
	}

	var runErr error

	select {
	case <-ctx.Done():
		log.InfoContext(ctx, "shutting down")
	case runErr = <-serveErr:
	}

	// ctx may be done already; the stop needs its own deadlines.
	stopCtx, cancelStop := context.WithTimeout(context.WithoutCancel(ctx), plan.timeout)
	defer cancelStop()

	deadline, _ := stopCtx.Deadline()

	plan.endStreams()

	drainErr := drain(stopCtx, servers, plan.timeout-plan.reserve)
	if errors.Is(drainErr, context.DeadlineExceeded) {
		log.WarnContext(ctx, "shutdown: canceling the requests still running at the drain deadline",
			slog.Int("requests", plan.handlers.count()))
		plan.stopRequests()

		for _, srv := range servers {
			// Shutdown already closed the listeners: closing one again is
			// no failure.
			if err := srv.Close(); err != nil && !errors.Is(err, net.ErrClosed) {
				drainErr = errors.Join(drainErr, fmt.Errorf("close %s: %w", srv.Addr, err))
			}
		}

		waitCtx, cancelWait := context.WithDeadline(stopCtx, deadline.Add(-plan.flushReserve))
		defer cancelWait()

		if !plan.handlers.wait(waitCtx) {
			log.ErrorContext(ctx, "shutdown: requests still running at the deadline",
				slog.Int("requests", plan.handlers.count()))
		}
	}

	return deadline, errors.Join(runErr, drainErr)
}

// drain shuts every server down at once, waiting at most bound for their
// requests to end. Its error wraps context.DeadlineExceeded when the bound
// cut a server's drain short.
func drain(ctx context.Context, servers []*http.Server, bound time.Duration) error {
	drainCtx, cancel := context.WithTimeout(ctx, bound)
	defer cancel()

	errs := make([]error, len(servers))

	var wg sync.WaitGroup

	for i, srv := range servers {
		wg.Go(func() {
			if err := srv.Shutdown(drainCtx); err != nil {
				errs[i] = fmt.Errorf("shutdown %s: %w", srv.Addr, err)
			}
		})
	}

	wg.Wait()

	return errors.Join(errs...)
}

// stopParts are the components of a stop, in the order they stop.
type stopParts struct {
	servers   []*http.Server
	listeners []net.Listener
	plan      shutdownPlan
	// stopBackground tells the background jobs to end; background waits for
	// them.
	stopBackground func()
	background     *sync.WaitGroup
	// sessions holds the WhatsApp sessions and their pending anchors.
	sessions sessionStopper
	// closeStore closes the database: the last step.
	closeStore func() error
}

// stopServe is the whole stop, bounded by parts.plan.timeout from the signal:
//  1. the requests drain (serveUntilDone);
//  2. the jobs stop and end;
//  3. the pending chat anchors are written, the sessions disconnect, the anchors
//     noted meanwhile are written (stopSessions);
//  4. the store closes, after everything that uses it.
//
// Every step after the drain shares the stop's deadline: a step that hangs is
// reported and the next one still runs, the store included. Any error makes
// the process exit non-zero.
func stopServe(ctx context.Context, log *slog.Logger, p stopParts) (err error) {
	storeClosed := false
	closeStore := func() error {
		storeClosed = true

		return p.closeStore()
	}

	// A panic while stopping (a session close, a flush) still closes the store
	// and turns into an error, so the process exits non-zero. Only the panic's
	// type is reported: its value could hold personal data.
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("shutdown: panic of type %T", r)

			if !storeClosed {
				err = errors.Join(err, closeStore())
			}
		}
	}()

	deadline, runErr := serveUntilDone(ctx, log, p.servers, p.listeners, p.plan)

	p.stopBackground()

	// The jobs get what is left of the stop's bound.
	if !waitUntil(p.background, deadline) {
		log.ErrorContext(ctx, "shutdown: background jobs still running at the deadline")
	}

	sessionsErr := stopSessions(ctx, p.sessions, deadline)

	return errors.Join(runErr, sessionsErr, closeStore())
}

// waitUntil waits for wg until deadline and reports whether wg finished.
func waitUntil(wg *sync.WaitGroup, deadline time.Time) bool {
	done := make(chan struct{})

	go func() {
		wg.Wait()
		close(done)
	}()

	timer := time.NewTimer(time.Until(deadline))
	defer timer.Stop()

	select {
	case <-done:
		return true
	case <-timer.C:
		return false
	}
}

// signalContext returns a context canceled at the first SIGINT or SIGTERM.
// That first signal also restores the default handling, so a second one
// during the stop ends the process at once.
func signalContext(parent context.Context) (context.Context, context.CancelFunc) {
	ctx, stop := signal.NotifyContext(parent, os.Interrupt, syscall.SIGTERM)
	context.AfterFunc(ctx, stop)

	return ctx, stop
}
