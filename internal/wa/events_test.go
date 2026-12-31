package wa

import (
	"testing"
	"time"

	"go.mau.fi/whatsmeow/proto/waCommon"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/proto/waHistorySync"
	"go.mau.fi/whatsmeow/proto/waWeb"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	"google.golang.org/protobuf/proto"
)

const (
	// testChatUser is a fictional account number in the reserved 555 range.
	testChatUser = "15555550123"
	// testMsgID is a fictional message id.
	testMsgID = "3EB0TESTMSG0001"
	// testCaption is the caption every media message of the tests carries.
	testCaption = "look at this"
)

func testChatJID() types.JID { return types.NewJID(testChatUser, types.DefaultUserServer) }

func testInfo() types.MessageInfo {
	return types.MessageInfo{
		MessageSource: types.MessageSource{Chat: testChatJID(), Sender: testChatJID()},
		ID:            testMsgID,
		PushName:      "Alice",
		Timestamp:     time.Unix(testAnchorTS, 0),
	}
}

func TestMessageConversion_MediaKeepsOnlyKindAndCaption(t *testing.T) {
	t.Parallel()

	media := []byte("media-bytes-never-kept")
	url := "https://mmg.whatsapp.net/secret-media-url"

	cases := map[string]struct {
		msg      *waE2E.Message
		kind     string
		wantText string
	}{
		"image": {&waE2E.Message{ImageMessage: &waE2E.ImageMessage{
			Caption: new(testCaption), URL: new(url), JPEGThumbnail: media, MediaKey: media,
		}}, KindImage, testCaption},
		"video": {&waE2E.Message{VideoMessage: &waE2E.VideoMessage{
			Caption: new(testCaption), URL: new(url), JPEGThumbnail: media,
		}}, KindVideo, testCaption},
		"document": {&waE2E.Message{DocumentMessage: &waE2E.DocumentMessage{
			Caption: new(testCaption), URL: new(url), FileName: new("secret.pdf"),
		}}, KindDocument, testCaption},
		"audio": {&waE2E.Message{AudioMessage: &waE2E.AudioMessage{
			URL: new(url), MediaKey: media,
		}}, KindAudio, ""},
		"sticker": {&waE2E.Message{StickerMessage: &waE2E.StickerMessage{
			URL: new(url), PngThumbnail: media,
		}}, KindSticker, ""},
		"text": {&waE2E.Message{Conversation: new("hello")}, KindText, "hello"},
		"extended text": {&waE2E.Message{ExtendedTextMessage: &waE2E.ExtendedTextMessage{
			Text: new("hi"), JPEGThumbnail: media,
		}}, KindText, "hi"},
		"location": {&waE2E.Message{LocationMessage: &waE2E.LocationMessage{
			DegreesLatitude: new(1.0), JPEGThumbnail: media,
		}}, KindOther, ""},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			got, ok := convertMessage(testInfo(), tc.msg)
			if !ok {
				t.Fatal("message dropped, want kept")
			}

			want := Message{
				ID: testMsgID, ChatJID: testChatJID().String(), SenderJID: testChatJID().String(),
				SenderName: "Alice", Time: time.Unix(testAnchorTS, 0), Kind: tc.kind, Text: tc.wantText,
			}
			if got != want {
				t.Errorf("convertMessage = %+v, want %+v", got, want)
			}
		})
	}
}

func TestMessageConversion_UnwrapsAndSkipsProtocol(t *testing.T) {
	t.Parallel()

	wrapped := &waE2E.Message{EphemeralMessage: &waE2E.FutureProofMessage{
		Message: &waE2E.Message{ViewOnceMessage: &waE2E.FutureProofMessage{
			Message: &waE2E.Message{ImageMessage: &waE2E.ImageMessage{Caption: new(testCaption)}},
		}},
	}}
	if got, ok := convertMessage(testInfo(), wrapped); !ok || got.Kind != KindImage || got.Text != testCaption {
		t.Errorf("wrapped image = %+v, %v; want image with caption", got, ok)
	}

	skipped := map[string]*waE2E.Message{
		"nil":      nil,
		"protocol": {ProtocolMessage: &waE2E.ProtocolMessage{Type: waE2E.ProtocolMessage_REVOKE.Enum()}},
		"reaction": {ReactionMessage: &waE2E.ReactionMessage{Text: new("+1")}},
		"sender key only": {SenderKeyDistributionMessage: &waE2E.SenderKeyDistributionMessage{
			GroupID: new("g"),
		}},
	}
	for name, m := range skipped {
		if _, ok := convertMessage(testInfo(), m); ok {
			t.Errorf("%s: kept, want dropped", name)
		}
	}
}

func webMsg(id string, ts uint64, fromMe bool, m *waE2E.Message) *waHistorySync.HistorySyncMsg {
	return &waHistorySync.HistorySyncMsg{Message: &waWeb.WebMessageInfo{
		Key:              &waCommon.MessageKey{RemoteJID: new(testChatJID().String()), ID: new(id), FromMe: new(fromMe)},
		MessageTimestamp: new(ts),
		Message:          m,
	}}
}

func TestTranslate_HistoryKinds(t *testing.T) {
	t.Parallel()

	conv := &waHistorySync.Conversation{
		ID:          new(testChatJID().String()),
		Name:        new("Chat title"),
		UnreadCount: proto.Uint32(2),
		Messages: []*waHistorySync.HistorySyncMsg{
			webMsg("m1", uint64(testAnchorTS), false, &waE2E.Message{Conversation: new("a")}),
			webMsg("m2", uint64(testAnchorTS+1), true, &waE2E.Message{ImageMessage: &waE2E.ImageMessage{Caption: new(testCaption)}}),
		},
	}

	kinds := map[waHistorySync.HistorySync_HistorySyncType]historyKind{
		waHistorySync.HistorySync_ON_DEMAND:                      historyOnDemand,
		waHistorySync.HistorySync_RECENT_CONVERSATIONS_ON_DEMAND: historyRecent,
		waHistorySync.HistorySync_INITIAL_BOOTSTRAP:              historyBootstrap,
		waHistorySync.HistorySync_RECENT:                         historyPushed,
	}

	for typ, want := range kinds {
		checkHistoryEvent(t, typ, want, translate(&events.HistorySync{Data: &waHistorySync.HistorySync{
			SyncType: typ.Enum(), Conversations: []*waHistorySync.Conversation{conv},
		}}, testNow()))
	}
}

func checkHistoryEvent(t *testing.T, typ waHistorySync.HistorySync_HistorySyncType, want historyKind, evs []any) {
	t.Helper()

	if len(evs) != 1 {
		t.Fatalf("%v: %d events, want 1", typ, len(evs))
	}

	h, ok := evs[0].(historyEvent)
	if !ok {
		t.Fatalf("%v: event %T, want historyEvent", typ, evs[0])
	}

	if h.Kind != want || len(h.Chats) != 1 || len(h.Chats[0].Msgs) != 2 {
		t.Fatalf("%v: %+v, want kind %v with 1 chat of 2 messages", typ, h, want)
	}

	c := h.Chats[0]
	if c.JID != testChatJID().String() || c.Title != "Chat title" || c.Unread != 2 {
		t.Errorf("%v: chat %+v", typ, c)
	}

	if m := c.Msgs[1]; !m.FromMe || m.Kind != KindImage || m.Text != testCaption || m.ID != "m2" {
		t.Errorf("%v: message %+v", typ, m)
	}
}

func TestTranslate_SessionEvents(t *testing.T) {
	t.Parallel()

	cases := map[string]struct {
		in   any
		want any
	}{
		"logged out from phone":  {&events.LoggedOut{}, loggedOutEvent{Reason: ReasonLoggedOut}},
		"logged out on connect":  {&events.LoggedOut{OnConnect: true, Reason: events.ConnectFailureLoggedOut}, loggedOutEvent{Reason: ReasonLoggedOut}},
		"banned":                 {&events.LoggedOut{OnConnect: true, Reason: events.ConnectFailureUnknownLogout}, loggedOutEvent{Reason: ReasonBanned}},
		"main device gone":       {&events.LoggedOut{OnConnect: true, Reason: events.ConnectFailureMainDeviceGone}, loggedOutEvent{Reason: ReasonOther}},
		"temporary ban":          {&events.TemporaryBan{Expire: time.Hour}, temporaryBanEvent{Expire: time.Hour}},
		"stream replaced":        {&events.StreamReplaced{}, streamReplacedEvent{}},
		"connected":              {&events.Connected{}, connectedEvent{}},
		"recent-chats peer data": {peerAnswer(), recentAnswerEvent{}},
		"client outdated":        {&events.ClientOutdated{}, clientOutdatedEvent{}},
		"offline queue done":     {&events.OfflineSyncCompleted{Count: 12}, offlineCompletedEvent{Count: 12}},
		"unreadable message": {
			&events.UndecryptableMessage{Info: testInfo(), IsUnavailable: true},
			undecryptableEvent{Chat: testChatJID().String(), Unavailable: true},
		},
		"undecryptable message": {&events.UndecryptableMessage{Info: testInfo()}, undecryptableEvent{Chat: testChatJID().String()}},
		"revoke":                {protocolMsg(waE2E.ProtocolMessage_REVOKE, nil), revokeEvent{Chat: testChatJID().String(), ID: "target", Sender: testChatJID().String()}},
		"edit": {
			protocolMsg(waE2E.ProtocolMessage_MESSAGE_EDIT, &waE2E.Message{Conversation: new("fixed")}),
			editEvent{Chat: testChatJID().String(), ID: "target", Text: "fixed", Sender: testChatJID().String()},
		},
		"protocol without type": {&events.Message{Info: testInfo(), Message: &waE2E.Message{ProtocolMessage: &waE2E.ProtocolMessage{
			Key: &waCommon.MessageKey{ID: new("target")},
		}}}, nil},
	}

	for name, tc := range cases {
		evs := translate(tc.in, testNow())
		if tc.want == nil {
			if len(evs) != 0 {
				t.Errorf("%s: translate = %#v, want none", name, evs)
			}

			continue
		}

		if len(evs) != 1 || evs[0] != tc.want {
			t.Errorf("%s: translate = %#v, want [%#v]", name, evs, tc.want)
		}
	}

	if evs := translate(&events.Receipt{}, testNow()); len(evs) != 0 {
		t.Errorf("receipt: translate = %#v, want none", evs)
	}
}

func protocolMsg(typ waE2E.ProtocolMessage_Type, edited *waE2E.Message) *events.Message {
	return &events.Message{Info: testInfo(), Message: &waE2E.Message{ProtocolMessage: &waE2E.ProtocolMessage{
		Type:          typ.Enum(),
		Key:           &waCommon.MessageKey{ID: new("target")},
		EditedMessage: edited,
	}}}
}

func TestTranslate_RevokeCarriesSenderForms(t *testing.T) {
	t.Parallel()

	ev := protocolMsg(waE2E.ProtocolMessage_REVOKE, nil)
	ev.Info.Sender = types.NewADJID(testChatUser, 0, 7) // a device JID
	ev.Info.SenderAlt = types.NewJID("99990000123", types.HiddenUserServer)
	ev.Info.IsFromMe = true

	evs := translate(ev, testNow())

	want := revokeEvent{Chat: testChatJID().String(), ID: "target", Sender: testChatJID().String(), SenderAlt: "99990000123@lid", FromMe: true}
	if len(evs) != 1 || evs[0] != want {
		t.Errorf("translate = %#v, want [%#v]", evs, want)
	}
}

func TestTranslate_RawCountIncludesUnconverted(t *testing.T) {
	t.Parallel()

	conv := &waHistorySync.Conversation{
		ID: new(testChatJID().String()),
		Messages: []*waHistorySync.HistorySyncMsg{
			webMsg("r1", uint64(testAnchorTS), false, &waE2E.Message{ReactionMessage: &waE2E.ReactionMessage{Text: new("+1")}}),
		},
	}

	evs := translate(&events.HistorySync{Data: &waHistorySync.HistorySync{
		SyncType: waHistorySync.HistorySync_ON_DEMAND.Enum(), Conversations: []*waHistorySync.Conversation{conv},
	}}, testNow())

	h, ok := evs[0].(historyEvent)
	if !ok || len(h.Chats) != 1 || h.Chats[0].RawCount != 1 || len(h.Chats[0].Msgs) != 0 {
		t.Fatalf("translate = %#v, want one chat with RawCount 1 and no converted message", evs)
	}

	want := rawKey{ID: "r1", TS: testAnchorTS}
	if got := h.Chats[0].Oldest; got != want {
		t.Errorf("oldest raw key = %+v, want %+v", got, want)
	}
}

func peerAnswer() *events.Message {
	info := testInfo()
	info.IsFromMe = true

	return &events.Message{Info: info, Message: &waE2E.Message{ProtocolMessage: &waE2E.ProtocolMessage{
		Type: waE2E.ProtocolMessage_PEER_DATA_OPERATION_REQUEST_RESPONSE_MESSAGE.Enum(),
		PeerDataOperationRequestResponseMessage: &waE2E.PeerDataOperationRequestResponseMessage{
			PeerDataOperationRequestType: waE2E.PeerDataOperationRequestType_RECENT_CONVERSATIONS_ON_DEMAND_REQUEST.Enum(),
		},
	}}}
}

func TestTranslate_LiveMessage(t *testing.T) {
	t.Parallel()

	evs := translate(&events.Message{Info: testInfo(), Message: &waE2E.Message{Conversation: new("hi")}}, testNow())
	if len(evs) != 1 {
		t.Fatalf("translate = %#v, want one event", evs)
	}

	live, ok := evs[0].(liveEvent)
	if !ok || live.Msg.Text != "hi" || live.Msg.Kind != KindText {
		t.Errorf("translate = %#v, want a live text message", evs[0])
	}
}

// TestMessageConversion_SenderHasNoDevicePart pins that the stored sender id
// names the person: read_chat shows it as sender_id, which mentions reuse.
func TestMessageConversion_SenderHasNoDevicePart(t *testing.T) {
	t.Parallel()

	info := testInfo()
	info.Sender = types.NewADJID("15555550123", 0, 12)

	got, ok := convertMessage(info, &waE2E.Message{Conversation: new("hello")})
	if !ok || got.SenderJID != changeSenderJID {
		t.Fatalf("sender = %q, %v; want the id without device part", got.SenderJID, ok)
	}
}
