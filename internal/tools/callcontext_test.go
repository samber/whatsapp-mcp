package tools

import (
	"context"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/samber/whatsapp-mcp/internal/wa"
)

const (
	// toolTestBlock is a Read tool, registered by tests only, that blocks
	// until its context ends.
	toolTestBlock = "get_test_block"
	// callContextWait bounds each wait of TestCallContext_CanceledWhenRequestEnds.
	callContextWait = 5 * time.Second
)

// TestCallContext_CanceledWhenRequestEnds: go-sdk detaches a tool handler's
// context from its HTTP request, so callContext must cancel it when the
// request ends (client gone, or server stopping). Without it a call would
// outlive its request.
func TestCallContext_CanceledWhenRequestEnds(t *testing.T) {
	t.Parallel()

	started := make(chan struct{})
	canceled := make(chan struct{})

	h := newHarness(t, withTools(func(s *Server) {
		Register(s, Spec{Name: toolTestBlock, Title: "Block", Description: "Blocks until canceled.", Access: Read},
			func(ctx context.Context, _ wa.Session, _ struct{}) (echoOut, error) {
				close(started)

				select {
				case <-ctx.Done():
					close(canceled)
				case <-time.After(callContextWait):
				}

				return echoOut{}, nil
			})
	}))

	callCtx, cancelCall := context.WithCancel(t.Context())
	defer cancelCall()

	go func() {
		// The result is irrelevant: the client abandons the call.
		_, _ = h.session.CallTool(callCtx, &mcp.CallToolParams{Name: toolTestBlock, Arguments: map[string]any{}})
	}()

	select {
	case <-started:
	case <-time.After(callContextWait):
		t.Fatal("the handler never started")
	}

	// Ending the call ends its HTTP request.
	cancelCall()

	select {
	case <-canceled:
	case <-time.After(callContextWait - time.Second):
		t.Fatal("the handler's context was not canceled when its request ended")
	}
}
