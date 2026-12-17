package wa

import (
	"context"
	"strings"
	"testing"
	"time"

	"go.mau.fi/whatsmeow/types"
)

const (
	// replyOwnBare is the fixture account's own id without the device part the
	// test gives it (device 7): the quote must drop that part.
	replyOwnBare = "15555550999@s.whatsapp.net"
	// replyQuotedID is the id of the message the tests reply to.
	replyQuotedID = "3EB0QUOTED"
)

func TestSend_PlainMessageGoesOutWithoutContext(t *testing.T) {
	t.Parallel()

	f := newManagerFixture(t)
	userID, _ := f.linkUser(t, "0001")
	s, c := f.live(t, userID)
	c.SendID, c.SendAt = sendMsgID, time.Unix(testNowTS, 0)

	if _, err := s.Send(context.Background(), testChatJID(), "hello", SendOptions{}); err != nil {
		t.Fatalf("Send: %v", err)
	}

	if sent := c.Sent(); len(sent) != 1 || sent[0].Context != nil {
		t.Fatalf("sent = %+v, want one message with no context", sent)
	}

	msg := textMessage("hello", nil)
	if msg.GetConversation() != "hello" || msg.GetExtendedTextMessage() != nil {
		t.Fatalf("plain wire message = %v, want a Conversation", msg)
	}
}

func TestSend_ReplyQuotesOtherSenderMessage(t *testing.T) {
	t.Parallel()

	f := newManagerFixture(t)
	userID, _ := f.linkUser(t, "0001")
	s, c := f.live(t, userID)
	c.SendID, c.SendAt = sendMsgID, time.Unix(testNowTS, 0)

	quoted := Message{ID: replyQuotedID, ChatJID: testChatJID().String(), SenderJID: changeSenderJID, Text: "are you coming?"}

	if _, err := s.Send(context.Background(), testChatJID(), "yes", SendOptions{Reply: &quoted}); err != nil {
		t.Fatalf("Send: %v", err)
	}

	ci := c.Sent()[0].Context
	if ci == nil {
		t.Fatal("no context sent")
	}

	if ci.GetStanzaID() != replyQuotedID || ci.GetParticipant() != quoted.SenderJID || ci.GetQuotedMessage().GetConversation() != "are you coming?" {
		t.Fatalf("context = %v", ci)
	}

	if len(ci.GetMentionedJID()) != 0 {
		t.Fatalf("mentions = %v, want none", ci.GetMentionedJID())
	}

	wire := textMessage("yes", ci)
	if wire.GetConversation() != "" || wire.GetExtendedTextMessage().GetText() != "yes" || wire.GetExtendedTextMessage().GetContextInfo() != ci {
		t.Fatalf("wire message = %v, want an ExtendedTextMessage carrying the context", wire)
	}
}

func TestSend_ReplyToOwnMessageQuotesOwnID(t *testing.T) {
	t.Parallel()

	f := newManagerFixture(t)
	userID, _ := f.linkUser(t, "0001")
	s, c := f.live(t, userID)
	c.SendID, c.SendAt = sendMsgID, time.Unix(testNowTS, 0)
	c.Own = types.JID{User: "15555550999", Server: types.DefaultUserServer, Device: 7}

	quoted := Message{ID: replyQuotedID, ChatJID: testChatJID().String(), FromMe: true, Text: "on my way"}

	if _, err := s.Send(context.Background(), testChatJID(), "see you", SendOptions{Reply: &quoted}); err != nil {
		t.Fatalf("Send: %v", err)
	}

	if got := c.Sent()[0].Context.GetParticipant(); got != replyOwnBare {
		t.Fatalf("participant = %q, want %q", got, replyOwnBare)
	}
}

func TestSend_MentionsGoIntoContext(t *testing.T) {
	t.Parallel()

	f := newManagerFixture(t)
	userID, _ := f.linkUser(t, "0001")
	s, c := f.live(t, userID)
	c.SendID, c.SendAt = sendMsgID, time.Unix(testNowTS, 0)

	mentions := []types.JID{types.NewJID("15555550123", types.DefaultUserServer), types.NewJID("987654321", types.HiddenUserServer)}

	if _, err := s.Send(context.Background(), testChatJID(), "hi @15555550123 @987654321", SendOptions{Mentions: mentions}); err != nil {
		t.Fatalf("Send: %v", err)
	}

	ci := c.Sent()[0].Context
	if ci == nil || len(ci.GetMentionedJID()) != 2 || ci.GetMentionedJID()[0] != changeSenderJID || ci.GetMentionedJID()[1] != "987654321@lid" {
		t.Fatalf("context = %v", ci)
	}

	if ci.StanzaID != nil || ci.QuotedMessage != nil {
		t.Fatalf("a mention-only message must not quote: %v", ci)
	}
}

func TestSend_ReplyAndMentionsTogetherStillBuffersTheSentText(t *testing.T) {
	t.Parallel()

	f := newManagerFixture(t)
	userID, _ := f.linkUser(t, "0001")
	s, c := f.live(t, userID)
	c.SendID, c.SendAt = sendMsgID, time.Unix(testNowTS, 0)

	opts := SendOptions{
		Reply:    &Message{ID: replyQuotedID, SenderJID: changeSenderJID, Text: "q"},
		Mentions: []types.JID{types.NewJID("15555550123", types.DefaultUserServer)},
	}

	if _, err := s.Send(context.Background(), testChatJID(), "ok @15555550123", opts); err != nil {
		t.Fatalf("Send: %v", err)
	}

	ci := c.Sent()[0].Context
	if ci.GetStanzaID() != replyQuotedID || len(ci.GetMentionedJID()) != 1 {
		t.Fatalf("context = %v", ci)
	}

	got, ok := s.HeldMessage(testChatJID().String(), sendMsgID)
	if !ok || got.Text != "ok @15555550123" || !got.FromMe {
		t.Fatalf("held = %+v, %v; want the sent text kept by keepSent", got, ok)
	}
}

func TestHeldMessage_OnlyTheNamedChat(t *testing.T) {
	t.Parallel()

	f := newManagerFixture(t)
	userID, _ := f.linkUser(t, "0001")
	s, c := f.live(t, userID)
	c.Emit(liveEvent{Msg: chatMsg("in1", testNowTS, "are you coming?")})

	if m, ok := s.HeldMessage(testChatJID().String(), "in1"); !ok || m.Text != "are you coming?" {
		t.Fatalf("HeldMessage = %+v, %v", m, ok)
	}

	if _, ok := s.HeldMessage(testOtherChat, "in1"); ok {
		t.Fatal("a message of another chat must not be found")
	}

	if _, ok := s.HeldMessage(testChatJID().String(), "nope"); ok {
		t.Fatal("an unknown id must not be found")
	}
}

func TestParseUserJID(t *testing.T) {
	t.Parallel()

	for _, in := range []string{"33612345678@s.whatsapp.net", "987654321@lid", " 987654321@lid "} {
		got, err := ParseUserJID(in)
		if err != nil || got.String() != strings.TrimSpace(in) {
			t.Errorf("ParseUserJID(%q) = %v, %v; want %s", in, got, err, strings.TrimSpace(in))
		}
	}

	for _, in := range []string{"", "+33612345678", "33612345678", "120363012345678901@g.us", "abc@s.whatsapp.net", "@lid", "1@other.net"} {
		if _, err := ParseUserJID(in); err == nil {
			t.Errorf("ParseUserJID(%q) accepted", in)
		}
	}
}

// TestParseUserJID_DropsDevicePart pins that a sender id carrying a device part
// (as read_chat can show it) is a valid mention id and names the person, not
// one phone.
func TestParseUserJID_DropsDevicePart(t *testing.T) {
	t.Parallel()

	cases := map[string]string{
		"33612345678:12@s.whatsapp.net": "33612345678@s.whatsapp.net",
		"987654321:3@lid":               "987654321@lid",
	}

	for in, want := range cases {
		got, err := ParseUserJID(in)
		if err != nil || got.String() != want || got.Device != 0 {
			t.Errorf("ParseUserJID(%q) = %v, %v; want %s", in, got, err, want)
		}
	}

	for _, in := range []string{"33612345678:@s.whatsapp.net", "33612345678:x@s.whatsapp.net", "33612345678:1:2@s.whatsapp.net", ":1@s.whatsapp.net", "120363012345678901:1@g.us"} {
		if _, err := ParseUserJID(in); err == nil {
			t.Errorf("ParseUserJID(%q) accepted", in)
		}
	}
}

// TestSend_ReplyQuoteParticipantHasNoDevice pins that the quoted sender goes
// out without its device part.
func TestSend_ReplyQuoteParticipantHasNoDevice(t *testing.T) {
	t.Parallel()

	f := newManagerFixture(t)
	userID, _ := f.linkUser(t, "0001")
	s, c := f.live(t, userID)
	c.SendID, c.SendAt = sendMsgID, time.Unix(testNowTS, 0)

	quoted := Message{ID: replyQuotedID, ChatJID: testChatJID().String(), SenderJID: "15555550123:12@s.whatsapp.net", Text: "q"}

	if _, err := s.Send(context.Background(), testChatJID(), "yes", SendOptions{Reply: &quoted}); err != nil {
		t.Fatalf("Send: %v", err)
	}

	if got := c.Sent()[0].Context.GetParticipant(); got != changeSenderJID {
		t.Fatalf("participant = %q, want no device part", got)
	}
}
