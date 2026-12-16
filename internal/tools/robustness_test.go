package tools

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/samber/whatsapp-mcp/internal/limits"
	"github.com/samber/whatsapp-mcp/internal/wa"
)

const (
	// toolTestPanic is a Write tool, registered by tests only, that panics
	// the way its mode argument asks.
	toolTestPanic = "add_test_panic"
	// panicSecret must never reach the client or the logs.
	panicSecret = "PANIC-SECRET-VALUE"
	// panicCalls is how many panicking calls the test makes before a good one.
	panicCalls = 3
	// panicCallTimeout fails the test instead of hanging when a panic left
	// the write lock held.
	panicCallTimeout = 5 * time.Second
)

// panicArgs selects how toolTestPanic panics; "" returns normally.
type panicArgs struct {
	Mode string `json:"mode"`
}

type panicTarget struct{ name string }

func testPanicTools(s *Server) {
	Register(s, Spec{Name: toolTestPanic, Title: "Add test panic", Description: "Test panic.", Access: Write},
		func(_ context.Context, _ wa.Session, in panicArgs) (echoOut, error) {
			switch in.Mode {
			case "string":
				panic(panicSecret)
			case "error":
				panic(errors.New(panicSecret))
			case "nil":
				var p *panicTarget

				return echoOut{Text: p.name}, nil
			}

			return echoOut{}, nil
		})
}

func TestHandlerPanicReturnsInternalError(t *testing.T) {
	t.Parallel()

	// panicCalls panics plus one good call spend the whole write budget, and
	// the global one: the next call is refused only if every panicking call
	// was charged.
	budget := panicCalls + 1
	h := newHarness(t, withTools(testPanicTools), withLimiter(limits.New(testRateBudget, budget, limits.WithGlobal(budget))))

	for _, mode := range []string{"string", "error", "nil"} {
		res := callWithTimeout(t, h, toolTestPanic, panicArgs{Mode: mode})
		if !res.IsError || resultText(res) != msgInternal {
			t.Fatalf("panic %s: result = %q (isError %v), want %q", mode, resultText(res), res.IsError, msgInternal)
		}
	}

	// The server keeps serving, and the write lock was released.
	if res := callWithTimeout(t, h, toolTestPanic, panicArgs{}); res.IsError {
		t.Fatalf("call after panics = %q, want success", resultText(res))
	}

	res := callWithTimeout(t, h, toolTestPanic, panicArgs{})
	if !res.IsError || !strings.HasPrefix(resultText(res), msgRateLimitedPrefix) {
		t.Fatalf("call over budget = %q, want rate limited: panicking calls must be charged", resultText(res))
	}

	checkPanicLogs(t, h)

	if got := metricValue(t, h.reg, metricToolCalls, map[string]string{"tool": toolTestPanic, keyStatus: statusError}); got != panicCalls {
		t.Errorf("tool_calls{error} = %v, want %d", got, panicCalls)
	}
}

// checkPanicLogs requires one ERROR line with a stack per panicking call and
// no trace of the panic value anywhere in the logs.
func checkPanicLogs(t *testing.T, h *harness) {
	t.Helper()

	panics := 0

	for _, rec := range h.logs.lines(t, msgToolCallLog) {
		if rec[keyErrorClass] == errorClassPanic {
			panics++

			if rec[keyStatus] != statusError || rec["level"] != "ERROR" {
				t.Errorf("panic line = %v, want ERROR with status error", rec)
			}

			if stack, ok := rec["stack"].(string); !ok || !strings.Contains(stack, "testPanicTools") {
				t.Errorf("panic line has no stack of the handler: %v", rec)
			}
		}
	}

	if panics != panicCalls {
		t.Errorf("panic lines = %d, want %d:\n%s", panics, panicCalls, h.logs.String())
	}

	if strings.Contains(h.logs.String(), panicSecret) {
		t.Errorf("logs contain the panic value:\n%s", h.logs.String())
	}
}

func callWithTimeout(t *testing.T, h *harness, name string, args any) *mcp.CallToolResult {
	t.Helper()

	ctx, cancel := context.WithTimeout(t.Context(), panicCallTimeout)
	defer cancel()

	res, err := h.session.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		t.Fatalf("CallTool(%s): %v", name, err)
	}

	return res
}

func TestRegisterDuplicateNamePanics(t *testing.T) {
	t.Parallel()

	defer func() {
		if r := recover(); r == nil || !strings.Contains(fmt.Sprint(r), toolEcho) {
			t.Errorf("recover() = %v, want a panic naming %s", r, toolEcho)
		}
	}()

	newServer(offlineDeps(), []func(*Server){echoTools, echoTools})
}

func TestContextErrorsMapping(t *testing.T) {
	t.Parallel()

	cases := []struct {
		err         error
		want        string
		unreachable bool
		canceled    bool
	}{
		{context.DeadlineExceeded, msgUnreachable, true, false},
		{fmt.Errorf("page 2: %w", context.DeadlineExceeded), msgUnreachable, true, false},
		{context.Canceled, msgCanceled, false, true},
	}
	for _, c := range cases {
		te, ok := errors.AsType[*toolError](mapError(c.err))
		if !ok || te.msg != c.want || te.unreachable != c.unreachable || te.canceled != c.canceled {
			t.Errorf("mapError(%v) = %+v, want %q unreachable %v canceled %v", c.err, te, c.want, c.unreachable, c.canceled)
		}
	}
}

func TestInvalidInputIsCountedAndLogged(t *testing.T) {
	t.Parallel()

	h := newHarness(t)

	// text must be a string: the input schema refuses a number before any handler.
	res := h.call(toolEcho, map[string]any{"text": 12345})
	if !res.IsError {
		t.Fatalf("result = %q, want a schema rejection", resultText(res))
	}

	rec := toolLine(t, h.logs, toolEcho)
	if rec[keyStatus] != statusInvalidInput || rec["user_id"] != testUserID {
		t.Errorf("line = %v, want status %s for the caller", rec, statusInvalidInput)
	}

	if strings.Contains(h.logs.String(), "12345") {
		t.Errorf("logs contain the argument:\n%s", h.logs.String())
	}

	if got := metricValue(t, h.reg, metricToolCalls, map[string]string{"tool": toolEcho, keyStatus: statusInvalidInput}); got != 1 {
		t.Errorf("tool_calls{invalid_input} = %v, want 1", got)
	}

	if n := len(h.logs.lines(t, "tool call")); n != 1 {
		t.Errorf("tool call lines = %d, want 1", n)
	}
}

// panickingLogHandler panics with panicSecret on the call log line while
// onCallLog is set and on the handler panic line while onPanicLog is set;
// every other record reaches Handler.
type panickingLogHandler struct {
	slog.Handler

	onCallLog, onPanicLog *atomic.Bool
}

func (p panickingLogHandler) Handle(ctx context.Context, rec slog.Record) error {
	if (rec.Message == msgToolCallLog && p.onCallLog.Load()) || (rec.Message == msgHandlerPanicLog && p.onPanicLog.Load()) {
		panic(panicSecret)
	}

	return p.Handler.Handle(ctx, rec)
}

// TestFinishCallPanicKeepsServing checks that a panic after runTool returned,
// here in the call log line, answers the internal error instead of crashing
// the server: the panic is logged with its type and stack, never its value,
// and a logger that also panics on that line still gets the call answered.
func TestFinishCallPanicKeepsServing(t *testing.T) {
	t.Parallel()

	const tool = toolTestPanic

	args := panicArgs{}

	var onCallLog, onPanicLog atomic.Bool

	onCallLog.Store(true)

	h := newHarness(t, withTools(testPanicTools), withLogHandler(func(next slog.Handler) slog.Handler {
		return panickingLogHandler{Handler: next, onCallLog: &onCallLog, onPanicLog: &onPanicLog}
	}))
	buf := h.logs
	h.fail(tool, args, msgInternal)

	lines := buf.lines(t, msgHandlerPanicLog)
	if len(lines) != 1 {
		t.Fatalf("panic lines = %d, want 1:\n%s", len(lines), buf.String())
	}

	if lines[0]["level"] != slog.LevelError.String() || lines[0]["tool"] != tool || lines[0]["panic_type"] != "string" {
		t.Errorf("panic line = %v, want ERROR for %s with panic_type string", lines[0], tool)
	}

	if stack, ok := lines[0]["stack"].(string); !ok || !strings.Contains(stack, "panickingLogHandler") {
		t.Errorf("panic line has no stack of the panic: %v", lines[0])
	}

	if strings.Contains(buf.String(), panicSecret) {
		t.Errorf("logs contain the panic value:\n%s", buf.String())
	}

	// The recovery survives a logger that panics on its own line too.
	onPanicLog.Store(true)
	h.fail(tool, args, msgInternal)

	onCallLog.Store(false)
	onPanicLog.Store(false)
	h.ok(tool, args, nil)
}
