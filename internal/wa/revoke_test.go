package wa

import (
	"context"
	"errors"
	"testing"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waE2E"
	wastore "go.mau.fi/whatsmeow/store"
	"go.mau.fi/whatsmeow/types"

	"github.com/samber/whatsapp-mcp/internal/msgbuf"
	"github.com/samber/whatsapp-mcp/internal/wa/watest"
)

const (
	// changeOwnID and changeOtherID are an own and a foreign message of the test
	// chat.
	changeOwnID   = "3EB0OWN"
	changeOtherID = "3EB0OTHER"
	// changeSenderJID is the sender of the foreign message.
	changeSenderJID = "15555550123@s.whatsapp.net"
	// changeOtherText is the foreign message's text.
	changeOtherText = "theirs"
	// changeAckID is what the fake WhatsApp answers a revoke or an edit with.
	changeAckID = "3EB0ACK"
)

// holdOwnAndOther puts an own and a foreign message of testChatJID in the
// buffer and returns their chat id.
func holdOwnAndOther(f *managerFixture, userID string) string {
	chat := testChatJID().String()
	at := time.Unix(testNowTS, 0)

	f.buf.Add(userID,
		msgbuf.Message{ID: changeOwnID, ChatJID: chat, FromMe: true, Time: at, Kind: KindText, Text: "mine"},
		msgbuf.Message{ID: changeOtherID, ChatJID: chat, SenderJID: changeSenderJID, Time: at.Add(time.Second), Kind: KindText, Text: changeOtherText})

	return chat
}

func heldText(f *managerFixture, userID, chat, id string) (string, bool) {
	m, ok := f.buf.Get(userID, chat, id)

	return m.Text, ok
}

func TestRevoke_SendsTheRevokeAndDropsTheMessageFromTheBuffer(t *testing.T) {
	t.Parallel()

	f := newManagerFixture(t)
	userID, _ := f.linkUser(t, "0001")
	s, c := f.live(t, userID)
	c.ChangeID, c.ChangeAt = changeAckID, time.Unix(testNowTS, 0)
	chat := holdOwnAndOther(f, userID)

	res, err := s.Revoke(context.Background(), testChatJID(), changeOwnID)
	if err != nil {
		t.Fatalf("Revoke: %v", err)
	}

	if res.MessageID != changeAckID {
		t.Fatalf("result = %+v", res)
	}

	if got := c.Revokes(); len(got) != 1 || got[0].Chat != testChatJID() || got[0].ID != changeOwnID {
		t.Fatalf("revokes = %+v", got)
	}

	if _, ok := heldText(f, userID, chat, changeOwnID); ok {
		t.Fatal("the revoked message is still in the buffer")
	}

	if text, ok := heldText(f, userID, chat, changeOtherID); !ok || text != changeOtherText {
		t.Fatalf("the other message = %q, %v; want it untouched", text, ok)
	}

	if len(c.Sent()) != 0 {
		t.Fatal("a revoke went out as a text message")
	}
}

// TestRevoke_DoesNotExtendTheRetentionWindow: removing a message is not an add,
// so the chat's remaining messages expire on schedule.
func TestRevoke_DoesNotExtendTheRetentionWindow(t *testing.T) {
	t.Parallel()

	f := newManagerFixture(t)
	userID, _ := f.linkUser(t, "0001")
	s, c := f.live(t, userID)
	c.ChangeID = changeAckID
	chat := holdOwnAndOther(f, userID)

	f.clock.Advance(testRetention - time.Hour)

	if _, err := s.Revoke(context.Background(), testChatJID(), changeOwnID); err != nil {
		t.Fatalf("Revoke: %v", err)
	}

	f.clock.Advance(2 * time.Hour)

	if _, ok := heldText(f, userID, chat, changeOtherID); ok {
		t.Fatal("the revoke extended the chat's window")
	}
}

// TestRevoke_NeverDropsAnotherSendersMessageFromTheBuffer: the buffer change
// itself accepts only the user's own messages, whatever the caller passes.
func TestRevoke_NeverDropsAnotherSendersMessageFromTheBuffer(t *testing.T) {
	t.Parallel()

	f := newManagerFixture(t)
	userID, _ := f.linkUser(t, "0001")
	s, c := f.live(t, userID)
	c.ChangeID = changeAckID
	chat := holdOwnAndOther(f, userID)

	if _, err := s.Revoke(context.Background(), testChatJID(), changeOtherID); err != nil {
		t.Fatalf("Revoke: %v", err)
	}

	if _, ok := heldText(f, userID, chat, changeOtherID); !ok {
		t.Fatal("a message of another sender left the buffer")
	}
}

func TestRevoke_ErrorsAreClassifiedAndKeepTheMessage(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		err  error
		want error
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
			c.RevokeErr, c.EditErr = tc.err, tc.err
			chat := holdOwnAndOther(f, userID)

			_, err := s.Revoke(context.Background(), testChatJID(), changeOwnID)
			if !errors.Is(err, tc.want) || err.Error() != tc.want.Error() {
				t.Fatalf("revoke err = %v, want exactly %v", err, tc.want)
			}

			_, err = s.Edit(context.Background(), testChatJID(), changeOwnID, "new")
			if !errors.Is(err, tc.want) || err.Error() != tc.want.Error() {
				t.Fatalf("edit err = %v, want exactly %v", err, tc.want)
			}

			if text, ok := heldText(f, userID, chat, changeOwnID); !ok || text != "mine" {
				t.Fatalf("buffered = %q, %v; a failed change must leave the message as it was", text, ok)
			}
		})
	}
}

func TestRevoke_CanceledCallIsUnconfirmed(t *testing.T) {
	t.Parallel()

	f := newManagerFixture(t)
	userID, _ := f.linkUser(t, "0001")
	s, c := f.live(t, userID)
	c.RevokeErr = context.Canceled

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	if _, err := s.Revoke(ctx, testChatJID(), changeOwnID); !errors.Is(err, ErrSendUnconfirmed) || !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want ErrSendUnconfirmed wrapping context.Canceled", err)
	}
}

func TestRevoke_LoggedOutMidCallNeedsPairing(t *testing.T) {
	t.Parallel()

	f := newManagerFixture(t)
	userID, _ := f.linkUser(t, "0001")
	s, c := f.live(t, userID)
	c.OnChange = func() { c.Emit(loggedOutEvent{Reason: ReasonLoggedOut}) }
	c.RevokeErr = errors.New("websocket not connected")

	if _, err := s.Revoke(context.Background(), testChatJID(), changeOwnID); !errors.Is(err, ErrNeedsPairing) {
		t.Fatalf("err = %v, want ErrNeedsPairing", err)
	}
}

func TestEdit_ReplacesTheBufferedTextAndKeepsItsTime(t *testing.T) {
	t.Parallel()

	f := newManagerFixture(t)
	userID, _ := f.linkUser(t, "0001")
	s, c := f.live(t, userID)
	c.ChangeID = changeAckID
	chat := holdOwnAndOther(f, userID)

	before, _ := f.buf.Get(userID, chat, changeOwnID)

	res, err := s.Edit(context.Background(), testChatJID(), changeOwnID, "mine, corrected")
	if err != nil || res.MessageID != changeAckID {
		t.Fatalf("Edit = %+v, %v", res, err)
	}

	if got := c.Edits(); len(got) != 1 || got[0].Chat != testChatJID() || got[0].ID != changeOwnID || got[0].Text != "mine, corrected" {
		t.Fatalf("edits = %+v", got)
	}

	after, ok := f.buf.Get(userID, chat, changeOwnID)
	if !ok || after.Text != "mine, corrected" || !after.Time.Equal(before.Time) || !after.FromMe {
		t.Fatalf("buffered = %+v, %v; want the new text at the old time (was %+v)", after, ok, before)
	}

	if text, _ := heldText(f, userID, chat, changeOtherID); text != changeOtherText {
		t.Fatalf("the other message = %q, want it untouched", text)
	}
}

func TestEdit_NeverRewritesAnotherSendersMessageInTheBuffer(t *testing.T) {
	t.Parallel()

	f := newManagerFixture(t)
	userID, _ := f.linkUser(t, "0001")
	s, c := f.live(t, userID)
	c.ChangeID = changeAckID
	chat := holdOwnAndOther(f, userID)

	if _, err := s.Edit(context.Background(), testChatJID(), changeOtherID, "forged"); err != nil {
		t.Fatalf("Edit: %v", err)
	}

	if text, _ := heldText(f, userID, chat, changeOtherID); text != changeOtherText {
		t.Fatalf("a message of another sender now reads %q", text)
	}
}

// TestChange_ConfirmedAfterLogoutLeavesNothing: a change confirmed while the
// session ended writes nothing back into the buffer: the session's data was
// dropped and must stay dropped.
func TestChange_ConfirmedAfterLogoutLeavesNothing(t *testing.T) {
	t.Parallel()

	f := newManagerFixture(t)
	userID, _ := f.linkUser(t, "0001")
	s, c := f.live(t, userID)
	c.ChangeID = changeAckID
	c.OnChange = func() { c.Emit(loggedOutEvent{Reason: ReasonLoggedOut}) }

	holdOwnAndOther(f, userID)

	if _, err := s.Edit(context.Background(), testChatJID(), changeOwnID, "late"); err != nil {
		t.Fatalf("Edit: %v", err)
	}

	if got := f.buf.Messages(userID, testChatJID().String(), msgbuf.Cursor{}, 10); len(got) != 0 {
		t.Fatalf("held %d messages after the logout, want 0", len(got))
	}
}

// ownAccount is the account the built-message tests run as, with a device part
// like a linked device has.
var ownAccount = types.JID{User: "15555550999", Server: types.DefaultUserServer, Device: 7}

func builderClient() *whatsmeow.Client {
	own := ownAccount

	return whatsmeow.NewClient(&wastore.Device{ID: &own}, nil)
}

// TestBuildRevoke_AlwaysKeysTheUsersOwnMessage checks the built proto: the key
// is the user's own (FromMe, no participant), in a group and in a direct chat.
// A revoke keyed to another sender is an admin delete in a group.
func TestBuildRevoke_AlwaysKeysTheUsersOwnMessage(t *testing.T) {
	t.Parallel()

	cli := builderClient()
	group := types.NewJID("120363012345678901", types.GroupServer)

	for name, chat := range map[string]types.JID{"group": group, "direct": testChatJID()} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			msg := buildRevoke(cli, chat, changeOwnID)
			pm := msg.GetProtocolMessage()

			if pm.GetType() != waE2E.ProtocolMessage_REVOKE {
				t.Fatalf("type = %v, want REVOKE", pm.GetType())
			}

			key := pm.GetKey()
			if !key.GetFromMe() || key.Participant != nil || key.GetID() != changeOwnID || key.GetRemoteJID() != chat.String() {
				t.Fatalf("key = %v, want FromMe, no participant, the id and the chat", key)
			}
		})
	}
}

// TestBuildRevoke_ControlForeignSenderIsAnAdminDelete is the positive control
// of the test above: whatsmeow keys a revoke with another sender as that
// sender's message, so the check would see the difference.
func TestBuildRevoke_ControlForeignSenderIsAnAdminDelete(t *testing.T) {
	t.Parallel()

	cli := builderClient()
	group := types.NewJID("120363012345678901", types.GroupServer)
	foreign := types.NewJID("15555550123", types.DefaultUserServer)

	key := cli.BuildRevoke(group, foreign, changeOtherID).GetProtocolMessage().GetKey()
	if key.GetFromMe() || key.GetParticipant() != foreign.String() {
		t.Fatalf("control key = %v, want a foreign participant", key)
	}
}

func TestBuildEdit_KeysTheUsersOwnMessageWithThePlainText(t *testing.T) {
	t.Parallel()

	cli := builderClient()
	group := types.NewJID("120363012345678901", types.GroupServer)

	pm := buildEdit(cli, group, changeOwnID, "new text").GetEditedMessage().GetMessage().GetProtocolMessage()
	if pm.GetType() != waE2E.ProtocolMessage_MESSAGE_EDIT {
		t.Fatalf("type = %v, want MESSAGE_EDIT", pm.GetType())
	}

	if key := pm.GetKey(); !key.GetFromMe() || key.GetID() != changeOwnID || key.GetRemoteJID() != group.String() {
		t.Fatalf("key = %v", key)
	}

	if got := pm.GetEditedMessage().GetConversation(); got != "new text" || pm.GetEditedMessage().GetExtendedTextMessage() != nil {
		t.Fatalf("edited message = %v, want a Conversation with the new text", pm.GetEditedMessage())
	}
}

func TestMeteredClient_ReportsRevokeAndEdit(t *testing.T) {
	t.Parallel()

	var log requestLog

	c := meter(&watest.Client{ChangeID: changeAckID}, log.report)
	ctx := context.Background()

	if _, _, err := c.Revoke(ctx, testChatJID(), changeOwnID); err != nil {
		t.Fatal(err)
	}

	if _, _, err := c.Edit(ctx, testChatJID(), changeOwnID, "x"); err != nil {
		t.Fatal(err)
	}

	boom := errors.New("down")
	failing := meter(&watest.Client{RevokeErr: boom, EditErr: boom}, log.report)

	if _, _, err := failing.Revoke(ctx, testChatJID(), changeOwnID); !errors.Is(err, boom) {
		t.Fatalf("err = %v", err)
	}

	if _, _, err := failing.Edit(ctx, testChatJID(), changeOwnID, "x"); !errors.Is(err, boom) {
		t.Fatalf("err = %v", err)
	}

	want := []string{OpRevoke + ":ok", OpEdit + ":ok", OpRevoke + ":error", OpEdit + ":error"}
	got := log.got()

	if len(got) != len(want) {
		t.Fatalf("reported %v, want %v", got, want)
	}

	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("reported %v, want %v", got, want)
		}
	}
}
