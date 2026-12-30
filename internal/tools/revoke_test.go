package tools

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"go.mau.fi/whatsmeow/types"

	"github.com/samber/whatsapp-mcp/internal/limits"
	"github.com/samber/whatsapp-mcp/internal/wa"
)

const (
	// ownMsgID is the user's own recent text message in testChatID.
	ownMsgID = "OWN1"
	// otherMsgID is someone else's message in testChatID.
	otherMsgID = "OTH1"
	// mediaMsgID is the user's own image, with a caption.
	mediaMsgID = "IMG1"
	// keyChat and keyMessageID are revoke_messages and edit_messages argument
	// names.
	keyChat      = "chat"
	keyMessageID = "message_id"
	// ownMsgAge is how old the user's own message is in the tests: recent.
	ownMsgAge = 5 * time.Minute
	// oneRevoked and oneEdited are the summaries of a call whose only item went
	// through.
	oneRevoked = "1 revoked"
	oneEdited  = "1 edited"
)

// newChangeHarness serves the three write tools with a held own message, a
// held message of someone else and a held own image in testChatID.
func newChangeHarness(t *testing.T, opts ...harnessOption) (*harness, *fakeClock) {
	t.Helper()

	clock := newFakeClock()
	h := newHarness(t, append([]harnessOption{withOnlyTools(toolSendMessages, toolRevokeMessages, toolEditMessages), withClock(clock)}, opts...)...)
	holdChangeFixtures(h.sessions.sess, clock)

	return h, clock
}

func holdChangeFixtures(sess *fakeSession, clock *fakeClock) {
	sess.hold(wa.Message{ID: ownMsgID, ChatJID: testChatID, SenderJID: ownID, FromMe: true, Kind: wa.KindText, Text: "my words", Time: clock.Now().Add(-ownMsgAge)})
	sess.hold(wa.Message{ID: otherMsgID, ChatJID: testChatID, SenderJID: memberPN, Kind: wa.KindText, Text: "hi", Time: clock.Now().Add(-ownMsgAge)})
	sess.hold(wa.Message{ID: mediaMsgID, ChatJID: testChatID, SenderJID: ownID, FromMe: true, Kind: "image", Text: "caption", Time: clock.Now().Add(-ownMsgAge)})
}

func revokeItem(chat, id string) map[string]any {
	return map[string]any{keyChat: chat, keyMessageID: id}
}

func editItem(chat, id, text string) map[string]any {
	return map[string]any{keyChat: chat, keyMessageID: id, keyText: text}
}

func (h *harness) revoke(list ...any) revokeMessagesOut {
	h.t.Helper()

	var out revokeMessagesOut

	h.ok(toolRevokeMessages, map[string]any{keyItems: list}, &out)

	return out
}

func (h *harness) edit(list ...any) editMessagesOut {
	h.t.Helper()

	var out editMessagesOut

	h.ok(toolEditMessages, map[string]any{keyItems: list}, &out)

	return out
}

func revokeStatuses(out revokeMessagesOut) []string {
	var s []string
	for _, r := range out.Results {
		s = append(s, r.Status)
	}

	return s
}

func editStatuses(out editMessagesOut) []string {
	var s []string
	for _, r := range out.Results {
		s = append(s, r.Status)
	}

	return s
}

// holdOwn holds n own text messages "M0".."M<n-1>" in testChatID.
func holdOwn(sess *fakeSession, clock *fakeClock, n int) []any {
	list := make([]any, 0, n)

	for i := range n {
		id := "M" + strconv.Itoa(i)
		sess.hold(wa.Message{ID: id, ChatJID: testChatID, FromMe: true, Kind: wa.KindText, Text: "t" + id, Time: clock.Now().Add(-ownMsgAge)})
		list = append(list, revokeItem(testChatID, id))
	}

	return list
}

func TestRevokeMessages_HappyPath(t *testing.T) {
	t.Parallel()

	h, _ := newChangeHarness(t)

	out := h.revoke(revokeItem(testChatID, ownMsgID))
	if out.Summary != oneRevoked || out.Results[0].Status != statusRevoked || out.Results[0].MessageID != ownMsgID || out.Results[0].Error != "" {
		t.Fatalf("out = %+v", out)
	}

	if out.resultCount() != 1 {
		t.Fatalf("resultCount = %d, want 1", out.resultCount())
	}

	got := h.sessions.sess.revoked()
	if len(got) != 1 || got[0].chat != testChatID || got[0].id != ownMsgID {
		t.Fatalf("revokes = %+v", got)
	}

	if len(h.sessions.sess.sent()) != 0 {
		t.Fatal("a revoke was sent as a message")
	}
}

// TestRevokeMessages_SecondRevokeFailsAsNotHeld checks the revoked message left
// the buffer: revoking twice is harmless and the text cannot be read back.
func TestRevokeMessages_SecondRevokeFailsAsNotHeld(t *testing.T) {
	t.Parallel()

	h, _ := newChangeHarness(t)

	h.revoke(revokeItem(testChatID, ownMsgID))

	out := h.revoke(revokeItem(testChatID, ownMsgID))
	if got := out.Results[0]; got.Status != statusFailed || got.Error != msgChangeNotHeld {
		t.Fatalf("second revoke = %+v", got)
	}

	if n := len(h.sessions.sess.revoked()); n != 1 {
		t.Fatalf("revokes = %d, want 1", n)
	}
}

func TestRevokeMessages_ChatGivenAsPhoneNumber(t *testing.T) {
	t.Parallel()

	h, clock := newChangeHarness(t)
	h.sessions.sess.hold(wa.Message{ID: "DM1", ChatJID: sendTo, FromMe: true, Kind: wa.KindText, Time: clock.Now().Add(-ownMsgAge)})

	out := h.revoke(revokeItem("+"+memberPNNumber, "DM1"))
	if out.Summary != oneRevoked {
		t.Fatalf("out = %+v", out)
	}

	if got := h.sessions.sess.revoked(); len(got) != 1 || got[0].chat != sendTo {
		t.Fatalf("revokes = %+v, want the chat id of the phone number", got)
	}
}

// TestChange_RefusalsSendNothingAndSpendNothing covers every refusal that
// needs no WhatsApp request: it fails its item before any pause, quota slot or
// request, for both tools.
func TestChange_RefusalsSendNothingAndSpendNothing(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name      string
		chat, id  string
		revokeErr string
		editErr   string
	}{
		{"not held", testChatID, "NOPE", msgChangeNotHeld, msgChangeNotHeld},
		{"held in another chat", replyOtherGroup, ownMsgID, msgChangeNotHeld, msgChangeNotHeld},
		{"someone else's message", testChatID, otherMsgID, msgRevokeNotOwn, msgEditNotOwn},
		{"blank id", testChatID, " ", msgChangeNotHeld, msgChangeNotHeld},
		{"id too long", testChatID, strings.Repeat("A", maxMessageIDLen+1), msgChangeNotHeld, msgChangeNotHeld},
		{"invalid chat", "not a chat", ownMsgID, msgInvalidChat, msgInvalidChat},
		{"chat too long", strings.Repeat("1", maxRecipientLen+1), ownMsgID, msgInvalidChat, msgInvalidChat},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			clock := newFakeClock()
			s := newServer(Deps{Limiter: limits.New(testRateBudget, testRateBudget), clock: clock}, nil)
			sess := &fakeSession{userID: testUserID}
			holdChangeFixtures(sess, clock)

			revoked, err := revokeMessagesHandler(s)(testCallContext(), sess, revokeMessagesIn{Items: []revokeItemIn{{Chat: tc.chat, MessageID: tc.id}}})
			if err != nil {
				t.Fatal(err)
			}

			if got := revoked.Results[0]; got.Status != statusFailed || got.Error != tc.revokeErr {
				t.Fatalf("revoke result = %+v, want failed with %q", got, tc.revokeErr)
			}

			edited, err := editMessagesHandler(s)(testCallContext(), sess, editMessagesIn{Items: []editItemIn{{Chat: tc.chat, MessageID: tc.id, Text: "new"}}})
			if err != nil {
				t.Fatal(err)
			}

			if got := edited.Results[0]; got.Status != statusFailed || got.Error != tc.editErr {
				t.Fatalf("edit result = %+v, want failed with %q", got, tc.editErr)
			}

			requireNothingSpent(t, s, sess, clock)
		})
	}
}

// requireNothingSpent fails when a refused item reached WhatsApp, waited, or
// spent a slot of the account's quota.
func requireNothingSpent(t *testing.T, s *Server, sess *fakeSession, clock *fakeClock) {
	t.Helper()

	if len(sess.revoked()) != 0 || len(sess.edited()) != 0 || len(clock.pauses()) != 0 {
		t.Fatalf("calls %v, pauses %v: a refused item reached WhatsApp or waited", sess.callNames(), clock.pauses())
	}

	if _, ok := s.lastSendOf(testUserID); ok {
		t.Fatal("a refused item counted as a send attempt")
	}

	for i := range sendsPerHour {
		if ok, _ := s.userSends.Take(testUserID); !ok {
			t.Fatalf("quota take %d refused: a refused item spent a slot", i+1)
		}
	}
}

// TestRevokeMessages_AgeLimit pins the revoke window and its boundary.
func TestRevokeMessages_AgeLimit(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		age  time.Duration
		want string
	}{
		{"fresh", time.Minute, statusRevoked},
		{"just inside", revokeWindow, statusRevoked},
		{"just past", revokeWindow + time.Second, statusFailed},
		{"three days", 72 * time.Hour, statusFailed},
		{"from the future", -time.Hour, statusRevoked},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			h, clock := newChangeHarness(t)
			h.sessions.sess.hold(wa.Message{ID: "AGED", ChatJID: testChatID, FromMe: true, Kind: wa.KindText, Time: clock.Now().Add(-tc.age)})

			out := h.revoke(revokeItem(testChatID, "AGED"))
			if got := out.Results[0]; got.Status != tc.want || (tc.want == statusFailed && got.Error != msgRevokeTooOld) {
				t.Fatalf("result = %+v, want %s", got, tc.want)
			}

			if refused := tc.want == statusFailed; refused != (len(h.sessions.sess.revoked()) == 0) {
				t.Fatalf("revokes = %v for a %s item", h.sessions.sess.revoked(), tc.want)
			}
		})
	}
}

func TestRevokeMessages_MessageWithoutTimeIsRefused(t *testing.T) {
	t.Parallel()

	h, _ := newChangeHarness(t)
	h.sessions.sess.hold(wa.Message{ID: "NOTIME", ChatJID: testChatID, FromMe: true, Kind: wa.KindText})

	out := h.revoke(revokeItem(testChatID, "NOTIME"))
	if got := out.Results[0]; got.Status != statusFailed || got.Error != msgRevokeTooOld {
		t.Fatalf("result = %+v", got)
	}
}

func TestEditMessages_HappyPath(t *testing.T) {
	t.Parallel()

	h, _ := newChangeHarness(t)

	out := h.edit(editItem(testChatID, ownMsgID, "hello again"))
	if out.Summary != oneEdited || out.Results[0].Status != statusEdited || out.Results[0].MessageID != ownMsgID || out.resultCount() != 1 {
		t.Fatalf("out = %+v", out)
	}

	got := h.sessions.sess.edited()
	if len(got) != 1 || got[0].chat != testChatID || got[0].id != ownMsgID || got[0].text != "hello again" {
		t.Fatalf("edits = %+v", got)
	}

	held, ok := h.sessions.sess.HeldMessage(testChatID, ownMsgID)
	if !ok || held.Text != "hello again" {
		t.Fatalf("held = %+v, %v; want the new text", held, ok)
	}
}

func TestEditMessages_Refusals(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name, id, text, want string
	}{
		{"image with caption", mediaMsgID, "new caption", msgEditNotText},
		{"empty text", ownMsgID, "  ", msgEmptyText},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			h, _ := newChangeHarness(t)

			out := h.edit(editItem(testChatID, tc.id, tc.text))
			if got := out.Results[0]; got.Status != statusFailed || got.Error != tc.want {
				t.Fatalf("result = %+v, want failed with %q", got, tc.want)
			}

			if len(h.sessions.sess.edited()) != 0 {
				t.Fatal("a refused edit reached WhatsApp")
			}
		})
	}
}

// TestEditMessages_HandlerRefusesTextOverTheCap calls the handler directly, so
// the input schema's maxLength is not in the way.
func TestEditMessages_HandlerRefusesTextOverTheCap(t *testing.T) {
	t.Parallel()

	clock := newFakeClock()
	s := newServer(Deps{Limiter: limits.New(testRateBudget, testRateBudget), clock: clock}, nil)
	sess := &fakeSession{userID: testUserID}
	holdChangeFixtures(sess, clock)

	out, err := editMessagesHandler(s)(testCallContext(), sess, editMessagesIn{Items: []editItemIn{{Chat: testChatID, MessageID: ownMsgID, Text: strings.Repeat("a", maxSendTextRunes+1)}}})
	if err != nil {
		t.Fatal(err)
	}

	if got := out.Results[0]; got.Status != statusFailed || got.Error != msgTextTooLong || len(sess.edited()) != 0 {
		t.Fatalf("result = %+v, edits %v", got, sess.edited())
	}
}

func TestEditMessages_TextAtTheCapPasses(t *testing.T) {
	t.Parallel()

	h, _ := newChangeHarness(t)

	out := h.edit(editItem(testChatID, ownMsgID, strings.Repeat("é", maxSendTextRunes)))
	if out.Summary != oneEdited {
		t.Fatalf("out = %+v", out)
	}
}

// TestEditMessages_AgeLimit pins the edit window, margin included.
func TestEditMessages_AgeLimit(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		age  time.Duration
		want string
	}{
		{"fresh", time.Minute, statusEdited},
		{"just inside", editMaxAge, statusEdited},
		{"just past", editMaxAge + time.Second, statusFailed},
		{"at WhatsApp's own limit", wa.EditWindow, statusFailed},
		{"revoke-old", 3 * time.Hour, statusFailed},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			h, clock := newChangeHarness(t)
			h.sessions.sess.hold(wa.Message{ID: "AGED", ChatJID: testChatID, FromMe: true, Kind: wa.KindText, Time: clock.Now().Add(-tc.age)})

			out := h.edit(editItem(testChatID, "AGED", "x"))
			if got := out.Results[0]; got.Status != tc.want || (tc.want == statusFailed && got.Error != msgEditTooOld) {
				t.Fatalf("result = %+v, want %s", got, tc.want)
			}
		})
	}

	if editMaxAge >= wa.EditWindow {
		t.Fatalf("editMaxAge %v leaves no margin under %v", editMaxAge, wa.EditWindow)
	}
}

// TestChange_QuotaExhaustedReturnsNotSentWithRetryAfter: the account's hourly
// quota counts revokes and edits with sends.
func TestChange_QuotaExhaustedReturnsNotSentWithRetryAfter(t *testing.T) {
	t.Parallel()

	h, clock := newChangeHarness(t)
	list := holdOwn(h.sessions.sess, clock, 3)

	// Spend the hour's quota but two with sends.
	for range (sendsPerHour - 2) / maxSendItems {
		h.send(items(maxSendItems)...)
	}

	for range (sendsPerHour - 2) % maxSendItems {
		h.send(items(1)...)
	}

	out := h.revoke(list...)

	if got := revokeStatuses(out); !slices.Equal(got, []string{statusRevoked, statusRevoked, statusNotSent}) {
		t.Fatalf("statuses = %v", got)
	}

	if out.RetryAfterSeconds <= 0 || !slices.Equal(out.Remaining, []int{2}) || !strings.HasPrefix(out.Results[2].Error, msgRateLimitedPrefix) {
		t.Fatalf("out = %+v", out)
	}

	if out.Summary != "2 revoked, 1 not sent: item 2" {
		t.Fatalf("summary = %q", out.Summary)
	}

	// The same quota refuses an edit too.
	out2 := h.edit(editItem(testChatID, ownMsgID, "x"))
	if out2.Results[0].Status != statusNotSent || out2.RetryAfterSeconds <= 0 {
		t.Fatalf("edit after the quota ended = %+v", out2)
	}

	if n := len(h.sessions.sess.edited()); n != 0 {
		t.Fatalf("edits = %d, want none", n)
	}
}

func TestChange_GlobalQuotaCapsRevokes(t *testing.T) {
	t.Parallel()

	clock := newFakeClock()
	h := newHarness(t, withOnlyTools(toolRevokeMessages), withClock(clock), func(c *harnessConfig) { c.deps.GlobalSendsPerHour = 1 })
	list := holdOwn(h.sessions.sess, clock, 2)

	out := h.revoke(list...)
	if got := revokeStatuses(out); !slices.Equal(got, []string{statusRevoked, statusNotSent}) || out.RetryAfterSeconds <= 0 {
		t.Fatalf("out = %+v", out)
	}
}

// TestChange_SpacingIsSharedWithSends: a revoke or an edit in the next call
// waits the 2 s after a send, and a send waits after them.
func TestChange_SpacingIsSharedWithSends(t *testing.T) {
	t.Parallel()

	h, clock := newChangeHarness(t)

	h.send(item(sendTo, "x", ""))
	// The next call arrives a little later, still inside the spacing.
	clock.Advance(500 * time.Millisecond)
	h.revoke(revokeItem(testChatID, ownMsgID))

	if p := clock.pauses(); !slices.Equal(p, []time.Duration{specSpacing - 500*time.Millisecond}) {
		t.Fatalf("pauses = %v, want the rest of the spacing after the send", p)
	}

	h.sessions.sess.hold(wa.Message{ID: "E1", ChatJID: testChatID, FromMe: true, Kind: wa.KindText, Time: clock.Now()})
	h.edit(editItem(testChatID, "E1", "y"))
	h.send(item(sendTo, "z", ""))

	if p := clock.pauses(); !slices.Equal(p[1:], []time.Duration{specSpacing, specSpacing}) {
		t.Fatalf("pauses = %v, want %v after the revoke and after the edit", p, specSpacing)
	}
}

func TestChange_SpacingWithinABatch(t *testing.T) {
	t.Parallel()

	h, clock := newChangeHarness(t)
	list := holdOwn(h.sessions.sess, clock, 4)

	h.revoke(list...)

	if p := clock.pauses(); !slices.Equal(p, repeatDur(specSpacing, 3)) {
		t.Fatalf("pauses = %v, want 3 of %v", p, specSpacing)
	}
}

func TestChange_BudgetExceededReturnsRemaining(t *testing.T) {
	t.Parallel()

	h, clock := newChangeHarness(t)
	h.sessions.sess.revoke = func(context.Context, types.JID, string) (wa.SendResult, error) {
		clock.Advance(5 * time.Second)
		return wa.SendResult{MessageID: "R"}, nil
	}

	out := h.revoke(holdOwn(h.sessions.sess, clock, maxSendItems)...)

	want := append(repeat(statusRevoked, 5), repeat(statusNotSent, 5)...)
	if got := revokeStatuses(out); !slices.Equal(got, want) {
		t.Fatalf("statuses = %v, want %v", got, want)
	}

	wantMsg := msgTimeBudgetPrefix + toolRevokeMessages + msgTimeBudgetSuffix
	if !slices.Equal(out.Remaining, []int{5, 6, 7, 8, 9}) || out.Results[5].Error != wantMsg {
		t.Fatalf("remaining %v, error %q, want %q", out.Remaining, out.Results[5].Error, wantMsg)
	}

	if out.Summary != "5 revoked, 5 not sent: items 5, 6, 7, 8, 9" {
		t.Fatalf("summary = %q", out.Summary)
	}
}

func TestEditMessages_BudgetErrorNamesTheEditTool(t *testing.T) {
	t.Parallel()

	h, clock := newChangeHarness(t)
	h.sessions.sess.edit = func(context.Context, types.JID, string, string) (wa.SendResult, error) {
		clock.Advance(5 * time.Second)
		return wa.SendResult{MessageID: "E"}, nil
	}

	holdOwn(h.sessions.sess, clock, maxSendItems)

	list := make([]any, 0, maxSendItems)
	for i := range maxSendItems {
		list = append(list, editItem(testChatID, "M"+strconv.Itoa(i), "x"))
	}

	out := h.edit(list...)
	if out.Results[9].Status != statusNotSent || !strings.Contains(out.Results[9].Error, toolEditMessages) || strings.Contains(out.Results[9].Error, toolSendMessages) {
		t.Fatalf("result = %+v", out.Results[9])
	}
}

func TestChange_AccountEndedStopsTheBatch(t *testing.T) {
	t.Parallel()

	h, clock := newChangeHarness(t)
	list := holdOwn(h.sessions.sess, clock, 4)

	n := 0
	h.sessions.sess.revoke = func(context.Context, types.JID, string) (wa.SendResult, error) {
		n++
		if n == 2 {
			return wa.SendResult{}, wa.ErrNeedsPairing
		}

		return wa.SendResult{MessageID: "R" + strconv.Itoa(n)}, nil
	}

	out := h.revoke(list...)

	if got := revokeStatuses(out); !slices.Equal(got, []string{statusRevoked, statusFailed, statusNotSent, statusNotSent}) {
		t.Fatalf("statuses = %v", got)
	}

	for _, r := range out.Results[1:] {
		if r.Error != msgNeedsPairing {
			t.Errorf("item %d error = %q, want the pairing text", r.Index, r.Error)
		}
	}

	if n != 2 || !slices.Equal(out.Remaining, []int{2, 3}) {
		t.Fatalf("revokes attempted = %d, remaining %v; want 2 and [2 3]", n, out.Remaining)
	}
}

func TestEditMessages_AccountEndedStopsTheBatch(t *testing.T) {
	t.Parallel()

	h, clock := newChangeHarness(t)
	holdOwn(h.sessions.sess, clock, 3)

	h.sessions.sess.edit = func(context.Context, types.JID, string, string) (wa.SendResult, error) {
		return wa.SendResult{}, &wa.TemporaryBanError{}
	}

	out := h.edit(editItem(testChatID, "M0", "a"), editItem(testChatID, "M1", "b"), editItem(testChatID, "M2", "c"))

	if got := editStatuses(out); !slices.Equal(got, []string{statusFailed, statusNotSent, statusNotSent}) {
		t.Fatalf("statuses = %v", got)
	}
}

func TestChange_FailedItemDoesNotStopLaterItems(t *testing.T) {
	t.Parallel()

	h, clock := newChangeHarness(t)
	list := holdOwn(h.sessions.sess, clock, 3)

	n := 0
	h.sessions.sess.revoke = func(context.Context, types.JID, string) (wa.SendResult, error) {
		n++
		if n == 2 {
			return wa.SendResult{}, wa.ErrSendFailed
		}

		return wa.SendResult{MessageID: "R"}, nil
	}

	out := h.revoke(list...)
	if got := revokeStatuses(out); !slices.Equal(got, []string{statusRevoked, statusFailed, statusRevoked}) || out.Results[1].Error != msgRevokeFailed {
		t.Fatalf("out = %+v", out)
	}

	if out.Summary != "2 revoked, 1 failed: item 1" {
		t.Fatalf("summary = %q", out.Summary)
	}
}

func TestChange_UnconfirmedSaysOutcomeUnknown(t *testing.T) {
	t.Parallel()

	for _, cause := range []error{wa.ErrSendUnconfirmed, context.DeadlineExceeded} {
		t.Run(cause.Error(), func(t *testing.T) {
			t.Parallel()

			h, _ := newChangeHarness(t)
			h.sessions.sess.revoke = func(context.Context, types.JID, string) (wa.SendResult, error) { return wa.SendResult{}, cause }
			h.sessions.sess.edit = func(context.Context, types.JID, string, string) (wa.SendResult, error) { return wa.SendResult{}, cause }

			rev := h.revoke(revokeItem(testChatID, ownMsgID))
			if got := rev.Results[0]; got.Status != statusFailed || got.Error != msgRevokeUncertain || !strings.Contains(got.Error, "unknown") {
				t.Fatalf("revoke result = %+v", got)
			}

			ed := h.edit(editItem(testChatID, ownMsgID, "x"))
			if got := ed.Results[0]; got.Status != statusFailed || got.Error != msgEditUncertain || !strings.Contains(got.Error, "unknown") {
				t.Fatalf("edit result = %+v", got)
			}

			// The message stays in the buffer: the deletion is not confirmed.
			if _, ok := h.sessions.sess.HeldMessage(testChatID, ownMsgID); !ok {
				t.Fatal("an unconfirmed revoke left the buffer")
			}
		})
	}
}

func TestEditMessages_FailedSaysSo(t *testing.T) {
	t.Parallel()

	h, _ := newChangeHarness(t)
	h.sessions.sess.edit = func(context.Context, types.JID, string, string) (wa.SendResult, error) {
		return wa.SendResult{}, wa.ErrSendFailed
	}

	out := h.edit(editItem(testChatID, ownMsgID, "x"))
	if got := out.Results[0]; got.Status != statusFailed || got.Error != msgEditFailed {
		t.Fatalf("result = %+v", got)
	}
}

func TestChange_ZeroAndElevenItemsRefused(t *testing.T) {
	t.Parallel()

	h, clock := newChangeHarness(t)
	list := holdOwn(h.sessions.sess, clock, maxSendItems+1)

	for _, tool := range []string{toolRevokeMessages, toolEditMessages} {
		res := h.call(tool, map[string]any{keyItems: []any{}})
		if !res.IsError {
			t.Errorf("%s accepted zero items", tool)
		}

		res = h.call(tool, map[string]any{keyItems: list})
		if !res.IsError {
			t.Errorf("%s accepted %d items", tool, maxSendItems+1)
		}
	}

	if len(h.sessions.sess.revoked()) != 0 || len(h.sessions.sess.edited()) != 0 {
		t.Fatal("a refused call reached WhatsApp")
	}
}

// TestChange_HandlerRefusesBadBatchSize calls the handlers directly, so the
// input schema's bounds are not in the way.
func TestChange_HandlerRefusesBadBatchSize(t *testing.T) {
	t.Parallel()

	s := newServer(Deps{Limiter: limits.New(testRateBudget, testRateBudget), clock: newFakeClock()}, nil)
	sess := &fakeSession{userID: testUserID}

	_, err := revokeMessagesHandler(s)(testCallContext(), sess, revokeMessagesIn{})
	if err == nil {
		t.Error("revoke handler accepted zero items")
	}

	_, err = editMessagesHandler(s)(testCallContext(), sess, editMessagesIn{Items: make([]editItemIn, maxSendItems+1)})
	if err == nil {
		t.Error("edit handler accepted eleven items")
	}

	_, err = revokeMessagesHandler(s)(testCallContext(), nil, revokeMessagesIn{Items: []revokeItemIn{{Chat: testChatID, MessageID: ownMsgID}}})
	if err == nil {
		t.Error("revoke handler accepted a nil session")
	}
}

// TestChange_ScopeReadOnlyChoiceRefused: a user who allowed only reading sees
// neither tool, and a call from a cached list is refused before any session.
func TestChange_ScopeReadOnlyChoiceRefused(t *testing.T) {
	t.Parallel()

	h, _ := newChangeHarness(t, withScopes(fakeScopes{testUserID: scopesRead}))

	names := toolNames(t, h.session)
	if slices.Contains(names, toolRevokeMessages) || slices.Contains(names, toolEditMessages) {
		t.Fatalf("tools = %v, want no write tool for a read-only choice", names)
	}

	h.sessions.setErr(errors.New("session opened"))
	h.fail(toolRevokeMessages, map[string]any{keyItems: []any{revokeItem(testChatID, ownMsgID)}}, msgWriteNotAllowed)
	h.fail(toolEditMessages, map[string]any{keyItems: []any{editItem(testChatID, ownMsgID, "x")}}, msgWriteNotAllowed)

	if len(h.sessions.sess.revoked()) != 0 || len(h.sessions.sess.edited()) != 0 {
		t.Fatal("a write tool ran without the write scope")
	}
}

func TestChange_ScopeNoneRefused(t *testing.T) {
	t.Parallel()

	h, _ := newChangeHarness(t, withScopes(fakeScopes{testUserID: nil}))
	h.sessions.setErr(errors.New("session opened"))

	h.fail(toolRevokeMessages, map[string]any{keyItems: []any{revokeItem(testChatID, ownMsgID)}}, msgNoScope)
	h.fail(toolEditMessages, map[string]any{keyItems: []any{editItem(testChatID, ownMsgID, "x")}}, msgNoScope)
}

func TestChange_ScopeWriteWorks(t *testing.T) {
	t.Parallel()

	h, _ := newChangeHarness(t, withScopes(fakeScopes{testUserID: scopesReadWrite}))

	names := toolNames(t, h.session)
	if !slices.Contains(names, toolRevokeMessages) || !slices.Contains(names, toolEditMessages) {
		t.Fatalf("tools = %v, want both write tools", names)
	}

	if out := h.revoke(revokeItem(testChatID, ownMsgID)); out.Summary != oneRevoked {
		t.Fatalf("out = %+v", out)
	}
}

// TestChange_ReadOnlyHidesAndRefuses: with READ_ONLY and no allowlist neither
// tool is registered; with an allowlist they are listed for the allowlisted
// account only, and the handler refuses anyone else.
func TestChange_ReadOnlyHidesAndRefuses(t *testing.T) {
	t.Parallel()

	d := offlineDeps()
	d.ReadOnly = true

	for _, s := range NewServer(d).Specs() {
		if slices.Contains(writeTools, s.Name) {
			t.Fatalf("read-only server registers %s", s.Name)
		}
	}

	h, _ := newChangeHarness(t, withReadOnly(fakeAccountJIDs{testUserID: otherJID}, allowedNumber))

	names := toolNames(t, h.session)
	for _, tool := range writeTools {
		if slices.Contains(names, tool) {
			t.Errorf("tools list shows %s to an account that may not write", tool)
		}
	}

	// A call from a cached list is refused before any session opens.
	h.sessions.setErr(errors.New("session opened"))
	h.fail(toolRevokeMessages, map[string]any{keyItems: []any{revokeItem(testChatID, ownMsgID)}}, msgWritesDisabled)
	h.fail(toolEditMessages, map[string]any{keyItems: []any{editItem(testChatID, ownMsgID, "x")}}, msgWritesDisabled)

	if len(h.sessions.sess.revoked()) != 0 || len(h.sessions.sess.edited()) != 0 {
		t.Fatal("a write tool ran for an account that may not write")
	}
}

func TestChange_HandlerRefusedWhenReadOnly(t *testing.T) {
	t.Parallel()

	s := newServer(Deps{ReadOnly: true, clock: newFakeClock()}, nil)
	sess := &fakeSession{userID: testUserID}

	_, err := revokeMessagesHandler(s)(testCallContext(), sess, revokeMessagesIn{Items: []revokeItemIn{{Chat: testChatID, MessageID: ownMsgID}}})
	if err == nil || mapError(err).Error() != msgWritesDisabled {
		t.Fatalf("revoke err = %v, want %q", err, msgWritesDisabled)
	}

	_, err = editMessagesHandler(s)(testCallContext(), sess, editMessagesIn{Items: []editItemIn{{Chat: testChatID, MessageID: ownMsgID, Text: "x"}}})
	if err == nil || mapError(err).Error() != msgWritesDisabled {
		t.Fatalf("edit err = %v, want %q", err, msgWritesDisabled)
	}

	if len(sess.callNames()) != 0 {
		t.Fatalf("session calls = %v, want none", sess.callNames())
	}
}

func TestChange_ReadOnlyAllowlistedAccountListedAndWorks(t *testing.T) {
	t.Parallel()

	h, _ := newChangeHarness(t, withReadOnly(fakeAccountJIDs{testUserID: allowedJID}, allowedNumber))

	names := toolNames(t, h.session)
	// The change harness registers only the two change tools.
	for _, tool := range []string{toolRevokeMessages, toolEditMessages} {
		if !slices.Contains(names, tool) {
			t.Errorf("tools list lacks %s for an allowlisted account", tool)
		}
	}

	if out := h.revoke(revokeItem(testChatID, ownMsgID)); out.Summary != oneRevoked {
		t.Fatalf("out = %+v", out)
	}
}

func TestChange_AnnotationsDescriptionAndSchema(t *testing.T) {
	t.Parallel()

	tools := listTools(t, NewServer(offlineDeps()))

	checkChangeTool(t, tools[toolRevokeMessages],
		[]string{
			"Confirm with the user first", "read_chat", "detailed format", "This message was deleted", "notifications or backups",
			"2 days", "own messages", "remaining", "retry_after_seconds", "no undo", "revoked", strconv.Itoa(maxSendItems), writeWarning,
		},
		[]string{`"maxItems":10,"minItems":1,"type":"array"`, `"message_id"`, `"chat"`})

	checkChangeTool(t, tools[toolEditMessages],
		[]string{
			"Confirm with the user first", "read_chat", "detailed format", "Edited", "20 minutes", "own plain text",
			"remaining", "retry_after_seconds", "no undo", "edited", strconv.Itoa(maxSendItems), writeWarning,
		},
		[]string{`"maxItems":10,"minItems":1,"type":"array"`, `"maxLength":4096`, `"message_id"`, `"chat"`})
}

// checkChangeTool requires the destructive open-world annotations, the words
// in the description and the fragments in the input schema.
func checkChangeTool(t *testing.T, tool *mcp.Tool, descriptionHas, schemaHas []string) {
	t.Helper()

	if tool == nil {
		t.Fatal("tool not listed")
	}

	a := tool.Annotations
	if a.ReadOnlyHint || a.DestructiveHint == nil || !*a.DestructiveHint || a.OpenWorldHint == nil || !*a.OpenWorldHint || a.Title == "" {
		t.Errorf("%s annotations = %+v, want readOnly false, destructive true, openWorld true, a title", tool.Name, a)
	}

	requireContains(t, tool.Name+" description", tool.Description, descriptionHas)

	schema, err := json.Marshal(tool.InputSchema)
	if err != nil {
		t.Fatal(err)
	}

	requireContains(t, tool.Name+" input schema", string(schema), schemaHas)

	if strings.Contains(string(schema), "dry_run") || strings.Contains(tool.Description, "dry_run") {
		t.Errorf("%s mentions dry_run", tool.Name)
	}
}

// requireContains fails for each fragment text lacks.
func requireContains(t *testing.T, what, text string, fragments []string) {
	t.Helper()

	for _, want := range fragments {
		if !strings.Contains(text, want) {
			t.Errorf("%s lacks %q", what, want)
		}
	}
}

func TestChange_ToolCallsAreCounted(t *testing.T) {
	t.Parallel()

	h, _ := newChangeHarness(t, withLogLevel(slog.LevelInfo))

	h.revoke(revokeItem(testChatID, ownMsgID))
	h.edit(editItem(testChatID, otherMsgID, "x"))

	logs := h.logs.String()
	for _, want := range []string{toolRevokeMessages, toolEditMessages} {
		if !strings.Contains(logs, want) {
			t.Errorf("no log line names %s:\n%s", want, logs)
		}
	}
}

func TestChange_LogHasNoIDsTextOrChat(t *testing.T) {
	t.Parallel()

	const (
		privID   = "3EB0SECRETMSGID"
		privText = "meet me at the old mill at 9"
		privChat = "120363099988877766@g.us"
		digits   = "120363099988877766"
	)

	clock := newFakeClock()
	h := newHarness(t, withOnlyTools(toolRevokeMessages, toolEditMessages), withClock(clock), withLogLevel(slog.LevelDebug))
	h.sessions.sess.hold(wa.Message{ID: privID, ChatJID: privChat, FromMe: true, Kind: wa.KindText, Text: privText, Time: clock.Now()})
	h.sessions.sess.revoke = func(context.Context, types.JID, string) (wa.SendResult, error) {
		return wa.SendResult{}, errors.New("revoke in " + digits + " of " + privID + " failed: " + privText)
	}
	h.sessions.sess.edit = func(context.Context, types.JID, string, string) (wa.SendResult, error) {
		return wa.SendResult{MessageID: "E"}, nil
	}

	h.revoke(revokeItem(privChat, privID), revokeItem(privChat, "UNHELD-"+privID))
	h.edit(editItem(privChat, privID, privText))

	logs := h.logs.String()
	if !strings.Contains(logs, toolRevokeMessages) {
		t.Fatalf("positive control: no log line names the tool:\n%s", logs)
	}

	for _, priv := range []string{privID, privText, privChat, digits} {
		if strings.Contains(logs, priv) {
			t.Errorf("logs contain %q:\n%s", priv, logs)
		}
	}
}

func TestChange_RefusalTextsNameNoArgument(t *testing.T) {
	t.Parallel()

	for _, msg := range []string{
		msgChangeNotHeld, msgRevokeNotOwn, msgEditNotOwn, msgEditNotText, msgRevokeTooOld, msgEditTooOld,
		msgRevokeFailed, msgEditFailed, msgRevokeUncertain, msgEditUncertain,
	} {
		if strings.Contains(msg, "%") || strings.Contains(msg, "@") {
			t.Errorf("message %q looks like a template or an id", msg)
		}
	}
}

func TestSummarizeAs(t *testing.T) {
	t.Parallel()

	results := []sendItemResult{{Status: statusRevoked}, {Status: statusFailed, Index: 1}, {Status: statusRevoked, Index: 2}}
	if got := summarizeAs(results, statusRevoked); got != "2 revoked, 1 failed: item 1" {
		t.Fatalf("summary = %q", got)
	}

	// A send summary is unchanged.
	if got := summarize([]sendItemResult{{Status: statusSent}}); got != "1 sent" {
		t.Fatalf("summary = %q", got)
	}
}

// TestEditTooOldMessageTellsTheRealLimits pins that the refusal names both
// WhatsApp's window and the shorter limit this server applies.
func TestEditTooOldMessageTellsTheRealLimits(t *testing.T) {
	t.Parallel()

	for _, d := range []time.Duration{wa.EditWindow, editMaxAge} {
		if want := strconv.Itoa(int(d.Minutes())) + " minutes"; !strings.Contains(msgEditTooOld, want) {
			t.Errorf("msgEditTooOld = %q, want it to name %s", msgEditTooOld, want)
		}
	}
}
