package wa

import (
	"math"
	"time"

	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/proto/waHistorySync"
	"go.mau.fi/whatsmeow/proto/waWeb"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"

	"github.com/samber/whatsapp-mcp/internal/store"
)

// Message kinds. Media is never downloaded: a media message keeps only its kind
// and caption.
const (
	KindText     = "text"
	KindImage    = "image"
	KindVideo    = "video"
	KindAudio    = "audio"
	KindDocument = "document"
	KindSticker  = "sticker"
	KindOther    = "other"
)

// Session death reasons, a fixed set for the session_deaths_total metric.
const (
	// ReasonLoggedOut: the device was removed from the phone or logged out by
	// WhatsApp.
	ReasonLoggedOut = "logged_out"
	// ReasonBanned: WhatsApp ended the session for an account ban.
	ReasonBanned = "banned"
	// ReasonOther: any other logout reason WhatsApp gives.
	ReasonOther = "other"
)

// Kinds of unreadable message, a fixed set for the undecryptable_messages_total
// metric.
const (
	// UndecryptableFailed: a ciphertext arrived and did not decrypt.
	UndecryptableFailed = "undecryptable"
	// UndecryptableUnavailable: the sender sent no ciphertext for this device.
	UndecryptableUnavailable = "unavailable"
)

// Types of system entry of a history answer, a fixed set for the
// history_system_entries_total metric. A system entry is a chat event (security
// code change, group change, call) the phone sends in the message list: it has
// no message content, so it is never a message.
const (
	// SystemSecurity: the security code of a contact changed.
	SystemSecurity = "security"
	// SystemDevice: a contact's device list changed.
	SystemDevice = "device"
	// SystemGroup: a group member or setting changed.
	SystemGroup = "group"
	// SystemCall: a missed call.
	SystemCall = "call"
	// SystemOther: any other system entry.
	SystemOther = "other"
)

// The events below are what the whatsmeow adapter hands the Manager, already
// stripped to the fields it uses: the Manager never sees a whatsmeow event, so
// its tests deliver these directly.

// liveEvent is one message received live or from the offline queue.
type liveEvent struct{ Msg Message }

// historyKind tells which request, if any, a history push answers.
type historyKind int

const (
	// historyPushed: pushed by the phone without a request (pairing-time RECENT,
	// FULL and similar).
	historyPushed historyKind = iota
	// historyBootstrap: the pairing-time chat list (INITIAL_BOOTSTRAP); it
	// counts as the first fill.
	historyBootstrap
	// historyOnDemand: the answer to a history request for one chat.
	historyOnDemand
	// historyRecent: the answer to the recent-chats request.
	historyRecent
)

// historyChat is one conversation of a history push. Title is untrusted text.
type historyChat struct {
	JID     string
	Title   string
	IsGroup bool
	Unread  int
	LastAt  time.Time
	Msgs    []Message
	// RawCount is the number of messages the phone sent for the chat,
	// counting those not kept (reactions, protocol messages): an answer of
	// only such messages is not "no older messages".
	RawCount int
	// Oldest is the oldest of those raw messages (zero when none): paging
	// continues from it, so a block of messages not kept can be passed.
	Oldest rawKey
}

// rawKey positions a raw history message: id, from-me flag, unix seconds.
type rawKey struct {
	ID     string
	FromMe bool
	TS     int64
}

// olderThan reports whether k sorts before (ts, id), like a cursor.
func (k rawKey) olderThan(ts int64, id string) bool {
	if k.TS != ts {
		return k.TS < ts
	}

	return k.ID < id
}

// historyEvent is one decoded history push.
type historyEvent struct {
	Kind  historyKind
	Chats []historyChat
	// System counts the system entries of the push by System* type. Only the
	// count is kept: no entry is stored, so no id or text can leak.
	System map[string]int
}

// recentAnswerEvent is the phone's peer-data response to the recent-chats
// request. Its fields for conversations are unknown in this protocol version,
// so it only tells that the phone answered without data.
type recentAnswerEvent struct{}

// loggedOutEvent: the session is dead and must be deleted.
type loggedOutEvent struct{ Reason string }

// temporaryBanEvent: the account is banned for Expire (zero when unknown).
type temporaryBanEvent struct{ Expire time.Duration }

// streamReplacedEvent: another client connected with the same keys.
type streamReplacedEvent struct{}

// connectedEvent: the connection (re)opened.
type connectedEvent struct{}

// offlineCompletedEvent: the server finished delivering the events queued while
// the device was offline; Count is how many it sent. Queued messages arrive as
// ordinary liveEvents before it.
type offlineCompletedEvent struct{ Count int }

// undecryptableEvent: a message of Chat reached this device but cannot be read:
// either its ciphertext does not decrypt (Unavailable false), or the sender sent
// none for this device (Unavailable true). The message is lost to the buffer.
type undecryptableEvent struct {
	Chat        string
	Unavailable bool
}

// clientOutdatedEvent: WhatsApp refuses this client version.
type clientOutdatedEvent struct{}

// revokeEvent: message ID of Chat was deleted for everyone by its sender.
// Sender and SenderAlt are the sender's two address forms (phone number and
// LID, device part removed, either may be empty); FromMe marks the user's own.
type revokeEvent struct {
	Chat, ID, Sender, SenderAlt string
	FromMe                      bool
}

// editEvent: message ID of Chat now reads Text, per its sender (see
// revokeEvent for the sender fields).
type editEvent struct {
	Chat, ID, Text, Sender, SenderAlt string
	FromMe                            bool
}

// translate turns a whatsmeow event into the Manager's events; events the
// Manager does not use give none. It never keeps media bytes, links or keys. now
// bounds the times of a history push (see unixSeconds).
func translate(evt any, now time.Time) []any {
	switch e := evt.(type) {
	case *events.Message:
		return translateMessage(e)
	case *events.HistorySync:
		return []any{convertHistory(e.Data, now)}
	case *events.LoggedOut:
		return []any{loggedOutEvent{Reason: logoutReason(e)}}
	case *events.TemporaryBan:
		return []any{temporaryBanEvent{Expire: e.Expire}}
	case *events.StreamReplaced:
		return []any{streamReplacedEvent{}}
	case *events.Connected:
		return []any{connectedEvent{}}
	case *events.OfflineSyncCompleted:
		return []any{offlineCompletedEvent{Count: e.Count}}
	case *events.UndecryptableMessage:
		return []any{undecryptableEvent{Chat: e.Info.Chat.String(), Unavailable: e.IsUnavailable}}
	case *events.ClientOutdated:
		return []any{clientOutdatedEvent{}}
	default:
		return nil
	}
}

func translateMessage(e *events.Message) []any {
	if resp := e.Message.GetProtocolMessage().GetPeerDataOperationRequestResponseMessage(); resp != nil {
		if e.Info.IsFromMe && resp.GetPeerDataOperationRequestType() == waE2E.PeerDataOperationRequestType_RECENT_CONVERSATIONS_ON_DEMAND_REQUEST {
			return []any{recentAnswerEvent{}}
		}

		return nil
	}

	if ev, ok := revokeOrEdit(e.Info, unwrap(e.Message).GetProtocolMessage()); ok {
		return []any{ev}
	}

	m, ok := convertMessage(e.Info, e.Message)
	if !ok {
		return nil
	}

	return []any{liveEvent{Msg: m}}
}

// revokeOrEdit turns a "delete for everyone" or an edit into its event. The
// target is looked up in the same chat only. A protocol message with no
// explicit type is neither: REVOKE is the type's zero value.
func revokeOrEdit(info types.MessageInfo, pm *waE2E.ProtocolMessage) (any, bool) {
	id := pm.GetKey().GetID()
	if pm == nil || pm.Type == nil || id == "" {
		return nil, false
	}

	chat := info.Chat.String()
	sender, alt := nonAD(info.Sender), nonAD(info.SenderAlt)

	switch pm.GetType() { //nolint:exhaustive // only these two types change a buffered message
	case waE2E.ProtocolMessage_REVOKE:
		return revokeEvent{Chat: chat, ID: id, Sender: sender, SenderAlt: alt, FromMe: info.IsFromMe}, true
	case waE2E.ProtocolMessage_MESSAGE_EDIT:
		if _, text, ok := content(unwrap(pm.GetEditedMessage())); ok {
			return editEvent{Chat: chat, ID: id, Text: text, Sender: sender, SenderAlt: alt, FromMe: info.IsFromMe}, true
		}
	}

	return nil, false
}

// nonAD returns jid without its device part, "" for an empty JID.
func nonAD(jid types.JID) string {
	if jid.IsEmpty() {
		return ""
	}

	return jid.ToNonAD().String()
}

// logoutReason maps WhatsApp's logout reason to the fixed metric set: 406 is
// called BANNED by WhatsApp Web; 403 (LOCKED) happens for both bans and phone
// switches, so it stays "other".
func logoutReason(e *events.LoggedOut) string {
	switch {
	case !e.OnConnect || e.Reason == events.ConnectFailureLoggedOut:
		return ReasonLoggedOut
	case e.Reason == events.ConnectFailureUnknownLogout:
		return ReasonBanned
	default:
		return ReasonOther
	}
}

// convertMessage keeps a message's ids, time, kind and text or caption. It
// drops protocol messages, reactions and key distributions (ok false).
func convertMessage(info types.MessageInfo, msg *waE2E.Message) (Message, bool) {
	kind, text, ok := content(unwrap(msg))
	if !ok {
		return Message{}, false
	}

	out := Message{
		ID:         info.ID,
		ChatJID:    info.Chat.String(),
		SenderName: info.PushName,
		FromMe:     info.IsFromMe,
		Time:       info.Timestamp,
		Kind:       kind,
		Text:       text,
	}
	if !info.Sender.IsEmpty() {
		// The person's id, without device part: read_chat shows it as
		// sender_id, which mentions and quotes reuse.
		out.SenderJID = info.Sender.ToNonAD().String()
	}

	return out, true
}

// maxUnwrapDepth bounds the wrapper chain unwrap follows: real messages nest two
// or three wrappers, and a crafted message must not loop forever.
const maxUnwrapDepth = 8

// unwrap returns the message inside ephemeral, view-once, edit, device-sent
// and document-with-caption wrappers.
func unwrap(m *waE2E.Message) *waE2E.Message {
	for range maxUnwrapDepth {
		var inner *waE2E.Message

		switch {
		case m.GetEphemeralMessage() != nil:
			inner = m.GetEphemeralMessage().GetMessage()
		case m.GetViewOnceMessage() != nil:
			inner = m.GetViewOnceMessage().GetMessage()
		case m.GetViewOnceMessageV2() != nil:
			inner = m.GetViewOnceMessageV2().GetMessage()
		case m.GetViewOnceMessageV2Extension() != nil:
			inner = m.GetViewOnceMessageV2Extension().GetMessage()
		case m.GetDocumentWithCaptionMessage() != nil:
			inner = m.GetDocumentWithCaptionMessage().GetMessage()
		case m.GetEditedMessage() != nil:
			inner = m.GetEditedMessage().GetMessage()
		case m.GetDeviceSentMessage() != nil:
			inner = m.GetDeviceSentMessage().GetMessage()
		default:
			return m
		}

		if inner == nil {
			return m
		}

		m = inner
	}

	return m
}

// content returns the kind and the text or caption of m. Media fields other
// than the caption (links, keys, thumbnails, file names) are never read.
func content(m *waE2E.Message) (kind, text string, ok bool) {
	switch {
	case m == nil:
		return "", "", false
	case m.Conversation != nil:
		return KindText, m.GetConversation(), true
	case m.GetExtendedTextMessage() != nil:
		return KindText, m.GetExtendedTextMessage().GetText(), true
	case m.GetImageMessage() != nil:
		return KindImage, m.GetImageMessage().GetCaption(), true
	case m.GetVideoMessage() != nil:
		return KindVideo, m.GetVideoMessage().GetCaption(), true
	case m.GetDocumentMessage() != nil:
		return KindDocument, m.GetDocumentMessage().GetCaption(), true
	case m.GetAudioMessage() != nil:
		return KindAudio, "", true
	case m.GetStickerMessage() != nil:
		return KindSticker, "", true
	case m.GetProtocolMessage() != nil, m.GetReactionMessage() != nil,
		m.GetSenderKeyDistributionMessage() != nil, m.GetEncReactionMessage() != nil,
		m.GetPollUpdateMessage() != nil, m.GetKeepInChatMessage() != nil:
		return "", "", false
	default:
		return KindOther, "", true
	}
}

// historyKinds maps the history sync types that answer a request; every
// other type is a push.
var historyKinds = map[waHistorySync.HistorySync_HistorySyncType]historyKind{
	waHistorySync.HistorySync_ON_DEMAND:                      historyOnDemand,
	waHistorySync.HistorySync_RECENT_CONVERSATIONS_ON_DEMAND: historyRecent,
	waHistorySync.HistorySync_INITIAL_BOOTSTRAP:              historyBootstrap,
}

// unixSeconds returns a time of a history push in unix seconds, or false when it
// is further past now than an anchor may be. The phone states no unit: a value in
// milliseconds would put its chat first in the list, ahead of every real message.
func unixSeconds(ts uint64, now time.Time) (int64, bool) {
	if ts > math.MaxInt64 {
		return 0, false
	}

	sec := int64(ts)

	return sec, sec <= now.Add(store.MaxAnchorClockSkew).Unix()
}

// convertHistory decodes a history push: per conversation its id, title,
// unread count and messages. A message with an impossible time is dropped: it has
// no place in the chat's order.
func convertHistory(hs *waHistorySync.HistorySync, now time.Time) historyEvent {
	out := historyEvent{Kind: historyKinds[hs.GetSyncType()]}

	for _, conv := range hs.GetConversations() {
		chat, err := types.ParseJID(conv.GetID())
		if err != nil {
			continue
		}

		hc := historyChat{
			JID:      chat.String(),
			Title:    conv.GetName(),
			IsGroup:  chat.Server == types.GroupServer,
			Unread:   int(conv.GetUnreadCount()),
			RawCount: len(conv.GetMessages()),
		}

		if ts, ok := unixSeconds(conv.GetConversationTimestamp(), now); ok && ts > 0 {
			hc.LastAt = time.Unix(ts, 0)
		}

		for _, hm := range conv.GetMessages() {
			hc.Oldest = olderKey(hc.Oldest, hm.GetMessage(), now)

			if m, ok := convertWebMessage(chat, hm.GetMessage(), now); ok {
				hc.Msgs = append(hc.Msgs, m)

				if m.Time.After(hc.LastAt) {
					hc.LastAt = m.Time
				}

				continue
			}

			if typ, ok := systemType(hm.GetMessage()); ok {
				if out.System == nil {
					out.System = make(map[string]int)
				}

				out.System[typ]++
			}
		}

		out.Chats = append(out.Chats, hc)
	}

	return out
}

// systemType returns the System* type of a history entry that is a system
// event: it carries a stub type and no message content. An entry with a
// message is not one, whatever its stub type.
func systemType(wm *waWeb.WebMessageInfo) (string, bool) {
	if wm == nil || wm.MessageStubType == nil || wm.GetMessageStubType() == waWeb.WebMessageInfo_UNKNOWN {
		return "", false
	}

	if _, _, ok := content(unwrap(wm.GetMessage())); ok {
		return "", false
	}

	return classifyStub(wm.GetMessageStubType()), true
}

// classifyStub maps a stub type to its System* type. The sets are the ones of
// the read_chat_notifications design; every other stub is SystemOther.
func classifyStub(st waWeb.WebMessageInfo_StubType) string {
	switch st { //nolint:exhaustive // every stub type not listed is SystemOther
	case waWeb.WebMessageInfo_E2E_IDENTITY_CHANGED:
		return SystemSecurity
	case waWeb.WebMessageInfo_E2E_DEVICE_CHANGED:
		return SystemDevice
	case waWeb.WebMessageInfo_GROUP_PARTICIPANT_ADD,
		waWeb.WebMessageInfo_GROUP_PARTICIPANT_ADD_REQUEST_JOIN,
		waWeb.WebMessageInfo_GROUP_PARTICIPANT_ACCEPT,
		waWeb.WebMessageInfo_GROUP_PARTICIPANT_LINKED_GROUP_JOIN,
		waWeb.WebMessageInfo_GROUP_PARTICIPANT_REMOVE,
		waWeb.WebMessageInfo_GROUP_PARTICIPANT_LEAVE,
		waWeb.WebMessageInfo_GROUP_PARTICIPANT_PROMOTE,
		waWeb.WebMessageInfo_GROUP_PARTICIPANT_DEMOTE,
		waWeb.WebMessageInfo_GROUP_CHANGE_SUBJECT,
		waWeb.WebMessageInfo_GROUP_CHANGE_DESCRIPTION:
		return SystemGroup
	case waWeb.WebMessageInfo_CALL_MISSED_VOICE,
		waWeb.WebMessageInfo_CALL_MISSED_VIDEO,
		waWeb.WebMessageInfo_CALL_MISSED_GROUP_VOICE,
		waWeb.WebMessageInfo_CALL_MISSED_GROUP_VIDEO:
		return SystemCall
	default:
		return SystemOther
	}
}

// olderKey returns the older of cur and wm's key; wm without an id or with an
// impossible time is skipped.
func olderKey(cur rawKey, wm *waWeb.WebMessageInfo, now time.Time) rawKey {
	ts, ok := unixSeconds(wm.GetMessageTimestamp(), now)
	k := rawKey{ID: wm.GetKey().GetID(), FromMe: wm.GetKey().GetFromMe(), TS: ts}

	if !ok || k.ID == "" || k.TS <= 0 {
		return cur
	}

	if cur.ID == "" || k.olderThan(cur.TS, cur.ID) {
		return k
	}

	return cur
}

// convertWebMessage converts one history message of chat; false for one without
// an id, with an impossible time or that holds no message.
func convertWebMessage(chat types.JID, wm *waWeb.WebMessageInfo, now time.Time) (Message, bool) {
	key := wm.GetKey()

	ts, ok := unixSeconds(wm.GetMessageTimestamp(), now)
	if !ok || key.GetID() == "" {
		return Message{}, false
	}

	info := types.MessageInfo{
		MessageSource: types.MessageSource{Chat: chat, IsFromMe: key.GetFromMe()},
		ID:            key.GetID(),
		PushName:      wm.GetPushName(),
		Timestamp:     time.Unix(ts, 0),
	}

	switch {
	case wm.GetParticipant() != "":
		if p, err := types.ParseJID(wm.GetParticipant()); err == nil {
			info.Sender = p
		}
	case key.GetParticipant() != "":
		if p, err := types.ParseJID(key.GetParticipant()); err == nil {
			info.Sender = p
		}
	case !info.IsFromMe:
		info.Sender = chat
	}

	return convertMessage(info, wm.GetMessage())
}
