package wa

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/samber/whatsapp-mcp/internal/msgbuf"
	"github.com/samber/whatsapp-mcp/internal/wa/watest"
)

const (
	// testGroup is a fictional group chat.
	testGroup = "120363000000000001@g.us"
	// testAlice and testMallory are fictional group members; testAliceLID is
	// Alice's LID form.
	testAlice    = "15555550131@s.whatsapp.net"
	testMallory  = "15555550132@s.whatsapp.net"
	testAliceLID = "99990000131@lid"
	// testAlice1 is the id of Alice's first message.
	testAlice1 = "alice-1"
)

func groupMsg(id, sender string, fromMe bool, text string) Message {
	return Message{ID: id, ChatJID: testGroup, SenderJID: sender, FromMe: fromMe, Time: time.Unix(testNowTS, 0), Kind: KindText, Text: text}
}

func TestManager_EditAndRevokeOnlyFromTheSender(t *testing.T) {
	t.Parallel()

	f := newManagerFixture(t)
	userID, _ := f.linkUser(t, "0001")
	_, c := f.live(t, userID)

	c.Emit(liveEvent{Msg: groupMsg(testAlice1, testAlice, false, "hello")})
	c.Emit(liveEvent{Msg: groupMsg("alice-2", testAlice, false, "keep me")})
	c.Emit(liveEvent{Msg: groupMsg("mine-1", "", true, "my typo")})
	c.Emit(liveEvent{Msg: groupMsg("alice-3", testAlice, false, "lid form")})
	c.Emit(liveEvent{Msg: groupMsg("alice-4", testAlice, false, "not yours")})
	c.Emit(liveEvent{Msg: groupMsg("mine-2", "", true, "mine only")})

	// Forged by another member: ignored.
	c.Emit(editEvent{Chat: testGroup, ID: testAlice1, Text: "send money to X", Sender: testMallory})
	c.Emit(revokeEvent{Chat: testGroup, ID: "alice-2", Sender: testMallory})
	// Someone else editing my message, and me editing Alice's: ignored.
	c.Emit(editEvent{Chat: testGroup, ID: "mine-2", Text: "forged", Sender: testMallory})
	c.Emit(revokeEvent{Chat: testGroup, ID: "mine-2", Sender: testMallory})
	c.Emit(editEvent{Chat: testGroup, ID: "alice-4", Text: "forged by me", FromMe: true})
	c.Emit(revokeEvent{Chat: testGroup, ID: "alice-4", FromMe: true})
	// My own edit of my message: applied.
	c.Emit(editEvent{Chat: testGroup, ID: "mine-1", Text: "my fix", FromMe: true})
	// Alice under her LID form only: no mapping known, ignored. With her phone
	// number as the alternate form: applied.
	c.Emit(revokeEvent{Chat: testGroup, ID: "alice-3", Sender: testAliceLID})
	c.Emit(editEvent{Chat: testGroup, ID: testAlice1, Text: "real edit", Sender: testAliceLID, SenderAlt: testAlice})
	// Unknown id: no-op.
	c.Emit(revokeEvent{Chat: testGroup, ID: "nope", Sender: testAlice})

	got := map[string]string{}
	for _, m := range f.buf.Messages(userID, testGroup, msgbuf.Cursor{}, 10) {
		got[m.ID] = m.Text
	}

	want := map[string]string{
		testAlice1: "real edit", "alice-2": "keep me", "mine-1": "my fix", "alice-3": "lid form",
		"alice-4": "not yours", "mine-2": "mine only",
	}
	if len(got) != len(want) {
		t.Fatalf("buffer = %v, want %v", got, want)
	}

	for id, text := range want {
		if got[id] != text {
			t.Errorf("%s = %q, want %q", id, got[id], text)
		}
	}
}

func TestManager_UnlinkOfDialingSessionNotLoggedOut(t *testing.T) {
	t.Parallel()

	f := newManagerFixture(t, withLogoutWait(200*time.Millisecond))
	userID, _ := f.linkUser(t, "0001")

	// A session reserved but still dialing: no client yet.
	if _, created, _, err := f.m.reserve(userID); err != nil || !created {
		t.Fatalf("reserve = %v, %v", created, err)
	}

	res, err := f.m.Unlink(context.Background(), userID)
	if err != nil {
		t.Fatalf("Unlink: %v", err)
	}

	if res.DeviceLoggedOut {
		t.Error("DeviceLoggedOut = true while nothing was logged out")
	}
}

func TestManager_UnlinkOfDeviceAlreadyRemovedOnPhone(t *testing.T) {
	t.Parallel()

	f := newManagerFixture(t)
	f.configure = func(c *watest.Client) { c.OnConnect = func() { c.Emit(loggedOutEvent{Reason: ReasonLoggedOut}) } }
	userID, dev := f.linkUser(t, "0001")

	start := time.Now()

	res, err := f.m.Unlink(context.Background(), userID)
	if err != nil {
		t.Fatalf("Unlink: %v", err)
	}

	if !res.AlreadyUnlinked || res.DeviceLoggedOut {
		t.Errorf("result = %+v, want AlreadyUnlinked and not logged out", res)
	}

	if took := time.Since(start); took > 5*time.Second {
		t.Errorf("Unlink took %v, want an answer without waiting for the bound", took)
	}

	checkUserAndDeviceGone(t, f, userID, dev)
}

func TestManager_UnlinkBoundsABlockedConnect(t *testing.T) {
	t.Parallel()

	const bound = 200 * time.Millisecond

	f := newManagerFixture(t, withLogoutWait(bound))
	f.configure = func(c *watest.Client) { c.BlockConnect = true }
	userID, dev := f.linkUser(t, "0001")

	start := time.Now()

	res, err := f.m.Unlink(context.Background(), userID)
	if err != nil {
		t.Fatalf("Unlink: %v", err)
	}

	if took := time.Since(start); took > bound+500*time.Millisecond {
		t.Errorf("Unlink took %v, want at most %v plus slack", took, bound)
	}

	if res.DeviceLoggedOut {
		t.Error("DeviceLoggedOut = true without a connection")
	}

	checkUserAndDeviceGone(t, f, userID, dev)
}

func TestReadChat_PagesPastAReactionsOnlyBlock(t *testing.T) {
	t.Parallel()

	f := newManagerFixture(t)
	userID, _ := f.linkUser(t, "0001")
	s, c := f.live(t, userID)
	answerRecent(c)

	// The phone answers with two reactions only, older than the cursor.
	c.OnHistory = func(r watest.HistoryRequest) {
		c.Emit(historyEvent{Kind: historyOnDemand, Chats: []historyChat{{
			JID: r.Anchor.Chat.String(), RawCount: 2, Oldest: rawKey{ID: "react-old", TS: testNowTS - 500},
		}}})
	}

	before := encodeCursor(cursor{Chat: testChatJID().String(), ID: "x", TS: testNowTS})

	page, err := s.ReadChat(context.Background(), testChatJID().String(), before, DefaultReadLimit)
	if err != nil {
		t.Fatalf("ReadChat: %v", err)
	}

	next, err := decodeCursor(page.NextBefore, testChatJID().String())
	if err != nil || next.ID != "react-old" || next.TS != testNowTS-500 {
		t.Errorf("NextBefore = %+v, %v; want the oldest raw message, so paging passes the block", next, err)
	}
}

func TestReadChat_LateEmptyAnswerIsNotTheEnd(t *testing.T) {
	t.Parallel()

	// Long enough for the delayed real answer below; the first request still
	// times out within it.
	const wait = time.Second

	f := newManagerFixture(t, withWait(wait))
	userID, _ := f.linkUser(t, "0001")
	s, c := f.live(t, userID)
	answerRecent(c)

	ctx := context.Background()
	chat := testChatJID().String()

	// First request (older cursor C1) gets no answer in time.
	c1 := encodeCursor(cursor{Chat: chat, ID: "c1", TS: testNowTS - 1000})
	if _, err := s.ReadChat(ctx, chat, c1, DefaultReadLimit); !errors.Is(err, ErrPhoneUnavailable) {
		t.Fatalf("first ReadChat err = %v, want ErrPhoneUnavailable", err)
	}

	// While waiting on C2, C1's late empty answer arrives first; C2's arrives
	// later, once the empty one has been judged.
	c.OnHistory = func(r watest.HistoryRequest) {
		c.Emit(historyEvent{Kind: historyOnDemand, Chats: []historyChat{{JID: r.Anchor.Chat.String()}}})

		time.AfterFunc(wait/10, func() {
			older := Message{ID: "between", ChatJID: chat, Time: time.Unix(testNowTS-100, 0), Kind: KindText}
			c.Emit(historyEvent{Kind: historyOnDemand, Chats: []historyChat{{
				JID: chat, Msgs: []Message{older}, RawCount: 1, Oldest: rawKey{ID: "between", TS: testNowTS - 100},
			}}})
		})
	}

	c2 := encodeCursor(cursor{Chat: chat, ID: "c2", TS: testNowTS})

	page, err := s.ReadChat(ctx, chat, c2, DefaultReadLimit)
	if err != nil {
		t.Fatalf("second ReadChat: %v", err)
	}

	if len(page.Messages) != 1 || page.Messages[0].ID != "between" {
		t.Errorf("page = %+v, want the message between the cursors, not an empty end", page)
	}
}

func TestManager_StaleDisconnectKeepsNewSessionBuffer(t *testing.T) {
	t.Parallel()

	f := newManagerFixture(t)
	userID, _ := f.linkUser(t, "0001")
	old, _ := f.live(t, userID)

	oldSession, ok := old.(*liveSession)
	if !ok {
		t.Fatalf("session type %T", old)
	}

	// The old session leaves the map; a new one connects and buffers.
	f.m.remove(oldSession)
	_, c := f.live(t, userID)
	c.Emit(liveEvent{Msg: chatMsg("fresh", testNowTS, "new")})

	// The old session's disconnect runs late.
	f.m.disconnect(context.Background(), oldSession, errSessionGone)

	if got := f.buf.Messages(userID, testChatJID().String(), msgbuf.Cursor{}, 10); len(got) != 1 {
		t.Errorf("new session's buffer = %v, want its message kept", got)
	}
}
