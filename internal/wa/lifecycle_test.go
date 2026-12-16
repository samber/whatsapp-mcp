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

func withLogoutWait(d time.Duration) fixtureOption {
	return func(c *ManagerConfig, _ *ManagerDeps, _ *managerFixture) { c.LogoutWait = d }
}

// connectedOnConnect makes every new fake client report Connected once its
// Connect returns, as whatsmeow does after the login handshake.
func connectedOnConnect(c *watest.Client) {
	c.OnConnect = func() { c.Emit(connectedEvent{}) }
}

func checkUserAndDeviceGone(t *testing.T, f *managerFixture, userID string, dev types.JID) {
	t.Helper()

	ctx := context.Background()

	if _, err := f.st.Device(ctx, userID); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("user row: err = %v, want ErrNotFound", err)
	}

	if d, err := f.wrapped.GetDevice(ctx, dev); err != nil || d != nil {
		t.Errorf("whatsmeow device present %v, err %v; want deleted", d != nil, err)
	}
}

func TestManager_UnlinkWithoutLiveSessionLogsOut(t *testing.T) {
	t.Parallel()

	f := newManagerFixture(t)
	f.configure = connectedOnConnect
	userID, dev := f.linkUser(t, "0001")

	res, err := f.m.Unlink(context.Background(), userID)
	if err != nil {
		t.Fatalf("Unlink: %v", err)
	}

	if !res.DeviceLoggedOut {
		t.Error("DeviceLoggedOut = false, want true")
	}

	if c := f.lastClient(t); c.Count(watest.CallConnect) != 1 || c.Count(watest.CallLogout) != 1 {
		t.Errorf("calls %v, want one Connect and one Logout", c.Calls())
	}

	checkUserAndDeviceGone(t, f, userID, dev)
}

func TestManager_UnlinkConnectFailsStillDeletes(t *testing.T) {
	t.Parallel()

	f := newManagerFixture(t)
	f.configure = func(c *watest.Client) { c.ConnectErr = errors.New("dial failed") }
	userID, dev := f.linkUser(t, "0001")

	res, err := f.m.Unlink(context.Background(), userID)
	if err != nil {
		t.Fatalf("Unlink: %v", err)
	}

	if res.DeviceLoggedOut {
		t.Error("DeviceLoggedOut = true after a failed connect")
	}

	checkUserAndDeviceGone(t, f, userID, dev)
}

func TestManager_UnlinkLogoutIsTimeBound(t *testing.T) {
	t.Parallel()

	const bound = 200 * time.Millisecond

	f := newManagerFixture(t, withLogoutWait(bound))
	userID, dev := f.linkUser(t, "0001") // the fake never reports Connected

	start := time.Now()

	res, err := f.m.Unlink(context.Background(), userID)
	if err != nil {
		t.Fatalf("Unlink: %v", err)
	}

	if took := time.Since(start); took > 10*bound {
		t.Errorf("Unlink took %v, want about %v", took, bound)
	}

	if res.DeviceLoggedOut || f.lastClient(t).Count(watest.CallLogout) != 0 {
		t.Errorf("logged out without a connection: %+v, calls %v", res, f.lastClient(t).Calls())
	}

	checkUserAndDeviceGone(t, f, userID, dev)
}

func TestManager_OfflineLogoutConstant(t *testing.T) {
	t.Parallel()

	if offlineLogoutTimeout != 15*time.Second {
		t.Errorf("offlineLogoutTimeout = %v, want 15s", offlineLogoutTimeout)
	}
}

// checkLateMessageIgnored emits a message on an ended session's client: it
// must not reach the buffer nor the anchors.
func checkLateMessageIgnored(t *testing.T, f *managerFixture, c *watest.Client, userID string) {
	t.Helper()

	late := Message{ID: "late", ChatJID: testOtherChat, Time: time.Unix(testNowTS, 0), Kind: KindText, Text: "after the end"}
	c.Emit(liveEvent{Msg: late})

	if got := f.buf.Messages(userID, testOtherChat, msgbuf.Cursor{}, 10); len(got) != 0 {
		t.Errorf("late message buffered: %v", got)
	}

	if _, ok, _ := f.m.anchors.Lookup(context.Background(), userID, testOtherChat); ok {
		t.Error("late message noted as an anchor")
	}
}

func TestManager_EventsAfterEndIgnored(t *testing.T) {
	t.Parallel()

	ends := map[string]func(f *managerFixture, userID string){
		"unlink": func(f *managerFixture, userID string) {
			if _, err := f.m.Unlink(context.Background(), userID); err != nil {
				t.Fatalf("Unlink: %v", err)
			}
		},
		"death": func(f *managerFixture, _ string) {
			f.lastClient(t).Emit(loggedOutEvent{Reason: ReasonLoggedOut})
		},
		"idle": func(f *managerFixture, _ string) {
			f.clock.Advance(testIdle)
			f.m.sweepIdle(context.Background())
		},
	}

	for name, end := range ends {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			f := newManagerFixture(t)
			userID, _ := f.linkUser(t, "0001")
			_, c := f.live(t, userID)

			end(f, userID)
			checkLateMessageIgnored(t, f, c, userID)
		})
	}
}

func TestReadChat_AnswerOfUnconvertedMessagesIsNotTheEnd(t *testing.T) {
	t.Parallel()

	f := newManagerFixture(t)
	userID, _ := f.linkUser(t, "0001")
	s, c := f.live(t, userID)
	answerRecent(c)

	// Two reactions answer: no message to show, but older ones exist.
	c.OnHistory = func(r watest.HistoryRequest) {
		c.Emit(historyEvent{Kind: historyOnDemand, Chats: []historyChat{{JID: r.Anchor.Chat.String(), RawCount: 2}}})
	}

	before := encodeCursor(cursor{Chat: testChatJID().String(), ID: "x", TS: testNowTS})

	page, err := s.ReadChat(context.Background(), testChatJID().String(), before, DefaultReadLimit)
	if !errors.Is(err, ErrPhoneUnavailable) {
		t.Errorf("ReadChat = %+v, %v; want ErrPhoneUnavailable, not a final empty page", page, err)
	}
}

func TestReadChat_LateAnswerForEarlierCursorIgnored(t *testing.T) {
	t.Parallel()

	f := newManagerFixture(t, withWait(2*time.Second))
	userID, _ := f.linkUser(t, "0001")
	s, c := f.live(t, userID)
	answerRecent(c)

	c.OnHistory = func(r watest.HistoryRequest) {
		chat := r.Anchor.Chat.String()
		// The late answer of an earlier request: messages newer than this cursor.
		late := Message{ID: "newer", ChatJID: chat, Time: time.Unix(testNowTS+100, 0), Kind: KindText}
		c.Emit(historyEvent{Kind: historyOnDemand, Chats: []historyChat{{JID: chat, Msgs: []Message{late}, RawCount: 1}}})
		// Then the answer to this request.
		older := Message{ID: "older", ChatJID: chat, Time: time.Unix(testNowTS-100, 0), Kind: KindText}
		c.Emit(historyEvent{Kind: historyOnDemand, Chats: []historyChat{{JID: chat, Msgs: []Message{older}, RawCount: 1}}})
	}

	before := encodeCursor(cursor{Chat: testChatJID().String(), ID: "x", TS: testNowTS})

	page, err := s.ReadChat(context.Background(), testChatJID().String(), before, DefaultReadLimit)
	if err != nil {
		t.Fatalf("ReadChat: %v", err)
	}

	if len(page.Messages) != 1 || page.Messages[0].ID != "older" || page.NextBefore == "" {
		t.Errorf("page = %+v, want the older message with a cursor", page)
	}
}

func TestReadChat_OnlyLateAnswerIsNotAnEmptyPage(t *testing.T) {
	t.Parallel()

	f := newManagerFixture(t)
	userID, _ := f.linkUser(t, "0001")
	s, c := f.live(t, userID)
	answerRecent(c)

	c.OnHistory = func(r watest.HistoryRequest) {
		chat := r.Anchor.Chat.String()
		late := Message{ID: "newer", ChatJID: chat, Time: time.Unix(testNowTS+100, 0), Kind: KindText}
		c.Emit(historyEvent{Kind: historyOnDemand, Chats: []historyChat{{JID: chat, Msgs: []Message{late}, RawCount: 1}}})
	}

	before := encodeCursor(cursor{Chat: testChatJID().String(), ID: "x", TS: testNowTS})

	if page, err := s.ReadChat(context.Background(), testChatJID().String(), before, DefaultReadLimit); !errors.Is(err, ErrPhoneUnavailable) {
		t.Errorf("ReadChat = %+v, %v; want ErrPhoneUnavailable", page, err)
	}
}

func TestReadChat_StreamReplacedMidCallIsPublicError(t *testing.T) {
	t.Parallel()

	f := newManagerFixture(t, withWait(time.Minute))
	userID, _ := f.linkUser(t, "0001")
	s, c := f.live(t, userID)
	answerRecent(c)

	c.Emit(liveEvent{Msg: chatMsg("m1", testNowTS, "x")})
	c.OnHistory = func(watest.HistoryRequest) { go c.Emit(streamReplacedEvent{}) }

	_, err := s.ReadChat(context.Background(), testChatJID().String(), "", DefaultReadLimit)
	if errors.Is(err, errSessionGone) || !errors.Is(err, ErrPhoneUnavailable) {
		t.Errorf("err = %v, want ErrPhoneUnavailable", err)
	}
}

func TestManager_ConnectCutByCloseIsShuttingDown(t *testing.T) {
	t.Parallel()

	f := newManagerFixture(t)
	f.configure = func(c *watest.Client) { c.ConnectDelay = 200 * time.Millisecond }
	userID, _ := f.linkUser(t, "0001")

	errc := make(chan error, 1)

	go func() {
		_, err := f.m.Session(context.Background(), userID)
		errc <- err
	}()

	time.Sleep(50 * time.Millisecond)

	if err := f.m.Close(time.Now().Add(time.Second)); err != nil {
		t.Fatalf("Close: %v", err)
	}

	if err := <-errc; !errors.Is(err, ErrShuttingDown) {
		t.Errorf("Session err = %v, want ErrShuttingDown", err)
	}
}

func TestManager_NewSessionIsNotIdle(t *testing.T) {
	t.Parallel()

	f := newManagerFixture(t)
	s := newLiveSession(f.m, "user")
	s.succeed()

	if d := s.idleSince(f.clock.Now()); d != 0 {
		t.Errorf("idle time right after connect = %v, want 0", d)
	}
}

func TestManager_TemporaryBanExpiryReconnects(t *testing.T) {
	t.Parallel()

	f := newManagerFixture(t)
	userID, _ := f.linkUser(t, "0001")
	s, c := f.live(t, userID)

	c.Emit(temporaryBanEvent{Expire: time.Hour})
	f.clock.Advance(time.Hour)

	_, err := s.ReadChat(context.Background(), testChatJID().String(), "", DefaultReadLimit)

	if _, banned := errors.AsType[*TemporaryBanError](err); banned {
		t.Fatalf("still banned after the expiry: %v", err)
	}

	if n := f.clientCount(); n != 2 || c.Count(watest.CallDisconnect) != 1 {
		t.Errorf("clients built = %d, old client calls %v; want a reconnect", n, c.Calls())
	}
}

func TestManager_ClientOutdatedFailsFast(t *testing.T) {
	t.Parallel()

	f := newManagerFixture(t, withWait(time.Minute))
	userID, _ := f.linkUser(t, "0001")
	s, c := f.live(t, userID)

	c.Emit(clientOutdatedEvent{})

	start := time.Now()

	if _, err := s.ReadChat(context.Background(), testChatJID().String(), "", DefaultReadLimit); !errors.Is(err, ErrClientOutdated) {
		t.Errorf("err = %v, want ErrClientOutdated", err)
	}

	if time.Since(start) > time.Second || c.Count(watest.CallRequestHistory)+c.Count(watest.CallRequestRecentChats) != 0 {
		t.Errorf("waited %v with calls %v, want a fast refusal", time.Since(start), c.Calls())
	}
}

func TestManager_CloseWaitsForSessionDeath(t *testing.T) {
	t.Parallel()

	started, release := make(chan struct{}), make(chan struct{})
	f := newManagerFixture(t)
	f.m.hooks.SessionDeath = func(string) {
		close(started)
		<-release
	}

	userID, _ := f.linkUser(t, "0001")
	_, c := f.live(t, userID)

	go c.Emit(loggedOutEvent{Reason: ReasonLoggedOut})

	<-started

	closed := make(chan error, 1)

	go func() { closed <- f.m.Close(time.Now().Add(5 * time.Second)) }()

	select {
	case err := <-closed:
		t.Fatalf("Close returned %v while a session death was running", err)
	case <-time.After(100 * time.Millisecond):
	}

	close(release)

	if err := <-closed; err != nil {
		t.Errorf("Close: %v", err)
	}
}

func TestManager_RevokeAndEditApplyToBufferedMessages(t *testing.T) {
	t.Parallel()

	f := newManagerFixture(t)
	userID, _ := f.linkUser(t, "0001")
	_, c := f.live(t, userID)
	chat := testChatJID().String()

	c.Emit(liveEvent{Msg: chatMsg("m1", testNowTS, "secret")})
	c.Emit(liveEvent{Msg: chatMsg("m2", testNowTS+1, "typo")})

	sender := testChatJID().String()
	c.Emit(revokeEvent{Chat: chat, ID: "m1", Sender: sender})
	c.Emit(editEvent{Chat: chat, ID: "m2", Text: "fixed", Sender: sender})
	c.Emit(revokeEvent{Chat: chat, ID: "unknown", Sender: sender})              // no-op
	c.Emit(editEvent{Chat: testOtherChat, ID: "m2", Text: "x", Sender: sender}) // another chat: no effect

	got := f.buf.Messages(userID, chat, msgbuf.Cursor{}, 10)
	if len(got) != 1 || got[0].ID != "m2" || got[0].Text != "fixed" {
		t.Errorf("buffer = %+v, want only m2 with the edited text", got)
	}

	if other := f.buf.Messages(userID, testOtherChat, msgbuf.Cursor{}, 10); len(other) != 0 {
		t.Errorf("edit created messages in another chat: %v", other)
	}
}
