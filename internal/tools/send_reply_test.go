package tools

import (
	"context"
	"encoding/json"
	"log/slog"
	"regexp"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"go.mau.fi/whatsmeow/types"

	"github.com/samber/whatsapp-mcp/internal/limits"
	"github.com/samber/whatsapp-mcp/internal/wa"
)

const (
	// replyGroup is the group the reply and mention tests send to.
	replyGroup = testChatID
	// replyOtherGroup is a second group.
	replyOtherGroup = "120363000000000002@g.us"
	// quotedID is the held message the tests reply to.
	quotedID = "3EB0QUOTED"
	// memberPN is a member addressed by phone-number id.
	memberPN = "33612345678@s.whatsapp.net"
	// memberPNNumber is memberPN's user part, the text token without the @.
	memberPNNumber = "33612345678"
	// memberLID is a member addressed by hidden id, whose number is known.
	memberLID = "987654321@lid"
	// memberLIDNumber is memberLID's phone number.
	memberLIDNumber = "+33698765432"
	// strangerID is a person who is not a member of the group.
	strangerID = "33611111111@s.whatsapp.net"
	// oneSent is the summary of a call whose only item went out.
	oneSent = "1 sent"
	// ownID is the account's own id, sender of a from_me message.
	ownID = "33600000000@s.whatsapp.net"
)

// replyItem is a send item with reply_to and mentions.
func replyItem(to, text, replyTo string, mentions ...string) map[string]any {
	m := item(to, text, "")
	if replyTo != "" {
		m["reply_to"] = replyTo
	}

	if len(mentions) > 0 {
		m["mentions"] = mentions
	}

	return m
}

// withMembers makes the fake session's group hold members.
func withMembers(sess *fakeSession, members ...wa.GroupMember) {
	sess.groupMembers = func(context.Context, string) (wa.GroupMembers, error) {
		return wa.GroupMembers{Members: members}, nil
	}
}

func defaultMembers() []wa.GroupMember {
	return []wa.GroupMember{
		{JID: memberPN, Number: "+" + memberPNNumber},
		{JID: memberLID, Number: memberLIDNumber},
	}
}

// newReplyHarness is a send_messages harness with a held message in
// replyGroup and the default members.
func newReplyHarness(t *testing.T, opts ...harnessOption) (*harness, *fakeClock) {
	t.Helper()

	clock := newFakeClock()
	h := newHarness(t, append([]harnessOption{withOnlyTools(toolSendMessages), withClock(clock)}, opts...)...)
	h.sessions.sess.hold(wa.Message{ID: quotedID, ChatJID: replyGroup, SenderJID: memberPN, Text: "who is coming?"})
	withMembers(h.sessions.sess, defaultMembers()...)

	return h, clock
}

func failedWith(t *testing.T, out sendMessagesOut, want string) {
	t.Helper()

	if len(out.Results) != 1 || out.Results[0].Status != statusFailed || out.Results[0].Error != want {
		t.Fatalf("results = %+v, want one failed item with %q", out.Results, want)
	}
}

func TestSendMessages_PlainItemSendsNoOptions(t *testing.T) {
	t.Parallel()

	h, _ := newReplyHarness(t)

	out := h.send(item(replyGroup, "hello", ""))
	if out.Summary != oneSent {
		t.Fatalf("out = %+v", out)
	}

	got := h.sessions.sess.sent()[0].opts
	if got.Reply != nil || got.Mentions != nil {
		t.Fatalf("opts = %+v, want the zero options", got)
	}

	if slices.Contains(h.sessions.sess.callNames(), "HeldMessage") || slices.Contains(h.sessions.sess.callNames(), "GroupMembers") {
		t.Fatalf("a plain item looked up a message or the members: %v", h.sessions.sess.callNames())
	}
}

func TestSendMessages_ReplyPassesTheHeldMessage(t *testing.T) {
	t.Parallel()

	h, _ := newReplyHarness(t)

	out := h.send(replyItem(replyGroup, "me", quotedID))
	if out.Summary != oneSent {
		t.Fatalf("out = %+v", out)
	}

	got := h.sessions.sess.sent()[0].opts
	if got.Reply == nil || got.Reply.ID != quotedID || got.Reply.SenderJID != memberPN || got.Reply.Text != "who is coming?" || len(got.Mentions) != 0 {
		t.Fatalf("opts = %+v", got)
	}
}

func TestSendMessages_ReplyToOwnMessagePassesFromMe(t *testing.T) {
	t.Parallel()

	h, _ := newReplyHarness(t)
	h.sessions.sess.hold(wa.Message{ID: "OWN1", ChatJID: replyGroup, SenderJID: ownID, FromMe: true, Text: "I am"})

	h.send(replyItem(replyGroup, "me too", "OWN1"))

	if got := h.sessions.sess.sent()[0].opts.Reply; got == nil || !got.FromMe || got.Text != "I am" {
		t.Fatalf("reply = %+v", got)
	}
}

// TestSendMessages_ReplyGuardsRefuseWithoutSendingOrSpending covers a reply_to
// that is unknown, held in another chat, or too long: the item fails before
// its pause, its quota slot and its send.
func TestSendMessages_ReplyGuardsRefuseWithoutSendingOrSpending(t *testing.T) {
	t.Parallel()

	for name, replyTo := range map[string]string{
		"unknown id":       "NOPE",
		"id of other chat": "OTHERCHAT",
		"too long":         strings.Repeat("A", maxMessageIDLen+1),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			clock := newFakeClock()
			s := newServer(Deps{Limiter: limits.New(testRateBudget, testRateBudget), clock: clock}, nil)
			sess := &fakeSession{userID: testUserID}
			sess.hold(wa.Message{ID: "OTHERCHAT", ChatJID: replyOtherGroup, Text: "elsewhere"})

			out, err := sendMessagesHandler(s)(testCallContext(), sess, sendMessagesIn{Items: []sendItemIn{{To: replyGroup, Text: "x", ReplyTo: replyTo}}})
			if err != nil {
				t.Fatal(err)
			}

			failedWith(t, out, msgReplyNotHeld)

			if len(sess.sent()) != 0 || len(clock.pauses()) != 0 {
				t.Fatalf("sent %d, paused %v: the refused item must do neither", len(sess.sent()), clock.pauses())
			}

			for i := range sendsPerHour {
				if ok, _ := s.userSends.Take(testUserID); !ok {
					t.Fatalf("quota take %d refused: the refused item spent a slot", i+1)
				}
			}
		})
	}
}

func TestSendMessages_MentionsPassParsedIDs(t *testing.T) {
	t.Parallel()

	h, _ := newReplyHarness(t)

	// A duplicate collapses, and the token of each id is in the text.
	out := h.send(replyItem(replyGroup, "hi @"+memberPNNumber+" and @987654321", "", memberPN, memberLID, memberPN))
	if out.Summary != oneSent {
		t.Fatalf("out = %+v", out)
	}

	got := h.sessions.sess.sent()[0].opts.Mentions
	want := []types.JID{types.NewJID(memberPNNumber, types.DefaultUserServer), types.NewJID("987654321", types.HiddenUserServer)}

	if !slices.Equal(got, want) {
		t.Fatalf("mentions = %v, want %v", got, want)
	}
}

func TestSendMessages_PhoneNumberIDMatchesAMemberKnownByHiddenID(t *testing.T) {
	t.Parallel()

	h, _ := newReplyHarness(t)

	// +33698765432 is memberLID's number: the phone-number id names that member.
	out := h.send(replyItem(replyGroup, "hi @33698765432", "", "33698765432@s.whatsapp.net"))
	if out.Summary != oneSent {
		t.Fatalf("out = %+v", out)
	}
}

func TestSendMessages_ReplyAndMentionsTogether(t *testing.T) {
	t.Parallel()

	h, _ := newReplyHarness(t)

	h.send(replyItem(replyGroup, "@"+memberPNNumber+" I am", quotedID, memberPN))

	got := h.sessions.sess.sent()[0].opts
	if got.Reply == nil || got.Reply.ID != quotedID || len(got.Mentions) != 1 {
		t.Fatalf("opts = %+v", got)
	}
}

func TestSendMessages_MentionsOnDirectChatRefused(t *testing.T) {
	t.Parallel()

	h, clock := newReplyHarness(t)

	out := h.send(replyItem(sendTo, "hi @"+memberPNNumber, "", memberPN))
	failedWith(t, out, msgMentionsNotGroup)

	if len(h.sessions.sess.sent()) != 0 || len(clock.pauses()) != 0 {
		t.Fatal("a refused item sent or paused")
	}
}

func TestSendMessages_MentionGuards(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name     string
		text     string
		mentions []string
		want     string
		// asksMembers is whether the refusal needs the member list.
		asksMembers bool
	}{
		{"not a member", "hi @33611111111", []string{strangerID}, msgMentionNotMember, true},
		{"one of two not a member", "@" + memberPNNumber + " @33611111111", []string{memberPN, strangerID}, msgMentionNotMember, true},
		{"token missing", "hello everyone", []string{memberPN}, msgMentionNoToken, false},
		{"token of another id", "hi @987654321", []string{memberPN}, msgMentionNoToken, false},
		{"token is the start of a longer number", "hi @" + memberPNNumber + "9", []string{memberPN}, msgMentionNoToken, false},
		{"token is the start of a longer number at the end", "@" + memberPNNumber + "99 hi", []string{memberPN}, msgMentionNoToken, false},
		{"phone number is not an id", "hi @33612345678", []string{"+33612345678"}, msgInvalidMention, false},
		{"group id is not a person", "hi @120363012345678901", []string{replyGroup}, msgInvalidMention, false},
		{"malformed device part", "hi @33612345678", []string{"33612345678:x@s.whatsapp.net"}, msgInvalidMention, false},
		{"blank id", "hi", []string{" "}, msgInvalidMention, false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			h, _ := newReplyHarness(t)

			out := h.send(replyItem(replyGroup, tc.text, "", tc.mentions...))
			failedWith(t, out, tc.want)

			if n := len(h.sessions.sess.sent()); n != 0 {
				t.Fatalf("sent %d messages for a refused item", n)
			}

			if asked := len(h.sessions.sess.memberArgs) > 0; asked != tc.asksMembers {
				t.Fatalf("member list asked = %v, want %v", asked, tc.asksMembers)
			}
		})
	}
}

// TestSendMessages_MemberRefusalSpendsNoQuotaSlot checks that a mention
// refused after the member list was read leaves the account's quota intact.
func TestSendMessages_MemberRefusalSpendsNoQuotaSlot(t *testing.T) {
	t.Parallel()

	s := newServer(Deps{Limiter: limits.New(testRateBudget, testRateBudget), clock: newFakeClock()}, nil)
	sess := &fakeSession{userID: testUserID}
	withMembers(sess, defaultMembers()...)

	out, err := sendMessagesHandler(s)(testCallContext(), sess, sendMessagesIn{Items: []sendItemIn{{To: replyGroup, Text: "hi @33611111111", Mentions: []string{strangerID}}}})
	if err != nil {
		t.Fatal(err)
	}

	failedWith(t, out, msgMentionNotMember)

	for i := range sendsPerHour {
		if ok, _ := s.userSends.Take(testUserID); !ok {
			t.Fatalf("quota take %d refused: the refused item spent a slot", i+1)
		}
	}
}

// TestSendMessages_HandlerRefusesTooManyMentions calls the handler directly,
// so the input schema's maxItems is not in the way.
func TestSendMessages_HandlerRefusesTooManyMentions(t *testing.T) {
	t.Parallel()

	s := newServer(Deps{Limiter: limits.New(testRateBudget, testRateBudget), clock: newFakeClock()}, nil)
	sess := &fakeSession{userID: testUserID}
	withMembers(sess, defaultMembers()...)

	ids := func(n int) []string {
		out := make([]string, n)
		for i := range out {
			out[i] = memberPN
		}

		return out
	}

	// maxMentions duplicates collapse to one and go through: the positive
	// control that the count, not the content, is refused.
	ok, err := sendMessagesHandler(s)(testCallContext(), sess, sendMessagesIn{Items: []sendItemIn{{To: replyGroup, Text: "@" + memberPNNumber, Mentions: ids(maxMentions)}}})
	if err != nil || ok.Results[0].Status != statusSent {
		t.Fatalf("%d mentions: %+v, %v", maxMentions, ok, err)
	}

	out, err := sendMessagesHandler(s)(testCallContext(), sess, sendMessagesIn{Items: []sendItemIn{{To: replyGroup, Text: "@" + memberPNNumber, Mentions: ids(maxMentions + 1)}}})
	if err != nil {
		t.Fatal(err)
	}

	failedWith(t, out, msgTooManyMentions)

	if n := len(sess.sent()); n != 1 {
		t.Fatalf("sent %d messages, want only the positive control", n)
	}
}

func TestSendMessages_MembersFetchedOncePerGroupPerCall(t *testing.T) {
	t.Parallel()

	s := newServer(Deps{Limiter: limits.New(testRateBudget, testRateBudget), clock: newFakeClock()}, nil)
	sess := &fakeSession{userID: testUserID}
	withMembers(sess, defaultMembers()...)

	var spent atomic.Int32

	ctx := wa.WithPhoneBudget(testCallContext(), func() error { spent.Add(1); return nil })
	mention := func(to, text string) sendItemIn {
		return sendItemIn{To: to, Text: text + " @" + memberPNNumber, Mentions: []string{memberPN}}
	}

	call := func(items ...sendItemIn) {
		t.Helper()

		out, err := sendMessagesHandler(s)(ctx, sess, sendMessagesIn{Items: items})
		if err != nil || out.Summary != "4 sent" {
			t.Fatalf("out = %+v, err = %v", out, err)
		}
	}

	call(mention(replyGroup, "a"), mention(replyGroup, "b"), mention(replyOtherGroup, "c"), mention(replyGroup, "d"))

	if !slices.Equal(sess.memberArgs, []string{replyGroup, replyOtherGroup}) {
		t.Fatalf("member requests = %v, want one per group", sess.memberArgs)
	}

	if spent.Load() != 2 {
		t.Fatalf("budget spent %d times, want 2 (one per group request)", spent.Load())
	}

	// A second call asks again: the cache lives for one call.
	call(mention(replyGroup, "a"), mention(replyGroup, "b"), mention(replyGroup, "c"), mention(replyGroup, "d"))

	if n := len(sess.memberArgs); n != 3 {
		t.Fatalf("member requests after two calls = %d, want 3", n)
	}
}

func TestSendMessages_MemberRequestFailureFailsOnlyThatItem(t *testing.T) {
	t.Parallel()

	h, _ := newReplyHarness(t)
	h.sessions.sess.groupMembers = func(context.Context, string) (wa.GroupMembers, error) {
		return wa.GroupMembers{}, wa.ErrPhoneUnavailable
	}

	out := h.send(replyItem(replyGroup, "@"+memberPNNumber, "", memberPN), item(replyGroup, "plain", ""))

	if got := statuses(out); !slices.Equal(got, []string{statusFailed, statusSent}) {
		t.Fatalf("statuses = %v, want the mention to fail and the plain item to go", got)
	}

	if msg := out.Results[0].Error; msg == "" || strings.Contains(msg, memberPNNumber) {
		t.Fatalf("error = %q", msg)
	}
}

func TestSendMessages_MemberRequestSeesAnEndedAccount(t *testing.T) {
	t.Parallel()

	h, _ := newReplyHarness(t)
	h.sessions.sess.groupMembers = func(context.Context, string) (wa.GroupMembers, error) {
		return wa.GroupMembers{}, wa.ErrNeedsPairing
	}

	out := h.send(replyItem(replyGroup, "@"+memberPNNumber, "", memberPN), item(replyGroup, "plain", ""))

	if got := statuses(out); !slices.Equal(got, []string{statusNotSent, statusNotSent}) {
		t.Fatalf("statuses = %v, want the batch stopped", got)
	}

	if n := len(h.sessions.sess.sent()); n != 0 {
		t.Fatalf("sent %d messages", n)
	}
}

func TestSendMessages_NotAMemberOfTheGroupAnswerIsPublic(t *testing.T) {
	t.Parallel()

	h, _ := newReplyHarness(t)
	h.sessions.sess.groupMembers = func(context.Context, string) (wa.GroupMembers, error) {
		return wa.GroupMembers{}, wa.ErrNotGroupMember
	}

	out := h.send(replyItem(replyGroup, "@"+memberPNNumber, "", memberPN))
	failedWith(t, out, msgNotGroupMember)
}

func TestSendMessages_MemberRequestThrottledStopsTheBatch(t *testing.T) {
	t.Parallel()

	s := newServer(Deps{Limiter: limits.New(testRateBudget, testRateBudget), clock: newFakeClock()}, nil)
	sess := &fakeSession{userID: testUserID}
	withMembers(sess, defaultMembers()...)

	ctx := wa.WithPhoneBudget(testCallContext(), func() error { return &wa.ThrottledError{RetryAfter: 3 * time.Second, Scope: rateKindRead} })

	out, err := sendMessagesHandler(s)(ctx, sess, sendMessagesIn{Items: []sendItemIn{
		{To: replyGroup, Text: "@" + memberPNNumber, Mentions: []string{memberPN}},
		{To: sendTo, Text: "later"},
	}})
	if err != nil {
		t.Fatal(err)
	}

	if got := statuses(out); !slices.Equal(got, []string{statusNotSent, statusNotSent}) || out.RetryAfterSeconds != 3 || !slices.Equal(out.Remaining, []int{0, 1}) {
		t.Fatalf("out = %+v", out)
	}

	if len(sess.sent()) != 0 || len(sess.memberArgs) != 0 {
		t.Fatal("a throttled member request still reached the phone")
	}
}

func TestSendMessages_ReplyAndMentionDescriptionsAndSchema(t *testing.T) {
	t.Parallel()

	tool := listTools(t, NewServer(offlineDeps()))[toolSendMessages]
	if tool == nil {
		t.Fatal("send_messages not listed")
	}

	for _, want := range []string{"reply_to", "mentions", "list_group_members", "@<number>"} {
		if !strings.Contains(tool.Description, want) {
			t.Errorf("description lacks %q", want)
		}
	}

	raw, err := json.Marshal(tool.InputSchema)
	if err != nil {
		t.Fatal(err)
	}

	schema := string(raw)
	for _, want := range []string{
		`"reply_to":{"description":"Message id from read_chat (detailed format) in the same chat, to reply to it.","maxLength":128,"minLength":1,"type":"string"}`,
		`"maxItems":20,"minItems":1,"type":"array"`,
	} {
		if !strings.Contains(schema, want) {
			t.Errorf("input schema lacks %s: %s", want, schema)
		}
	}
}

// logTimePattern matches the "time" field of a JSON log line.
var logTimePattern = regexp.MustCompile(`"time":"[^"]*",`)

// TestSendMessages_LogHasNoReplyOrMentions requires that no log line carries
// the quoted message's id or text, nor a mentioned id.
func TestSendMessages_LogHasNoReplyOrMentions(t *testing.T) {
	t.Parallel()

	h, _ := newReplyHarness(t, withLogLevel(slog.LevelDebug))
	h.sessions.sess.hold(wa.Message{ID: "3EB0SECRETQUOTE", ChatJID: replyGroup, SenderJID: memberPN, Text: "the vault code is 4711"})

	h.send(replyItem(replyGroup, "@"+memberPNNumber+" ok", "3EB0SECRETQUOTE", memberPN))
	h.send(replyItem(replyGroup, "no token", "3EB0SECRETQUOTE", memberPN))
	h.send(replyItem(replyGroup, "@"+memberPNNumber, "UNKNOWN-ID-77", memberPN))

	// The timestamp is nine random-looking digits: "4711" shows up in one of
	// them about once in a thousand runs, so only the rest of the line is checked.
	logs := logTimePattern.ReplaceAllString(h.logs.String(), "")
	if !strings.Contains(logs, toolSendMessages) {
		t.Fatalf("positive control: no log line names the tool:\n%s", logs)
	}

	for _, priv := range []string{"3EB0SECRETQUOTE", "vault code", "4711", memberPNNumber, "UNKNOWN-ID-77"} {
		if strings.Contains(logs, priv) {
			t.Errorf("logs contain %q:\n%s", priv, logs)
		}
	}
}

// TestHasMentionToken pins the token boundary: the user part ends the text or
// is followed by a non-digit.
func TestHasMentionToken(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name, text string
		want       bool
	}{
		{"whole text", "@123", true},
		{"followed by space", "hi @123 you", true},
		{"followed by punctuation", "hi @123, you", true},
		{"followed by letter", "hi @123x", true},
		{"followed by longer number", "hi @1234", false},
		{"longer number then exact token", "@1234 and @123", true},
		{"exact token then longer number", "@123 and @1234", true},
		{"only longer numbers", "@1234 and @12345", false},
		{"no prefix", "123", false},
		{"empty text", "", false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			if got := hasMentionToken(tc.text, "123"); got != tc.want {
				t.Fatalf("hasMentionToken(%q) = %v, want %v", tc.text, got, tc.want)
			}
		})
	}
}

// TestSendMessages_MentionWithDevicePartIsNormalized pins that a sender_id
// carrying a device part is accepted and sent as a non-device id, whose token
// is "@<user>".
func TestSendMessages_MentionWithDevicePartIsNormalized(t *testing.T) {
	t.Parallel()

	h, _ := newReplyHarness(t)

	out := h.send(replyItem(replyGroup, "hi @"+memberPNNumber, "", "33612345678:12@s.whatsapp.net"))
	if out.Summary != oneSent {
		t.Fatalf("out = %+v", out)
	}

	got := h.sessions.sess.sent()[0].opts.Mentions
	want := []types.JID{types.NewJID(memberPNNumber, types.DefaultUserServer)}

	if !slices.Equal(got, want) {
		t.Fatalf("mentions = %v, want %v", got, want)
	}
}
