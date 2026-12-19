package tools

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	// listenBody opens a stateless subscriptions/listen stream (protocol 2026-07-28).
	listenBody = `{"jsonrpc":"2.0","id":2,"method":"subscriptions/listen","params":{"_meta":{"io.modelcontextprotocol/clientCapabilities":{},"io.modelcontextprotocol/clientInfo":{"name":"c","version":"1"},"io.modelcontextprotocol/protocolVersion":"2026-07-28"},"notifications":{"toolsListChanged":true}}}`
	// listenAllChatsBody is listenBody that also subscribes to every chat: the
	// subscription opens a Watch.
	listenAllChatsBody = `{"jsonrpc":"2.0","id":2,"method":"subscriptions/listen","params":{"_meta":{"io.modelcontextprotocol/clientCapabilities":{},"io.modelcontextprotocol/clientInfo":{"name":"c","version":"1"},"io.modelcontextprotocol/protocolVersion":"2026-07-28"},"notifications":{"resourceSubscriptions":["whatsapp://chats"]}}}`

	// streamOpen is the outcome of openListen for an accepted stream.
	streamOpen = "open"

	streamWait = 10 * time.Second
	// shortLifetime keeps lifetime tests fast; Deps accepts any positive value.
	shortLifetime = 300 * time.Millisecond

	metricStreamsRefused = "whatsapp_mcp_streams_refused_total"
	metricStreamsExpired = "whatsapp_mcp_streams_expired_total"
	metricStreamsOpen    = "whatsapp_mcp_streams_in_flight"
)

func withDeps(f func(*Deps)) harnessOption {
	return func(c *harnessConfig) { f(&c.deps) }
}

// stream is one open raw subscriptions/listen request.
type stream struct {
	resp   *http.Response
	cancel context.CancelFunc
	lines  chan string
	done   chan struct{}
	mu     sync.Mutex
	all    strings.Builder
}

// openListen opens a listen stream with body and waits for its first answer:
// the acknowledgement (accepted) or a JSON-RPC error (refused).
func openListen(t *testing.T, h *harness, token, body string) (*stream, string) {
	t.Helper()

	ctx, cancel := context.WithCancel(t.Context())

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, h.srv.URL, strings.NewReader(body))
	if err != nil {
		cancel()
		t.Fatal(err)
	}

	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Mcp-Protocol-Version", "2026-07-28")
	req.Header.Set("Mcp-Method", methodSubscriptionsListen)

	resp, err := http.DefaultClient.Do(req) //nolint:bodyclose // closed by the t.Cleanup below
	if err != nil {
		cancel()
		t.Fatal(err)
	}

	s := &stream{resp: resp, cancel: cancel, lines: make(chan string, 64), done: make(chan struct{})}

	go func() {
		defer close(s.done)
		defer close(s.lines)

		sc := bufio.NewScanner(resp.Body)
		for sc.Scan() {
			s.mu.Lock()
			s.all.WriteString(sc.Text() + "\n")
			s.mu.Unlock()

			s.lines <- sc.Text()
		}
	}()

	t.Cleanup(func() { cancel(); _ = resp.Body.Close() })

	// A plain JSON error answer has no SSE frame, and a stream that ends
	// before any frame is closed.
	deadline := time.After(streamWait)

	for {
		select {
		case line, ok := <-s.lines:
			if !ok {
				return s, "closed"
			}

			switch {
			case strings.Contains(line, "subscriptions/acknowledged"):
				return s, streamOpen
			case strings.Contains(line, `"error"`):
				return s, line
			}
		case <-deadline:
			t.Fatalf("no answer to the listen request within %v", streamWait)
		}
	}
}

// text returns everything read so far.
func (s *stream) text() string {
	s.mu.Lock()
	defer s.mu.Unlock()

	return s.all.String()
}

// waitEnded fails unless the stream ends by itself within streamWait.
func (s *stream) waitEnded(t *testing.T) {
	t.Helper()

	select {
	case <-s.done:
	case <-time.After(streamWait):
		t.Fatal("stream still open")
	}
}

func streamsInFlight(t *testing.T, h *harness) float64 {
	t.Helper()

	return unlabeledMetricValue(t, h.reg, metricStreamsOpen)
}

func TestStreams_ServerCap(t *testing.T) {
	t.Parallel()

	fw, ts := &fakeWatcher{}, &timers{}
	h := newHarness(t, withWatcher(fw, ts), withDeps(func(d *Deps) { d.MaxInFlightStreams = 2 }))

	first, got := openListen(t, h, testToken, listenAllChatsBody)
	if got != streamOpen {
		t.Fatalf("first stream = %q, want %s", got, streamOpen)
	}

	if _, got := openListen(t, h, testToken, listenAllChatsBody); got != streamOpen {
		t.Fatalf("second stream = %q, want %s", got, streamOpen)
	}

	if n := fw.opened(); n != 2 {
		t.Fatalf("%d watches after two streams, want 2", n)
	}

	_, got = openListen(t, h, testToken, listenAllChatsBody)
	if !strings.Contains(got, msgStreamsServerFull) || !strings.Contains(got, "-32000") {
		t.Fatalf("third stream = %q, want a -32000 refusal saying %q", got, msgStreamsServerFull)
	}

	// A refused stream opens no Watch, so no WhatsApp session is connected.
	if n := fw.opened(); n != 2 {
		t.Errorf("%d watches after a refused stream, want 2", n)
	}

	if v := metricValue(t, h.reg, metricStreamsRefused, map[string]string{"reason": "server_cap"}); v != 1 {
		t.Errorf("streams_refused_total{server_cap} = %v, want 1", v)
	}

	if v := h.refusedSubscriptions("other"); v != 1 {
		t.Errorf("subscriptions_opened_total{other,refused} = %v, want 1", v)
	}

	if v := streamsInFlight(t, h); v != 2 {
		t.Errorf("streams_in_flight = %v, want 2", v)
	}

	requireStreamRefusedLog(t, h)

	first.cancel()
	eventually(t, "the slot of the closed stream", func() bool { return streamsInFlight(t, h) == 1 })

	if _, got := openListen(t, h, testToken, listenAllChatsBody); got != streamOpen {
		t.Errorf("stream after one closed = %q, want %s", got, streamOpen)
	}
}

// requireStreamRefusedLog checks the one line of the one refusal: fixed labels
// and the internal user id only, no chat id, no URI, no token, and not the
// line of a refused subscription.
func requireStreamRefusedLog(t *testing.T, h *harness) {
	t.Helper()

	lines := h.logs.lines(t, "stream refused")
	if len(lines) != 1 {
		t.Fatalf("%d stream refused lines, want 1", len(lines))
	}

	if lines[0]["reason"] != "server_cap" || lines[0]["user_id"] != testUserID {
		t.Errorf("stream refused line = %v, want reason server_cap and user_id %s", lines[0], testUserID)
	}

	if line := fmt.Sprint(lines[0]); strings.Contains(line, testToken) || strings.Contains(line, "whatsapp://") {
		t.Errorf("stream refused line holds the token or a URI: %v", lines[0])
	}

	if n := len(h.logs.lines(t, msgSubscribeRefusedLog)); n != 0 {
		t.Errorf("%d subscription refused lines for a stream refusal, want 0", n)
	}
}

func TestStreams_LifetimeEndsGracefullyAndReleasesTheWatch(t *testing.T) {
	t.Parallel()

	fw, ts := &fakeWatcher{}, &timers{}
	h := newHarness(t, withWatcher(fw, ts), withDeps(func(d *Deps) { d.MaxStreamLifetime = shortLifetime }))

	s, got := openListen(t, h, testToken, listenAllChatsBody)
	if got != streamOpen {
		t.Fatalf("stream = %q, want %s", got, streamOpen)
	}

	if n := fw.opened(); n != 1 {
		t.Fatalf("%d watches, want 1", n)
	}

	s.waitEnded(t)

	body := s.text()
	if !strings.Contains(body, `"result"`) || strings.Contains(body, `"error"`) {
		t.Errorf("stream ended with %q, want the graceful result and no error", body)
	}

	// Released as on a client disconnect: the Watch closes (the session may
	// idle-disconnect again), the registry and its slot empty, the stream
	// count is back to 0.
	eventually(t, "the watch to close", func() bool { return fw.watch(0).isClosed() })
	eventually(t, "the registry to empty", func() bool { return h.openSubscriptions(testUserID) == 0 && h.slots(testUserID) == 0 })
	eventually(t, "streams_in_flight back to 0", func() bool { return streamsInFlight(t, h) == 0 })

	if v := unlabeledMetricValue(t, h.reg, metricStreamsExpired); v != 1 {
		t.Errorf("streams_expired_total = %v, want 1", v)
	}
}

func TestStreams_DrainingStillEndsStreams(t *testing.T) {
	t.Parallel()

	draining := make(chan struct{})
	fw, ts := &fakeWatcher{}, &timers{}
	h := newHarness(t, withWatcher(fw, ts), withDeps(func(d *Deps) {
		d.Draining = draining
		d.MaxStreamLifetime = time.Hour
	}))

	s, got := openListen(t, h, testToken, listenAllChatsBody)
	if got != streamOpen {
		t.Fatalf("stream = %q, want %s", got, streamOpen)
	}

	close(draining)
	s.waitEnded(t)

	if body := s.text(); !strings.Contains(body, `"result"`) || strings.Contains(body, `"error"`) {
		t.Errorf("stream ended with %q, want the graceful result", body)
	}

	eventually(t, "the watch to close", func() bool { return fw.watch(0).isClosed() })
	eventually(t, "streams_in_flight back to 0", func() bool { return streamsInFlight(t, h) == 0 })

	if v := unlabeledMetricValue(t, h.reg, metricStreamsExpired); v != 0 {
		t.Errorf("streams_expired_total = %v after a drain, want 0", v)
	}
}

func TestStreams_ClientDisconnectReleases(t *testing.T) {
	t.Parallel()

	fw, ts := &fakeWatcher{}, &timers{}
	h := newHarness(t, withWatcher(fw, ts), withDeps(func(d *Deps) { d.MaxStreamLifetime = time.Hour }))

	s, got := openListen(t, h, testToken, listenAllChatsBody)
	if got != streamOpen {
		t.Fatalf("stream = %q, want %s", got, streamOpen)
	}

	if v := streamsInFlight(t, h); v != 1 {
		t.Fatalf("streams_in_flight = %v, want 1", v)
	}

	s.cancel()
	_, _ = io.Copy(io.Discard, s.resp.Body)

	eventually(t, "the watch to close", func() bool { return fw.watch(0).isClosed() })
	eventually(t, "the registry to empty", func() bool { return h.openSubscriptions(testUserID) == 0 && h.slots(testUserID) == 0 })
	eventually(t, "streams_in_flight back to 0", func() bool { return streamsInFlight(t, h) == 0 })

	if v := unlabeledMetricValue(t, h.reg, metricStreamsExpired); v != 0 {
		t.Errorf("streams_expired_total = %v after a disconnect, want 0", v)
	}
}

func TestStreams_ZeroDepsDisableTheBounds(t *testing.T) {
	t.Parallel()

	h := newHarness(t)

	const streams = 5

	for i := range streams {
		if _, got := openListen(t, h, testToken, listenBody); got != streamOpen {
			t.Fatalf("stream %d = %q, want %s", i+1, got, streamOpen)
		}
	}

	if v := streamsInFlight(t, h); v != streams {
		t.Errorf("streams_in_flight = %v, want %d", v, streams)
	}
}

// The per-user cap of 50 subscriptions is not a stream cap: a user's refusal
// keeps its own line and metric, and never counts in streams_refused_total.
func TestStreams_UserSubscriptionCapIsNotAStreamRefusal(t *testing.T) {
	t.Parallel()

	fw, ts := &fakeWatcher{}, &timers{}
	h := newHarness(t, withWatcher(fw, ts), withDeps(func(d *Deps) { d.MaxInFlightStreams = 100 }))

	for range maxSubscriptionsPerUser {
		if _, got := openListen(t, h, testToken, listenAllChatsBody); got != streamOpen {
			t.Fatalf("stream = %q, want %s", got, streamOpen)
		}
	}

	if _, got := openListen(t, h, testToken, listenAllChatsBody); got == streamOpen {
		t.Fatal("subscription over the per-user cap was accepted")
	}

	if v := metricValue(t, h.reg, metricStreamsRefused, map[string]string{"reason": "server_cap"}); v != 0 {
		t.Errorf("streams_refused_total{server_cap} = %v for a per-user refusal, want 0", v)
	}

	if n := len(h.logs.lines(t, "stream refused")); n != 0 {
		t.Errorf("%d stream refused lines for a per-user refusal, want 0", n)
	}

	if n := len(h.logs.lines(t, msgSubscribeRefusedLog)); n != 1 {
		t.Errorf("%d subscription refused lines, want 1", n)
	}
}

func TestStreamCount(t *testing.T) {
	t.Parallel()

	c := &streamCount{}

	rel1 := c.acquire(2)
	rel2 := c.acquire(2)

	if rel1 == nil || rel2 == nil {
		t.Fatal("the first two streams were refused")
	}

	if c.acquire(2) != nil {
		t.Error("a third stream was admitted over a cap of 2")
	}

	if c.acquire(0) == nil {
		t.Error("a cap of 0 refused a stream: it must disable the cap")
	}

	rel1()
	rel1() // a second release must not go negative
	rel2()

	if c.total != 1 {
		t.Errorf("total = %d after the releases, want 1 (the stream of the cap-0 call)", c.total)
	}
}
