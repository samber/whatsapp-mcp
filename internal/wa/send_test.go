package wa

import (
	"context"
	"errors"
	"testing"
	"time"

	"go.mau.fi/whatsmeow/types"

	"github.com/samber/whatsapp-mcp/internal/msgbuf"
	"github.com/samber/whatsapp-mcp/internal/store"
	"github.com/samber/whatsapp-mcp/internal/wa/watest"
)

const (
	// sendStranger is a number the fixture user never wrote to.
	sendStranger = "+15550000009"
	// sendMsgID is the id the fake answers a send with.
	sendMsgID = "3EB0SENT"
)

func mustRecipient(t *testing.T, raw string) Recipient {
	t.Helper()

	r, err := ParseRecipient(raw)
	if err != nil {
		t.Fatalf("ParseRecipient(%q): %v", raw, err)
	}

	return r
}

func TestResolveRecipient_KnownContactByNumberOrID(t *testing.T) {
	t.Parallel()

	f := newManagerFixture(t)
	userID, _ := f.linkUser(t, "0001")
	s, c := f.live(t, userID)
	c.ContactsMap = dirContacts()

	for _, raw := range []string{"+1 555 000 0001", "0015550000001", dirCarolJID} {
		got, err := s.ResolveRecipient(context.Background(), mustRecipient(t, raw))
		if err != nil || got.String() != dirCarolJID {
			t.Errorf("ResolveRecipient(%q) = %v, %v; want %s", raw, got, err, dirCarolJID)
		}
	}
}

func TestResolveRecipient_UnknownNumberRefused(t *testing.T) {
	t.Parallel()

	f := newManagerFixture(t)
	userID, _ := f.linkUser(t, "0001")
	s, c := f.live(t, userID)
	c.ContactsMap = dirContacts()
	c.Groups = []*types.GroupInfo{groupInfo(t, dirGroupA, "Chess", 2)}

	for _, raw := range []string{sendStranger, "15550000009@s.whatsapp.net", "999@lid", dirGroupB} {
		if _, err := s.ResolveRecipient(context.Background(), mustRecipient(t, raw)); !errors.Is(err, ErrUnknownRecipient) {
			t.Errorf("ResolveRecipient(%q) err = %v, want ErrUnknownRecipient", raw, err)
		}
	}

	if n := c.Count(watest.CallSendText); n != 0 {
		t.Fatalf("SendText called %d times while resolving", n)
	}
}

func TestResolveRecipient_ChatInBufferOrStoredAnchor(t *testing.T) {
	t.Parallel()

	f := newManagerFixture(t)
	userID, _ := f.linkUser(t, "0001")
	s, c := f.live(t, userID)

	// A chat with a live message in the buffer, not in the contacts.
	c.Emit(liveEvent{Msg: chatMsg("m1", testNowTS, "hello")})

	// A chat known only by its stored anchor (a restart emptied the buffer).
	anchored := "15550000077@s.whatsapp.net"
	if _, err := f.st.UpsertAnchorsBatch(context.Background(), map[string][]store.Anchor{
		userID: {{ChatJID: anchored, MsgID: "a1", TS: testNowTS - 60}},
	}); err != nil {
		t.Fatalf("UpsertAnchorsBatch: %v", err)
	}

	for _, raw := range []string{testChatJID().String(), "+" + testChatUser, anchored} {
		got, err := s.ResolveRecipient(context.Background(), mustRecipient(t, raw))
		if err != nil {
			t.Errorf("ResolveRecipient(%q): %v", raw, err)
			continue
		}

		if got.User == "" || got.Server != types.DefaultUserServer {
			t.Errorf("ResolveRecipient(%q) = %v", raw, got)
		}
	}

	if n := c.Count(watest.CallJoinedGroups); n != 0 {
		t.Errorf("JoinedGroups called %d times for person chats", n)
	}
}

func TestResolveRecipient_JoinedGroupSpendsOneRequest(t *testing.T) {
	t.Parallel()

	f := newManagerFixture(t)
	userID, _ := f.linkUser(t, "0001")
	s, c := f.live(t, userID)
	c.Groups = []*types.GroupInfo{groupInfo(t, dirGroupA, "Chess", 2)}

	spent := 0
	ctx := WithPhoneBudget(context.Background(), func() error { spent++; return nil })

	got, err := s.ResolveRecipient(ctx, mustRecipient(t, dirGroupA))
	if err != nil || got.String() != dirGroupA {
		t.Fatalf("ResolveRecipient(group) = %v, %v", got, err)
	}

	if spent != 1 || c.Count(watest.CallJoinedGroups) != 1 {
		t.Fatalf("budget spent %d, JoinedGroups %d; want 1 and 1", spent, c.Count(watest.CallJoinedGroups))
	}

	// A refused budget asks nothing.
	denied := WithPhoneBudget(context.Background(), func() error { return &ThrottledError{RetryAfter: time.Second, Scope: "read"} })

	if _, err := s.ResolveRecipient(denied, mustRecipient(t, dirGroupA)); !isThrottled(err) {
		t.Fatalf("err = %v, want a ThrottledError", err)
	}

	if n := c.Count(watest.CallJoinedGroups); n != 1 {
		t.Fatalf("JoinedGroups called %d times, want 1 (refused budget asks nothing)", n)
	}
}

func TestResolveRecipient_GroupListFailureIsPhoneUnavailable(t *testing.T) {
	t.Parallel()

	f := newManagerFixture(t)
	userID, _ := f.linkUser(t, "0001")
	s, c := f.live(t, userID)
	c.GroupsErr = errors.New("timeout")

	if _, err := s.ResolveRecipient(context.Background(), mustRecipient(t, dirGroupA)); !errors.Is(err, ErrPhoneUnavailable) {
		t.Fatalf("err = %v, want ErrPhoneUnavailable", err)
	}
}

func TestSend_ReturnsIDAndSendsExactlyOnce(t *testing.T) {
	t.Parallel()

	f := newManagerFixture(t)
	userID, _ := f.linkUser(t, "0001")
	s, c := f.live(t, userID)
	c.SendID, c.SendAt = sendMsgID, time.Unix(testNowTS, 0)

	res, err := s.Send(context.Background(), testChatJID(), "hi there", SendOptions{})
	if err != nil {
		t.Fatalf("Send: %v", err)
	}

	if res.MessageID != sendMsgID || !res.Time.Equal(time.Unix(testNowTS, 0)) {
		t.Fatalf("Send = %+v", res)
	}

	sent := c.Sent()
	if len(sent) != 1 || sent[0].To != testChatJID() || sent[0].Text != "hi there" {
		t.Fatalf("sent = %+v", sent)
	}
}

func TestSend_ErrorsAreClassified(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name    string
		sendErr error
		want    error
	}{
		{"refused", errors.New("server returned error 479 for 15550000001@s.whatsapp.net"), ErrSendFailed},
		{"unconfirmed", ErrSendUnconfirmed, ErrSendUnconfirmed},
		{"deadline", context.DeadlineExceeded, ErrSendUnconfirmed},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			f := newManagerFixture(t)
			userID, _ := f.linkUser(t, "0001")
			s, c := f.live(t, userID)
			c.SendErr = tc.sendErr

			_, err := s.Send(context.Background(), testChatJID(), "x", SendOptions{})
			if !errors.Is(err, tc.want) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}

			// whatsmeow's error text can name the recipient: never passed on.
			if err.Error() != tc.want.Error() {
				t.Fatalf("err text = %q, want exactly %q", err.Error(), tc.want.Error())
			}
		})
	}
}

func TestSend_CanceledCallIsUnconfirmed(t *testing.T) {
	t.Parallel()

	f := newManagerFixture(t)
	userID, _ := f.linkUser(t, "0001")
	s, c := f.live(t, userID)

	ctx, cancel := context.WithCancel(context.Background())
	c.OnSend = func(context.Context, types.JID, string) { cancel() }
	c.SendErr = context.Canceled

	if _, err := s.Send(ctx, testChatJID(), "x", SendOptions{}); !errors.Is(err, ErrSendUnconfirmed) || !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want ErrSendUnconfirmed wrapping context.Canceled", err)
	}
}

func TestSend_LoggedOutMidSendNeedsPairing(t *testing.T) {
	t.Parallel()

	f := newManagerFixture(t)
	userID, _ := f.linkUser(t, "0001")
	s, c := f.live(t, userID)
	c.OnSend = func(context.Context, types.JID, string) { c.Emit(loggedOutEvent{Reason: "logged_out"}) }
	c.SendErr = errors.New("websocket not connected")

	if _, err := s.Send(context.Background(), testChatJID(), "x", SendOptions{}); !errors.Is(err, ErrNeedsPairing) {
		t.Fatalf("err = %v, want ErrNeedsPairing", err)
	}
}

// TestSendTools_NeverMarkRead drives Send and ResolveRecipient against the
// fake client and allows only the calls they exist for: no read receipt, no
// presence, no chat-state change can be reached from the send path.
func TestSendTools_NeverMarkRead(t *testing.T) {
	t.Parallel()

	f := newManagerFixture(t)
	userID, _ := f.linkUser(t, "0001")
	s, c := f.live(t, userID)
	c.ContactsMap = dirContacts()
	c.Groups = []*types.GroupInfo{groupInfo(t, dirGroupA, "Chess", 2)}
	c.SendID = sendMsgID

	ctx := context.Background()

	for _, raw := range []string{dirCarolJID, dirGroupA} {
		jid, err := s.ResolveRecipient(ctx, mustRecipient(t, raw))
		if err != nil {
			t.Fatalf("ResolveRecipient(%q): %v", raw, err)
		}

		if _, err := s.Send(ctx, jid, "x", SendOptions{}); err != nil {
			t.Fatalf("Send: %v", err)
		}
	}

	allowed := map[string]bool{
		watest.CallConnect: true, watest.CallAddEventHandler: true, watest.CallContact: true,
		watest.CallJoinedGroups: true, watest.CallSendText: true,
	}

	for _, name := range c.Calls() {
		if !allowed[name] {
			t.Errorf("the send path made the call %q", name)
		}
	}

	// Positive control: the sends happened.
	if n := c.Count(watest.CallSendText); n != 2 {
		t.Fatalf("SendText calls = %d, want 2", n)
	}
}

// TestResolveRecipient_PushNameOnlyIsNotAContact checks that a contact means an
// address-book entry: whatsmeow also stores a push-name-only row for every
// sender it sees, group members included, and those are strangers.
func TestResolveRecipient_PushNameOnlyIsNotAContact(t *testing.T) {
	t.Parallel()

	f := newManagerFixture(t)
	userID, _ := f.linkUser(t, "0001")
	s, c := f.live(t, userID)

	stranger := types.NewJID("15550000044", types.DefaultUserServer)
	business := types.NewJID("15550000045", types.DefaultUserServer)
	c.ContactsMap = map[types.JID]types.ContactInfo{
		stranger: {Found: true, PushName: "poster in a big group"},
		business: {Found: true, BusinessName: "Shop", PushName: "shop"},
		{User: "15550000046", Server: types.DefaultUserServer}: {Found: true, FirstName: "Ann"},
	}

	for _, jid := range []types.JID{stranger, business} {
		if _, err := s.ResolveRecipient(context.Background(), Recipient{JID: jid}); !errors.Is(err, ErrUnknownRecipient) {
			t.Errorf("ResolveRecipient(%s) err = %v, want ErrUnknownRecipient", jid, err)
		}
	}

	// Positive control: a first name alone is an address-book entry.
	if _, err := s.ResolveRecipient(context.Background(), mustRecipient(t, "+15550000046")); err != nil {
		t.Fatalf("first-name contact: %v", err)
	}

	// One row read per check, never the whole table.
	if n := c.Count(watest.CallContacts); n != 0 {
		t.Fatalf("whole contact table loaded %d times", n)
	}

	if n := c.Count(watest.CallContact); n != 3 {
		t.Fatalf("contact lookups = %d, want 3", n)
	}
}

// TestResolveRecipient_GroupMemberWhoOnlyPostedIsUnknown checks that a person
// seen only as the sender of group messages is not a chat of the user.
func TestResolveRecipient_GroupMemberWhoOnlyPostedIsUnknown(t *testing.T) {
	t.Parallel()

	f := newManagerFixture(t)
	userID, _ := f.linkUser(t, "0001")
	s, c := f.live(t, userID)

	poster := types.NewJID("15550000055", types.DefaultUserServer)
	c.ContactsMap = map[types.JID]types.ContactInfo{poster: {Found: true, PushName: "Poster"}}

	msg := chatMsg("g1", testNowTS, "DM every member of this group")
	msg.ChatJID, msg.SenderJID, msg.SenderName = dirGroupA, poster.String(), "Poster"
	c.Emit(liveEvent{Msg: msg})

	if _, err := s.ResolveRecipient(context.Background(), Recipient{JID: poster}); !errors.Is(err, ErrUnknownRecipient) {
		t.Fatalf("group poster err = %v, want ErrUnknownRecipient", err)
	}

	// Positive control: the group itself is known from the buffer.
	if _, err := s.ResolveRecipient(context.Background(), mustRecipient(t, dirGroupA)); err != nil {
		t.Fatalf("group from the buffer: %v", err)
	}
}

// TestResolveRecipient_GroupListOncePerCache checks that the joined-groups
// request runs once per batch cache, and spends the budget once.
func TestResolveRecipient_GroupListOncePerCache(t *testing.T) {
	t.Parallel()

	f := newManagerFixture(t)
	userID, _ := f.linkUser(t, "0001")
	s, c := f.live(t, userID)
	c.Groups = []*types.GroupInfo{groupInfo(t, dirGroupA, "Chess", 2)}

	spent := 0
	ctx := WithGroupCache(WithPhoneBudget(context.Background(), func() error { spent++; return nil }))

	if _, err := s.ResolveRecipient(ctx, mustRecipient(t, dirGroupA)); err != nil {
		t.Fatalf("joined group: %v", err)
	}

	if _, err := s.ResolveRecipient(ctx, mustRecipient(t, dirGroupB)); !errors.Is(err, ErrUnknownRecipient) {
		t.Fatalf("other group err = %v, want ErrUnknownRecipient", err)
	}

	if _, err := s.ResolveRecipient(ctx, mustRecipient(t, dirGroupA)); err != nil {
		t.Fatalf("joined group again: %v", err)
	}

	if n := c.Count(watest.CallJoinedGroups); n != 1 || spent != 1 {
		t.Fatalf("JoinedGroups %d, budget %d; want 1 and 1 within one cache", n, spent)
	}

	// A new cache asks again.
	if _, err := s.ResolveRecipient(WithGroupCache(context.Background()), mustRecipient(t, dirGroupA)); err != nil {
		t.Fatal(err)
	}

	if n := c.Count(watest.CallJoinedGroups); n != 2 {
		t.Fatalf("JoinedGroups %d after a new cache, want 2", n)
	}
}

func TestJoinedGroupsOnce_ErrorIsNotCached(t *testing.T) {
	t.Parallel()

	ctx := WithGroupCache(context.Background())
	calls := 0
	load := func() ([]types.JID, error) {
		calls++
		if calls == 1 {
			return nil, errors.New("timeout")
		}

		return []types.JID{{User: "1", Server: types.GroupServer}}, nil
	}

	if _, err := JoinedGroupsOnce(ctx, load); err == nil {
		t.Fatal("first load error swallowed")
	}

	if got, err := JoinedGroupsOnce(ctx, load); err != nil || len(got) != 1 {
		t.Fatalf("second load = %v, %v", got, err)
	}

	if _, err := JoinedGroupsOnce(ctx, load); err != nil || calls != 2 {
		t.Fatalf("calls = %d, want 2 (success cached)", calls)
	}

	// Without a cache every call loads.
	if _, err := JoinedGroupsOnce(context.Background(), load); err != nil || calls != 3 {
		t.Fatalf("calls = %d, want 3", calls)
	}
}

// TestSend_ConfirmedSendIsBuffered checks that a message WhatsApp confirmed is
// held like a received one: from me, its text and id, readable by ReadChat,
// with the chat's anchor noted.
func TestSend_ConfirmedSendIsBuffered(t *testing.T) {
	t.Parallel()

	f := newManagerFixture(t)
	userID, _ := f.linkUser(t, "0001")
	s, c := f.live(t, userID)
	c.SendID, c.SendAt = sendMsgID, time.Unix(testNowTS, 0)

	if _, err := s.Send(context.Background(), testChatJID(), "on my way", SendOptions{}); err != nil {
		t.Fatalf("Send: %v", err)
	}

	page, err := s.ReadChat(context.Background(), testChatJID().String(), "", DefaultReadLimit)
	if err != nil {
		t.Fatalf("ReadChat: %v", err)
	}

	// The phone does not answer the history request the short page triggers,
	// so only the buffer can hold this message.
	if len(page.Messages) != 1 {
		t.Fatalf("page = %+v, want the sent message", page)
	}

	m := page.Messages[0]
	if m.ID != sendMsgID || !m.FromMe || m.Text != "on my way" || m.Kind != KindText || m.ChatJID != testChatJID().String() {
		t.Fatalf("buffered = %+v", m)
	}

	a, ok, err := f.m.anchors.Lookup(context.Background(), userID, testChatJID().String())
	if err != nil || !ok || a.MsgID != sendMsgID || !a.FromMe {
		t.Fatalf("anchor = %+v, %v, %v; want the sent message", a, ok, err)
	}
}

// TestSend_RenewsRetentionWindow checks that a sent message restarts the
// chat's window, like a received or fetched one.
func TestSend_RenewsRetentionWindow(t *testing.T) {
	t.Parallel()

	f := newManagerFixture(t)
	userID, _ := f.linkUser(t, "0001")
	s, c := f.live(t, userID)
	c.Emit(liveEvent{Msg: chatMsg("in1", testNowTS, "are you coming?")})

	f.clock.Advance(testRetention - time.Hour)

	c.SendID, c.SendAt = sendMsgID, f.clock.Now()

	if _, err := s.Send(context.Background(), testChatJID(), "yes", SendOptions{}); err != nil {
		t.Fatalf("Send: %v", err)
	}

	// Past the first message's window, inside the send's.
	f.clock.Advance(2 * time.Hour)

	if got := f.buf.Messages(userID, testChatJID().String(), msgbuf.Cursor{}, 10); len(got) != 2 {
		t.Fatalf("held %d messages, want 2 (window renewed by the send)", len(got))
	}
}

func TestSend_UnsentMessagesAreNotBuffered(t *testing.T) {
	t.Parallel()

	for _, sendErr := range []error{errors.New("server returned error 479"), ErrSendUnconfirmed} {
		f := newManagerFixture(t)
		userID, _ := f.linkUser(t, "0001")
		s, c := f.live(t, userID)
		c.SendErr = sendErr

		if _, err := s.Send(context.Background(), testChatJID(), "x", SendOptions{}); err == nil {
			t.Fatal("Send succeeded")
		}

		if got := f.buf.Messages(userID, testChatJID().String(), msgbuf.Cursor{}, 10); len(got) != 0 {
			t.Fatalf("%v: buffered %d messages, want 0", sendErr, len(got))
		}
	}
}

// TestSend_ConfirmedAfterLogoutIsNotKept checks that a send confirmed while
// the session ended (logout from the phone) leaves nothing in memory: the
// session's data was dropped and must stay dropped.
func TestSend_ConfirmedAfterLogoutIsNotKept(t *testing.T) {
	t.Parallel()

	f := newManagerFixture(t)
	userID, _ := f.linkUser(t, "0001")
	s, c := f.live(t, userID)
	c.SendID = sendMsgID
	c.OnSend = func(context.Context, types.JID, string) { c.Emit(loggedOutEvent{Reason: "logged_out"}) }

	if _, err := s.Send(context.Background(), testChatJID(), "late", SendOptions{}); err != nil {
		t.Fatalf("Send: %v", err)
	}

	if got := f.buf.Messages(userID, testChatJID().String(), msgbuf.Cursor{}, 10); len(got) != 0 {
		t.Fatalf("held %d messages after the logout, want 0", len(got))
	}
}
