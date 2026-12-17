// Package msgbuf is the in-memory retention buffer for WhatsApp message
// content. Message text and sender names live here and nowhere
// else: nothing in this package touches disk, and nothing logs.
//
// While a chat is retained, what the buffer holds of it is always the newest
// messages by date, with no gap: it never removes a message while an older one
// of the same chat stays, and it never stores one that sorts at or before a
// message the caps already evicted from that chat. Three rules keep that true:
//
//   - A chat has one window. All its messages expire together once Retention
//     has passed since the most recent Add for that chat. Reads never extend
//     the window. A chat that keeps receiving messages keeps all its messages
//     alive: only the count and byte caps bound it.
//   - The count and byte caps evict the oldest message by date (WhatsApp
//     timestamp, then id), never by reception order.
//   - Each chat remembers a floor: the date of the newest message the caps
//     evicted from it. An Add of a message at or before the floor is ignored
//     (not stored, not counted, window not renewed) until the chat's window
//     ends and the chat entry, floor included, is deleted.
//
// Reads filter at exactly Retention. Content leaves the heap through two
// paths: a lazy purge of the touched user on Add, Messages, Chats and Stats,
// and Sweep, which purges one sweepInterval early so that, with a sweep every
// sweepInterval, no content stays in the heap past Retention. A user with no
// access at all is purged only by Sweep, so Run must be started.
package msgbuf

import (
	"context"
	"slices"
	"sort"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"
)

const (
	// MaxRetention is the longest retention the buffer accepts: the public
	// texts state that a chat's messages are dropped 6 hours after the last
	// message received, sent or fetched in that chat.
	MaxRetention = 6 * time.Hour

	// MaxMessagesPerUser caps one user's messages: a busy day of chats, about
	// 2 MiB of text.
	MaxMessagesPerUser = 2000

	// MaxBytesPerUser caps one user's accounted bytes: 200 sessions x 2 MiB =
	// 400 MiB worst case.
	MaxBytesPerUser = 2 << 20

	// MaxChatsPerUser caps one user's chat summaries. The chat anchors table
	// persisted on disk shares this cap.
	MaxChatsPerUser = 500

	// maxStoredTextBytes caps one stored text: WhatsApp texts reach 65 KiB,
	// the assistant needs far less.
	maxStoredTextBytes = 16 << 10

	// maxStoredNameBytes caps a stored sender name or chat title: names are
	// short, and the cap keeps the byte accounting honest.
	maxStoredNameBytes = 1 << 10

	// entryOverheadBytes approximates the per-message cost beyond string
	// contents (time, flags, slice and map headers), so tiny messages cannot
	// dodge the byte cap.
	entryOverheadBytes = 128

	// maxRevokedPerChat caps the revoked ids a chat remembers: a chat that keeps
	// receiving messages never ends its window, so the set would otherwise grow
	// with every delete. 256 ids (about 20 KiB) cover the deletes of a busy
	// chat for as long as a copy may come back in a history answer; the oldest
	// is forgotten first.
	maxRevokedPerChat = 256

	// sweepInterval bounds how far a chat's content can outlive its window to
	// one minute; reads filter exactly, so the overshoot is never visible.
	sweepInterval = time.Minute

	// sweepPurgeMargin is how much earlier than Retention Sweep purges: purge
	// one sweep interval early so that, with a sweep every sweepInterval, no
	// content stays in the heap past Retention.
	sweepPurgeMargin = sweepInterval

	// minRetention is the shortest Retention New accepts: the early-purge
	// margin is one sweep interval, so a shorter retention would purge
	// everything at every sweep.
	minRetention = 2 * sweepInterval
)

// Config sets the buffer limits. A zero limit selects its package default;
// Retention has no default and must be set.
type Config struct {
	// Retention is how long a chat's messages live after the most recent Add
	// for that chat, at most MaxRetention. A chat that keeps receiving Adds
	// keeps its messages alive: only the count and byte caps bound it.
	Retention          time.Duration
	MaxMessagesPerUser int
	MaxBytesPerUser    int
	MaxChatsPerUser    int
}

// Message is one buffered message. SenderName and Text are untrusted
// third-party text.
type Message struct {
	ID         string
	ChatJID    string
	SenderJID  string
	SenderName string
	FromMe     bool
	// Time is the WhatsApp timestamp: it orders messages and drives cursors.
	Time time.Time
	// Kind is text, image, video, audio, document, sticker or other.
	Kind string
	// Text holds the body or caption, truncated to maxStoredTextBytes.
	Text string
}

// Chat is one buffered chat summary. Title is untrusted third-party text.
type Chat struct {
	JID           string
	Title         string
	IsGroup       bool
	LastMessageAt time.Time
	Unread        int
}

// Cursor marks a position in a chat: messages "older than" it are the ones
// with a smaller WhatsApp timestamp (Unix seconds of Message.Time), ties
// broken by a smaller message id. Expiry never uses it: expiry counts from the
// time of the chat's last Add, a different clock. The zero Cursor means "from
// the newest message".
type Cursor struct {
	ID   string
	Unix int64
}

// CursorOf returns the cursor positioned at m.
func CursorOf(m Message) Cursor { return Cursor{ID: m.ID, Unix: m.Time.Unix()} }

// IsZero reports whether c is the "from the newest" cursor.
func (c Cursor) IsZero() bool { return c == Cursor{} }

// olderThan reports whether a message at (unix, id) lies before c.
func (c Cursor) olderThan(unix int64, id string) bool {
	if unix != c.Unix {
		return unix < c.Unix
	}

	return id < c.ID
}

type msgEntry struct {
	msg      Message
	storedAt time.Time
	size     int
}

// before reports whether a sorts before b by date: WhatsApp second, then id.
func before(a, b Message) bool {
	if au, bu := a.Time.Unix(), b.Time.Unix(); au != bu {
		return au < bu
	}

	return a.ID < b.ID
}

// thread holds one chat's messages, oldest first by date.
type thread struct {
	msgs []msgEntry
	ids  map[string]struct{}
	// lastAddAt is when the most recent Add stored a message in this chat; the
	// whole chat expires Retention after it. Two Add cases leave it alone: a
	// duplicate of a retained message and a message at or before the floor.
	// A message that is stored and then evicted at once by the caps still
	// renews it: it is a real new message of the chat, and the caps drop it
	// for lack of room, not for age.
	lastAddAt time.Time
	// floor is the date (time and id only) of the newest message the caps
	// evicted from this chat; hasFloor is false until one was evicted. The
	// entry may then hold no message at all and still carries the floor until
	// its window ends.
	floor    Message
	hasFloor bool
	// revoked holds the ids deleted for everyone in this chat (nil until the
	// first): a copy arriving later, from a history answer, is not stored
	// again. revokedOrder lists them oldest first, for the cap.
	revoked      map[string]struct{}
	revokedOrder []string
}

type chatEntry struct {
	chat     Chat
	storedAt time.Time
}

// userBuf is one user's data behind its own mutex.
type userBuf struct {
	// pool receives the pool-wide counters this user's changes move.
	pool    *Pool
	mu      sync.Mutex
	threads map[string]*thread
	count   int
	bytes   int
	// summaries are the chat list entries, each with its own reception time.
	summaries map[string]chatEntry
	// filledAt is when MarkFilled last ran; the zero time means never.
	filledAt time.Time
	// dead is set when the pool unlinked this user: a goroutine holding a
	// stale pointer must fetch a fresh one.
	dead bool
}

// Pool holds every user's buffer.
type Pool struct {
	cfg      Config
	now      func() time.Time
	interval time.Duration

	mu    sync.RWMutex
	users map[string]*userBuf

	totals counters
}

// counters are the pool-wide figures TotalStats reads without a lock. Each
// moves under the user lock, at the place the per-user value moves.
type counters struct {
	bytes, messages, chats, users, bytesMax atomic.Int64
	added, dropped                          atomic.Int64
	evictedWindow, evictedCount             atomic.Int64
	evictedBytes                            atomic.Int64
}

// evictReason names why a message left the buffer for the eviction counters.
type evictReason int

const (
	// evictNone is a removal that is not an eviction (Drop).
	evictNone evictReason = iota
	// evictWindow: the chat was idle past the retention window.
	evictWindow
	// evictCount: the per-user message cap was over.
	evictCount
	// evictBytes: the per-user byte cap was over.
	evictBytes
)

// TotalStats is a lock-free snapshot of the whole pool, for metrics. Gauge
// fields describe what the heap holds now; the others only grow.
//
// The fields are loaded one by one, not at one instant: a read racing an Add
// can see Added - Dropped one off Messages, or Bytes from a slightly different
// moment than Messages. The identities hold exactly when the pool is at rest.
// BytesMax counts the transient peak too: a message is stored before the caps
// evict, so it can exceed MaxBytesPerUser by one message per user.
type TotalStats struct {
	// Bytes are the accounted bytes held, all users.
	Bytes int64
	// Messages are the messages held.
	Messages int64
	// Chats are the chats holding at least one message.
	Chats int64
	// Users are the users holding at least one message.
	Users int64
	// BytesMax is the highest Bytes since the pool was built.
	BytesMax int64
	// Added counts the messages stored by Add.
	Added int64
	// Dropped counts the messages removed for any reason; Added - Dropped is
	// Messages.
	Dropped int64
	// EvictedWindow, EvictedCount and EvictedBytes count the dropped messages
	// by reason: chat idle past the window, count cap, byte cap.
	EvictedWindow, EvictedCount, EvictedBytes int64
}

// TotalStats returns the pool-wide figures without locking or walking any
// user, so a metrics scrape costs nothing. Expiry happens in purges (Sweep
// runs one every minute), so the figures report the heap, not a filtered view.
func (p *Pool) TotalStats() TotalStats {
	c := &p.totals

	return TotalStats{
		Bytes: c.bytes.Load(), Messages: c.messages.Load(), Chats: c.chats.Load(),
		Users: c.users.Load(), BytesMax: c.bytesMax.Load(),
		Added: c.added.Load(), Dropped: c.dropped.Load(),
		EvictedWindow: c.evictedWindow.Load(), EvictedCount: c.evictedCount.Load(),
		EvictedBytes: c.evictedBytes.Load(),
	}
}

// addBytes moves the byte gauge by delta and keeps the peak.
func (c *counters) addBytes(delta int64) {
	now := c.bytes.Add(delta)

	for {
		peak := c.bytesMax.Load()
		if now <= peak || c.bytesMax.CompareAndSwap(peak, now) {
			return
		}
	}
}

// New builds a Pool. It panics on a programming error: a non-positive
// Retention, a Retention below minRetention or above MaxRetention, or a nil
// clock.
func New(cfg Config, now func() time.Time) *Pool {
	if now == nil {
		panic("msgbuf: New requires a non-nil clock")
	}

	if cfg.Retention <= 0 {
		panic("msgbuf: Config.Retention must be positive")
	}

	if cfg.Retention > MaxRetention {
		panic("msgbuf: Config.Retention exceeds MaxRetention")
	}

	if cfg.Retention < minRetention {
		panic("msgbuf: Config.Retention is below minRetention (2 sweep intervals)")
	}

	if cfg.MaxMessagesPerUser <= 0 {
		cfg.MaxMessagesPerUser = MaxMessagesPerUser
	}

	if cfg.MaxBytesPerUser <= 0 {
		cfg.MaxBytesPerUser = MaxBytesPerUser
	}

	if cfg.MaxChatsPerUser <= 0 {
		cfg.MaxChatsPerUser = MaxChatsPerUser
	}

	return &Pool{cfg: cfg, now: now, interval: sweepInterval, users: map[string]*userBuf{}}
}

// lock returns userID's buffer locked, creating it when create is set. It
// returns nil when the user is absent and create is false.
func (p *Pool) lock(userID string, create bool) *userBuf {
	for {
		p.mu.RLock()
		u := p.users[userID]
		p.mu.RUnlock()

		if u == nil {
			if !create {
				return nil
			}

			p.mu.Lock()
			if u = p.users[userID]; u == nil {
				u = &userBuf{pool: p, threads: map[string]*thread{}, summaries: map[string]chatEntry{}}
				p.users[userID] = u
			}
			p.mu.Unlock()
		}

		u.mu.Lock()
		if !u.dead {
			return u
		}

		u.mu.Unlock()
	}
}

func (p *Pool) expired(now, storedAt time.Time) bool {
	return now.Sub(storedAt) >= p.cfg.Retention
}

func truncateUTF8(s string, limit int) string {
	if len(s) <= limit {
		return s
	}

	cut := limit
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}

	return s[:cut]
}

func entrySize(m Message) int {
	return entryOverheadBytes + len(m.ID) + len(m.ChatJID) + len(m.SenderJID) +
		len(m.SenderName) + len(m.Kind) + len(m.Text)
}

// insert places e at its date position.
func (t *thread) insert(e msgEntry) {
	i := sort.Search(len(t.msgs), func(i int) bool { return !before(t.msgs[i].msg, e.msg) })
	t.msgs = append(t.msgs, msgEntry{})
	copy(t.msgs[i+1:], t.msgs[i:])
	t.msgs[i] = e
	t.ids[e.msg.ID] = struct{}{}
}

// removeFront removes the n oldest messages of t from the chat and the user's
// counters, and from the pool-wide ones under reason. Caller holds u.mu.
func (u *userBuf) removeFront(t *thread, n int, reason evictReason) {
	if n == 0 {
		return
	}

	userWas := u.count > 0

	var freed int

	for _, e := range t.msgs[:n] {
		delete(t.ids, e.msg.ID)
		u.bytes -= e.size
		u.count--
		freed += e.size
	}

	rest := copy(t.msgs, t.msgs[n:])
	clear(t.msgs[rest:]) // release the strings of removed entries
	t.msgs = t.msgs[:rest]

	u.pool.noteRemoved(n, freed, len(t.msgs) == 0, userWas && u.count == 0, reason)
}

// noteRemoved moves the pool-wide counters for n removed messages of freed
// bytes. chatEmptied and userEmptied report a 1 to 0 transition.
func (p *Pool) noteRemoved(n, freed int, chatEmptied, userEmptied bool, reason evictReason) {
	c := &p.totals
	c.addBytes(-int64(freed))
	c.messages.Add(-int64(n))
	c.dropped.Add(int64(n))

	if chatEmptied {
		c.chats.Add(-1)
	}

	if userEmptied {
		c.users.Add(-1)
	}

	switch reason {
	case evictWindow:
		c.evictedWindow.Add(int64(n))
	case evictCount:
		c.evictedCount.Add(int64(n))
	case evictBytes:
		c.evictedBytes.Add(int64(n))
	case evictNone:
	}
}

// removeThread deletes the whole chat entry jid, floor included. Caller holds
// u.mu.
func (u *userBuf) removeThread(jid string, t *thread, reason evictReason) {
	u.removeFront(t, len(t.msgs), reason)
	delete(u.threads, jid)
}

// Add buffers messages for userID, stamping them with the reception time and
// renewing the window of every chat that stored a message. A message with an
// empty id or chat JID, or one already buffered and unexpired (same chat and
// id), is ignored. An expired duplicate counts as absent: the purge below
// removes it, so the new copy is stored with a fresh reception time.
func (p *Pool) Add(userID string, msgs ...Message) {
	if len(msgs) == 0 {
		return
	}

	now := p.now()

	u := p.lock(userID, true)
	defer u.mu.Unlock()

	p.purgeLazy(u, now)

	for _, m := range msgs {
		if m.ID == "" || m.ChatJID == "" {
			continue
		}

		t := u.threads[m.ChatJID]
		if t == nil {
			t = &thread{ids: map[string]struct{}{}}
			u.threads[m.ChatJID] = t
		} else {
			if _, dup := t.ids[m.ID]; dup {
				continue
			}

			if _, gone := t.revoked[m.ID]; gone {
				continue
			}

			// History the caps already evicted must not come back: it would
			// leave a gap above it.
			if t.hasFloor && !before(t.floor, m) {
				continue
			}
		}

		m.Text = truncateUTF8(m.Text, maxStoredTextBytes)
		m.SenderName = truncateUTF8(m.SenderName, maxStoredNameBytes)
		e := msgEntry{msg: m, storedAt: now, size: entrySize(m)}
		t.insert(e)
		t.lastAddAt = now

		userWas, chatWas := u.count > 0, len(t.msgs) > 1
		u.count++
		u.bytes += e.size

		p.noteAdded(e.size, !chatWas, !userWas)
	}

	p.enforceCaps(u)
}

// noteAdded moves the pool-wide counters for one stored message of size
// bytes. chatFilled and userFilled report a 0 to 1 transition.
func (p *Pool) noteAdded(size int, chatFilled, userFilled bool) {
	c := &p.totals
	c.addBytes(int64(size))
	c.messages.Add(1)
	c.added.Add(1)

	if chatFilled {
		c.chats.Add(1)
	}

	if userFilled {
		c.users.Add(1)
	}
}

// find returns the index of message id in t, -1 when absent.
func (t *thread) find(id string) int {
	if _, ok := t.ids[id]; !ok {
		return -1
	}

	for i, e := range t.msgs {
		if e.msg.ID == id {
			return i
		}
	}

	return -1
}

// Revoke removes message id of chatJID ("deleted for everyone") and reports
// whether it did. allow (nil allows) sees the stored message and may refuse,
// for a revoke not sent by the message's author. Only a buffered message is
// touched: nothing new is stored except the id, which keeps a later copy out.
// The chat's window is unchanged.
func (p *Pool) Revoke(userID, chatJID, id string, allow func(Message) bool) bool {
	if chatJID == "" || id == "" {
		return false
	}

	u := p.lock(userID, false)
	if u == nil {
		return false
	}
	defer u.mu.Unlock()

	p.purgeLazy(u, p.now())

	t := u.threads[chatJID]
	if t == nil {
		return false
	}

	i := t.find(id)
	if i < 0 || (allow != nil && !allow(t.msgs[i].msg)) {
		return false
	}

	e := t.msgs[i]
	t.msgs = slices.Delete(t.msgs, i, i+1) // zeroes the freed slot, releasing its strings
	delete(t.ids, id)

	t.rememberRevoked(id)

	userWas := u.count > 0
	u.count--
	u.bytes -= e.size

	p.noteRemoved(1, e.size, len(t.msgs) == 0, userWas && u.count == 0, evictNone)

	return true
}

// rememberRevoked records id as revoked, forgetting the oldest past
// maxRevokedPerChat.
func (t *thread) rememberRevoked(id string) {
	if t.revoked == nil {
		t.revoked = map[string]struct{}{}
	}

	t.revoked[id] = struct{}{}
	t.revokedOrder = append(t.revokedOrder, id)

	if len(t.revokedOrder) > maxRevokedPerChat {
		delete(t.revoked, t.revokedOrder[0])
		t.revokedOrder = slices.Delete(t.revokedOrder, 0, 1)
	}
}

// Edit replaces the text of buffered message id of chatJID and reports
// whether it did. allow (nil allows) sees the stored message and may refuse,
// for an edit not sent by the message's author. Another chat's message, or an
// unknown id, is left alone and nothing is stored. The chat's window is
// unchanged.
func (p *Pool) Edit(userID, chatJID, id, text string, allow func(Message) bool) bool {
	if chatJID == "" || id == "" {
		return false
	}

	u := p.lock(userID, false)
	if u == nil {
		return false
	}
	defer u.mu.Unlock()

	p.purgeLazy(u, p.now())

	t := u.threads[chatJID]
	if t == nil {
		return false
	}

	i := t.find(id)
	if i < 0 || (allow != nil && !allow(t.msgs[i].msg)) {
		return false
	}

	e := &t.msgs[i]
	e.msg.Text = truncateUTF8(text, maxStoredTextBytes)
	size := entrySize(e.msg)
	u.bytes += size - e.size
	p.totals.addBytes(int64(size - e.size))
	e.size = size

	p.enforceCaps(u)

	return true
}

// enforceCaps evicts the oldest message by date across the user's chats until
// both caps hold. Evicting from the oldest end of a chat keeps what remains a
// suffix of the chat's thread. Caller holds u.mu.
func (p *Pool) enforceCaps(u *userBuf) {
	for u.count > p.cfg.MaxMessagesPerUser || u.bytes > p.cfg.MaxBytesPerUser {
		var (
			oldestJID string
			oldest    *thread
		)

		for jid, t := range u.threads {
			if len(t.msgs) == 0 {
				continue
			}

			if oldest == nil || before(t.msgs[0].msg, oldest.msgs[0].msg) ||
				(!before(oldest.msgs[0].msg, t.msgs[0].msg) && jid < oldestJID) {
				oldestJID, oldest = jid, t
			}
		}

		if oldest == nil {
			return
		}

		// The chat entry stays even when this empties it: it carries the floor.
		first := oldest.msgs[0].msg
		oldest.floor, oldest.hasFloor = Message{ID: first.ID, Time: first.Time}, true

		reason := evictBytes
		if u.count > p.cfg.MaxMessagesPerUser {
			reason = evictCount
		}

		u.removeFront(oldest, 1, reason)
	}
}

// PutChats inserts or replaces chat summaries for userID, stamping them with
// the reception time. Over MaxChatsPerUser the chats with the oldest
// LastMessageAt are evicted.
func (p *Pool) PutChats(userID string, chats ...Chat) {
	if len(chats) == 0 {
		return
	}

	now := p.now()

	u := p.lock(userID, true)
	defer u.mu.Unlock()

	p.purgeLazy(u, now)

	for _, c := range chats {
		if c.JID == "" {
			continue
		}

		c.Title = truncateUTF8(c.Title, maxStoredNameBytes)
		u.summaries[c.JID] = chatEntry{chat: c, storedAt: now}
	}

	if over := len(u.summaries) - p.cfg.MaxChatsPerUser; over > 0 {
		all := p.sortedChats(u.summaries, now, 0, false)
		for _, c := range all[len(all)-over:] {
			delete(u.summaries, c.JID)
		}
	}
}

// sortedChats returns the chats newest LastMessageAt first (ties by JID),
// skipping expired ones when skipExpired is set.
func (p *Pool) sortedChats(m map[string]chatEntry, now time.Time, limit int, skipExpired bool) []Chat {
	out := make([]Chat, 0, len(m))
	for _, e := range m {
		if skipExpired && p.expired(now, e.storedAt) {
			continue
		}

		out = append(out, e.chat)
	}

	sort.Slice(out, func(i, j int) bool {
		if !out[i].LastMessageAt.Equal(out[j].LastMessageAt) {
			return out[i].LastMessageAt.After(out[j].LastMessageAt)
		}

		return out[i].JID < out[j].JID
	})

	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}

	return out
}

// Messages returns up to limit unexpired messages of chatJID older than
// before (all of them when before is the zero Cursor), newest first. It
// returns nil for an unknown user, an empty chat JID or a non-positive limit.
// It never extends the chat's window.
func (p *Pool) Messages(userID, chatJID string, before Cursor, limit int) []Message {
	if chatJID == "" || limit <= 0 {
		return nil
	}

	now := p.now()

	u := p.lock(userID, false)
	if u == nil {
		return nil
	}
	defer u.mu.Unlock()

	p.purgeLazy(u, now)

	t := u.threads[chatJID]
	if t == nil {
		return nil
	}

	// The messages older than the cursor are a prefix of the date-ordered chat.
	end := len(t.msgs)
	if !before.IsZero() {
		end = sort.Search(len(t.msgs), func(i int) bool {
			return !before.olderThan(t.msgs[i].msg.Time.Unix(), t.msgs[i].msg.ID)
		})
	}

	var out []Message

	for i := end - 1; i >= 0 && len(out) < limit; i-- {
		out = append(out, t.msgs[i].msg)
	}

	return out
}

// Get returns message id of chatJID when the buffer holds it unexpired. It
// never extends the chat's window.
func (p *Pool) Get(userID, chatJID, id string) (Message, bool) {
	if chatJID == "" || id == "" {
		return Message{}, false
	}

	u := p.lock(userID, false)
	if u == nil {
		return Message{}, false
	}
	defer u.mu.Unlock()

	p.purgeLazy(u, p.now())

	t := u.threads[chatJID]
	if t == nil {
		return Message{}, false
	}

	i := t.find(id)
	if i < 0 {
		return Message{}, false
	}

	return t.msgs[i].msg, true
}

// Chats returns up to limit unexpired chat summaries, most recent
// LastMessageAt first. A non-positive limit returns nil.
func (p *Pool) Chats(userID string, limit int) []Chat {
	if limit <= 0 {
		return nil
	}

	now := p.now()

	u := p.lock(userID, false)
	if u == nil {
		return nil
	}
	defer u.mu.Unlock()

	p.purgeLazy(u, now)

	out := p.sortedChats(u.summaries, now, limit, true)
	if len(out) == 0 {
		return nil
	}

	return out
}

// Filled reports whether the user's buffer was marked filled from the phone
// less than Retention ago: the filled data has expired by then.
func (p *Pool) Filled(userID string) bool {
	now := p.now()

	u := p.lock(userID, false)
	if u == nil {
		return false
	}
	defer u.mu.Unlock()

	return p.filledNow(u, now)
}

func (p *Pool) filledNow(u *userBuf, now time.Time) bool {
	return !u.filledAt.IsZero() && !p.expired(now, u.filledAt)
}

// MarkFilled records that the user's buffer was filled from the phone.
func (p *Pool) MarkFilled(userID string) {
	now := p.now()

	u := p.lock(userID, true)
	defer u.mu.Unlock()

	u.filledAt = now
}

// Drop forgets everything about userID, the filled flag included.
func (p *Pool) Drop(userID string) {
	p.mu.Lock()
	u := p.users[userID]
	delete(p.users, userID)
	p.mu.Unlock()

	if u == nil {
		return
	}

	u.mu.Lock()
	for _, t := range u.threads {
		if len(t.msgs) > 0 {
			p.totals.chats.Add(-1)
		}
	}

	if u.count > 0 {
		p.totals.users.Add(-1)
	}

	p.totals.addBytes(-int64(u.bytes))
	p.totals.messages.Add(-int64(u.count))
	p.totals.dropped.Add(int64(u.count))

	u.dead = true
	u.threads, u.summaries, u.count, u.bytes = nil, nil, 0, 0
	u.mu.Unlock()
}

// Sweep removes expired messages and chat summaries and returns how many
// messages it evicted. It purges one sweepInterval before each limit and never
// holds the pool lock while walking a user's buffer.
func (p *Pool) Sweep() (evicted int) {
	now := p.now()
	p.mu.RLock()

	ids := make([]string, 0, len(p.users))
	for id := range p.users {
		ids = append(ids, id)
	}

	p.mu.RUnlock()

	for _, id := range ids {
		u := p.lock(id, false)
		if u == nil {
			continue
		}

		evicted += p.purge(u, now, p.cfg.Retention-sweepPurgeMargin)

		empty := len(u.threads) == 0 && len(u.summaries) == 0 && !p.filledNow(u, now)
		u.mu.Unlock()

		if empty {
			p.unlinkIfEmpty(id)
		}
	}

	return evicted
}

// unlinkIfEmpty removes id from the pool when it is still empty. Lock order is
// pool, then user; no other path takes the pool lock while holding a user lock.
func (p *Pool) unlinkIfEmpty(id string) {
	now := p.now()

	p.mu.Lock()
	defer p.mu.Unlock()

	u := p.users[id]
	if u == nil {
		return
	}

	u.mu.Lock()
	defer u.mu.Unlock()

	if len(u.threads) == 0 && len(u.summaries) == 0 && !p.filledNow(u, now) {
		u.dead = true

		delete(p.users, id)
	}
}

// Run sweeps every sweepInterval until ctx ends.
func (p *Pool) Run(ctx context.Context) {
	t := time.NewTicker(p.interval)
	defer t.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			p.Sweep()
		}
	}
}

// Stats returns the number of linked users and the total unexpired buffered
// messages and accounted bytes. Expired entries are purged first, so the
// figures never include content past Retention.
func (p *Pool) Stats() (users, messages, bytes int) {
	p.mu.RLock()

	all := make([]*userBuf, 0, len(p.users))
	for _, u := range p.users {
		all = append(all, u)
	}

	p.mu.RUnlock()

	now := p.now()

	for _, u := range all {
		u.mu.Lock()
		if !u.dead {
			p.purgeLazy(u, now)

			users++
			messages += u.count
			bytes += u.bytes
		}
		u.mu.Unlock()
	}

	return users, messages, bytes
}

// purgeLazy drops what reached Retention. Caller holds u.mu.
func (p *Pool) purgeLazy(u *userBuf, now time.Time) {
	p.purge(u, now, p.cfg.Retention)
}

// purge drops every chat whose window is at least window old, and every chat
// summary at least that old. It returns the number of messages dropped. Caller
// holds u.mu.
func (p *Pool) purge(u *userBuf, now time.Time, window time.Duration) (dropped int) {
	for jid, t := range u.threads {
		if now.Sub(t.lastAddAt) >= window {
			dropped += len(t.msgs)

			u.removeThread(jid, t, evictWindow)
		}
	}

	for jid, c := range u.summaries {
		if now.Sub(c.storedAt) >= window {
			delete(u.summaries, jid)
		}
	}

	return dropped
}
