package main

import (
	"context"
	"log/slog"
	"net/http"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// TestShutdownEndsListenStreamAtStart: a subscriptions/listen stream never
// ends on its own; the shutdown ends it at once instead of holding the drain
// until its deadline, and ends without an error. waitServed's bound, far
// below the drain deadline, catches a stream that held it.
func TestShutdownEndsListenStreamAtStart(t *testing.T) {
	t.Parallel()

	a := newTestApp(t, servedAuthConfig(t, slog.New(slog.DiscardHandler)))
	token := connectClient(t, a)

	s := startShutdownServer(t, shutdownTimeout, shutdownReserve, *a.app.Load(), a.endStreams)

	// A handler for tools/list_changed makes the client open a listen stream.
	client := mcp.NewClient(&mcp.Implementation{Name: "listen-client", Version: "1"}, &mcp.ClientOptions{
		ToolListChangedHandler: func(context.Context, *mcp.ToolListChangedRequest) {},
	})

	cs, err := client.Connect(t.Context(), &mcp.StreamableClientTransport{
		Endpoint: "http://" + s.addr + "/mcp", HTTPClient: &http.Client{Transport: bearer{token: token}}, MaxRetries: -1,
	}, nil)
	if err != nil {
		t.Fatalf("connect the listening client: %v", err)
	}

	t.Cleanup(func() { _ = cs.Close() })

	s.waitHandlers(t, 1)

	start := time.Now()

	s.stop()

	if _, err := s.waitServed(t, start, serveWait); err != nil {
		t.Errorf("serveUntilDone = %v, want nil: the listen stream held the drain", err)
	}

	if n := s.handlers.count(); n != 0 {
		t.Errorf("%d handlers still running after the shutdown", n)
	}
}
