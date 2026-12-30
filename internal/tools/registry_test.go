package tools

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/samber/whatsapp-mcp/internal/limits"
	"github.com/samber/whatsapp-mcp/internal/wa"
)

const (
	// toolTestWrite is a Write tool registered by tests only.
	toolTestWrite = "add_test_item"
	// concurrentWrites is how many writes TestWriteToolsSerializedPerUser
	// starts at once; more than one is enough to overlap without the lock.
	concurrentWrites = 6
	// writeHold keeps each test write inside its handler long enough for the
	// others to arrive while it runs.
	writeHold = 30 * time.Millisecond
	// registeredToolCount is the number of tools the catalog registers; the
	// name of TestRegistryHas13Tools carries it, and tool tasks raise both.
	registeredToolCount = 13
	// readOnlyToolCount is the catalog without the six write tools
	// (send_messages, revoke_messages, edit_messages and the three scheduling tools); the name of
	// TestRegistryHas7ToolsReadOnly carries it.
	readOnlyToolCount = 7
)

// TestRegistryHas13Tools pins the catalog size and names, so adding or dropping
// a tool is a deliberate edit of this test.
func TestRegistryHas13Tools(t *testing.T) {
	t.Parallel()

	specs := NewServer(offlineDeps()).Specs()
	if len(specs) != registeredToolCount {
		t.Fatalf("catalog registers %d tools, want %d", len(specs), registeredToolCount)
	}

	var names []string
	for _, s := range specs {
		names = append(names, s.Name)
	}

	want := []string{toolListChats, toolReadChat, toolListContacts, toolListGroups, toolListGroupMembers, toolConnectionStatus, toolUnlink, toolSendMessages, toolRevokeMessages, toolEditMessages, toolScheduleMessages, toolListScheduled, toolCancelScheduled}
	if slices.Sort(names); !slices.Equal(names, slices.Sorted(slices.Values(want))) {
		t.Fatalf("catalog tools = %v, want %v", names, want)
	}
}

// destroyPrefixes are the tool name prefixes that must be Destroy (spec §8).
var destroyPrefixes = []string{"remove_", "cancel_", "delete_", "unlink", "revoke_", "edit_"}

// accessByPrefix pins every tool name prefix to its access level, so a new
// tool cannot be mislabeled (a list_ tool marked Write, an add_ tool marked
// Read) and a new prefix must be added here deliberately.
var accessByPrefix = map[string]Access{
	"search_": Read, "get_": Read, "list_": Read, "read_": Read, "connection_": Read,
	"add_": Write, "create_": Write, "update_": Write, "send_": Write, "schedule_": Write,
	"remove_": Destroy, "cancel_": Destroy, "delete_": Destroy, "unlink": Destroy, "revoke_": Destroy, "edit_": Destroy,
}

// testServer is a server with the test tools registered.
func testServer() *Server {
	return newServer(offlineDeps(), []func(*Server){echoTools, testWriteTools(nil)})
}

func TestToolAnnotations(t *testing.T) {
	t.Parallel()

	srv := testServer()
	got := listTools(t, srv)

	if len(got) == 0 || len(got) != len(srv.Specs()) {
		t.Fatalf("listed %d tools, registry has %d", len(got), len(srv.Specs()))
	}

	for name, tool := range got {
		a := tool.Annotations
		if tool.Title == "" || a == nil || a.Title != tool.Title {
			t.Errorf("%s: want a title on the tool and in its annotations", name)
			continue
		}

		if a.DestructiveHint == nil || a.OpenWorldHint == nil || !*a.OpenWorldHint {
			t.Errorf("%s: want explicit destructiveHint and openWorldHint true", name)
		}

		if tool.Description == "" || tool.OutputSchema == nil || tool.InputSchema == nil {
			t.Errorf("%s: want a description, an input schema and an output schema", name)
		}
	}
}

func TestEveryToolHasReadWriteAnnotationsConsistent(t *testing.T) {
	t.Parallel()

	// The mapping itself, so the registry check below is never vacuous.
	for access, want := range map[Access][2]bool{Read: {true, false}, Write: {false, false}, Destroy: {false, true}} {
		a := access.annotations("T")
		if a.ReadOnlyHint != want[0] || a.DestructiveHint == nil || *a.DestructiveHint != want[1] ||
			a.OpenWorldHint == nil || !*a.OpenWorldHint || a.Title != "T" {
			t.Errorf("access %d annotations = %+v, want readOnly %v destructive %v", access, a, want[0], want[1])
		}
	}

	for _, srv := range []*Server{NewServer(offlineDeps()), testServer()} {
		listed := listTools(t, srv)

		for _, spec := range srv.Specs() {
			checkSpecConsistent(t, spec, listed[spec.Name])
		}
	}
}

// checkSpecConsistent requires the listed tool to match its spec's access:
// destroy-like names are Destroy, only Read tools are readOnly, and write
// tools warn that they act on the real account.
func checkSpecConsistent(t *testing.T, spec Spec, tool *mcp.Tool) {
	t.Helper()

	if tool == nil {
		t.Errorf("%s: registered but not listed", spec.Name)
		return
	}

	for _, p := range destroyPrefixes {
		if strings.HasPrefix(spec.Name, p) && spec.Access != Destroy {
			t.Errorf("%s: name starts with %q, want Destroy access", spec.Name, p)
		}
	}

	checkAccessPrefix(t, spec)

	if (spec.Access == Read) != tool.Annotations.ReadOnlyHint {
		t.Errorf("%s: access %d but readOnlyHint %v", spec.Name, spec.Access, tool.Annotations.ReadOnlyHint)
	}

	if spec.Access != Read && !strings.Contains(tool.Description, writeWarning) {
		t.Errorf("%s: write tool description lacks the account warning", spec.Name)
	}
}

// checkAccessPrefix requires the spec's name prefix to be listed in
// accessByPrefix with the spec's access level.
func checkAccessPrefix(t *testing.T, spec Spec) {
	t.Helper()

	matched := false

	for p, want := range accessByPrefix {
		if strings.HasPrefix(spec.Name, p) {
			matched = true

			if spec.Access != want {
				t.Errorf("%s: name starts with %q, access %d, want %d", spec.Name, p, spec.Access, want)
			}
		}
	}

	if !matched {
		t.Errorf("%s: name prefix not in accessByPrefix", spec.Name)
	}
}

func TestRegisterAddsWriteWarningOnce(t *testing.T) {
	t.Parallel()

	srv := newServer(offlineDeps(), []func(*Server){testWriteTools(nil)})
	tool := listTools(t, srv)[toolTestWrite]

	if tool == nil || strings.Count(tool.Description, writeWarning) != 1 {
		t.Fatalf("tool = %+v, want the warning exactly once", tool)
	}
}

// testWriteTools registers toolTestWrite, a Write tool that holds for
// writeHold and records how many calls overlap.
func testWriteTools(maxActive *atomic.Int64) func(*Server) {
	var active atomic.Int64

	return func(s *Server) {
		Register(s, Spec{Name: toolTestWrite, Title: "Add test item", Description: "Test write.", Access: Write},
			func(context.Context, wa.Session, struct{}) (echoOut, error) {
				n := active.Add(1)
				defer active.Add(-1)

				if maxActive != nil {
					for {
						cur := maxActive.Load()
						if n <= cur || maxActive.CompareAndSwap(cur, n) {
							break
						}
					}
				}

				time.Sleep(writeHold)

				return echoOut{}, nil
			})
	}
}

func TestWriteToolsSerializedPerUser(t *testing.T) {
	t.Parallel()

	var maxActive atomic.Int64

	h := newHarness(t, withTools(testWriteTools(&maxActive)))

	var wg sync.WaitGroup
	for range concurrentWrites {
		wg.Go(func() {
			res, err := h.session.CallTool(context.Background(), &mcp.CallToolParams{Name: toolTestWrite, Arguments: map[string]any{}})
			if err != nil || res.IsError {
				t.Errorf("write: %v %v", err, res)
			}
		})
	}

	wg.Wait()

	if got := maxActive.Load(); got != 1 {
		t.Fatalf("max concurrent writes of one user = %d, want 1", got)
	}
}

func TestRateLimitedToolError(t *testing.T) {
	t.Parallel()

	h := newHarness(t, withLimiter(limits.New(1, testRateBudget)))
	h.ok(toolEcho, echoIn{Text: "a"}, nil)

	res := h.call(toolEcho, echoIn{Text: "b"})
	if !res.IsError || !strings.HasPrefix(resultText(res), "rate limited, retry after ") || !strings.HasSuffix(resultText(res), " s") {
		t.Fatalf("second read = %q, want rate limited with a delay in seconds", resultText(res))
	}

	if got := metricValue(t, h.reg, metricRateLimited, map[string]string{labelKind: "read"}); got != 1 {
		t.Errorf("rate_limited{read} = %v, want 1", got)
	}
}

func TestGlobalBudgetSpentIsRateLimited(t *testing.T) {
	t.Parallel()

	h := newHarness(t, withLimiter(limits.New(testRateBudget, testRateBudget, limits.WithGlobal(1))))
	h.ok(toolEcho, echoIn{Text: "a"}, nil)

	res := h.call(toolEcho, echoIn{Text: "b"})
	if !res.IsError || !strings.HasPrefix(resultText(res), "rate limited, retry after ") {
		t.Fatalf("call over the global budget = %q, want rate limited", resultText(res))
	}

	if got := metricValue(t, h.reg, metricRateLimited, map[string]string{labelKind: "global"}); got != 1 {
		t.Errorf("rate_limited{global} = %v, want 1", got)
	}
}

func TestSessionErrorToolError(t *testing.T) {
	t.Parallel()

	cases := map[string]struct {
		err  error
		want string
	}{
		"needs pairing":     {wa.ErrNeedsPairing, msgNeedsPairing},
		"shutting down":     {wa.ErrShuttingDown, msgShuttingDown},
		"session cap":       {wa.ErrSessionCapReached, msgSessionCap},
		"phone unavailable": {wa.ErrPhoneUnavailable, msgPhoneUnavailable},
		"wrapped":           {fmt.Errorf("open: %w", wa.ErrNeedsPairing), msgNeedsPairing},
	}

	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			h := newHarness(t)
			h.sessions.setErr(c.err)
			h.fail(toolEcho, echoIn{Text: "a"}, c.want)
		})
	}
}

func TestErrorMapping(t *testing.T) {
	t.Parallel()

	if got := mapError(errors.New("secret detail")).Error(); got != msgInternal {
		t.Errorf("unknown error = %q, want %q", got, msgInternal)
	}

	if got := mapError(invalidArgument("id")).Error(); got != "invalid argument: id" {
		t.Errorf("validation error = %q", got)
	}

	if got := rateLimitedMessage(0); got != msgRateLimitedNoDelay {
		t.Errorf("no delay = %q, want %q", got, msgRateLimitedNoDelay)
	}

	if got := rateLimitedMessage(1500 * time.Millisecond); got != "rate limited, retry after 2 s" {
		t.Errorf("1.5 s = %q, want it rounded up to 2 s", got)
	}
}

func TestToolCallLogHasNoArguments(t *testing.T) {
	t.Parallel()

	const secretText = "SECRET-ARGUMENT-TEXT"

	h := newHarness(t)
	h.ok(toolEcho, echoIn{Text: secretText}, nil)

	rec := toolLine(t, h.logs, toolEcho)
	if rec["level"] != "INFO" {
		t.Errorf("level = %v, want INFO", rec["level"])
	}

	for _, key := range []string{"args", "result"} {
		if _, ok := rec[key]; ok {
			t.Errorf("info line has %q", key)
		}
	}

	want := map[string]any{
		"user_id":      testUserID,
		keyStatus:      statusOK,
		"result_count": float64(0),
	}
	for k, v := range want {
		if rec[k] != v {
			t.Errorf("%s = %v, want %v", k, rec[k], v)
		}
	}

	if _, ok := rec["duration_ms"].(float64); !ok {
		t.Errorf("duration_ms = %v, want a number", rec["duration_ms"])
	}

	if logs := h.logs.String(); strings.Contains(logs, secretText) {
		t.Errorf("info logs contain an argument or a result:\n%s", logs)
	}

	if got := h.toucher.ids(); len(got) != 1 || got[0] != testUserID {
		t.Errorf("touched = %v, want the caller once", got)
	}
}

func TestToolCallLogDebugHasNoPayload(t *testing.T) {
	t.Parallel()

	h := newHarness(t, withLogLevel(slog.LevelDebug))
	h.ok(toolEcho, echoIn{Text: "debug text"}, nil)

	rec := toolLine(t, h.logs, toolEcho)
	for _, key := range []string{"args", "result", "error"} {
		if _, ok := rec[key]; ok {
			t.Errorf("debug line has %q: %v", key, rec)
		}
	}

	if rec["tool"] != toolEcho || rec[keyStatus] != statusOK {
		t.Errorf("debug line = %v, want the tool name and the outcome", rec)
	}

	if _, ok := rec["duration_ms"].(float64); !ok {
		t.Errorf("duration_ms = %v, want a number", rec["duration_ms"])
	}

	if strings.Contains(h.logs.String(), "debug text") {
		t.Error("debug logs contain the argument or the result")
	}
}

func TestToolCallInternalErrorHidesCause(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	cause := errors.New("store: disk I/O error")
	h.sessions.setErr(cause)
	h.fail(toolEcho, echoIn{Text: "secret-arg"}, msgInternal)

	rec := toolLine(t, h.logs, toolEcho)
	if rec[keyStatus] != statusError || rec["level"] != "ERROR" || rec[keyErrorClass] != errorClassInternal ||
		rec[keyErrorType] != "*errors.errorString" {
		t.Errorf("line = %v, want ERROR, class internal and the cause's type", rec)
	}

	if logs := h.logs.String(); strings.Contains(logs, "secret-arg") || strings.Contains(logs, cause.Error()) {
		t.Errorf("logs contain the tool argument or the raw cause:\n%s", logs)
	}

	if n := len(h.logs.lines(t, msgToolCallLog)); n != 1 {
		t.Errorf("log lines = %d, want 1", n)
	}
}

func TestToolCallUnreachableIsWarn(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	h.sessions.setErr(wa.ErrPhoneUnavailable)
	h.fail(toolEcho, echoIn{Text: "a"}, msgPhoneUnavailable)

	rec := toolLine(t, h.logs, toolEcho)
	if rec[keyStatus] != statusError || rec["level"] != "WARN" || rec[keyErrorClass] != errorClassPhone {
		t.Errorf("log line = %v, want WARN, error, class %s", rec, errorClassPhone)
	}
}

func TestToolCallCanceledIsInfo(t *testing.T) {
	t.Parallel()

	buf := &syncBuffer{}
	deps := offlineDeps()
	deps.Logger = slog.New(slog.NewJSONHandler(buf, nil))

	err := mapError(context.Canceled)
	deps.finishCall(t.Context(), callRecord{tool: toolEcho, userID: testUserID, err: err})

	rec := toolLine(t, buf, toolEcho)
	if rec[keyStatus] != statusCanceled || rec["level"] != "INFO" {
		t.Errorf("line = %v, want INFO with status canceled", rec)
	}

	// Classed, so that a failed call always says why, but at info: the client left.
	if rec[keyErrorClass] != errorClassCanceled {
		t.Errorf("canceled call class = %v, want %q", rec[keyErrorClass], errorClassCanceled)
	}

	if got := mapError(context.Canceled).Error(); got != msgCanceled {
		t.Errorf("context.Canceled = %q", got)
	}
}

func TestToolCallMetrics(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	h.ok(toolEcho, echoIn{Text: "a"}, nil)

	labels := map[string]string{"tool": toolEcho, keyStatus: statusOK}
	if got := metricValue(t, h.reg, metricToolCalls, labels); got != 1 {
		t.Errorf("%s%v = %v, want 1", metricToolCalls, labels, got)
	}
}

// legacyToolPrefix is a verb prefix no tool name may use.
const legacyToolPrefix = "fetch_"

func TestNoFetchPrefix(t *testing.T) {
	t.Parallel()

	specs := testServer().Specs()

	// Positive control: an empty registry would pass the loop vacuously.
	if !slices.ContainsFunc(specs, func(s Spec) bool { return s.Name == toolEcho }) {
		t.Fatalf("registry lacks %s", toolEcho)
	}

	for _, spec := range specs {
		if strings.HasPrefix(spec.Name, legacyToolPrefix) {
			t.Errorf("%s: name starts with %q, want get_ or list_", spec.Name, legacyToolPrefix)
		}
	}
}
