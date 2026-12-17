package wa

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sync"
	"time"

	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"

	"github.com/samber/whatsapp-mcp/internal/logerr"
	"github.com/samber/whatsapp-mcp/internal/msgbuf"
)

var (
	// ErrUnknownRecipient means the recipient is not a chat, contact or joined
	// group of the user: messaging numbers the user never wrote to is the main
	// reported ban trigger, so the server refuses it.
	ErrUnknownRecipient = errors.New("wa: recipient is not a known chat, contact or group")
	// ErrSendFailed means WhatsApp did not accept the message.
	ErrSendFailed = errors.New("wa: whatsapp did not accept the message")
	// ErrSendUnconfirmed means the send started but no confirmation came back
	// (timeout, cancellation): WhatsApp may still deliver the message.
	ErrSendUnconfirmed = errors.New("wa: send not confirmed")
)

// SendOptions are the optional parts of a text message. The zero value sends a
// plain message.
type SendOptions struct {
	// Reply is the held message the new one answers: its id, sender and text
	// fill the quote.
	Reply *Message
	// Mentions are the people the text names with "@<number>" tokens.
	Mentions []types.JID
}

// plain reports whether the message carries neither a quote nor a mention.
func (o SendOptions) plain() bool { return o.Reply == nil && len(o.Mentions) == 0 }

// SendResult is WhatsApp's answer to one sent message.
type SendResult struct {
	MessageID string
	Time      time.Time
}

// unconfirmedError is ErrSendUnconfirmed with its cause kept for errors.Is
// (context.Canceled tells a stopped call apart). Its text is the sentinel's
// alone: the cause can come from whatsmeow and name the recipient.
type unconfirmedError struct{ cause error }

func (e unconfirmedError) Error() string   { return ErrSendUnconfirmed.Error() }
func (e unconfirmedError) Unwrap() []error { return []error{ErrSendUnconfirmed, e.cause} }

// ResolveRecipient implements Session.
func (s *liveSession) ResolveRecipient(ctx context.Context, r Recipient) (types.JID, error) {
	if err := s.enter(ctx); err != nil {
		if errors.Is(err, errSessionGone) {
			ns, nerr := s.m.Session(ctx, s.userID)
			if nerr != nil {
				return types.JID{}, nerr
			}

			return ns.ResolveRecipient(ctx, r)
		}

		return types.JID{}, err
	}
	defer s.leave()

	if r.JID.User == "" || r.JID.Server == "" {
		return types.JID{}, ErrInvalidRecipient
	}

	known, err := s.knownChat(ctx, r.JID)
	if err != nil {
		return types.JID{}, publicErr(err)
	}

	if !known {
		return types.JID{}, ErrUnknownRecipient
	}

	return r.JID, nil
}

// knownChat reports whether jid is a chat the user already has: one held in
// memory or with a stored anchor, a contact of the session store, or a joined
// group. Only the group check asks WhatsApp, and it spends one request of the
// budget.
func (s *liveSession) knownChat(ctx context.Context, jid types.JID) (bool, error) {
	chat := jid.String()

	if len(s.m.buf.Messages(s.userID, chat, msgbuf.Cursor{}, 1)) > 0 ||
		slices.ContainsFunc(s.m.buf.Chats(s.userID, msgbuf.MaxChatsPerUser), func(c msgbuf.Chat) bool { return c.JID == chat }) {
		return true, nil
	}

	if _, ok, err := s.m.anchors.Lookup(ctx, s.userID, chat); err != nil {
		return false, fmt.Errorf("wa: read anchor: %w", err)
	} else if ok {
		return true, nil
	}

	if jid.Server == types.GroupServer {
		return s.joinedGroup(ctx, jid)
	}

	ci, err := s.client().Contact(ctx, jid)
	if err != nil {
		// Only the error's type: whatsmeow's errors can name a contact.
		s.m.log.WarnContext(ctx, "contact lookup failed", slog.String("user_id", s.userID), slog.String("error_type", logerr.Type(err)))

		return false, fmt.Errorf("wa: contact: %w", ErrPhoneUnavailable)
	}

	return isAddressBookEntry(ci), nil
}

// isAddressBookEntry reports whether a contact row comes from the user's
// address book. whatsmeow also writes a row holding only a push name (or a
// business name) for every sender it sees, group members included: those are
// strangers, and messaging strangers is the main reported ban trigger.
func isAddressBookEntry(ci types.ContactInfo) bool {
	return ci.FirstName != "" || ci.FullName != ""
}

// joinedGroup reports whether jid is a joined group. The group list comes from
// the batch's cache, else from WhatsApp's servers after taking one request
// from the budget.
func (s *liveSession) joinedGroup(ctx context.Context, jid types.JID) (bool, error) {
	groups, err := JoinedGroupsOnce(ctx, func() ([]types.JID, error) { return s.fetchGroups(ctx) })
	if err != nil {
		return false, err
	}

	return slices.Contains(groups, jid), nil
}

func (s *liveSession) fetchGroups(ctx context.Context) ([]types.JID, error) {
	if err := SpendPhoneRequest(ctx); err != nil {
		return nil, err
	}

	groups, err := s.client().JoinedGroups(ctx)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}

		// Only the error's type: whatsmeow's errors can name a group.
		s.m.log.WarnContext(ctx, "group list failed", slog.String("user_id", s.userID), slog.String("error_type", logerr.Type(err)))

		return nil, fmt.Errorf("wa: joined groups: %w", ErrPhoneUnavailable)
	}

	out := make([]types.JID, 0, len(groups))
	for _, g := range groups {
		if g != nil {
			out = append(out, g.JID)
		}
	}

	return out, nil
}

// groupCacheKey keys a batch's joined-groups cache in a context.
type groupCacheKey struct{}

// groupCache holds one batch's joined-group list once it was fetched.
type groupCache struct {
	mu     sync.Mutex
	groups []types.JID
	loaded bool
}

// WithGroupCache returns ctx carrying a joined-groups cache: ResolveRecipient
// calls under it ask WhatsApp for the group list at most once (one send batch).
func WithGroupCache(ctx context.Context) context.Context {
	return context.WithValue(ctx, groupCacheKey{}, &groupCache{})
}

// JoinedGroupsOnce returns the list cached in ctx, or calls load and caches a
// successful result. Without a cache in ctx it always calls load. Errors are
// not cached, so a later item can try again.
func JoinedGroupsOnce(ctx context.Context, load func() ([]types.JID, error)) ([]types.JID, error) {
	c, ok := ctx.Value(groupCacheKey{}).(*groupCache)
	if !ok {
		return load()
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	if c.loaded {
		return c.groups, nil
	}

	groups, err := load()
	if err != nil {
		return nil, err
	}

	c.groups, c.loaded = groups, true

	return groups, nil
}

// keepSent holds a message WhatsApp confirmed like a received one: in the
// buffer, which restarts the chat's window (a chat's messages are dropped that
// long after the last message received, sent or fetched), with its anchor
// noted. Nothing is kept once the session ended: its data was dropped.
func (s *liveSession) keepSent(msg Message) {
	s.evMu.RLock()
	defer s.evMu.RUnlock()

	if s.ended() {
		return
	}

	s.onLive(msg)
}

// HeldMessage implements Session.
func (s *liveSession) HeldMessage(chatJID, id string) (Message, bool) {
	m, ok := s.m.buf.Get(s.userID, chatJID, id)

	return Message(m), ok
}

// contextInfoOf is the ContextInfo of opts: the quoted message and the mention
// list. It is nil for a plain message, which then goes out as Conversation.
// own is the user's own id, the quoted sender of a message the user sent.
func contextInfoOf(opts SendOptions, own types.JID) *waE2E.ContextInfo {
	if opts.plain() {
		return nil
	}

	ci := &waE2E.ContextInfo{}

	if q := opts.Reply; q != nil {
		sender := nonADString(q.SenderJID)
		if q.FromMe {
			sender = own.ToNonAD().String()
		}

		ci.StanzaID = new(q.ID)
		ci.Participant = new(sender)
		ci.QuotedMessage = &waE2E.Message{Conversation: new(q.Text)}
	}

	for _, j := range opts.Mentions {
		ci.MentionedJID = append(ci.MentionedJID, j.String())
	}

	return ci
}

// textMessage is the wire message of a text: a Conversation when there is no
// context, so plain sends are unchanged, else an ExtendedTextMessage carrying
// it.
func textMessage(text string, ci *waE2E.ContextInfo) *waE2E.Message {
	if ci == nil {
		return &waE2E.Message{Conversation: new(text)}
	}

	return &waE2E.Message{ExtendedTextMessage: &waE2E.ExtendedTextMessage{Text: new(text), ContextInfo: ci}}
}

// Send implements Session. It sends one text message and nothing else: no
// presence, no typing state, no read receipt (the client seam has none).
func (s *liveSession) Send(ctx context.Context, to types.JID, text string, opts SendOptions) (SendResult, error) {
	if err := s.enter(ctx); err != nil {
		if errors.Is(err, errSessionGone) {
			ns, nerr := s.m.Session(ctx, s.userID)
			if nerr != nil {
				return SendResult{}, nerr
			}

			return ns.Send(ctx, to, text, opts)
		}

		return SendResult{}, err
	}
	defer s.leave()

	c := s.client()

	id, at, err := c.SendText(ctx, to, text, contextInfoOf(opts, c.OwnJID()))
	if err == nil {
		if at.IsZero() {
			at = s.m.now()
		}

		s.keepSent(Message{ID: id, ChatJID: to.String(), FromMe: true, Time: at, Kind: KindText, Text: text})

		return SendResult{MessageID: id, Time: at}, nil
	}

	return SendResult{}, s.sendError(ctx, err, "message not sent")
}

// ownOnly lets a buffer change through only for a message the user sent: the
// buffer never drops or rewrites another sender's message on the user's word.
func ownOnly(m msgbuf.Message) bool { return m.FromMe }

// Revoke implements Session. The revoke is built for the user's own message
// only (the client seam takes no sender), and the message leaves the buffer
// once WhatsApp accepted it.
func (s *liveSession) Revoke(ctx context.Context, chat types.JID, id string) (SendResult, error) {
	if err := s.enter(ctx); err != nil {
		if errors.Is(err, errSessionGone) {
			ns, nerr := s.m.Session(ctx, s.userID)
			if nerr != nil {
				return SendResult{}, nerr
			}

			return ns.Revoke(ctx, chat, id)
		}

		return SendResult{}, err
	}
	defer s.leave()

	rid, at, err := s.client().Revoke(ctx, chat, id)
	if err != nil {
		return SendResult{}, s.sendError(ctx, err, "message not revoked")
	}

	s.applyToBuffer(func() { s.m.buf.Revoke(s.userID, chat.String(), id, ownOnly) })

	return SendResult{MessageID: rid, Time: s.confirmedAt(at)}, nil
}

// Edit implements Session. The buffered text is replaced once WhatsApp
// accepted the edit; the message keeps its time.
func (s *liveSession) Edit(ctx context.Context, chat types.JID, id, text string) (SendResult, error) {
	if err := s.enter(ctx); err != nil {
		if errors.Is(err, errSessionGone) {
			ns, nerr := s.m.Session(ctx, s.userID)
			if nerr != nil {
				return SendResult{}, nerr
			}

			return ns.Edit(ctx, chat, id, text)
		}

		return SendResult{}, err
	}
	defer s.leave()

	eid, at, err := s.client().Edit(ctx, chat, id, text)
	if err != nil {
		return SendResult{}, s.sendError(ctx, err, "message not edited")
	}

	s.applyToBuffer(func() { s.m.buf.Edit(s.userID, chat.String(), id, text, ownOnly) })

	return SendResult{MessageID: eid, Time: s.confirmedAt(at)}, nil
}

// applyToBuffer runs change unless the session ended: its data was dropped,
// and nothing must be written back.
func (s *liveSession) applyToBuffer(change func()) {
	s.evMu.RLock()
	defer s.evMu.RUnlock()

	if s.ended() {
		return
	}

	change()
}

// confirmedAt is at, or now when WhatsApp's answer carried no time.
func (s *liveSession) confirmedAt(at time.Time) time.Time {
	if at.IsZero() {
		return s.m.now()
	}

	return at
}

// sendError maps the failure of an outbound message to the session's error:
// the session's own end first, then ErrSendUnconfirmed when WhatsApp may
// still have applied it, else ErrSendFailed. what names the failure in the
// log.
func (s *liveSession) sendError(ctx context.Context, err error, what string) error {
	if s.ended() {
		return publicErr(s.endErr)
	}

	// Only the error's type: whatsmeow's send errors can name the recipient.
	s.m.log.WarnContext(ctx, what, slog.String("user_id", s.userID), slog.String("error_type", logerr.Type(err)))

	switch {
	case errors.Is(err, ErrSendUnconfirmed), errors.Is(err, context.DeadlineExceeded), errors.Is(err, context.Canceled):
		return unconfirmedError{cause: err}
	case ctx.Err() != nil:
		return unconfirmedError{cause: ctx.Err()}
	}

	return ErrSendFailed
}
