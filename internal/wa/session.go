// Package wa is the seam between the MCP tools and the WhatsApp linked-device
// client: tools see only the Session and Provider interfaces and the errors
// below, so they can be tested with a fake.
package wa

import (
	"context"
	"errors"
	"time"

	"go.mau.fi/whatsmeow/types"
)

// Limits and timeouts of the read contract
// (docs/superpowers/specs/2026-12-04-read-chat-contract.md).
const (
	// DefaultReadLimit is the page size of read_chat when the caller sets
	// none: a screenful of conversation, small enough to stay within one
	// history request.
	DefaultReadLimit = 20
	// MaxReadLimit caps a read_chat page: whatsmeow recommends at most 50
	// messages per history request (BuildHistorySyncRequest).
	MaxReadLimit = 50
	// DefaultChatsLimit is the number of chats list_chats returns when the
	// caller sets none: the most recent chats fit in one answer.
	DefaultChatsLimit = 20
	// MaxChatsLimit caps list_chats and is the conversation count the
	// reconnect fill asks the phone for, so one fill serves any limit.
	MaxChatsLimit = 50
	// HistoryWaitTimeout bounds the wait for the phone's answer to a history
	// or chat-list request: online answers took 0.8-1.3 s in the spike, the
	// offline-phone case is unmeasured, and 20 s still fits an MCP client
	// timeout.
	HistoryWaitTimeout = 20 * time.Second
)

// Page sources.
const (
	// SourceBuffer marks a page served from the in-memory buffer only.
	SourceBuffer = "buffer"
	// SourcePhone marks a page that needed a request to the phone in this
	// call.
	SourcePhone = "phone"
)

// Session is one user's live WhatsApp connection.
type Session interface {
	// UserID is the app user id the session belongs to, never a JID.
	UserID() string
	// Chats returns up to limit recent chats, newest activity first. The
	// first call after a (re)connect asks the phone for the chat list. If
	// the phone does not answer, the list comes from stored anchors, the
	// buffer, contacts and groups, with Partial set. ErrPhoneUnavailable
	// comes only when that fallback list is empty too.
	Chats(ctx context.Context, limit int) (ChatList, error)
	// ReadChat returns up to limit messages of chatJID older than the
	// before cursor (the newest when before is empty), oldest first. A call
	// sends at most two phone requests: the chat-list fill on the first call
	// after a (re)connect, then one history request. Calls of one user
	// serialize, and each re-reads the buffer once it holds the lock. On
	// timeout, held messages older than before come back with
	// Page.Incomplete set; with none it returns ErrPhoneUnavailable. With no held message, no cursor
	// and no stored anchor it returns ErrChatNotLoaded.
	ReadChat(ctx context.Context, chatJID, before string, limit int) (Page, error)
	// Contacts lists up to limit contacts of the session store whose name or
	// number contains query (every contact when query is empty), ordered by
	// name. It sends nothing to the phone.
	Contacts(ctx context.Context, query string, limit int) ([]Contact, error)
	// Groups lists up to limit joined groups ordered by name. It asks
	// WhatsApp's servers once; a failed request is ErrPhoneUnavailable.
	Groups(ctx context.Context, limit int) ([]Group, error)
	// GroupMembers lists the members of one joined group. It asks WhatsApp's
	// servers once, then stores the answer on disk (ids, names, numbers and
	// admin flags, replacing the group's earlier rows); a failed write never
	// changes the answer. whatsmeow also caches the group in memory and stores
	// the id-to-number mappings it learns. A group id that is not a group chat
	// id is ErrInvalidGroup; a group the user is not in, or that does not exist,
	// is ErrNotGroupMember; any other failed request is ErrPhoneUnavailable.
	GroupMembers(ctx context.Context, groupJID string) (GroupMembers, error)
	// ResolveRecipient returns r's chat id when it is a chat the user already
	// has: held in memory or with a stored anchor, a contact, or a joined
	// group (the only check that asks WhatsApp, for one request of the
	// budget). Anything else is ErrUnknownRecipient.
	ResolveRecipient(ctx context.Context, r Recipient) (types.JID, error)
	// HeldMessage returns message id of chat when the buffer holds it. It
	// sends nothing and does not extend the chat's window.
	HeldMessage(chatJID, id string) (Message, bool)
	// Send sends one text message to a resolved chat, as a reply and with
	// mentions when opts says so. It sets no presence or typing state and sends
	// no read receipt. ErrSendFailed means WhatsApp did not accept it;
	// ErrSendUnconfirmed (wrapping the context error when the call ended) that
	// it may still be delivered.
	Send(ctx context.Context, to types.JID, text string, opts SendOptions) (SendResult, error)
	// Revoke deletes the user's own message id of chat for everyone. It never
	// names another sender, so it is never an admin delete in a group. On
	// success the message leaves the buffer, and the chat's window is not
	// extended. Errors are Send's: ErrSendFailed, ErrSendUnconfirmed.
	Revoke(ctx context.Context, chat types.JID, id string) (SendResult, error)
	// Edit replaces the text of the user's own message id of chat. On success
	// the buffered text is replaced and the message keeps its time. Errors are
	// Send's.
	Edit(ctx context.Context, chat types.JID, id, text string) (SendResult, error)
}

// Contact is one entry of the address book the session store holds. Name is
// untrusted third-party text.
type Contact struct {
	JID  string
	Name string
}

// Group is one joined group. Name is untrusted third-party text; Members counts
// the participants without naming them.
type Group struct {
	JID     string
	Name    string
	Members int
}

// ChatList is one list_chats answer.
type ChatList struct {
	// Chats are ordered by newest activity first.
	Chats []ChatSummary
	// Partial is true when the phone gave no chat list and the entries come
	// from what the server already holds (buffer, stored anchors, contacts,
	// groups). Entries from the contact and group sources carry no
	// last-message time.
	Partial bool
	// Stored is true when the phone was not asked at all: the list is the
	// buffer's chats and the stored anchors, newest first, with the
	// last-message time of each and an unread count only for chats the buffer
	// holds. Partial is true too.
	Stored bool
	// Throttled is true when the request budget refused the phone request, so
	// the phone was not asked.
	Throttled bool
	// PhoneRequests is the number of requests this call sent to the phone.
	PhoneRequests int
}

// ChatSummary is one entry of the chat list. Title is untrusted third-party
// text.
type ChatSummary struct {
	JID           string
	Title         string
	IsGroup       bool
	LastMessageAt time.Time
	// Unread is the phone's count at the last fill plus messages received
	// since.
	Unread int
}

// Message is one chat message held in memory. SenderName and Text are
// untrusted third-party text.
type Message struct {
	ID         string
	ChatJID    string
	SenderJID  string
	SenderName string
	FromMe     bool
	Time       time.Time
	// Kind is text, image, video, audio, document, sticker or other; Text
	// holds the body or the caption.
	Kind string
	Text string
}

// Page is one read_chat answer.
type Page struct {
	// Messages are ordered oldest first.
	Messages []Message
	// NextBefore is the opaque cursor for older messages; empty means the
	// phone holds no older messages. An empty page is valid only when the
	// phone answered with none.
	NextBefore string
	// Source is SourceBuffer or SourcePhone.
	Source string
	// Incomplete is true only when the phone did not answer in time and the
	// page holds just the buffered messages older than before: older
	// messages may be missing. NextBefore is then the cursor of the oldest
	// returned message, so a retry resumes from it.
	Incomplete bool
	// MayBeStale is true on a first page (empty before) while no newer
	// message for this chat has been confirmed this session, so the latest
	// messages may be missing. The per-chat state is raised when a first
	// page rests on a stored anchor. It clears when a live message or a
	// recent-chats answer for the chat arrives, and resets on reconnect. A
	// quiet chat stays MayBeStale on purpose. It is independent of
	// Incomplete: both can be true.
	MayBeStale bool
	// Throttled is true when the request budget refused a phone request this
	// call needed: the page holds only what the server already had, and
	// Incomplete is true with it.
	Throttled bool
	// PhoneRequests is the number of requests this call sent to the phone.
	PhoneRequests int
}

// Provider hands out the live Session of a user.
type Provider interface {
	// Session returns the user's session, or one of the errors below.
	Session(ctx context.Context, userID string) (Session, error)
}

var (
	// ErrNeedsPairing means the user's WhatsApp device is not linked, or was
	// logged out from the phone: the user must sign in again.
	ErrNeedsPairing = errors.New("wa: whatsapp is not linked")
	// ErrShuttingDown means the server is stopping and starts no new session.
	ErrShuttingDown = errors.New("wa: shutting down")
	// ErrSessionCapReached means the server already holds its maximum number
	// of live sessions.
	ErrSessionCapReached = errors.New("wa: session cap reached")
	// ErrPhoneUnavailable means the linked phone did not answer, so the
	// request cannot complete.
	ErrPhoneUnavailable = errors.New("wa: phone unavailable")
	// ErrChatNotLoaded means no message of the chat is held in the buffer, no
	// cursor was given and no anchor is stored for the chat, so there is no
	// message to page back from.
	ErrChatNotLoaded = errors.New("wa: chat not loaded")
	// ErrInvalidGroup means a group argument is not a group chat id. Its text
	// never quotes the input.
	ErrInvalidGroup = errors.New("wa: invalid group id")
	// ErrNotGroupMember means the user is not in the group, or no such group
	// exists: WhatsApp answers both the same way.
	ErrNotGroupMember = errors.New("wa: not a member of the group")
)
