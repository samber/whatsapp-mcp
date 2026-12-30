package tools

import (
	"context"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"go.mau.fi/whatsmeow/types"

	"github.com/samber/whatsapp-mcp/internal/crypto"
	"github.com/samber/whatsapp-mcp/internal/store"
	"github.com/samber/whatsapp-mcp/internal/wa"
)

const (
	// scheduleTestKey is a fixed 32-byte keyring entry for the scheduling tests.
	scheduleTestKey = "A:AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA="
	keySendAt       = "send_at"
	keyID           = "id"
	// metricScheduled is the scheduled-message counter family, with the namespace.
	metricScheduled = "whatsapp_mcp_scheduled_messages_total"
	labelResult     = "result"
	secretText      = "the lighthouse at noon"
)

// scheduleHarness serves the three scheduling tools, with a real store, a fake
// clock and a Scheduler on the same server.
type scheduleHarness struct {
	*harness
	st    *store.Store
	clock *fakeClock
	sc    *Scheduler
}

func newScheduleHarness(t *testing.T, opts ...harnessOption) *scheduleHarness {
	t.Helper()

	kr, err := crypto.ParseKeyring(scheduleTestKey)
	if err != nil {
		t.Fatalf("ParseKeyring: %v", err)
	}

	st, err := store.Open(context.Background(), filepath.Join(t.TempDir(), "s.db"), kr)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}

	t.Cleanup(func() {
		if err := st.Close(); err != nil {
			t.Errorf("store.Close: %v", err)
		}
	})

	clock := newFakeClock()
	all := append([]harnessOption{
		withOnlyTools(toolScheduleMessages, toolListScheduled, toolCancelScheduled),
		withClock(clock),
		withDeps(func(d *Deps) { d.Schedule = st }),
	}, opts...)
	h := newHarness(t, all...)

	return &scheduleHarness{harness: h, st: st, clock: clock, sc: &Scheduler{s: h.server}}
}

// at is a send_at value d after the fake clock's now, as an assistant writes it,
// in a +01:00 zone.
func (h *scheduleHarness) at(d time.Duration) string {
	return h.clock.Now().Add(d).In(time.FixedZone("", 3600)).Format(time.RFC3339)
}

func schedItem(to, text, sendAt, ref string) map[string]any {
	m := map[string]any{"to": to, keyText: text, keySendAt: sendAt}
	if ref != "" {
		m["ref"] = ref
	}

	return m
}

func (h *scheduleHarness) schedule(items ...any) scheduleMessagesOut {
	h.t.Helper()

	var out scheduleMessagesOut

	h.ok(toolScheduleMessages, map[string]any{keyItems: items}, &out)

	return out
}

func (h *scheduleHarness) list() listScheduledOut {
	h.t.Helper()

	var out listScheduledOut

	h.ok(toolListScheduled, map[string]any{}, &out)

	return out
}

func (h *scheduleHarness) cancel(ids ...string) cancelScheduledOut {
	h.t.Helper()

	items := make([]any, len(ids))
	for i, id := range ids {
		items[i] = map[string]any{keyID: id}
	}

	var out cancelScheduledOut

	h.ok(toolCancelScheduled, map[string]any{keyItems: items}, &out)

	return out
}

func TestSchedule_StoresAndEchoesUTC(t *testing.T) {
	t.Parallel()

	h := newScheduleHarness(t)
	out := h.schedule(schedItem(sendTo, secretText, h.at(time.Hour), ""))

	r := out.Results[0]
	if r.Status != statusScheduled || !strings.HasPrefix(r.ID, "sm_") || r.SendAt != "2026-12-04T11:00:00Z" || out.Summary != "1 scheduled" {
		t.Fatalf("out = %+v, want one scheduled message at 11:00Z", out)
	}

	got, err := h.st.ListScheduled(context.Background(), testUserID)
	if err != nil || len(got) != 1 || got[0].Text != secretText || got[0].ChatJID != sendTo || got[0].ClientID != testClientID {
		t.Fatalf("stored = %+v, %v; want the message with its client", got, err)
	}

	if calls := h.sessions.sess.sent(); len(calls) != 0 {
		t.Fatalf("scheduling sent %d messages, want none", len(calls))
	}
}

func TestSchedule_RefusesBadItems(t *testing.T) {
	t.Parallel()

	h := newScheduleHarness(t)

	out := h.schedule(
		schedItem(sendTo, "x", h.at(30*time.Second), ""),  // 0: too soon
		schedItem(sendTo, "x", h.at(31*24*time.Hour), ""), // 1: too far
		schedItem(sendTo, "x", "tomorrow at nine", ""),    // 2: not RFC 3339
		schedItem(sendTo, "x", "2026-12-04T12:00:00", ""), // 3: no offset
		schedItem(sendTo, "  ", h.at(time.Hour), ""),      // 4: empty text
		schedItem("0612345678", "x", h.at(time.Hour), ""), // 5: national number
		schedItem(sendTo, "x", h.at(time.Hour), "ok-ref"), // 6: fine
	)

	want := []string{statusFailed, statusFailed, statusFailed, statusFailed, statusFailed, statusFailed, statusScheduled}
	for i, r := range out.Results {
		if r.Status != want[i] {
			t.Errorf("item %d status = %s (%s), want %s", i, r.Status, r.Error, want[i])
		}
	}

	if !strings.Contains(out.Results[0].Error, "2026-12-04T10:00:00Z") || !strings.Contains(out.Results[1].Error, "within 30 days") {
		t.Errorf("time errors = %q, %q; want them to say the server's now", out.Results[0].Error, out.Results[1].Error)
	}

	if n, err := h.st.CountScheduled(context.Background()); err != nil || n != 1 {
		t.Fatalf("stored = %d, %v; want only the valid item", n, err)
	}
}

func TestSchedule_UnknownRecipientFailsItemOnly(t *testing.T) {
	t.Parallel()

	h := newScheduleHarness(t)
	h.sessions.sess.resolve = func(_ context.Context, r wa.Recipient) (types.JID, error) {
		if strings.HasPrefix(r.JID.User, "999") {
			return types.JID{}, wa.ErrUnknownRecipient
		}

		return r.JID, nil
	}

	out := h.schedule(schedItem("+999999999", "x", h.at(time.Hour), ""), schedItem(sendTo, "y", h.at(time.Hour), ""))
	if out.Results[0].Status != statusFailed || out.Results[0].Error != msgUnknownRecipient || out.Results[1].Status != statusScheduled {
		t.Fatalf("out = %+v, want the first failed (unknown) and the second scheduled", out)
	}
}

func TestSchedule_PhoneUnavailableStopsCall(t *testing.T) {
	t.Parallel()

	h := newScheduleHarness(t)
	h.sessions.sess.resolve = func(context.Context, wa.Recipient) (types.JID, error) { return types.JID{}, wa.ErrPhoneUnavailable }

	out := h.schedule(schedItem(sendTo, "x", h.at(time.Hour), ""), schedItem(sendTo, "y", h.at(time.Hour), ""))
	if len(out.Remaining) != 2 || out.Results[0].Status != statusNotScheduled || out.Results[0].Error != msgPhoneUnavailable {
		t.Fatalf("out = %+v, want both not_scheduled and remaining", out)
	}
}

func TestSchedule_RefIsIdempotent(t *testing.T) {
	t.Parallel()

	h := newScheduleHarness(t)

	first := h.schedule(schedItem(sendTo, "x", h.at(time.Hour), "dinner-1"))
	again := h.schedule(schedItem(sendTo, "x", h.at(2*time.Hour), "dinner-1"))

	if again.Results[0].Status != statusDuplicate || again.Results[0].ID != first.Results[0].ID || again.Results[0].SendAt != first.Results[0].SendAt {
		t.Fatalf("second call = %+v, want duplicate of the first (%+v)", again.Results[0], first.Results[0])
	}

	if n, _ := h.st.CountScheduled(context.Background()); n != 1 {
		t.Fatalf("stored = %d, want 1", n)
	}
}

func TestSchedule_CapPerAccount(t *testing.T) {
	t.Parallel()

	h := newScheduleHarness(t)

	for batch := range maxScheduledPerUser / maxSendItems {
		items := make([]any, maxSendItems)
		for i := range items {
			items[i] = schedItem(sendTo, "m"+strconv.Itoa(batch*maxSendItems+i), h.at(time.Hour), "")
		}

		if out := h.schedule(items...); out.Summary != "10 scheduled" {
			t.Fatalf("batch %d = %s", batch, out.Summary)
		}
	}

	out := h.schedule(schedItem(sendTo, "one too many", h.at(time.Hour), ""))
	if out.Results[0].Status != statusFailed || out.Results[0].Error != msgScheduleLimit {
		t.Fatalf("over the cap = %+v, want failed with the limit message", out.Results[0])
	}
}

func TestSchedule_RefusedWhenWritesOff(t *testing.T) {
	t.Parallel()

	h := newScheduleHarness(t, withScopes(fakeScopes{testUserID: scopesRead}))

	for _, tool := range []string{toolScheduleMessages, toolCancelScheduled} {
		args := map[string]any{keyItems: []any{schedItem(sendTo, "x", h.at(time.Hour), "")}}
		if tool == toolCancelScheduled {
			args = map[string]any{keyItems: []any{map[string]any{keyID: "sm_" + strings.Repeat("0", 32)}}}
		}

		h.fail(tool, args, msgWriteNotAllowed)
	}
}

func TestSchedule_NotConfigured(t *testing.T) {
	t.Parallel()

	h := newHarness(t, withOnlyTools(toolScheduleMessages, toolListScheduled, toolCancelScheduled))
	h.fail(toolListScheduled, map[string]any{}, msgScheduleNotConfigured)
	h.fail(toolScheduleMessages, map[string]any{keyItems: []any{schedItem(sendTo, "x", "2026-12-31T09:00:00Z", "")}}, msgScheduleNotConfigured)
}

func TestList_ShowsWaitingPreviewAndRecent(t *testing.T) {
	t.Parallel()

	h := newScheduleHarness(t)

	long := strings.Repeat("a", scheduledPreviewRunes+50)
	h.schedule(schedItem(sendTo, long, h.at(2*time.Hour), "late"), schedItem(sendTo, secretText, h.at(time.Hour), "soon"))

	out := h.list()
	if len(out.Scheduled) != 2 || out.Scheduled[0].Text != secretText || out.Scheduled[0].Ref != "soon" {
		t.Fatalf("list = %+v, want the nearest message first", out.Scheduled)
	}

	if e := out.Scheduled[1]; !e.TextTruncated || len([]rune(e.Text)) != scheduledPreviewRunes {
		t.Fatalf("long entry = truncated %v, %d runes; want cut to %d", e.TextTruncated, len([]rune(e.Text)), scheduledPreviewRunes)
	}

	if out.Now != "2026-12-04T10:00:00Z" || out.Summary != "2 scheduled, next at 2026-12-04T11:00:00Z" {
		t.Fatalf("now/summary = %q / %q", out.Now, out.Summary)
	}

	// An hour later the first one goes: the list shows how it ended.
	h.clock.Advance(time.Hour + time.Second)
	h.sc.sendDue(context.Background())

	out = h.list()
	if len(out.Scheduled) != 1 || len(out.Recent) != 1 || out.Recent[0].Status != outcomeSent || out.Recent[0].To != sendTo {
		t.Fatalf("list after the send = %+v, want one waiting and one recent sent", out)
	}
}

func TestCancel_DeletesOnlyOwnWaiting(t *testing.T) {
	t.Parallel()

	h := newScheduleHarness(t)

	out := h.schedule(schedItem(sendTo, "a", h.at(time.Hour), ""), schedItem(sendTo, "b", h.at(time.Hour), ""))
	idA, idB := out.Results[0].ID, out.Results[1].ID

	// A message of another account, with a known id.
	other := store.ScheduledMessage{ID: "sm_" + strings.Repeat("a", 32), UserID: "user-2", ClientID: testClientID, ChatJID: sendTo, Text: "z", SendAt: h.clock.Now().Add(time.Hour)}
	if _, err := h.st.AddScheduled(context.Background(), other, 5); err != nil {
		t.Fatalf("AddScheduled: %v", err)
	}

	res := h.cancel(idA, other.ID, "sm_"+strings.Repeat("f", 32))
	got := []string{res.Results[0].Status, res.Results[1].Status, res.Results[2].Status}

	if got[0] != statusCancelled || got[1] != statusNotFound || got[2] != statusNotFound || res.Summary != "1 cancelled, 2 not found: items 1, 2" {
		t.Fatalf("cancel = %v / %q", got, res.Summary)
	}

	if left, _ := h.st.ListScheduled(context.Background(), testUserID); len(left) != 1 || left[0].ID != idB {
		t.Fatalf("left = %+v, want only %s", left, idB)
	}

	if left, _ := h.st.ListScheduled(context.Background(), "user-2"); len(left) != 1 {
		t.Fatal("another account's message was cancelled")
	}

	// A cancelled message is never sent.
	h.clock.Advance(time.Hour + time.Second)
	h.sc.sendDue(context.Background())

	if sent := h.sessions.sess.sent(); len(sent) != 1 || sent[0].text != "b" {
		t.Fatalf("sent = %+v, want only b", sent)
	}
}

func TestCancel_RefusesBadID(t *testing.T) {
	t.Parallel()

	h := newScheduleHarness(t)

	res := h.call(toolCancelScheduled, map[string]any{keyItems: []any{map[string]any{keyID: "not-an-id"}}})
	if !res.IsError {
		t.Fatal("a malformed id passed the input schema")
	}
}

// ---- the sender ----

func (h *scheduleHarness) waiting() []store.ScheduledMessage {
	h.t.Helper()

	got, err := h.st.ListScheduled(context.Background(), testUserID)
	if err != nil {
		h.t.Fatalf("ListScheduled: %v", err)
	}

	return got
}

func TestSender_SendsWhenDueAndDeletesTheText(t *testing.T) {
	t.Parallel()

	h := newScheduleHarness(t)
	h.schedule(schedItem(sendTo, secretText, h.at(time.Hour), ""))

	// Not due: nothing leaves.
	h.clock.Advance(59 * time.Minute)
	h.sc.sendDue(context.Background())

	if len(h.sessions.sess.sent()) != 0 {
		t.Fatal("a message was sent before its time")
	}

	h.clock.Advance(2 * time.Minute)
	h.sc.sendDue(context.Background())

	sent := h.sessions.sess.sent()
	if len(sent) != 1 || sent[0].text != secretText || sent[0].to != sendTo {
		t.Fatalf("sent = %+v, want the message once", sent)
	}

	if len(h.waiting()) != 0 {
		t.Fatal("the row, and its text, outlived the send")
	}

	// A second look sends nothing more.
	h.sc.sendDue(context.Background())

	if len(h.sessions.sess.sent()) != 1 {
		t.Fatal("the message was sent twice")
	}

	if got := metricValue(t, h.reg, metricScheduled, map[string]string{labelResult: "sent"}); got != 1 {
		t.Fatalf("scheduled_messages_total{sent} = %v, want 1", got)
	}
}

func TestSender_DropsMessagesTooLate(t *testing.T) {
	t.Parallel()

	h := newScheduleHarness(t)
	h.schedule(schedItem(sendTo, "good morning", h.at(time.Hour), ""))

	// The server was down: it is back 31 minutes after the time.
	h.clock.Advance(time.Hour + scheduleLateGrace + time.Minute)
	h.sc.sendDue(context.Background())

	if len(h.sessions.sess.sent()) != 0 || len(h.waiting()) != 0 {
		t.Fatalf("a message %v late was sent or kept", scheduleLateGrace+time.Minute)
	}

	if out := h.list(); len(out.Recent) != 1 || out.Recent[0].Status != outcomeExpired {
		t.Fatalf("recent = %+v, want one expired", out.Recent)
	}
}

func TestSender_SendsALittleLate(t *testing.T) {
	t.Parallel()

	h := newScheduleHarness(t)
	h.schedule(schedItem(sendTo, "x", h.at(time.Hour), ""))

	h.clock.Advance(time.Hour + scheduleLateGrace - time.Minute)
	h.sc.sendDue(context.Background())

	if len(h.sessions.sess.sent()) != 1 {
		t.Fatal("a message 29 minutes late was not sent")
	}
}

func TestSender_RetriesWhenThePhoneIsUnreachable(t *testing.T) {
	t.Parallel()

	h := newScheduleHarness(t)
	h.schedule(schedItem(sendTo, "x", h.at(time.Hour), ""))
	h.clock.Advance(time.Hour + time.Second)

	h.sessions.setErr(wa.ErrPhoneUnavailable)
	h.sc.sendDue(context.Background())

	if len(h.sessions.sess.sent()) != 0 || len(h.waiting()) != 1 {
		t.Fatal("a message was lost or sent while the session was unavailable")
	}

	h.sessions.setErr(nil)
	h.clock.Advance(schedulerTick)
	h.sc.sendDue(context.Background())

	if len(h.sessions.sess.sent()) != 1 || len(h.waiting()) != 0 {
		t.Fatal("the message was not sent once the session was back")
	}
}

func TestSender_NeverResendsAnUnconfirmedMessage(t *testing.T) {
	t.Parallel()

	h := newScheduleHarness(t)
	h.sessions.sess.send = func(context.Context, types.JID, string) (wa.SendResult, error) {
		return wa.SendResult{}, wa.ErrSendUnconfirmed
	}

	h.schedule(schedItem(sendTo, "x", h.at(time.Hour), ""))
	h.clock.Advance(time.Hour + time.Second)
	h.sc.sendDue(context.Background())
	h.clock.Advance(time.Minute)
	h.sc.sendDue(context.Background())

	if len(h.sessions.sess.sent()) != 1 || len(h.waiting()) != 0 {
		t.Fatalf("sends = %d, waiting = %d; want one attempt and nothing left", len(h.sessions.sess.sent()), len(h.waiting()))
	}

	if out := h.list(); len(out.Recent) != 1 || out.Recent[0].Status != outcomeUnconfirmed {
		t.Fatalf("recent = %+v, want one unconfirmed", out.Recent)
	}
}

func TestSender_FailedSendIsFinal(t *testing.T) {
	t.Parallel()

	h := newScheduleHarness(t)
	h.sessions.sess.send = func(context.Context, types.JID, string) (wa.SendResult, error) {
		return wa.SendResult{}, wa.ErrSendFailed
	}

	h.schedule(schedItem(sendTo, "x", h.at(time.Hour), ""))
	h.clock.Advance(time.Hour + time.Second)
	h.sc.sendDue(context.Background())

	if len(h.waiting()) != 0 {
		t.Fatal("a refused message was kept for another try")
	}

	if out := h.list(); len(out.Recent) != 1 || out.Recent[0].Status != outcomeFailed {
		t.Fatalf("recent = %+v, want one failed", out.Recent)
	}
}

func TestSender_NotLinkedDropsTheMessage(t *testing.T) {
	t.Parallel()

	h := newScheduleHarness(t)
	h.schedule(schedItem(sendTo, "x", h.at(time.Hour), ""))
	h.clock.Advance(time.Hour + time.Second)
	h.sessions.setErr(wa.ErrNeedsPairing)
	h.sc.sendDue(context.Background())

	if len(h.waiting()) != 0 || len(h.sessions.sess.sent()) != 0 {
		t.Fatal("a message of an unlinked account was kept or sent")
	}
}

func TestSender_ChecksTheWritePermissionAgain(t *testing.T) {
	t.Parallel()

	scopes := &mutableScopes{scopes: scopesReadWrite}
	h := newScheduleHarness(t, withScopes(scopes))
	h.schedule(schedItem(sendTo, "x", h.at(time.Hour), ""))

	// The user pairs again and allows reading only.
	scopes.set(scopesRead)
	h.clock.Advance(time.Hour + time.Second)
	h.sc.sendDue(context.Background())

	if len(h.sessions.sess.sent()) != 0 || len(h.waiting()) != 0 {
		t.Fatal("a message was sent after write access was withdrawn, or kept")
	}

	// The listing is a write tool too, so it is refused now: read the memory.
	if recent := h.server.outcomes.recent(testUserID, h.clock.Now()); len(recent) != 1 || recent[0].Status != outcomeRefused {
		t.Fatalf("recent = %+v, want one refused", recent)
	}
}

func TestSender_ReadOnlyServerNeverSends(t *testing.T) {
	t.Parallel()

	h := newScheduleHarness(t)
	h.schedule(schedItem(sendTo, "x", h.at(time.Hour), ""))

	// The operator turns read-only mode on and restarts.
	h.server.deps.ReadOnly = true
	h.clock.Advance(time.Hour + time.Second)
	h.sc.sendDue(context.Background())

	if len(h.sessions.sess.sent()) != 0 || len(h.waiting()) != 0 {
		t.Fatal("a message was sent in read-only mode, or kept")
	}
}

func TestSender_StopLeavesUnstartedMessagesWaiting(t *testing.T) {
	t.Parallel()

	h := newScheduleHarness(t)
	h.schedule(schedItem(sendTo, "x", h.at(time.Hour), ""))
	h.clock.Advance(time.Hour + time.Second)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	h.sc.sendDue(ctx)

	if len(h.sessions.sess.sent()) != 0 || len(h.waiting()) != 1 {
		t.Fatal("a stop sent or lost a message it had not started")
	}
}

func TestSender_StartDiscardsInterruptedSends(t *testing.T) {
	t.Parallel()

	h := newScheduleHarness(t)
	h.schedule(schedItem(sendTo, "x", h.at(time.Hour), ""))
	h.clock.Advance(time.Hour + time.Second)

	// A previous process claimed it and died.
	if claimed, err := h.st.ClaimDueScheduled(context.Background(), h.clock.Now(), 5); err != nil || len(claimed) != 1 {
		t.Fatalf("claim = %v, %v", claimed, err)
	}

	h.sc.discardInterrupted(context.Background())

	if len(h.waiting()) != 0 || len(h.sessions.sess.sent()) != 0 {
		t.Fatal("an interrupted message was kept or resent")
	}

	if got := metricValue(t, h.reg, metricScheduled, map[string]string{labelResult: "interrupted"}); got != 1 {
		t.Fatalf("scheduled_messages_total{interrupted} = %v, want 1", got)
	}
}

func TestSender_SendsFollowTheSpacingAndQuota(t *testing.T) {
	t.Parallel()

	h := newScheduleHarness(t)
	h.schedule(schedItem(sendTo, "a", h.at(time.Hour), ""), schedItem(sendTo, "b", h.at(time.Hour), ""))
	h.clock.Advance(time.Hour + time.Second)
	h.sc.sendDue(context.Background())

	if len(h.sessions.sess.sent()) != 2 {
		t.Fatalf("sent = %d, want 2", len(h.sessions.sess.sent()))
	}

	if sleeps := h.clock.pauses(); len(sleeps) == 0 || sleeps[len(sleeps)-1] <= 0 {
		t.Fatalf("sleeps = %v, want the 2 s spacing between the two sends", sleeps)
	}
}

// mutableScopes is a ScopeReader whose answer a test changes between calls.
type mutableScopes struct {
	mu     sync.Mutex
	scopes []string
}

func (m *mutableScopes) set(s []string) {
	m.mu.Lock()
	defer m.mu.Unlock()

	m.scopes = s
}

func (m *mutableScopes) Scopes(context.Context, string, string) ([]string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	return m.scopes, nil
}
