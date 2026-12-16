package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"go.mau.fi/whatsmeow/types"

	"github.com/samber/whatsapp-mcp/internal/limits"
	"github.com/samber/whatsapp-mcp/internal/store"
	"github.com/samber/whatsapp-mcp/internal/wa"
)

const (
	// testUser2 is a second account.
	testUser2 = "user-2"
	// specSpacing is the spec's pause between two sends, written out so a
	// changed sendSpacing fails the spacing test.
	specSpacing = 2 * time.Second
	// keyItems and keyText are send_messages argument names.
	keyItems = "items"
	keyText  = "text"
	// sendTo is a chat id the fake session resolves as is.
	sendTo = "33612345678@s.whatsapp.net"
	// sendLatency is how long the fake WhatsApp takes per message in the timing
	// tests: short, so the batch budget is never reached by accident.
	sendLatency = 300 * time.Millisecond
)

// fakeClock is the send path's clock in tests: Sleep advances it at once and
// records each pause.
type fakeClock struct {
	mu     sync.Mutex
	now    time.Time
	sleeps []time.Duration
	// onSleep runs before each pause is applied; a test cancels the call
	// from there.
	onSleep func(n int)
	// onNow, when set, runs at every Now call.
	onNow func()
}

func newFakeClock() *fakeClock {
	return &fakeClock{now: time.Date(2026, 12, 4, 10, 0, 0, 0, time.UTC)}
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	now, hook := c.now, c.onNow
	c.mu.Unlock()

	if hook != nil {
		hook()
	}

	return now
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.now = c.now.Add(d)
}

func (c *fakeClock) Sleep(ctx context.Context, d time.Duration) error {
	c.mu.Lock()
	n := len(c.sleeps)
	hook := c.onSleep
	c.mu.Unlock()

	if hook != nil {
		hook(n)
	}

	if err := ctx.Err(); err != nil {
		return err
	}

	c.mu.Lock()
	c.sleeps = append(c.sleeps, d)
	c.now = c.now.Add(d)
	c.mu.Unlock()

	return nil
}

func (c *fakeClock) pauses() []time.Duration {
	c.mu.Lock()
	defer c.mu.Unlock()

	return slices.Clone(c.sleeps)
}

func withClock(c *fakeClock) harnessOption {
	return func(h *harnessConfig) { h.deps.clock = c }
}

// fakeAccountJIDs maps user ids to their paired account JIDs; others are
// unknown users, as the store answers.
type fakeAccountJIDs map[string]string

func (f fakeAccountJIDs) AccountJID(_ context.Context, userID string) (string, error) {
	jid, ok := f[userID]
	if !ok {
		return "", store.ErrNotFound
	}

	return jid, nil
}

// withReadOnly turns read-only mode on with the given allowlist and paired
// account JIDs.
func withReadOnly(accounts fakeAccountJIDs, allowlist ...string) harnessOption {
	return func(h *harnessConfig) {
		h.deps.ReadOnly = true
		h.deps.ReadOnlyAllowlist = mustAllowlist(allowlist...)
		h.deps.AccountJIDs = accounts
	}
}

func item(to, text, ref string) map[string]any {
	m := map[string]any{"to": to, keyText: text}
	if ref != "" {
		m["ref"] = ref
	}

	return m
}

func items(n int) []any {
	out := make([]any, 0, n)
	for i := range n {
		out = append(out, item(sendTo, fmt.Sprintf("message %d", i), ""))
	}

	return out
}

// send calls send_messages and decodes its output.
func (h *harness) send(list ...any) sendMessagesOut {
	h.t.Helper()

	var out sendMessagesOut

	h.ok(toolSendMessages, map[string]any{keyItems: list}, &out)

	return out
}

func statuses(out sendMessagesOut) []string {
	var s []string
	for _, r := range out.Results {
		s = append(s, r.Status)
	}

	return s
}

func repeat(s string, n int) []string {
	out := make([]string, n)
	for i := range out {
		out[i] = s
	}

	return out
}

func TestSendMessages_ZeroItemsRefused(t *testing.T) {
	t.Parallel()

	h := newHarness(t, withOnlyTools(toolSendMessages))

	for _, args := range []map[string]any{{keyItems: []any{}}, {}, {keyItems: nil}} {
		if res := h.call(toolSendMessages, args); !res.IsError {
			t.Errorf("args %v accepted, want refused", args)
		}
	}

	if n := len(h.sessions.sess.sent()); n != 0 {
		t.Fatalf("sent %d messages, want 0", n)
	}
}

func TestSendMessages_ElevenItemsRefused(t *testing.T) {
	t.Parallel()

	h := newHarness(t, withOnlyTools(toolSendMessages), withClock(newFakeClock()))

	if res := h.call(toolSendMessages, map[string]any{keyItems: items(maxSendItems + 1)}); !res.IsError {
		t.Fatal("11 items accepted, want refused")
	}

	if n := len(h.sessions.sess.sent()); n != 0 {
		t.Fatalf("sent %d messages for a refused call, want 0", n)
	}

	// Positive control: exactly 10 go through.
	out := h.send(items(maxSendItems)...)
	if n := len(h.sessions.sess.sent()); n != maxSendItems || out.Summary != "10 sent" {
		t.Fatalf("10 items: sent %d, summary %q", n, out.Summary)
	}
}

// TestSendMessages_HandlerRefusesBadBatchSize checks the handler's own bound,
// for a caller that skips the input schema.
func TestSendMessages_HandlerRefusesBadBatchSize(t *testing.T) {
	t.Parallel()

	s := newServer(offlineDeps(), nil)
	sess := &fakeSession{userID: testUserID}
	h := sendMessagesHandler(s)

	for _, n := range []int{0, maxSendItems + 1} {
		in := sendMessagesIn{Items: make([]sendItemIn, n)}
		for i := range in.Items {
			in.Items[i] = sendItemIn{To: sendTo, Text: "x"}
		}

		if _, err := h(testCallContext(), sess, in); err == nil || !strings.Contains(err.Error(), keyItems) {
			t.Errorf("%d items: err = %v, want an items error", n, err)
		}
	}

	if len(sess.sent()) != 0 {
		t.Fatal("handler sent messages for a refused batch")
	}
}

func TestSendMessages_SpacingTwoSecondsBetweenSends(t *testing.T) {
	t.Parallel()

	clock := newFakeClock()
	h := newHarness(t, withOnlyTools(toolSendMessages), withClock(clock))

	var times []time.Time

	h.sessions.sess.send = func(context.Context, types.JID, string) (wa.SendResult, error) {
		times = append(times, clock.Now())
		clock.Advance(sendLatency)

		return wa.SendResult{MessageID: "M"}, nil
	}

	start := clock.Now()

	h.send(items(4)...)

	if len(times) != 4 || !times[0].Equal(start) {
		t.Fatalf("send times = %v, want 4 with the first at the call start", times)
	}

	for i := 1; i < len(times); i++ {
		if gap := times[i].Sub(times[i-1]); gap != specSpacing+sendLatency {
			t.Errorf("gap %d = %v, want %v (spacing after the previous send ended)", i, gap, specSpacing+sendLatency)
		}
	}

	if p := clock.pauses(); !slices.Equal(p, repeatDur(specSpacing, 3)) {
		t.Fatalf("pauses = %v, want 3 of %v", p, specSpacing)
	}
}

func repeatDur(d time.Duration, n int) []time.Duration {
	out := make([]time.Duration, n)
	for i := range out {
		out[i] = d
	}

	return out
}

// TestSendMessages_NoPauseAroundSkippedItems checks that only actual sends
// are spaced: a refused item costs no pause.
func TestSendMessages_NoPauseAroundSkippedItems(t *testing.T) {
	t.Parallel()

	clock := newFakeClock()
	h := newHarness(t, withOnlyTools(toolSendMessages), withClock(clock))

	out := h.send(item(sendTo, "a", ""), item("0612345678", "b", ""), item(sendTo, "c", ""))

	if got := statuses(out); !slices.Equal(got, []string{statusSent, statusFailed, statusSent}) {
		t.Fatalf("statuses = %v", got)
	}

	if p := clock.pauses(); len(p) != 1 {
		t.Fatalf("pauses = %v, want one between the two sends", p)
	}
}

func TestSendMessages_DuplicateRefReturnsFirstResult(t *testing.T) {
	t.Parallel()

	h := newHarness(t, withOnlyTools(toolSendMessages), withClock(newFakeClock()))

	first := h.send(item(sendTo, "hello", "order-1"))
	if first.Results[0].Status != statusSent {
		t.Fatalf("first = %+v", first)
	}

	again := h.send(item(sendTo, "hello", "order-1"))

	got := again.Results[0]
	if got.Status != statusDuplicate || got.MessageID != first.Results[0].MessageID {
		t.Fatalf("retry = %+v, want duplicate with message id %s", got, first.Results[0].MessageID)
	}

	if n := len(h.sessions.sess.sent()); n != 1 {
		t.Fatalf("sent %d messages, want 1", n)
	}

	// Another ref sends.
	h.send(item(sendTo, "hello", "order-2"))

	if n := len(h.sessions.sess.sent()); n != 2 {
		t.Fatalf("sent %d messages after a new ref, want 2", n)
	}
}

func TestSendMessages_DuplicateRefInOneBatch(t *testing.T) {
	t.Parallel()

	h := newHarness(t, withOnlyTools(toolSendMessages), withClock(newFakeClock()))

	out := h.send(item(sendTo, "a", "r1"), item(sendTo, "a", "r1"), item(sendTo, "b", "r2"))

	if got := statuses(out); !slices.Equal(got, []string{statusSent, statusDuplicate, statusSent}) {
		t.Fatalf("statuses = %v", got)
	}

	if out.Results[1].MessageID != out.Results[0].MessageID {
		t.Fatalf("duplicate message id %q, want %q", out.Results[1].MessageID, out.Results[0].MessageID)
	}

	if n := len(h.sessions.sess.sent()); n != 2 {
		t.Fatalf("sent %d, want 2", n)
	}
}

func TestSendMessages_RefIsPerUser(t *testing.T) {
	t.Parallel()

	h := newHarness(t, withOnlyTools(toolSendMessages), withClock(newFakeClock()))
	other := &fakeSession{userID: testUser2}
	h.sessions.others = map[string]*fakeSession{testUser2: other}

	h.send(item(sendTo, "a", "same"))

	var out sendMessagesOut

	res, err := h.connectAs(testUser2).CallTool(context.Background(), &mcp.CallToolParams{
		Name: toolSendMessages, Arguments: map[string]any{keyItems: []any{item(sendTo, "a", "same")}},
	})
	if err != nil || res.IsError {
		t.Fatalf("user-2 call: %v %v", err, res)
	}

	decode(t, res, &out)

	if out.Results[0].Status != statusSent || len(other.sent()) != 1 {
		t.Fatalf("user-2 result %+v, sent %d; want its own send", out.Results[0], len(other.sent()))
	}
}

func decode(t *testing.T, res *mcp.CallToolResult, out any) {
	t.Helper()

	raw, err := json.Marshal(res.StructuredContent)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}

	if err := json.Unmarshal(raw, out); err != nil {
		t.Fatalf("decode %s: %v", raw, err)
	}
}

func TestSendMessages_RefExpiresAfter6h(t *testing.T) {
	t.Parallel()

	clock := newFakeClock()
	h := newHarness(t, withOnlyTools(toolSendMessages), withClock(clock))

	h.send(item(sendTo, "a", "r"))
	clock.Advance(refTTL - time.Second)

	if out := h.send(item(sendTo, "a", "r")); out.Results[0].Status != statusDuplicate {
		t.Fatalf("1 s before expiry: %+v, want duplicate", out.Results[0])
	}

	clock.Advance(time.Second)

	if out := h.send(item(sendTo, "a", "r")); out.Results[0].Status != statusSent {
		t.Fatalf("after 6 h: %+v, want sent again", out.Results[0])
	}

	if n := len(h.sessions.sess.sent()); n != 2 {
		t.Fatalf("sent %d, want 2", n)
	}
}

func TestRefStore_CapEvictsOldest(t *testing.T) {
	t.Parallel()

	clock := newFakeClock()
	refs := newRefStore(clock.Now)

	for i := range maxRefsPerUser + 1 {
		refs.put("u", "r"+strconv.Itoa(i), sendItemResult{Status: statusSent})
		clock.Advance(time.Millisecond)
	}

	if _, ok := refs.get("u", "r0"); ok {
		t.Error("oldest ref kept past the cap")
	}

	if _, ok := refs.get("u", "r1"); !ok {
		t.Error("second-oldest ref dropped, want only the oldest gone")
	}

	if _, ok := refs.get("u", "r"+strconv.Itoa(maxRefsPerUser)); !ok {
		t.Error("newest ref missing")
	}
}

func TestSendMessages_CancelMidBatch(t *testing.T) {
	t.Parallel()

	clock := newFakeClock()
	s := newServer(Deps{Limiter: limits.New(testRateBudget, testRateBudget), clock: clock}, nil)
	sess := &fakeSession{userID: testUserID}
	h := sendMessagesHandler(s)

	ctx, cancel := context.WithCancel(testCallContext())
	defer cancel()

	// The pause before the third send: two were sent, the call ends there.
	clock.onSleep = func(n int) {
		if n == 1 {
			cancel()
		}
	}

	in := sendMessagesIn{}
	for i := range 5 {
		in.Items = append(in.Items, sendItemIn{To: sendTo, Text: "x", Ref: "c" + strconv.Itoa(i)})
	}

	out, err := h(ctx, sess, in)
	if err != nil {
		t.Fatalf("canceled batch returned an error, want partial results: %v", err)
	}

	want := []string{statusSent, statusSent, statusNotSent, statusNotSent, statusNotSent}
	if got := statuses(out); !slices.Equal(got, want) {
		t.Fatalf("statuses = %v, want %v", got, want)
	}

	if out.Summary != "2 sent, 3 not sent: items 2, 3, 4" || !slices.Equal(out.Remaining, []int{2, 3, 4}) {
		t.Fatalf("summary %q, remaining %v", out.Summary, out.Remaining)
	}

	// The retry with the same refs before a restart sends only the rest.
	clock.onSleep = nil

	retry, err := h(testCallContext(), sess, in)
	if err != nil {
		t.Fatalf("retry: %v", err)
	}

	want = []string{statusDuplicate, statusDuplicate, statusSent, statusSent, statusSent}
	if got := statuses(retry); !slices.Equal(got, want) {
		t.Fatalf("retry statuses = %v, want %v", got, want)
	}

	if n := len(sess.sent()); n != 5 {
		t.Fatalf("sent %d messages over both calls, want 5 (none twice)", n)
	}
}

// TestSendMessages_CanceledDuringSendIsUnconfirmed checks that a call ended
// while WhatsApp handles a message reports it as possibly delivered, keeps
// its ref spent, and sends nothing after it.
func TestSendMessages_CanceledDuringSendIsUnconfirmed(t *testing.T) {
	t.Parallel()

	s := newServer(Deps{Limiter: limits.New(testRateBudget, testRateBudget), clock: newFakeClock()}, nil)

	ctx, cancel := context.WithCancel(testCallContext())
	defer cancel()

	sess := &fakeSession{userID: testUserID, send: func(context.Context, types.JID, string) (wa.SendResult, error) {
		cancel()

		return wa.SendResult{}, fmt.Errorf("%w: %w", wa.ErrSendUnconfirmed, context.Canceled)
	}}

	in := sendMessagesIn{Items: []sendItemIn{{To: sendTo, Text: "x", Ref: "u1"}, {To: sendTo, Text: "y"}}}

	out, err := sendMessagesHandler(s)(ctx, sess, in)
	if err != nil {
		t.Fatalf("err = %v", err)
	}

	if got := statuses(out); !slices.Equal(got, []string{statusFailed, statusNotSent}) || out.Results[0].Error != msgSendUnconfirmed {
		t.Fatalf("results = %+v", out.Results)
	}

	// Nothing reached the session for the item after the ended call.
	if calls := sess.callNames(); !slices.Equal(calls, []string{"ResolveRecipient", "Send"}) {
		t.Fatalf("session calls = %v, want one resolve and one send", calls)
	}

	sess.send = nil

	retry, _ := sendMessagesHandler(s)(testCallContext(), sess, in)
	if retry.Results[0].Status != statusDuplicate {
		t.Fatalf("retry of an unconfirmed ref = %+v, want duplicate", retry.Results[0])
	}
}

func TestSendMessages_LoggedOutMidBatch(t *testing.T) {
	t.Parallel()

	h := newHarness(t, withOnlyTools(toolSendMessages), withClock(newFakeClock()))
	n := 0
	h.sessions.sess.send = func(context.Context, types.JID, string) (wa.SendResult, error) {
		n++
		if n == 2 {
			return wa.SendResult{}, wa.ErrNeedsPairing
		}

		return wa.SendResult{MessageID: "M" + strconv.Itoa(n)}, nil
	}

	out := h.send(items(4)...)

	// The send that met the logout failed; the later items were not attempted.
	if got := statuses(out); !slices.Equal(got, []string{statusSent, statusFailed, statusNotSent, statusNotSent}) {
		t.Fatalf("statuses = %v", got)
	}

	for _, r := range out.Results[1:] {
		if r.Error != msgNeedsPairing {
			t.Errorf("item %d error = %q, want the pairing text", r.Index, r.Error)
		}
	}

	if n != 2 || !slices.Equal(out.Remaining, []int{2, 3}) {
		t.Fatalf("sends attempted = %d, remaining %v; want 2 and [2 3]", n, out.Remaining)
	}
}

// TestSendMessages_LoggedOutBeforeAnItemIsNotSent checks that an item whose
// recipient check meets the logout is reported not attempted.
func TestSendMessages_LoggedOutBeforeAnItemIsNotSent(t *testing.T) {
	t.Parallel()

	h := newHarness(t, withOnlyTools(toolSendMessages), withClock(newFakeClock()))
	n := 0
	h.sessions.sess.resolve = func(_ context.Context, r wa.Recipient) (types.JID, error) {
		n++
		if n == 2 {
			return types.JID{}, wa.ErrNeedsPairing
		}

		return r.JID, nil
	}

	out := h.send(items(3)...)

	if got := statuses(out); !slices.Equal(got, []string{statusSent, statusNotSent, statusNotSent}) || out.Results[1].Error != msgNeedsPairing {
		t.Fatalf("results = %+v", out.Results)
	}
}

func TestSendMessages_FailedItemDoesNotStopLaterItems(t *testing.T) {
	t.Parallel()

	h := newHarness(t, withOnlyTools(toolSendMessages), withClock(newFakeClock()))
	h.sessions.sess.send = func(_ context.Context, _ types.JID, text string) (wa.SendResult, error) {
		switch text {
		case "refused":
			return wa.SendResult{}, wa.ErrSendFailed
		case "phone":
			return wa.SendResult{}, wa.ErrPhoneUnavailable
		case "boom":
			return wa.SendResult{}, errors.New("disk full at /var/lib/x for +33612345678")
		}

		return wa.SendResult{MessageID: "OK-" + text}, nil
	}

	out := h.send(item(sendTo, "refused", ""), item(sendTo, "a", ""), item(sendTo, "phone", ""), item(sendTo, "boom", ""), item(sendTo, "b", ""))

	want := []string{statusFailed, statusSent, statusFailed, statusFailed, statusSent}
	if got := statuses(out); !slices.Equal(got, want) {
		t.Fatalf("statuses = %v, want %v", got, want)
	}

	if out.Results[0].Error != msgSendFailed || out.Results[2].Error != msgPhoneUnavailable || out.Results[3].Error != msgInternal {
		t.Fatalf("errors = %q / %q / %q", out.Results[0].Error, out.Results[2].Error, out.Results[3].Error)
	}

	if out.Summary != "2 sent, 3 failed: items 0, 2, 3" {
		t.Fatalf("summary = %q", out.Summary)
	}
}

func TestSendMessages_QuotaExhaustedMidBatch(t *testing.T) {
	t.Parallel()

	clock := newFakeClock()
	h := newHarness(t, withOnlyTools(toolSendMessages), withClock(clock))

	// Use the hour's quota but two.
	for range (sendsPerHour - 2) / maxSendItems {
		h.send(items(maxSendItems)...)
	}

	for range (sendsPerHour - 2) % maxSendItems {
		h.send(items(1)...)
	}

	out := h.send(items(4)...)

	if got := statuses(out); !slices.Equal(got, []string{statusSent, statusSent, statusNotSent, statusNotSent}) {
		t.Fatalf("statuses = %v", got)
	}

	if out.RetryAfterSeconds <= 0 || !slices.Equal(out.Remaining, []int{2, 3}) {
		t.Fatalf("retry_after_seconds %d, remaining %v", out.RetryAfterSeconds, out.Remaining)
	}

	if !strings.HasPrefix(out.Results[2].Error, msgRateLimitedPrefix) {
		t.Fatalf("not_sent error = %q, want the rate-limit text", out.Results[2].Error)
	}

	if n := len(h.sessions.sess.sent()); n != sendsPerHour {
		t.Fatalf("sent %d, want exactly the hourly quota %d", n, sendsPerHour)
	}
}

func TestSendMessages_EachSendSpendsAWriteAndAGlobalToken(t *testing.T) {
	t.Parallel()

	// Write budget 3 per minute, global 4: the 4th send hits the user bucket.
	h := newHarness(t, withOnlyTools(toolSendMessages), withClock(newFakeClock()),
		withLimiter(limits.New(testRateBudget, 3, limits.WithGlobal(testRateBudget))))

	out := h.send(items(5)...)
	if got := statuses(out); !slices.Equal(got, []string{statusSent, statusSent, statusSent, statusNotSent, statusNotSent}) {
		t.Fatalf("write bucket: statuses = %v", got)
	}

	h2 := newHarness(t, withOnlyTools(toolSendMessages), withClock(newFakeClock()),
		withLimiter(limits.New(testRateBudget, testRateBudget, limits.WithGlobal(2))))

	out = h2.send(items(3)...)
	if got := statuses(out); !slices.Equal(got, []string{statusSent, statusSent, statusNotSent}) {
		t.Fatalf("global bucket: statuses = %v", got)
	}
}

func TestSendMessages_GlobalQuotaCapsAllUsers(t *testing.T) {
	t.Parallel()

	const perHour = 3

	clock := newFakeClock()
	s := newServer(Deps{Limiter: limits.New(testRateBudget, testRateBudget), clock: clock, GlobalSendsPerHour: perHour, GlobalSendsPerDay: 10}, nil)
	h := sendMessagesHandler(s)
	sent := 0

	// Distinct users, each well under their own quota.
	for u := 0; sent < perHour; u++ {
		ctx := withTestUser(context.Background(), "u"+strconv.Itoa(u))
		in := sendMessagesIn{Items: []sendItemIn{{To: sendTo, Text: "x"}}}

		out, err := h(ctx, &fakeSession{userID: "u"}, in)
		if err != nil || out.Results[0].Status != statusSent {
			t.Fatalf("send %d: %+v %v", sent, out, err)
		}

		sent++
	}

	out, _ := h(withTestUser(context.Background(), "fresh"), &fakeSession{userID: "fresh"},
		sendMessagesIn{Items: []sendItemIn{{To: sendTo, Text: "x"}}})
	if out.Results[0].Status != statusNotSent || out.RetryAfterSeconds <= 0 {
		t.Fatalf("send past the global quota = %+v, want not_sent with a delay", out)
	}
}

func TestSendMessages_BudgetExceededReturnsRemaining(t *testing.T) {
	t.Parallel()

	clock := newFakeClock()
	h := newHarness(t, withOnlyTools(toolSendMessages), withClock(clock))
	h.sessions.sess.send = func(context.Context, types.JID, string) (wa.SendResult, error) {
		clock.Advance(5 * time.Second)
		return wa.SendResult{MessageID: "M"}, nil
	}

	out := h.send(items(maxSendItems)...)

	// Each item may start only when it can end within the budget: 5 sends of
	// 5 s plus 4 pauses take 33 s, and a sixth could end at 33+2+10 = 45 s.
	want := append(repeat(statusSent, 5), repeat(statusNotSent, 5)...)
	if got := statuses(out); !slices.Equal(got, want) {
		t.Fatalf("statuses = %v, want %v", got, want)
	}

	if !slices.Equal(out.Remaining, []int{5, 6, 7, 8, 9}) || out.Results[5].Error != msgSendTimeBudget {
		t.Fatalf("remaining %v, error %q", out.Remaining, out.Results[5].Error)
	}

	if out.Summary != "5 sent, 5 not sent: items 5, 6, 7, 8, 9" {
		t.Fatalf("summary = %q", out.Summary)
	}
}

// TestSendMessages_WorstCaseFitsTheBudget checks the arithmetic of the batch
// bound: ten sends that each take the whole per-send timeout still end
// within sendBatchBudget, under the clients' request timeout.
func TestSendMessages_WorstCaseFitsTheBudget(t *testing.T) {
	t.Parallel()

	if worst := sendBatchBudget; worst >= clientRequestTimeout {
		t.Fatalf("batch budget %v not under the client timeout %v", worst, clientRequestTimeout)
	}

	clock := newFakeClock()
	h := newHarness(t, withOnlyTools(toolSendMessages), withClock(clock))
	h.sessions.sess.send = func(context.Context, types.JID, string) (wa.SendResult, error) {
		clock.Advance(sendTimeout)
		return wa.SendResult{MessageID: "M"}, nil
	}

	start := clock.Now()
	out := h.send(items(maxSendItems)...)

	if took := clock.Now().Sub(start); took > sendBatchBudget {
		t.Fatalf("batch took %v, over the budget %v", took, sendBatchBudget)
	}

	if out.Results[0].Status != statusSent || len(out.Remaining) == 0 {
		t.Fatalf("results = %v", statuses(out))
	}
}

// TestSendMessages_TimeBudgetCountsTheWaitForTheWriteLock holds the user's
// write lock while a call arrives: the call's budget starts at its arrival,
// so after a 35 s wait it sends nothing.
func TestSendMessages_TimeBudgetCountsTheWaitForTheWriteLock(t *testing.T) {
	t.Parallel()

	clock := newFakeClock()
	arrived := make(chan struct{})

	var once sync.Once

	clock.onNow = func() { once.Do(func() { close(arrived) }) }

	lim := limits.New(testRateBudget, testRateBudget)
	h := newHarness(t, withOnlyTools(toolSendMessages), withClock(clock), withLimiter(lim))
	unlock := lim.WriteLock(testUserID)

	done := make(chan *mcp.CallToolResult, 1)

	go func() {
		res, err := h.session.CallTool(context.Background(), &mcp.CallToolParams{Name: toolSendMessages, Arguments: map[string]any{keyItems: items(1)}})
		if err != nil {
			t.Errorf("CallTool: %v", err)
		}

		done <- res
	}()

	select {
	case <-arrived:
	case <-time.After(2 * time.Second):
		// The start was not stamped before the lock: go on, the check below fails.
	}

	clock.Advance(35 * time.Second)
	unlock()

	var out sendMessagesOut

	decode(t, <-done, &out)

	if out.Results[0].Status != statusNotSent || len(h.sessions.sess.sent()) != 0 {
		t.Fatalf("results = %+v, sent %d; want not_sent and nothing sent", out.Results, len(h.sessions.sess.sent()))
	}
}

func TestSendMessages_EmptyTextRefused(t *testing.T) {
	t.Parallel()

	h := newHarness(t, withOnlyTools(toolSendMessages), withClock(newFakeClock()))

	if res := h.call(toolSendMessages, map[string]any{keyItems: []any{item(sendTo, "", "")}}); !res.IsError {
		t.Fatal("empty text accepted by the schema")
	}

	out := h.send(item(sendTo, " \n\t ", ""), item(sendTo, "ok", ""))
	if got := statuses(out); !slices.Equal(got, []string{statusFailed, statusSent}) || out.Results[0].Error != msgEmptyText {
		t.Fatalf("results = %+v", out.Results)
	}
}

func TestSendMessages_TextCap(t *testing.T) {
	t.Parallel()

	h := newHarness(t, withOnlyTools(toolSendMessages), withClock(newFakeClock()))
	atCap := strings.Repeat("é", maxSendTextRunes)

	out := h.send(item(sendTo, atCap, ""))
	if out.Results[0].Status != statusSent {
		t.Fatalf("text at the cap: %+v", out.Results[0])
	}

	if res := h.call(toolSendMessages, map[string]any{keyItems: []any{item(sendTo, atCap+"é", "")}}); !res.IsError {
		t.Fatal("text over the cap accepted by the schema")
	}

	// The handler's own check, for a caller that skips the schema.
	s := newServer(Deps{Limiter: limits.New(testRateBudget, testRateBudget), clock: newFakeClock()}, nil)
	sess := &fakeSession{userID: testUserID}

	got, err := sendMessagesHandler(s)(testCallContext(), sess, sendMessagesIn{Items: []sendItemIn{{To: sendTo, Text: atCap + "é"}}})
	if err != nil || got.Results[0].Status != statusFailed || got.Results[0].Error != msgTextTooLong || len(sess.sent()) != 0 {
		t.Fatalf("over the cap via the handler: %+v %v", got, err)
	}
}

func TestSendMessages_UnknownNumberRefused(t *testing.T) {
	t.Parallel()

	h := newHarness(t, withOnlyTools(toolSendMessages), withClock(newFakeClock()))
	h.sessions.sess.resolve = func(context.Context, wa.Recipient) (types.JID, error) {
		return types.JID{}, wa.ErrUnknownRecipient
	}

	out := h.send(item("+15550000009", "hi", ""))
	if out.Results[0].Status != statusFailed || out.Results[0].Error != msgUnknownRecipient {
		t.Fatalf("result = %+v", out.Results[0])
	}

	if !strings.Contains(msgUnknownRecipient, toolListContacts) {
		t.Fatalf("unknown-recipient text %q does not name %s", msgUnknownRecipient, toolListContacts)
	}

	if len(h.sessions.sess.sent()) != 0 {
		t.Fatal("a message went to an unknown number")
	}
}

func TestSendMessages_InvalidRecipientNamesTheFormat(t *testing.T) {
	t.Parallel()

	h := newHarness(t, withOnlyTools(toolSendMessages), withClock(newFakeClock()))

	out := h.send(item("06 12 34 56 78", "hi", ""))
	if out.Results[0].Error != msgInvalidRecipient || !strings.Contains(msgInvalidRecipient, "+33612345678") {
		t.Fatalf("result = %+v", out.Results[0])
	}

	if slices.Contains(h.sessions.sess.callNames(), "ResolveRecipient") {
		t.Fatal("an unparsable recipient reached the session")
	}
}

func TestSendMessages_InvalidRefFailsItsItem(t *testing.T) {
	t.Parallel()

	s := newServer(Deps{Limiter: limits.New(testRateBudget, testRateBudget), clock: newFakeClock()}, nil)
	sess := &fakeSession{userID: testUserID}

	out, err := sendMessagesHandler(s)(testCallContext(), sess, sendMessagesIn{Items: []sendItemIn{
		{To: sendTo, Text: "x", Ref: "has space"}, {To: sendTo, Text: "x", Ref: strings.Repeat("a", 65)}, {To: sendTo, Text: "y", Ref: strings.Repeat("a", 64)},
	}})
	if err != nil {
		t.Fatal(err)
	}

	if got := statuses(out); !slices.Equal(got, []string{statusFailed, statusFailed, statusSent}) || out.Results[0].Error != msgInvalidRef {
		t.Fatalf("results = %+v", out.Results)
	}
}

func TestSendMessages_NilSessionInternalError(t *testing.T) {
	t.Parallel()

	s := newServer(Deps{Limiter: limits.New(testRateBudget, testRateBudget), clock: newFakeClock()}, nil)

	_, err := sendMessagesHandler(s)(testCallContext(), nil, sendMessagesIn{Items: []sendItemIn{{To: sendTo, Text: "x"}}})
	if err == nil || mapError(err).Error() != msgInternal {
		t.Fatalf("err = %v, want internal error", err)
	}
}

func TestSendMessages_SummaryLine(t *testing.T) {
	t.Parallel()

	results := make([]sendItemResult, 10)
	for i := range results {
		results[i] = sendItemResult{Index: i, Status: statusSent}
	}

	results[3].Status, results[7].Status = statusFailed, statusFailed

	if got := summarize(results); got != "8 sent, 2 failed: items 3, 7" {
		t.Fatalf("summary = %q", got)
	}

	results[9].Status = statusNotSent
	results[0].Status = statusDuplicate

	if got := summarize(results); got != "6 sent, 2 failed: items 3, 7; 1 not sent: item 9; 1 duplicate: item 0" {
		t.Fatalf("summary = %q", got)
	}

	if got := summarize([]sendItemResult{{Status: statusFailed}}); got != "0 sent, 1 failed: item 0" {
		t.Fatalf("summary = %q", got)
	}
}

// TestSendMessages_LogHasNoTextOrRecipient runs send_messages at debug level,
// with a success and every kind of failure, and requires that no log line
// carries the text, the recipient, the ref or the message id.
func TestSendMessages_LogHasNoTextOrRecipient(t *testing.T) {
	t.Parallel()

	const (
		privText = "meet me at the old mill at 9"
		privRef  = "ref-secret-7"
		privID   = "3EB0SECRETID"
		number   = "+33 6 99 88 77 66"
		digits   = "33699887766"
	)

	h := newHarness(t, withOnlyTools(toolSendMessages), withClock(newFakeClock()), withLogLevel(slog.LevelDebug))
	n := 0
	h.sessions.sess.send = func(context.Context, types.JID, string) (wa.SendResult, error) {
		n++
		if n == 1 {
			return wa.SendResult{MessageID: privID}, nil
		}

		return wa.SendResult{}, errors.New("send to " + digits + " failed: " + privText)
	}

	out := h.send(item(number, privText, privRef), item(number, privText, ""), item("0699887766", privText, ""))
	if out.Results[0].MessageID != privID {
		t.Fatalf("results = %+v", out.Results)
	}

	logs := h.logs.String()
	if !strings.Contains(logs, toolSendMessages) {
		t.Fatalf("positive control: no log line names the tool:\n%s", logs)
	}

	for _, priv := range []string{privText, privRef, privID, digits, "99 88 77 66", "0699887766"} {
		if strings.Contains(logs, priv) {
			t.Errorf("logs contain %q:\n%s", priv, logs)
		}
	}
}

func TestSendMessages_AnnotationsAndDescription(t *testing.T) {
	t.Parallel()

	tool := listTools(t, NewServer(offlineDeps()))[toolSendMessages]
	if tool == nil {
		t.Fatal("send_messages not listed")
	}

	a := tool.Annotations
	if a.ReadOnlyHint || a.DestructiveHint == nil || *a.DestructiveHint || a.OpenWorldHint == nil || !*a.OpenWorldHint {
		t.Fatalf("annotations = %+v, want readOnly false, destructive false, openWorld true", a)
	}

	for _, want := range []string{
		"shows in read_chat", "restart", "received, sent or fetched", "not in the user's chats, contacts or groups",
		"ref", "duplicate", "twice", "untrusted", "list_contacts", "not_sent", "remaining", "retry_after_seconds",
		strconv.Itoa(maxSendItems), strconv.Itoa(sendsPerHour), strconv.Itoa(sendsPerDay), "6 hours",
		"marks nothing as read", writeWarning,
	} {
		if !strings.Contains(tool.Description, want) {
			t.Errorf("description lacks %q", want)
		}
	}

	if strings.Contains(tool.Description, "dry_run") {
		t.Error("description mentions dry_run")
	}

	checkSendSchema(t, tool)
}

// checkSendSchema requires the batch and text bounds and the ref pattern in
// send_messages' input schema, and no dry_run.
func checkSendSchema(t *testing.T, tool *mcp.Tool) {
	t.Helper()

	schema, err := json.Marshal(tool.InputSchema)
	if err != nil {
		t.Fatal(err)
	}

	for _, want := range []string{`"maxItems":10,"minItems":1,"type":"array"`, `"maxLength":4096`, `"pattern":"^[A-Za-z0-9._:-]{1,64}$"`} {
		if !strings.Contains(string(schema), want) {
			t.Errorf("input schema lacks %s: %s", want, schema)
		}
	}

	if strings.Contains(string(schema), "dry_run") {
		t.Error("input schema has dry_run")
	}
}

// TestSendMessages_SpacedAcrossCalls checks the 2 s pause between two sends of
// one account also holds across calls: 30 one-item calls in a loop.
func TestSendMessages_SpacedAcrossCalls(t *testing.T) {
	t.Parallel()

	clock := newFakeClock()
	h := newHarness(t, withOnlyTools(toolSendMessages), withClock(clock))

	var times []time.Time

	h.sessions.sess.send = func(context.Context, types.JID, string) (wa.SendResult, error) {
		times = append(times, clock.Now())
		return wa.SendResult{MessageID: "M"}, nil
	}

	const calls = 30

	for range calls {
		h.send(items(1)...)
		// The next call arrives a little later, still inside the spacing.
		clock.Advance(500 * time.Millisecond)
	}

	for i := 1; i < len(times); i++ {
		if gap := times[i].Sub(times[i-1]); gap != specSpacing {
			t.Fatalf("gap %d = %v, want %v", i, gap, specSpacing)
		}
	}

	// A send long after the previous one does not pause.
	clock.Advance(10 * time.Second)

	before := len(clock.pauses())

	h.send(items(1)...)

	if n := len(clock.pauses()); n != before || len(times) != calls+1 {
		t.Fatalf("pauses %d -> %d, sends %d; want no new pause", before, n, len(times))
	}
}

// TestSendMessages_SpacingIsPerUser checks that another account's send does
// not delay this one.
func TestSendMessages_SpacingIsPerUser(t *testing.T) {
	t.Parallel()

	clock := newFakeClock()
	h := newHarness(t, withOnlyTools(toolSendMessages), withClock(clock))
	h.sessions.others = map[string]*fakeSession{testUser2: {userID: testUser2}}

	h.send(items(1)...)

	res, err := h.connectAs(testUser2).CallTool(context.Background(), &mcp.CallToolParams{Name: toolSendMessages, Arguments: map[string]any{keyItems: items(1)}})
	if err != nil || res.IsError {
		t.Fatalf("user-2: %v %v", err, res)
	}

	if p := clock.pauses(); len(p) != 0 {
		t.Fatalf("pauses = %v, want none across accounts", p)
	}
}

func TestSendMessages_UnconfirmedTextSaysOutcomeUnknown(t *testing.T) {
	t.Parallel()

	for _, want := range []string{"unknown", "may or may not", "ask the user", "same ref"} {
		if !strings.Contains(msgSendUnconfirmed, want) {
			t.Errorf("unconfirmed text %q lacks %q", msgSendUnconfirmed, want)
		}
	}

	if strings.Contains(msgSendUnconfirmed, "read_chat") {
		t.Errorf("unconfirmed text %q points to read_chat", msgSendUnconfirmed)
	}
}

// TestReadChat_RetentionWordingIncludesSent keeps the retention sentence of
// the read tool and the instructions in step with sent messages being held.
func TestReadChat_RetentionWordingIncludesSent(t *testing.T) {
	t.Parallel()

	tool := listTools(t, NewServer(offlineDeps()))[toolReadChat]

	for name, text := range map[string]string{"read_chat": tool.Description, "instructions": serverInstructions} {
		if !strings.Contains(text, "received, sent or fetched") {
			t.Errorf("%s lacks %q", name, "received, sent or fetched")
		}
	}
}

// TestUnlink_DoesNotWaitForASendBatch starts a batch, pauses it between two
// sends, and unlinks: unlink returns at once, and the batch stops at its next
// item.
func TestUnlink_DoesNotWaitForASendBatch(t *testing.T) {
	t.Parallel()

	clock := newFakeClock()
	h := newHarness(t, withOnlyTools(toolSendMessages, toolUnlink), withClock(clock))

	paused, release := make(chan struct{}), make(chan struct{})

	var releaseOnce sync.Once

	t.Cleanup(func() { releaseOnce.Do(func() { close(release) }) })

	clock.onSleep = func(n int) {
		if n == 0 {
			close(paused)
			<-release
		}
	}

	var unlinked atomic.Bool

	h.accounts.onUnlink = func() { unlinked.Store(true) }
	h.sessions.sess.resolve = func(_ context.Context, r wa.Recipient) (types.JID, error) {
		if unlinked.Load() {
			return types.JID{}, wa.ErrNeedsPairing
		}

		return r.JID, nil
	}

	batch := make(chan *mcp.CallToolResult, 1)

	go func() {
		res, err := h.session.CallTool(context.Background(), &mcp.CallToolParams{Name: toolSendMessages, Arguments: map[string]any{keyItems: items(3)}})
		if err != nil {
			t.Errorf("send: %v", err)
		}

		batch <- res
	}()

	<-paused

	unlinkDone := make(chan error, 1)

	go func() {
		res, err := h.session.CallTool(context.Background(), &mcp.CallToolParams{Name: toolUnlink, Arguments: map[string]any{}})
		if err == nil && res.IsError {
			err = errors.New(resultText(res))
		}

		unlinkDone <- err
	}()

	select {
	case err := <-unlinkDone:
		if err != nil {
			t.Fatalf("unlink: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("unlink waited behind the send batch")
	}

	releaseOnce.Do(func() { close(release) })

	var out sendMessagesOut

	decode(t, <-batch, &out)

	if got := statuses(out); !slices.Equal(got, []string{statusSent, statusNotSent, statusNotSent}) || out.Results[1].Error != msgNeedsPairing {
		t.Fatalf("results = %+v", out.Results)
	}

	if n := len(h.sessions.sess.sent()); n != 1 {
		t.Fatalf("sent %d messages, want 1 (none after the unlink)", n)
	}
}

// TestSendMessages_QuotaRefusalSpendsNoUserSlot checks a send refused by the
// server quota leaves the account's own quota untouched.
func TestSendMessages_QuotaRefusalSpendsNoUserSlot(t *testing.T) {
	t.Parallel()

	s := newServer(Deps{Limiter: limits.New(testRateBudget, testRateBudget), clock: newFakeClock(), GlobalSendsPerHour: 1, GlobalSendsPerDay: 10}, nil)
	h := sendMessagesHandler(s)
	in := sendMessagesIn{Items: []sendItemIn{{To: sendTo, Text: "x"}}}

	if out, _ := h(withTestUser(context.Background(), "a"), &fakeSession{userID: "a"}, in); out.Results[0].Status != statusSent {
		t.Fatalf("first send: %+v", out.Results)
	}

	if out, _ := h(withTestUser(context.Background(), "b"), &fakeSession{userID: "b"}, in); out.Results[0].Status != statusNotSent {
		t.Fatalf("second send: %+v, want not_sent", out.Results)
	}

	for i := range sendsPerHour {
		if ok, _ := s.userSends.Take("b"); !ok {
			t.Fatalf("b's quota take %d refused: the refused send spent a slot", i+1)
		}
	}
}

// TestSendMessages_GroupListOncePerBatch checks that one call asks WhatsApp
// for the joined groups at most once, however many group items it has.
func TestSendMessages_GroupListOncePerBatch(t *testing.T) {
	t.Parallel()

	h := newHarness(t, withOnlyTools(toolSendMessages), withClock(newFakeClock()))
	loads := 0
	h.sessions.sess.resolve = func(ctx context.Context, r wa.Recipient) (types.JID, error) {
		if r.JID.Server == types.GroupServer {
			if _, err := wa.JoinedGroupsOnce(ctx, func() ([]types.JID, error) { loads++; return nil, nil }); err != nil {
				return types.JID{}, err
			}
		}

		return r.JID, nil
	}

	groups := []any{item(testChatID, "a", ""), item("120363000000000002@g.us", "b", ""), item(sendTo, "c", ""), item(testChatID, "d", "")}

	h.send(groups...)

	if loads != 1 {
		t.Fatalf("group list loaded %d times in one call, want 1", loads)
	}

	h.send(groups...)

	if loads != 2 {
		t.Fatalf("group list loaded %d times over two calls, want 2", loads)
	}
}

// TestRecipientParsing_SameForBothTools checks read_chat and send_messages
// accept and refuse the same recipients, through one parser.
func TestRecipientParsing_SameForBothTools(t *testing.T) {
	t.Parallel()

	h := newHarness(t, withOnlyTools(toolSendMessages, toolReadChat), withClock(newFakeClock()))
	h.sessions.sess.readChat = func(context.Context, string, string, int) (wa.Page, error) { return wa.Page{}, nil }

	for _, in := range []string{
		"+33 6 12 34 56 78", "0033612345678", "0612345678", "33612345678", "33612345678:3@s.whatsapp.net",
		testChatID, "123@lid", "status@broadcast", "+123456", "+0612345678",
	} {
		readOK := !h.call(toolReadChat, map[string]any{argChat: in}).IsError
		out := h.send(item(in, "x", ""))
		sendParsed := out.Results[0].Error != msgInvalidRecipient

		if readOK != sendParsed {
			t.Errorf("%q: read_chat accepts %v, send_messages parses %v", in, readOK, sendParsed)
		}
	}
}

// TestSendMessages_ReadOnlyRefusalSpendsAReadToken checks a refused call is
// not free: each takes one read token, so probing is rate limited.
func TestSendMessages_ReadOnlyRefusalSpendsAReadToken(t *testing.T) {
	t.Parallel()

	h := newHarness(t, withReadOnly(fakeAccountJIDs{testUserID: otherJID}, allowedNumber),
		withOnlyTools(toolSendMessages), withLimiterReads(2))

	args := map[string]any{keyItems: []any{item(sendTo, "x", "")}}

	h.fail(toolSendMessages, args, msgWritesDisabled)
	h.fail(toolSendMessages, args, msgWritesDisabled)

	if got := resultText(h.call(toolSendMessages, args)); !strings.HasPrefix(got, msgRateLimitedPrefix) {
		t.Fatalf("third refused call = %q, want the rate-limit text", got)
	}
}

func TestNewAllowlist_RefusesGarbage(t *testing.T) {
	t.Parallel()

	for _, bad := range [][]string{
		{"33612345678"},
		{"+0612345678"},
		{"+123456"},
		{"+1234567890123456"},
		{"+33 612345678"},
		{""},
		{"+33612345678@s.whatsapp.net"},
		{allowedNumber, "garbage"},
	} {
		if _, err := NewAllowlist(bad); err == nil {
			t.Errorf("NewAllowlist(%q) accepted", bad)
		} else if strings.Contains(err.Error(), "612345678") || strings.Contains(err.Error(), "garbage") {
			t.Errorf("error %q quotes an entry", err)
		}
	}

	a, err := NewAllowlist([]string{allowedNumber, "+4915112345678"})
	if err != nil || a.Len() != 2 {
		t.Fatalf("valid list: %v, %v", a, err)
	}
}
