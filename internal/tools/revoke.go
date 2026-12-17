package tools

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/jsonschema-go/jsonschema"
	"go.mau.fi/whatsmeow/types"

	"github.com/samber/whatsapp-mcp/internal/wa"
)

const (
	toolRevokeMessages = "revoke_messages"
	toolEditMessages   = "edit_messages"

	// Item statuses of the two tools.
	statusRevoked = "revoked"
	statusEdited  = "edited"

	// revokeWindow is how old a message may be for a delete-for-everyone: public
	// reports say WhatsApp accepts it for about 2 days (48 hours) after sending.
	// UNVERIFIED: whatsmeow has no such constant, so the value must be checked in
	// spike/ before the limit is quoted as fact. The margin of an hour keeps a
	// request from reaching WhatsApp after the limit.
	revokeWindow = 47 * time.Hour
	// editMargin is cut from wa.EditWindow: the message's time comes from the
	// sender's clock, and the request can wait up to a call's pauses before it
	// leaves, so an edit at the limit would be refused by WhatsApp.
	editMargin = 2 * time.Minute
	// editMaxAge is how old a message may be for an edit.
	editMaxAge = wa.EditWindow - editMargin
)

// Messages of revoke_messages and edit_messages items. They never quote the
// chat, the message id or the text.
const (
	msgChangeNotHeld   = "Read the chat with read_chat first, then pass the message id."
	msgRevokeNotOwn    = "Only your own messages can be deleted."
	msgEditNotOwn      = "Only your own messages can be edited."
	msgEditNotText     = "Only the text of a plain text message can be edited: captions and media cannot."
	msgRevokeTooOld    = "WhatsApp lets a message be deleted for everyone only about 2 days after it was sent, and this one is older. It cannot be deleted from here."
	msgEditTooOld      = "WhatsApp lets a message be edited only within 20 minutes after it was sent, and this server stops at 18 minutes to stay inside that limit. Send a new message instead."
	msgRevokeFailed    = "WhatsApp did not accept this deletion. Read the chat with read_chat to see whether the message is still there, then retry this item."
	msgEditFailed      = "WhatsApp did not accept this edit. Read the chat with read_chat to see the message's text, then retry this item."
	msgRevokeUncertain = "WhatsApp did not confirm this deletion: the outcome is unknown, the message may or may not be deleted. Do not retry on your own: ask the user, who can check on the phone."
	msgEditUncertain   = "WhatsApp did not confirm this edit: the outcome is unknown, the message may or may not be edited. Do not retry on your own: ask the user, who can check on the phone."
	msgCallEndedNoRefs = msgCallEndedBase + "."
)

// changeKind is what differs between revoke_messages and edit_messages: the
// refusals, the age limit and the call to the session.
type changeKind struct {
	batchKind
	notOwn, tooOld, failed, uncertain string
	maxAge                            time.Duration
	// textOnly makes the item refuse a message that is not plain text.
	textOnly bool
	call     func(ctx context.Context, sess wa.Session, chat types.JID, it changeItem) (wa.SendResult, error)
}

var (
	revokeKind = changeKind{
		batchKind: batchKind{tool: toolRevokeMessages, done: statusRevoked, callEnded: msgCallEndedNoRefs},
		notOwn:    msgRevokeNotOwn, tooOld: msgRevokeTooOld, failed: msgRevokeFailed, uncertain: msgRevokeUncertain,
		maxAge: revokeWindow,
		call: func(ctx context.Context, sess wa.Session, chat types.JID, it changeItem) (wa.SendResult, error) {
			return sess.Revoke(ctx, chat, it.messageID)
		},
	}
	editKind = changeKind{
		batchKind: batchKind{tool: toolEditMessages, done: statusEdited, callEnded: msgCallEndedNoRefs},
		notOwn:    msgEditNotOwn, tooOld: msgEditTooOld, failed: msgEditFailed, uncertain: msgEditUncertain,
		maxAge: editMaxAge, textOnly: true,
		call: func(ctx context.Context, sess wa.Session, chat types.JID, it changeItem) (wa.SendResult, error) {
			return sess.Edit(ctx, chat, it.messageID, it.text)
		},
	}
)

// changeItem is one item of either tool; text is empty for a revoke.
type changeItem struct {
	chat, messageID, text string
}

// changeTools registers revoke_messages and edit_messages, with send_messages'
// rule: only where some account may write.
func changeTools(s *Server) {
	if !s.deps.sendRegistered() {
		return
	}

	Register(s, Spec{
		Name:  toolRevokeMessages,
		Title: "Delete own WhatsApp messages for everyone",
		Description: "Deletes the user's own messages for everyone in the chat at once, up to " + strconv.Itoa(maxSendItems) + " per call; there is no preview and no undo. " +
			"Use it only when the user asks to delete a message they sent. Confirm with the user first: say which message you will delete. " +
			"chat is the chat id as in read_chat; message_id is the id of the message from read_chat in detailed format, so read the chat first. Only the user's own messages can be deleted (from_me true in read_chat), never someone else's, whatever the chat. " +
			"Recipients see \"This message was deleted\" in its place. Deleting cannot remove copies that were already delivered to notifications or backups. " +
			"WhatsApp accepts it only about 2 days after the message was sent: older messages come back failed. The deleted message leaves this server's memory too, so read_chat no longer shows it. " +
			"Each item gets its own result, never all-or-nothing: status revoked, failed (with error) or not_sent (not attempted: time limit, rate limit, unlink or the call ended); summary counts them. Retry only the indexes in remaining, after retry_after_seconds when it is set. A failed item whose error says the outcome is unknown: ask the user before retrying. " +
			"Each deletion is an outbound message: it follows the pacing and the hourly and daily quotas of send_messages (at least 2 seconds apart, within a call and across calls, counted with sends). " +
			"Sets no online or typing state and marks nothing as read.",
		Access: Destroy,
		// Charged per deletion inside the call, like a send.
		Free: true,
		Gate: s.deps.writeGate,
		Input: func(in *jsonschema.Schema) {
			items := property(in, "items")
			boundArray(items, 1, maxSendItems)

			boundString(items.Items, "chat", 1, maxRecipientLen)
			boundString(items.Items, "message_id", 1, maxMessageIDLen)
		},
	}, revokeMessagesHandler(s))

	Register(s, Spec{
		Name:  toolEditMessages,
		Title: "Edit own WhatsApp messages",
		Description: "Replaces the text of the user's own messages at once, up to " + strconv.Itoa(maxSendItems) + " per call; the old text is lost for the recipients and there is no undo. " +
			"Use it only when the user asks to correct a message they sent. Confirm with the user first: say which message you will change and to what. " +
			"chat is the chat id as in read_chat; message_id is the id of the message from read_chat in detailed format, so read the chat first. Only the user's own plain text messages can be edited (from_me true, kind text), never someone else's, and never a caption or media. text is the full new text, at most 4096 characters; the quote and mentions of the original message stay as they were. " +
			"Recipients see the new text with an \"Edited\" label. WhatsApp accepts an edit only within 20 minutes after the message was sent, and this server stops at 18 minutes to stay inside that limit: older messages come back failed. The new text replaces the old one in this server's memory too. " +
			"Each item gets its own result, never all-or-nothing: status edited, failed (with error) or not_sent (not attempted: time limit, rate limit, unlink or the call ended); summary counts them. Retry only the indexes in remaining, after retry_after_seconds when it is set. A failed item whose error says the outcome is unknown: ask the user before retrying. " +
			"Each edit is an outbound message: it follows the pacing and the hourly and daily quotas of send_messages (at least 2 seconds apart, within a call and across calls, counted with sends). " +
			"Sets no online or typing state and marks nothing as read. Text only: no media.",
		Access: Destroy,
		Free:   true,
		Gate:   s.deps.writeGate,
		Input: func(in *jsonschema.Schema) {
			items := property(in, "items")
			boundArray(items, 1, maxSendItems)

			boundString(items.Items, "chat", 1, maxRecipientLen)
			boundString(items.Items, "message_id", 1, maxMessageIDLen)
			boundString(items.Items, "text", 1, maxSendTextRunes)
		},
	}, editMessagesHandler(s))
}

type revokeItemIn struct {
	Chat      string `json:"chat" jsonschema:"Chat id as in read_chat: a WhatsApp id such as 120363012345678901@g.us, or a phone number with country code."`
	MessageID string `json:"message_id" jsonschema:"Id of the user's own message, from read_chat in detailed format."`
}

type revokeMessagesIn struct {
	Items []revokeItemIn `json:"items" jsonschema:"The messages to delete, 1 to 10."`
}

type editItemIn struct {
	Chat      string `json:"chat" jsonschema:"Chat id as in read_chat: a WhatsApp id such as 120363012345678901@g.us, or a phone number with country code."`
	MessageID string `json:"message_id" jsonschema:"Id of the user's own text message, from read_chat in detailed format."`
	Text      string `json:"text" jsonschema:"The full new text, plain text, at most 4096 characters."`
}

type editMessagesIn struct {
	Items []editItemIn `json:"items" jsonschema:"The messages to edit, 1 to 10."`
}

type revokeItemResult struct {
	Index     int    `json:"index" jsonschema:"Position of the item in items, from 0."`
	Status    string `json:"status" jsonschema:"revoked, failed or not_sent (not attempted)."`
	MessageID string `json:"message_id,omitempty" jsonschema:"Id of the deleted message."`
	Error     string `json:"error,omitempty" jsonschema:"Why the message was not deleted, and what to do."`
}

type revokeMessagesOut struct {
	Results           []revokeItemResult `json:"results"`
	Summary           string             `json:"summary" jsonschema:"One line, e.g. 2 revoked, 1 failed: item 1."`
	Remaining         []int              `json:"remaining,omitempty" jsonschema:"Indexes of the items not attempted; retry only these."`
	RetryAfterSeconds int                `json:"retry_after_seconds,omitempty" jsonschema:"Wait this long before retrying the remaining items."`
}

func (o revokeMessagesOut) resultCount() int {
	n := 0

	for _, r := range o.Results {
		if r.Status == statusRevoked {
			n++
		}
	}

	return n
}

type editItemResult struct {
	Index     int    `json:"index" jsonschema:"Position of the item in items, from 0."`
	Status    string `json:"status" jsonschema:"edited, failed or not_sent (not attempted)."`
	MessageID string `json:"message_id,omitempty" jsonschema:"Id of the edited message."`
	Error     string `json:"error,omitempty" jsonschema:"Why the message was not edited, and what to do."`
}

type editMessagesOut struct {
	Results           []editItemResult `json:"results"`
	Summary           string           `json:"summary" jsonschema:"One line, e.g. 2 edited, 1 failed: item 1."`
	Remaining         []int            `json:"remaining,omitempty" jsonschema:"Indexes of the items not attempted; retry only these."`
	RetryAfterSeconds int              `json:"retry_after_seconds,omitempty" jsonschema:"Wait this long before retrying the remaining items."`
}

func (o editMessagesOut) resultCount() int {
	n := 0

	for _, r := range o.Results {
		if r.Status == statusEdited {
			n++
		}
	}

	return n
}

func revokeMessagesHandler(s *Server) func(context.Context, wa.Session, revokeMessagesIn) (revokeMessagesOut, error) {
	return func(ctx context.Context, sess wa.Session, in revokeMessagesIn) (revokeMessagesOut, error) {
		items := make([]changeItem, len(in.Items))
		for i, it := range in.Items {
			items[i] = changeItem{chat: it.Chat, messageID: it.MessageID}
		}

		b, err := runChange(ctx, s, sess, revokeKind, items)
		if err != nil {
			return revokeMessagesOut{}, err
		}

		out := revokeMessagesOut{Summary: summarizeAs(b.results, statusRevoked)}
		out.Remaining, out.RetryAfterSeconds = b.tail()

		for _, r := range b.results {
			out.Results = append(out.Results, revokeItemResult(r))
		}

		return out, nil
	}
}

func editMessagesHandler(s *Server) func(context.Context, wa.Session, editMessagesIn) (editMessagesOut, error) {
	return func(ctx context.Context, sess wa.Session, in editMessagesIn) (editMessagesOut, error) {
		items := make([]changeItem, len(in.Items))
		for i, it := range in.Items {
			items[i] = changeItem{chat: it.Chat, messageID: it.MessageID, text: it.Text}
		}

		b, err := runChange(ctx, s, sess, editKind, items)
		if err != nil {
			return editMessagesOut{}, err
		}

		out := editMessagesOut{Summary: summarizeAs(b.results, statusEdited)}
		out.Remaining, out.RetryAfterSeconds = b.tail()

		for _, r := range b.results {
			out.Results = append(out.Results, editItemResult(r))
		}

		return out, nil
	}
}

// runChange opens and runs one revoke or edit batch.
func runChange(ctx context.Context, s *Server, sess wa.Session, kind changeKind, items []changeItem) (*sendBatch, error) {
	b, err := s.openBatch(ctx, sess, len(items), kind.batchKind)
	if err != nil {
		return nil, err
	}

	for i, it := range items {
		b.results[i].Index = i

		if !b.change(ctx, i, kind, it) {
			break
		}
	}

	return b, nil
}

// change handles items[i] of a revoke or edit batch and reports whether the
// batch goes on. Every refusal that needs no WhatsApp request comes before the
// pause and the quota, so a refused item costs neither.
func (b *sendBatch) change(ctx context.Context, i int, kind changeKind, it changeItem) bool {
	chat, msg := b.checkChange(kind, it)
	if msg != "" {
		b.results[i].Status, b.results[i].Error = statusFailed, msg
		return true
	}

	return b.paced(ctx, i, nil, func(itemCtx context.Context) bool {
		_, err := kind.call(itemCtx, b.sess, chat, it)
		b.s.noteSend(b.userID, b.clock.Now())

		return b.changed(ctx, i, kind, it, err)
	})
}

// checkChange returns why the item cannot go, or "". The message must be held
// in the buffer of the chat it names (which also proves it belongs there), be
// the user's own, and be young enough for WhatsApp.
func (b *sendBatch) checkChange(kind changeKind, it changeItem) (types.JID, string) {
	if msg := checkChangeInput(kind, it); msg != "" {
		return types.JID{}, msg
	}

	rcpt, err := wa.ParseRecipient(it.chat)
	if err != nil {
		return types.JID{}, msgInvalidChat
	}

	held, ok := b.sess.HeldMessage(rcpt.JID.String(), it.messageID)

	switch {
	case !ok:
		return types.JID{}, msgChangeNotHeld
	case !held.FromMe:
		return types.JID{}, kind.notOwn
	case kind.textOnly && held.Kind != wa.KindText:
		return types.JID{}, msgEditNotText
	case b.clock.Now().Sub(held.Time) > kind.maxAge:
		// A message with no time reads as the oldest: it is refused.
		return types.JID{}, kind.tooOld
	}

	return rcpt.JID, ""
}

// checkChangeInput returns why the item's arguments are unusable, or "": the
// refusals that need neither the buffer nor the clock.
func checkChangeInput(kind changeKind, it changeItem) string {
	switch {
	case kind.textOnly && strings.TrimSpace(it.text) == "":
		return msgEmptyText
	case kind.textOnly && utf8.RuneCountInString(it.text) > maxSendTextRunes:
		return msgTextTooLong
	case len(it.chat) > maxRecipientLen:
		return msgInvalidChat
	case strings.TrimSpace(it.messageID) == "" || len(it.messageID) > maxMessageIDLen:
		// No message id is that long, so none is held.
		return msgChangeNotHeld
	}

	return ""
}

// changed records the outcome of the revoke or edit of items[i] and reports
// whether the batch goes on.
func (b *sendBatch) changed(ctx context.Context, i int, kind changeKind, it changeItem, err error) bool {
	r := &b.results[i]

	switch {
	case err == nil:
		// The id of the changed message, which the caller passed: the protocol
		// message WhatsApp answered with has no use for the assistant.
		r.Status, r.MessageID = kind.done, it.messageID

		return true
	case errors.Is(err, wa.ErrSendUnconfirmed), errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		// WhatsApp may have applied it. If the call itself ended, the next
		// item's pause stops the batch.
		r.Status, r.Error = statusFailed, kind.uncertain

		return true
	case errors.Is(err, wa.ErrSendFailed):
		r.Status, r.Error = statusFailed, kind.failed

		return true
	}

	return b.failure(ctx, i, err, true)
}
