package main

import (
	"bufio"
	"context"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/samber/whatsapp-mcp/internal/config"
	"github.com/samber/whatsapp-mcp/internal/mcpauth"
	"github.com/samber/whatsapp-mcp/internal/store"
)

const (
	// listenRequest opens a stateless subscriptions/listen stream (protocol 2026-07-28).
	listenRequest = `{"jsonrpc":"2.0","id":2,"method":"subscriptions/listen","params":{"_meta":{"io.modelcontextprotocol/clientCapabilities":{},"io.modelcontextprotocol/clientInfo":{"name":"c","version":"1"},"io.modelcontextprotocol/protocolVersion":"2026-07-28"},"notifications":{"toolsListChanged":true}}}`
	// streamTestLifetime is short so the lifetime test is quick.
	streamTestLifetime = 500 * time.Millisecond
	// streamTestWait bounds every wait: far above a local round trip.
	streamTestWait = 10 * time.Second
	// codeStreamRefusedText is the JSON-RPC code of a stream refused by the cap.
	codeStreamRefusedText = "-32000"
)

// listenStream is one open raw listen request.
type listenStream struct {
	resp   *http.Response
	cancel context.CancelFunc
	// ended closes when the response body ends.
	ended chan struct{}
	mu    sync.Mutex
	text  strings.Builder
}

func (l *listenStream) body() string {
	l.mu.Lock()
	defer l.mu.Unlock()

	return l.text.String()
}

// openListenStream posts a listen request with token.
func openListenStream(t *testing.T, a *testApp, token string) *listenStream {
	t.Helper()

	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, a.srv.URL+"/mcp", strings.NewReader(listenRequest))
	if err != nil {
		t.Fatal(err)
	}

	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Mcp-Protocol-Version", "2026-07-28")
	req.Header.Set("Mcp-Method", "subscriptions/listen")

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = resp.Body.Close() })

	l := &listenStream{resp: resp, cancel: cancel, ended: make(chan struct{})}

	go func() {
		defer close(l.ended)

		sc := bufio.NewScanner(io.Reader(resp.Body))
		for sc.Scan() {
			l.mu.Lock()
			l.text.WriteString(sc.Text() + "\n")
			l.mu.Unlock()
		}
	}()

	return l
}

func (l *listenStream) waitEnded(t *testing.T, what string) {
	t.Helper()

	select {
	case <-l.ended:
	case <-time.After(streamTestWait):
		t.Fatalf("%s: the stream stayed open", what)
	}
}

// newStreamApp is a test app whose configuration sets the stream bounds.
func newStreamApp(t *testing.T, streams int, lifetime time.Duration) (*testApp, string) {
	t.Helper()

	var stub *stubUpstream

	a := newTestAppConfig(t, servedAuthConfig(t, slog.New(slog.DiscardHandler)), func(st *store.Store, srvURL string) mcpauth.Upstream {
		stub = &stubUpstream{st: st, callback: srvURL + pairingCallbackPath}
		return stub
	}, func(c *config.Config) { c.MaxInFlightStreams, c.MaxStreamLifetime = streams, lifetime })
	a.upstream = stub

	return a, connectClient(t, a)
}

// TestListenStreamCap_FromConfig: serve hands --max-in-flight-streams to the
// MCP endpoint: with a cap of 1 the second stream is refused with a JSON-RPC
// error while the first stays open.
func TestListenStreamCap_FromConfig(t *testing.T) {
	t.Parallel()

	a, token := newStreamApp(t, 1, time.Hour)

	first := openListenStream(t, a, token)
	if first.resp.StatusCode != http.StatusOK {
		t.Fatalf("first stream status = %d, want 200", first.resp.StatusCode)
	}

	second := openListenStream(t, a, token)
	second.waitEnded(t, "second stream")

	if body := second.body(); !strings.Contains(body, codeStreamRefusedText) {
		t.Errorf("second stream = %q, want a %s refusal", body, codeStreamRefusedText)
	}

	select {
	case <-first.ended:
		t.Error("the first stream ended: the refusal must not touch it")
	default:
	}
}

// TestListenStreamLifetime_FromConfig: serve hands --max-stream-lifetime to the
// MCP endpoint: a stream ends by itself with its graceful result.
func TestListenStreamLifetime_FromConfig(t *testing.T) {
	t.Parallel()

	a, token := newStreamApp(t, 10, streamTestLifetime)

	s := openListenStream(t, a, token)
	s.waitEnded(t, "stream")

	if body := s.body(); !strings.Contains(body, `"result"`) || strings.Contains(body, `"error"`) {
		t.Errorf("stream ended with %q, want the graceful result and no error", body)
	}
}
