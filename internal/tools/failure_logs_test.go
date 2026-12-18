package tools

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"go.mau.fi/whatsmeow/types"

	"github.com/samber/whatsapp-mcp/internal/wa"
)

// Log level names as the JSON handler writes them.
const (
	levelNameInfo  = "INFO"
	levelNameWarn  = "WARN"
	levelNameError = "ERROR"
)

// A failed item is returned in an answer that is not an error, so the call line
// never says why: the item line must, without the recipient or the text.
func TestFailureLogs_FailedItemIsLoggedWithAFixedReason(t *testing.T) {
	t.Parallel()

	h := newHarness(t, withOnlyTools(toolSendMessages), withClock(newFakeClock()))
	h.sessions.sess.resolve = func(context.Context, wa.Recipient) (types.JID, error) {
		return types.JID{}, wa.ErrUnknownRecipient
	}

	h.send(item("+15550000009", "private words", ""))

	lines := h.logs.lines(t, msgItemFailureLog)
	if len(lines) != 1 {
		t.Fatalf("%d item lines, want 1:\n%s", len(lines), h.logs.String())
	}

	line := lines[0]
	if line["tool"] != toolSendMessages || line["item"] != float64(0) || line["status"] != statusFailed ||
		line["reason"] != reasonUnknownRecipient || line["level"] != levelNameWarn {
		t.Errorf("item line = %v", line)
	}

	for _, secret := range []string{"15550000009", "private words"} {
		if strings.Contains(h.logs.String(), secret) {
			t.Errorf("logs contain %q:\n%s", secret, h.logs.String())
		}
	}
}

// An unexpected WhatsApp error behind an item logs its class and Go type at
// error, never its text.
func TestFailureLogs_InternalErrorBehindAnItem(t *testing.T) {
	t.Parallel()

	h := newHarness(t, withOnlyTools(toolSendMessages), withClock(newFakeClock()))
	h.sessions.sess.resolve = func(context.Context, wa.Recipient) (types.JID, error) {
		return types.JID{}, errors.New("dial 15550000009 refused")
	}

	h.send(item("+15550000009", "hi", ""))

	lines := h.logs.lines(t, msgItemFailureLog)
	if len(lines) != 1 || lines[0]["error_class"] != errorClassInternal || lines[0]["error_type"] != "*errors.errorString" || lines[0]["level"] != levelNameError {
		t.Fatalf("item lines = %v", lines)
	}

	if strings.Contains(h.logs.String(), "refused") {
		t.Errorf("the error text reached the logs:\n%s", h.logs.String())
	}
}

// Every failed call carries its class: a pairing refusal or a rate limit used
// to log one bare info line.
func TestFailureLogs_ExpectedFailuresAreClassified(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		err   error
		class string
	}{
		{wa.ErrNeedsPairing, errorClassNeedsPairing},
		{wa.ErrChatNotLoaded, errorClassChatNotLoaded},
		{wa.ErrInvalidCursor, errorClassInvalidCursor},
		{wa.ErrSessionCapReached, errorClassSessionCap},
	} {
		te, ok := errors.AsType[*toolError](mapError(tc.err))
		if !ok || te.logClass() != tc.class {
			t.Errorf("mapError(%v) class = %v, want %q", tc.err, te, tc.class)
		}
	}

	level, attrs := failureAttrs(mapError(wa.ErrNeedsPairing))
	if level.String() != levelNameInfo || len(attrs) != 1 {
		t.Errorf("needs pairing: %v %v", level, attrs)
	}

	level, _ = failureAttrs(mapError(wa.ErrSessionCapReached))
	if level.String() != levelNameError {
		t.Errorf("session cap level = %v, want ERROR: an operator may need to raise the cap", level)
	}
}

// A refused subscription is logged with its kind and class, never its URI,
// which holds a chat id.
func TestFailureLogs_RefusedSubscriptions(t *testing.T) {
	t.Parallel()

	fw, ts := &fakeWatcher{err: wa.ErrNeedsPairing}, &timers{}
	h := newHarness(t, withWatcher(fw, ts))
	cs, _ := h.connectListening(testToken)

	h.subscribe(cs, "whatsapp://chats/"+testChatID+"/extra")
	h.subscribe(cs, uriAllChats)
	eventually(t, "both refusals logged", func() bool { return len(h.logs.lines(t, msgSubscribeRefusedLog)) == 2 })

	byKind := map[any]map[string]any{}
	for _, rec := range h.logs.lines(t, msgSubscribeRefusedLog) {
		byKind[rec["kind"]] = rec
	}

	if byKind["other"] == nil || byKind["other"]["level"] != levelNameInfo {
		t.Errorf("bad URI line = %v", byKind["other"])
	}

	if all := byKind["all"]; all == nil || all["error_class"] != errorClassNeedsPairing || all["user_id"] != testUserID {
		t.Errorf("refused watch line = %v", byKind["all"])
	}

	for _, rec := range h.logs.lines(t, msgSubscribeRefusedLog) {
		raw, err := json.Marshal(rec)
		if err != nil {
			t.Fatal(err)
		}

		if strings.Contains(string(raw), "12345") || strings.Contains(string(raw), "whatsapp://") {
			t.Errorf("the URI reached a refusal line: %s", raw)
		}
	}
}
