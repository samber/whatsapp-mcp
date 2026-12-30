package wa

import (
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sync"
	"time"

	"go.mau.fi/whatsmeow/types"

	"github.com/samber/whatsapp-mcp/internal/logerr"
	"github.com/samber/whatsapp-mcp/internal/msgbuf"
	"github.com/samber/whatsapp-mcp/internal/store"
)

// answerQueue is how many phone answers a waiting request can have queued:
// late answers of earlier timed-out requests can arrive back to back before
// the waiting call reads them, and a full queue would drop the real answer.
const answerQueue = 8

// cursorVersion is the version field of the before cursor, so a later format
// can refuse old cursors cleanly.
const cursorVersion = 1

// liveSession is one user's connection. It implements Session. Its phone
// requests (history and recent chats) go one at a time through sem: concurrent
// calls serialize, and each re-reads the buffer once it holds the slot, so an
// answer that landed meanwhile is used without a new request.
type liveSession struct {
	m      *Manager
	userID string

	// ready closes once the first connection attempt ended; readyErr is its
	// outcome, set before the close.
	ready    chan struct{}
	readyErr error
	// done closes when the session leaves the manager; endErr, set before the
	// close, is what calls on it return.
	done    chan struct{}
	endOnce sync.Once
	endErr  error
	// sem is the per-user phone-request slot.
	sem chan struct{}
	// evMu orders event handlers against the end of the session: handlers
	// hold it shared and drop the event once done is closed; quiesce takes it
	// exclusively after end, so no handler still writes the buffer or the
	// anchors when the session's data is dropped.
	evMu sync.RWMutex

	mu        sync.Mutex
	c         client
	lastUsed  time.Time
	inflight  int
	connected bool
	// connects counts Connected events: from the second one on, the
	// connection was reopened and the per-connection state resets.
	connects int
	// filled is set once the recent-chats fill was attempted on this
	// connection; fillOK once the phone answered it with data.
	filled, fillOK bool
	// stale marks chats whose first page rests on a stored anchor with no
	// newer message confirmed on this connection (Page.MayBeStale).
	stale map[string]bool
	// confirmed marks chats with a live or recent-chats message on this
	// connection.
	confirmed map[string]bool
	// late counts, per chat, the history requests of this connection that
	// timed out and whose answer has not arrived yet: an empty answer may be
	// theirs, so it does not end the paging of a later request.
	late     map[string]int
	banned   bool
	banUntil time.Time
	// groupsAt is the time of the last group refresh attempt of this session,
	// zero before the first.
	groupsAt time.Time
	// offlineDone closes when the server finished delivering the events queued
	// while the device was offline; offlineClosed tells it did. A reconnection
	// starts a new one.
	offlineDone   chan struct{}
	offlineClosed bool
	// gaps marks chats where a message reached this session unreadable: their
	// newest messages may be missing for the rest of the session, whatever
	// arrives later.
	gaps map[string]bool
	// wait is the phone request in flight, nil when none.
	wait *phoneWait
}

var _ Session = (*liveSession)(nil)

// phoneWait is one outstanding phone request. Answers match by chat id (for
// history) or by kind (recent chats): matching the request's session id is
// unverified.
type phoneWait struct {
	recent bool
	chat   string
	ch     chan phoneAnswer
}

// phoneAnswer is the phone's answer: msgs is the raw message count of a
// history answer and oldest its oldest raw message; data is false for a
// recent-chats answer that carried no chat list.
type phoneAnswer struct {
	msgs   int
	oldest rawKey
	data   bool
}

func newLiveSession(m *Manager, userID string) *liveSession {
	return &liveSession{
		m:         m,
		userID:    userID,
		ready:     make(chan struct{}),
		done:      make(chan struct{}),
		sem:       make(chan struct{}, 1),
		stale:     make(map[string]bool),
		confirmed: make(map[string]bool),
		late:      make(map[string]int),

		offlineDone: make(chan struct{}),
		gaps:        make(map[string]bool),
	}
}

// attach sets the client and registers the event handler, before any
// connection, so the offline queue is not missed.
func (s *liveSession) attach(c client, connects int) {
	s.mu.Lock()
	s.c = c
	s.connects = connects
	s.mu.Unlock()

	c.AddEventHandler(s.handle)
}

// isConnected reports whether the first connection attempt succeeded.
func (s *liveSession) isConnected() bool {
	s.mu.Lock()
	defer s.mu.Unlock()

	return s.connected
}

func (s *liveSession) client() client {
	s.mu.Lock()
	defer s.mu.Unlock()

	return s.c
}

func (s *liveSession) fail(err error) {
	s.readyErr = err
	close(s.ready)
	s.end(err)
}

func (s *liveSession) succeed() {
	s.mu.Lock()
	s.connected = true
	// A new session counts as used now, so a sweep cannot see it idle.
	s.lastUsed = s.m.now()
	s.mu.Unlock()

	close(s.ready)
}

// end closes the session with err for later calls; only the first call wins
// and reports true.
func (s *liveSession) end(err error) bool {
	first := false

	s.endOnce.Do(func() {
		s.endErr = err
		close(s.done)

		first = true
	})

	return first
}

// ended reports whether the session left the manager.
func (s *liveSession) ended() bool {
	select {
	case <-s.done:
		return true
	default:
		return false
	}
}

// quiesce waits for the event handlers running on the session; call it after
// end.
func (s *liveSession) quiesce() {
	s.evMu.Lock()
	s.evMu.Unlock() //nolint:staticcheck // SA2001: an empty critical section waits for the shared holders
}

func (s *liveSession) touch() {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.lastUsed = s.m.now()
}

// idleSince returns how long the session has been idle; a session still
// connecting or serving a call is never idle.
func (s *liveSession) idleSince(now time.Time) time.Duration {
	s.mu.Lock()
	defer s.mu.Unlock()

	if !s.connected || s.inflight > 0 {
		return 0
	}

	return now.Sub(s.lastUsed)
}

func (s *liveSession) status() Status {
	s.mu.Lock()
	defer s.mu.Unlock()

	switch {
	case s.bannedLocked(s.m.now()):
		return StatusTemporarilyBanned
	case !s.connected:
		return StatusConnecting
	default:
		return StatusLinked
	}
}

// bannedLocked reports whether a ban is in force at now. Caller holds s.mu.
func (s *liveSession) bannedLocked(now time.Time) bool {
	return s.banned && (s.banUntil.IsZero() || now.Before(s.banUntil))
}

// UserID implements Session.
func (s *liveSession) UserID() string { return s.userID }

// enter starts a call: it refuses on a closed or banned session, else counts
// the call in flight. Once a ban with a known end has expired, the session is
// closed (WhatsApp refused its socket) and errSessionGone sends the caller to
// a fresh connection.
func (s *liveSession) enter(ctx context.Context) error {
	if s.ended() {
		return s.endErr
	}

	s.mu.Lock()

	now := s.m.now()
	if s.bannedLocked(now) {
		until := s.banUntil
		s.mu.Unlock()

		return &TemporaryBanError{Until: until}
	}

	if s.banned {
		s.mu.Unlock()

		if s.m.remove(s) {
			s.m.disconnect(ctx, s, errSessionGone)
		}

		return errSessionGone
	}

	s.inflight++
	s.mu.Unlock()

	return nil
}

// publicErr maps an ending seen in the middle of a call to a public error: the
// session closed without the user being unlinked, so the phone is out of reach
// for this call.
func publicErr(err error) error {
	if errors.Is(err, errSessionGone) {
		return ErrPhoneUnavailable
	}

	return err
}

func (s *liveSession) leave() {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.inflight--
	s.lastUsed = s.m.now()
}

// acquire takes the per-user phone-request slot.
func (s *liveSession) acquire(ctx context.Context) error {
	select {
	case s.sem <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	case <-s.done:
		return s.endErr
	}
}

func (s *liveSession) release() { <-s.sem }

// Chats implements Session.
func (s *liveSession) Chats(ctx context.Context, limit int) (ChatList, error) {
	if err := s.enter(ctx); err != nil {
		if errors.Is(err, errSessionGone) {
			return s.retry(ctx, func(ns Session) (ChatList, error) { return ns.Chats(ctx, limit) })
		}

		return ChatList{}, err
	}
	defer s.leave()

	ctx, st := withStats(ctx)
	list, err := s.chats(ctx, clamp(limit, DefaultChatsLimit, MaxChatsLimit))
	list.PhoneRequests, list.Throttled = st.snapshot()

	return list, publicErr(err)
}

// ReadChat implements Session.
func (s *liveSession) ReadChat(ctx context.Context, chatJID, before string, limit int) (Page, error) {
	if err := s.enter(ctx); err != nil {
		if errors.Is(err, errSessionGone) {
			return retryPage(ctx, s, func(ns Session) (Page, error) { return ns.ReadChat(ctx, chatJID, before, limit) })
		}

		return Page{}, err
	}
	defer s.leave()

	ctx, st := withStats(ctx)
	page, err := s.readChat(ctx, chatJID, before, clamp(limit, DefaultReadLimit, MaxReadLimit))
	page.PhoneRequests, _ = st.snapshot()

	return page, publicErr(err)
}

// retry runs fn on a fresh session of the same user: the handle the caller
// holds was closed without unlinking (idle, replaced).
func (s *liveSession) retry(ctx context.Context, fn func(Session) (ChatList, error)) (ChatList, error) {
	ns, err := s.m.Session(ctx, s.userID)
	if err != nil {
		return ChatList{}, err
	}

	return fn(ns)
}

func retryPage(ctx context.Context, s *liveSession, fn func(Session) (Page, error)) (Page, error) {
	ns, err := s.m.Session(ctx, s.userID)
	if err != nil {
		return Page{}, err
	}

	return fn(ns)
}

func clamp(v, def, maxV int) int {
	if v <= 0 {
		return def
	}

	return min(v, maxV)
}

func (s *liveSession) chats(ctx context.Context, limit int) (ChatList, error) {
	s.awaitOfflineSync(ctx)
	s.refreshGroupsIfStale(ctx)

	if err := s.acquire(ctx); err != nil {
		return ChatList{}, err
	}
	defer s.release()

	// Until the phone has answered on this connection, the chats the server
	// already holds answer the call: a list needs no phone request, which keeps
	// the traffic to WhatsApp to what a read of a chat needs. Only a server that
	// knows no chat asks the phone.
	s.mu.Lock()
	answered := s.fillOK
	s.mu.Unlock()

	if !answered {
		if list, ok := s.storedChats(ctx, limit); ok {
			return list, nil
		}
	}

	if err := s.fillOnce(ctx); err != nil {
		return ChatList{}, err
	}

	s.mu.Lock()
	ok := s.fillOK
	s.mu.Unlock()

	if ok {
		list := summaries(s.m.buf.Chats(s.userID, limit))
		s.resolveTitles(ctx, list)

		return ChatList{Chats: list}, nil
	}

	return s.partialChats(ctx, limit)
}

// fillOnce sends the recent-chats request once per connection, or again once
// the filled data expired from the buffer. A failed or timed-out fill counts
// as attempted. Caller holds the request slot.
func (s *liveSession) fillOnce(ctx context.Context) error {
	s.mu.Lock()
	if s.fillOK && !s.m.buf.Filled(s.userID) {
		s.filled, s.fillOK = false, false
	}

	need := !s.filled
	s.filled = true
	c := s.c
	s.mu.Unlock()

	if !need {
		return nil
	}

	_, err := s.request(ctx, &phoneWait{recent: true, ch: make(chan phoneAnswer, answerQueue)},
		func() error { return c.RequestRecentChats(ctx, MaxChatsLimit) }, nil)
	if isThrottled(err) {
		// Not asked, so not attempted: a later call with budget asks again.
		s.mu.Lock()
		s.filled = false
		s.mu.Unlock()

		return nil
	}

	return err
}

// request registers w, sends the request and waits for its answer, the
// timeout, the caller or the session's end. accept (nil accepts all) rejects
// an answer that cannot be this request's, such as the late answer of an
// earlier request in the same chat: the wait goes on. A nil answer means no
// answer in time; a send failure counts as no answer. Caller holds the
// request slot.
func (s *liveSession) request(ctx context.Context, w *phoneWait, send func() error, accept func(phoneAnswer) bool) (*phoneAnswer, error) {
	// One token per phone request, asked before anything is sent.
	if err := SpendPhoneRequest(ctx); err != nil {
		statsOf(ctx).markThrottled()

		return nil, err
	}

	statsOf(ctx).addSent()

	s.mu.Lock()
	s.wait = w
	s.mu.Unlock()

	defer func() {
		s.mu.Lock()
		if s.wait == w {
			s.wait = nil
		}
		s.mu.Unlock()
	}()

	if err := send(); err != nil {
		// Only the error's type: whatsmeow's send errors can name the
		// recipient device, and JIDs are never logged.
		s.m.log.WarnContext(ctx, "phone request not sent", slog.String("user_id", s.userID), slog.String("error_type", logerr.Type(err)))
		return nil, nil
	}

	timer := time.NewTimer(s.m.cfg.HistoryWait)
	defer timer.Stop()

	for {
		select {
		case a := <-w.ch:
			if accept == nil || accept(a) {
				return &a, nil
			}
		case <-timer.C:
			if w.chat != "" {
				s.noteLate(w.chat)
			}

			return nil, nil
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-s.done:
			return nil, s.endErr
		}
	}
}

// partialChats lists chats from what the server knows without the phone:
// buffer, stored anchors, groups, then contacts. A source that fails is
// skipped. Empty, it is ErrPhoneUnavailable.
func (s *liveSession) partialChats(ctx context.Context, limit int) (ChatList, error) {
	l := chatLister{limit: limit, seen: make(map[string]bool)}
	l.add(summaries(s.m.buf.Chats(s.userID, limit))...)

	sources := []func(context.Context) ([]ChatSummary, error){s.anchorChats, s.groupChats, s.contactChats}
	for _, source := range sources {
		if l.full() {
			break
		}

		chats, err := source(ctx)
		if err != nil {
			// Only the error's type: whatsmeow's errors can name a contact.
			s.m.log.WarnContext(ctx, "a chat-list source failed, skipped", slog.String("user_id", s.userID), slog.String("error_type", logerr.Type(err)))
			continue
		}

		l.add(chats...)
	}

	if len(l.out) == 0 {
		return ChatList{}, ErrPhoneUnavailable
	}

	s.resolveTitles(ctx, l.out)

	return ChatList{Chats: l.out, Partial: true}, nil
}

// chatLister collects up to limit distinct chats in arrival order.
type chatLister struct {
	limit int
	seen  map[string]bool
	out   []ChatSummary
}

func (l *chatLister) full() bool { return len(l.out) >= l.limit }

func (l *chatLister) add(chats ...ChatSummary) {
	for _, cs := range chats {
		if !l.full() && cs.JID != "" && !l.seen[cs.JID] {
			l.seen[cs.JID] = true
			l.out = append(l.out, cs)
		}
	}
}

func (s *liveSession) anchorChats(ctx context.Context) ([]ChatSummary, error) {
	anchors, err := s.m.anchorSt.Anchors(ctx, s.userID)
	if err != nil {
		return nil, fmt.Errorf("wa: stored anchors: %w", err)
	}

	out := make([]ChatSummary, 0, len(anchors))
	for _, a := range anchors {
		out = append(out, ChatSummary{JID: a.ChatJID, IsGroup: isGroupJID(a.ChatJID), LastMessageAt: time.Unix(a.TS, 0)})
	}

	return out, nil
}

func (s *liveSession) groupChats(ctx context.Context) ([]ChatSummary, error) {
	groups, err := s.client().JoinedGroups(ctx)
	if err != nil {
		return nil, fmt.Errorf("wa: joined groups: %w", err)
	}

	out := make([]ChatSummary, 0, len(groups))
	for _, g := range groups {
		out = append(out, ChatSummary{JID: g.JID.String(), Title: g.Name, IsGroup: true})
	}

	return out, nil
}

func (s *liveSession) contactChats(ctx context.Context) ([]ChatSummary, error) {
	contacts, err := s.client().Contacts(ctx)
	if err != nil {
		return nil, fmt.Errorf("wa: contacts: %w", err)
	}

	return contactSummaries(contacts), nil
}

// contactSummaries lists contacts as chats, by JID for a stable order.
func contactSummaries(contacts map[types.JID]types.ContactInfo) []ChatSummary {
	out := make([]ChatSummary, 0, len(contacts))

	for jid, ci := range contacts {
		out = append(out, ChatSummary{JID: jid.String(), Title: cmp.Or(ci.FullName, ci.FirstName, ci.BusinessName, ci.PushName)})
	}

	slices.SortFunc(out, func(a, b ChatSummary) int { return cmp.Compare(a.JID, b.JID) })

	return out
}

func isGroupJID(jid string) bool {
	j, err := types.ParseJID(jid)
	return err == nil && j.Server == types.GroupServer
}

func summaries(chats []msgbuf.Chat) []ChatSummary {
	out := make([]ChatSummary, 0, len(chats))
	for _, c := range chats {
		out = append(out, ChatSummary(c))
	}

	return out
}

func (s *liveSession) readChat(ctx context.Context, chat, before string, limit int) (Page, error) {
	chat, err := normalizeChat(chat)
	if err != nil {
		return Page{}, err
	}

	cur, err := decodeCursor(before, chat)
	if err != nil {
		return Page{}, err
	}

	s.awaitOfflineSync(ctx)

	if err := s.acquire(ctx); err != nil {
		return Page{}, err
	}
	defer s.release()

	held := s.held(chat, cur, limit)
	if len(held) >= limit {
		return s.page(held, chat, cur, SourceBuffer, true), nil
	}

	if err := s.fillOnce(ctx); err != nil {
		return Page{}, err
	}

	if held = s.held(chat, cur, limit); len(held) >= limit {
		return s.page(held, chat, cur, SourceBuffer, true), nil
	}

	anchor, err := s.pickAnchor(ctx, chat, held, cur)
	if err != nil {
		return Page{}, err
	}

	c := s.client()
	w := &phoneWait{chat: chat, ch: make(chan phoneAnswer, answerQueue)}

	accept := s.acceptHistory(chat, cur, limit, len(held), anchor)

	answer, err := s.request(ctx, w, func() error { return c.RequestHistory(ctx, anchor, limit-len(held)) }, accept)
	if th, ok := errors.AsType[*ThrottledError](err); ok {
		return s.throttledPage(chat, cur, limit, th)
	}

	if err != nil {
		return Page{}, err
	}

	return s.answeredPage(chat, cur, limit, answer)
}

// throttledPage answers a read whose history request the budget refused: the
// held messages as an incomplete page, or the refusal itself when none is held.
func (s *liveSession) throttledPage(chat string, cur cursor, limit int, th *ThrottledError) (Page, error) {
	p, err := s.answeredPage(chat, cur, limit, nil)
	if err != nil {
		if errors.Is(err, ErrPhoneUnavailable) {
			return Page{}, th
		}

		return Page{}, err
	}

	p.Throttled = true

	return p, nil
}

// answeredPage builds the page once the phone answered (answer non-nil) or did
// not in time (nil).
func (s *liveSession) answeredPage(chat string, cur cursor, limit int, answer *phoneAnswer) (Page, error) {
	held := s.held(chat, cur, limit)

	if answer == nil {
		// The phone did not answer in time: what is held is all we have.
		if len(held) == 0 {
			return Page{}, ErrPhoneUnavailable
		}

		p := s.page(held, chat, cur, SourcePhone, true)
		p.Incomplete = true

		return p, nil
	}

	p := s.page(held, chat, cur, SourcePhone, answer.msgs > 0)
	if answer.msgs == 0 && len(held) == 0 {
		// An empty answer to a question about older messages: nothing stale.
		p.MayBeStale = false
	}

	// Raw messages older than the page's oldest (reactions, protocol
	// messages): the next page starts below them, or paging could never pass
	// a block of messages not kept. Only on a page that is not full: a full
	// one may have held messages above that point.
	if o := answer.oldest; answer.msgs > 0 && o.ID != "" && len(held) < limit &&
		(len(p.Messages) == 0 || o.olderThan(p.Messages[0].Time.Unix(), p.Messages[0].ID)) {
		p.NextBefore = encodeCursor(cursor{Chat: chat, ID: o.ID, FromMe: o.FromMe, TS: o.TS})
	}

	return p, nil
}

// acceptHistory decides whether a history answer for chat is this request's
// (anchored on anchor, heldBefore messages held before the cursor). Answers
// match by chat only, so the late answer of an earlier request can arrive
// first:
//   - new messages held before the cursor: accepted, they are real;
//   - raw messages older than the anchor: accepted, paging moves past them;
//   - no message at all: accepted as "nothing older", unless an earlier
//     request of the chat is still unanswered, whose late answer it may be;
//   - otherwise (messages, none older than the anchor): a late answer,
//     ignored, and counted as that earlier request's.
func (s *liveSession) acceptHistory(chat string, cur cursor, limit, heldBefore int, anchor *types.MessageInfo) func(phoneAnswer) bool {
	anchorTS, anchorID := anchor.Timestamp.Unix(), anchor.ID

	return func(a phoneAnswer) bool {
		switch {
		case len(s.held(chat, cur, limit)) > heldBefore:
			return true
		case a.msgs > 0 && a.oldest.ID != "" && a.oldest.olderThan(anchorTS, anchorID):
			return true
		case a.msgs == 0:
			return !s.consumeLate(chat)
		default:
			s.consumeLate(chat)
			return false
		}
	}
}

// noteLate records a timed-out history request of chat.
func (s *liveSession) noteLate(chat string) {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.late[chat]++
}

// consumeLate takes one pending late answer of chat; false when none.
func (s *liveSession) consumeLate(chat string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.late[chat] == 0 {
		return false
	}

	s.late[chat]--
	if s.late[chat] == 0 {
		delete(s.late, chat)
	}

	return true
}

// held returns the buffered messages of chat older than cur, newest first.
func (s *liveSession) held(chat string, cur cursor, limit int) []msgbuf.Message {
	return s.m.buf.Messages(s.userID, chat, msgbuf.Cursor{ID: cur.ID, Unix: cur.TS}, limit)
}

// page builds a page from newest-first held messages: oldest first, with the
// cursor of the oldest when more may exist.
func (s *liveSession) page(held []msgbuf.Message, chat string, cur cursor, source string, more bool) Page {
	p := Page{Source: source, Messages: make([]Message, 0, len(held))}

	for _, m := range slices.Backward(held) {
		p.Messages = append(p.Messages, Message(m))
	}

	if more && len(p.Messages) > 0 {
		oldest := p.Messages[0]
		p.NextBefore = encodeCursor(cursor{Chat: chat, ID: oldest.ID, FromMe: oldest.FromMe, TS: oldest.Time.Unix()})
	}

	if cur.isZero() {
		s.mu.Lock()
		p.MayBeStale = s.stale[chat] || s.gaps[chat]
		s.mu.Unlock()
	}

	return p
}

// pickAnchor chooses the history request's anchor: the oldest held message,
// else the cursor, else the stored anchor (which raises the chat's staleness
// on a first page), else ErrChatNotLoaded.
func (s *liveSession) pickAnchor(ctx context.Context, chat string, held []msgbuf.Message, cur cursor) (*types.MessageInfo, error) {
	jid, err := types.ParseJID(chat)
	if err != nil {
		return nil, ErrInvalidChat
	}

	info := &types.MessageInfo{MessageSource: types.MessageSource{Chat: jid, IsGroup: jid.Server == types.GroupServer}}

	switch {
	case len(held) > 0:
		oldest := held[len(held)-1]
		info.ID, info.IsFromMe, info.Timestamp = oldest.ID, oldest.FromMe, oldest.Time

		return info, nil
	case !cur.isZero():
		info.ID, info.IsFromMe, info.Timestamp = cur.ID, cur.FromMe, time.Unix(cur.TS, 0)

		return info, nil
	}

	a, ok, err := s.m.anchors.Lookup(ctx, s.userID, chat)
	if err != nil {
		return nil, fmt.Errorf("wa: read anchor: %w", err)
	}

	if !ok {
		return nil, ErrChatNotLoaded
	}

	s.mu.Lock()
	if !s.confirmed[chat] {
		s.stale[chat] = true
	}
	s.mu.Unlock()

	info.ID, info.IsFromMe, info.Timestamp = a.MsgID, a.FromMe, time.Unix(a.TS, 0)

	return info, nil
}

// normalizeChat parses a chat id and returns its canonical form.
func normalizeChat(chat string) (string, error) {
	if chat == "" {
		return "", ErrInvalidChat
	}

	jid, err := types.ParseJID(chat)
	if err != nil || jid.User == "" || jid.Server == "" {
		return "", ErrInvalidChat
	}

	return jid.String(), nil
}

// cursor is a full anchor, so paging survives the eviction of the message
// and a restart. Clients treat its encoding as opaque.
type cursor struct {
	V      int    `json:"v"`
	Chat   string `json:"c"`
	ID     string `json:"id"`
	FromMe bool   `json:"fm"`
	TS     int64  `json:"ts"`
}

func (c cursor) isZero() bool { return c.ID == "" }

func encodeCursor(c cursor) string {
	c.V = cursorVersion

	b, err := json.Marshal(c)
	if err != nil {
		// A struct of strings, a bool and ints always marshals.
		panic("wa: marshal cursor: " + err.Error())
	}

	return base64.RawURLEncoding.EncodeToString(b)
}

// decodeCursor parses before; empty gives the zero cursor. A cursor of another
// chat, or a malformed one, is ErrInvalidCursor.
func decodeCursor(before, chat string) (cursor, error) {
	if before == "" {
		return cursor{}, nil
	}

	b, err := base64.RawURLEncoding.DecodeString(before)
	if err != nil {
		return cursor{}, ErrInvalidCursor
	}

	var c cursor
	if err := json.Unmarshal(b, &c); err != nil || c.V != cursorVersion || c.ID == "" || c.TS <= 0 || c.Chat != chat {
		return cursor{}, ErrInvalidCursor
	}

	return c, nil
}

// handle receives the translated events of the session's client. It may run
// on whatsmeow's goroutines, concurrently with calls. Once the session ended,
// events are dropped: nothing reaches the buffer or the anchors of a session
// whose data was dropped.
func (s *liveSession) handle(evt any) {
	if !s.m.beginEvent() {
		return
	}
	defer s.m.endEvent()

	switch e := evt.(type) {
	case loggedOutEvent:
		s.m.die(s, e.Reason)
		return
	case streamReplacedEvent:
		s.m.replaced(s)
		return
	}

	s.evMu.RLock()
	defer s.evMu.RUnlock()

	if s.ended() {
		return
	}

	s.dispatch(evt)
}

// dispatch hands an event of a live session to its handler. The caller holds
// evMu shared and has checked that the session did not end.
func (s *liveSession) dispatch(evt any) {
	switch e := evt.(type) {
	case liveEvent:
		s.onLive(e.Msg)
	case historyEvent:
		s.onHistory(e)
	case recentAnswerEvent:
		s.signalRecent(false)
	case revokeEvent:
		s.m.buf.Revoke(s.userID, e.Chat, e.ID, sameAuthor(e.FromMe, e.Sender, e.SenderAlt))
	case editEvent:
		s.m.buf.Edit(s.userID, e.Chat, e.ID, e.Text, sameAuthor(e.FromMe, e.Sender, e.SenderAlt))
	case temporaryBanEvent:
		s.onBan(e.Expire)
	case clientOutdatedEvent:
		s.onOutdated()
	case connectedEvent:
		s.onConnected()
	case offlineCompletedEvent:
		s.onOfflineCompleted(e.Count)
	case undecryptableEvent:
		s.onUndecryptable(e)
	}
}

// onOutdated ends the session with ErrClientOutdated: calls fail at once
// instead of waiting for a phone that cannot answer. The session stays listed,
// so later calls get the same error until the idle sweep removes it.
func (s *liveSession) onOutdated() {
	s.end(ErrClientOutdated)

	if c := s.client(); c != nil {
		go c.Disconnect() // whatsmeow may be inside its own handler: never block it
	}
}

func toBuf(msgs []Message) []msgbuf.Message {
	out := make([]msgbuf.Message, 0, len(msgs))
	for _, m := range msgs {
		out = append(out, msgbuf.Message(m))
	}

	return out
}

func anchorOf(m Message) store.Anchor {
	return store.Anchor{ChatJID: m.ChatJID, MsgID: m.ID, FromMe: m.FromMe, TS: m.Time.Unix()}
}

// onLive buffers a live or offline-queue message, notes its anchor, confirms
// the chat as current and updates its chat-list entry.
func (s *liveSession) onLive(msg Message) {
	s.m.buf.Add(s.userID, toBuf([]Message{msg})...)
	s.m.anchors.Note(s.userID, anchorOf(msg))
	s.confirm(msg.ChatJID)

	cur := msgbuf.Chat{JID: msg.ChatJID, IsGroup: isGroupJID(msg.ChatJID)}

	for _, c := range s.m.buf.Chats(s.userID, msgbuf.MaxChatsPerUser) {
		if c.JID == msg.ChatJID {
			cur = c
			break
		}
	}

	if cur.Title == "" && !cur.IsGroup && !msg.FromMe {
		cur.Title = msg.SenderName
	}

	if msg.Time.After(cur.LastMessageAt) {
		cur.LastMessageAt = msg.Time
	}

	if msg.FromMe {
		cur.Unread = 0
	} else {
		cur.Unread++
	}

	s.m.buf.PutChats(s.userID, cur)

	// Only messages from others signal a watcher: the user's own sends are
	// known to them, and a watch is how Claude waits for an answer.
	if !msg.FromMe {
		s.m.noteActivity(s.userID, msg.ChatJID)
	}
}

func (s *liveSession) confirm(chat string) {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.confirmed[chat] = true
	delete(s.stale, chat)
}

// onHistory buffers a history push. Every message restarts its chat's
// retention window and notes its anchor. A recent-chats answer or the
// pairing-time chat list also fills the chat list and confirms its chats; a
// history answer wakes the request waiting for its chat.
func (s *liveSession) onHistory(e historyEvent) {
	listing := e.Kind == historyRecent || e.Kind == historyBootstrap

	s.countSystemEntries(e)

	for _, hc := range e.Chats {
		s.m.buf.Add(s.userID, toBuf(hc.Msgs)...)

		if newest, ok := newestOf(hc.Msgs); ok {
			s.m.anchors.Note(s.userID, anchorOf(newest))
		}

		if e.Kind != historyOnDemand {
			s.m.buf.PutChats(s.userID, msgbuf.Chat{JID: hc.JID, Title: hc.Title, IsGroup: hc.IsGroup, LastMessageAt: hc.LastAt, Unread: hc.Unread})
		}

		if listing {
			s.confirm(hc.JID)
		}

		if e.Kind == historyOnDemand {
			s.signalHistory(hc.JID, phoneAnswer{msgs: hc.RawCount, oldest: hc.Oldest, data: true})
		}
	}

	if listing {
		s.m.buf.MarkFilled(s.userID)

		s.mu.Lock()
		s.filled, s.fillOK = true, true
		s.mu.Unlock()

		if e.Kind == historyRecent {
			s.signalRecent(true)
		}
	}
}

// countSystemEntries counts the system entries of a history answer to a
// request. Pushes are left out: the question the count answers is whether the
// phone sends such entries when paged back, and a push at pairing would blur it.
func (s *liveSession) countSystemEntries(e historyEvent) {
	if e.Kind != historyOnDemand || s.m.hooks.HistorySystemEntries == nil {
		return
	}

	for _, typ := range []string{SystemSecurity, SystemDevice, SystemGroup, SystemCall, SystemOther} {
		if n := e.System[typ]; n > 0 {
			s.m.hooks.HistorySystemEntries(typ, n)
		}
	}
}

func newestOf(msgs []Message) (Message, bool) {
	if len(msgs) == 0 {
		return Message{}, false
	}

	newest := msgs[0]
	for _, m := range msgs[1:] {
		if m.Time.After(newest.Time) {
			newest = m
		}
	}

	return newest, true
}

// signalHistory hands a history answer to the request waiting for its chat.
// With none waiting it is the late answer of a request that timed out.
func (s *liveSession) signalHistory(chat string, a phoneAnswer) {
	s.mu.Lock()
	defer s.mu.Unlock()

	w := s.wait
	if w == nil || w.recent || w.chat != chat {
		if s.late[chat] > 0 {
			s.late[chat]--
			if s.late[chat] == 0 {
				delete(s.late, chat)
			}
		}

		return
	}

	select {
	case w.ch <- a:
	default:
	}
}

// sameAuthor returns the check a revoke or an edit must pass: it comes from
// the stored message's author. The user's own messages accept only the user's
// own changes; another sender's accept only the same account, compared without
// the device part, under either address form the event carries (phone number
// or LID). With no mapping between the forms, a mismatch is refused: a group
// member could otherwise rewrite another member's message.
func sameAuthor(fromMe bool, sender, alt string) func(msgbuf.Message) bool {
	return func(m msgbuf.Message) bool {
		if m.FromMe || fromMe {
			return m.FromMe && fromMe
		}

		stored := nonADString(m.SenderJID)

		return stored != "" && (stored == sender || stored == alt)
	}
}

// nonADString returns jid without its device part, "" when it does not parse.
func nonADString(jid string) string {
	j, err := types.ParseJID(jid)
	if err != nil || j.IsEmpty() {
		return ""
	}

	return j.ToNonAD().String()
}

func (s *liveSession) signalRecent(data bool) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if w := s.wait; w != nil && w.recent {
		select {
		case w.ch <- phoneAnswer{data: data}:
		default:
		}
	}
}

func (s *liveSession) onBan(expire time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.banned = true
	s.banUntil = time.Time{}

	if expire > 0 {
		s.banUntil = s.m.now().Add(expire)
	}
}

// onConnected resets the per-connection state from the second Connected event
// on: the connection was reopened, so the fill runs again and staleness
// starts over.
func (s *liveSession) onConnected() {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.connects++
	if s.connects < 2 {
		return
	}

	s.filled, s.fillOK = false, false
	s.stale = make(map[string]bool)
	s.confirmed = make(map[string]bool)
	s.late = make(map[string]int)
	s.offlineDone, s.offlineClosed = make(chan struct{}), false
}
