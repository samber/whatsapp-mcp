package msgbuf

import (
	"context"
	"fmt"
	"math"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	testRetention = 6 * time.Hour
	testUser      = "user-a"
	testChat      = "chat-1@s.whatsapp.net"
)

type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func newClock() *fakeClock {
	return &fakeClock{t: time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)}
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()

	return c.t
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.t = c.t.Add(d)
}

func newPool(t *testing.T, cfg Config) (*Pool, *fakeClock) {
	t.Helper()

	clock := newClock()

	if cfg.Retention == 0 {
		cfg.Retention = testRetention
	}

	return New(cfg, clock.Now), clock
}

func msg(id string, at time.Time, text string) Message {
	return Message{ID: id, ChatJID: testChat, SenderJID: "s@s.whatsapp.net", Time: at, Kind: "text", Text: text}
}

func ids(ms []Message) []string {
	out := make([]string, len(ms))
	for i, m := range ms {
		out[i] = m.ID
	}

	return out
}

func TestMessages_AgeExactlyRetentionExpired(t *testing.T) {
	t.Parallel()

	p, clock := newPool(t, Config{})
	p.Add(testUser, msg("1", clock.Now(), "hello"))
	clock.Advance(testRetention)
	assert.Empty(t, p.Messages(testUser, testChat, Cursor{}, 10))
}

func TestMessages_AgeJustUnderRetentionReturned(t *testing.T) {
	t.Parallel()

	p, clock := newPool(t, Config{})
	p.Add(testUser, msg("1", clock.Now(), "hello"))
	clock.Advance(testRetention - time.Nanosecond)
	assert.Equal(t, []string{"1"}, ids(p.Messages(testUser, testChat, Cursor{}, 10)))
}

func TestMessages_AgeCountsFromReceptionNotWhatsAppTime(t *testing.T) {
	t.Parallel()

	p, clock := newPool(t, Config{})
	// A message the phone sent two days ago, received just now.
	p.Add(testUser, msg("1", clock.Now().Add(-48*time.Hour), "old history"))
	assert.Equal(t, []string{"1"}, ids(p.Messages(testUser, testChat, Cursor{}, 10)))
}

func TestSweep_RemovesExpired(t *testing.T) {
	t.Parallel()

	p, clock := newPool(t, Config{})
	p.Add(testUser, msg("1", clock.Now(), "a"), msg("2", clock.Now(), "b"))
	p.PutChats(testUser, Chat{JID: testChat, Title: "t", LastMessageAt: clock.Now()})
	clock.Advance(testRetention)
	assert.Equal(t, 2, p.Sweep())
	_, messages, bytes := p.Stats()
	assert.Zero(t, messages)
	assert.Zero(t, bytes)
	assert.Empty(t, p.Chats(testUser, 10))
}

func TestSweep_KeepsLiveAndEmptiesPool(t *testing.T) {
	t.Parallel()

	p, clock := newPool(t, Config{})
	// Each chat expires on its own window: two chats, added an hour apart.
	p.Add(testUser, msg("1", clock.Now(), "a"))
	clock.Advance(time.Hour)
	p.Add(testUser, chatMsg("other", "2", 1000))
	clock.Advance(testRetention - time.Hour)
	assert.Equal(t, 1, p.Sweep())
	assert.Equal(t, []string{"2"}, ids(p.Messages(testUser, "other", Cursor{}, 10)))
	clock.Advance(time.Hour)
	assert.Equal(t, 1, p.Sweep())
	users, _, _ := p.Stats()
	assert.Zero(t, users, "an emptied user is unlinked")
}

func TestSweep_KeepsFilledUser(t *testing.T) {
	t.Parallel()

	p, _ := newPool(t, Config{})
	p.MarkFilled(testUser)
	p.Sweep()
	assert.True(t, p.Filled(testUser))
}

func TestAdd_EvictsOldestOverCount(t *testing.T) {
	t.Parallel()

	p, clock := newPool(t, Config{})
	for i := range MaxMessagesPerUser + 1 {
		p.Add(testUser, msg(fmt.Sprintf("m%05d", i), clock.Now().Add(time.Duration(i)*time.Second), "x"))
	}

	_, messages, _ := p.Stats()
	assert.Equal(t, MaxMessagesPerUser, messages)
	got := p.Messages(testUser, testChat, Cursor{}, MaxMessagesPerUser+10)
	require.Len(t, got, MaxMessagesPerUser)
	assert.NotContains(t, ids(got), "m00000", "oldest evicted")
	assert.Contains(t, ids(got), "m00001")
	assert.Equal(t, fmt.Sprintf("m%05d", MaxMessagesPerUser), got[0].ID, "newest kept")
}

func TestAdd_EvictsOldestOverBytes(t *testing.T) {
	t.Parallel()

	p, clock := newPool(t, Config{})
	text := strings.Repeat("a", maxStoredTextBytes)

	const added = 200 // 200 x 16 KiB = 3.2 MiB, over MaxBytesPerUser
	for i := range added {
		p.Add(testUser, msg(fmt.Sprintf("m%03d", i), clock.Now().Add(time.Duration(i)*time.Second), text))
	}

	_, messages, bytes := p.Stats()
	assert.LessOrEqual(t, bytes, MaxBytesPerUser)
	assert.Less(t, messages, added)
	assert.Positive(t, messages)

	got := p.Messages(testUser, testChat, Cursor{}, added)
	assert.Equal(t, "m199", got[0].ID, "newest kept")
	assert.NotContains(t, ids(got), "m000")
}

func TestAdd_TruncatesTextAtRuneBoundary(t *testing.T) {
	t.Parallel()

	p, clock := newPool(t, Config{})
	// A 3-byte rune straddles the cap whatever the alignment.
	for pad := range 3 {
		text := strings.Repeat("a", pad) + strings.Repeat("€", maxStoredTextBytes)
		p.Add(testUser, msg(fmt.Sprintf("p%d", pad), clock.Now(), text))
	}

	got := p.Messages(testUser, testChat, Cursor{}, 10)
	require.Len(t, got, 3)

	for _, m := range got {
		assert.True(t, utf8.ValidString(m.Text), m.ID)
		assert.LessOrEqual(t, len(m.Text), maxStoredTextBytes, m.ID)
		assert.Greater(t, len(m.Text), maxStoredTextBytes-utf8.UTFMax, m.ID)
	}
}

func TestAdd_DuplicateIDKeepsOne(t *testing.T) {
	t.Parallel()

	p, clock := newPool(t, Config{})
	p.Add(testUser, msg("1", clock.Now(), "first"))
	p.Add(testUser, msg("1", clock.Now(), "second"))
	got := p.Messages(testUser, testChat, Cursor{}, 10)
	require.Len(t, got, 1)
	assert.Equal(t, "first", got[0].Text)

	_, messages, _ := p.Stats()
	assert.Equal(t, 1, messages)
}

func TestAdd_SameIDInTwoChatsKeepsBoth(t *testing.T) {
	t.Parallel()

	p, clock := newPool(t, Config{})
	a, b := msg("1", clock.Now(), "a"), msg("1", clock.Now(), "b")
	b.ChatJID = "chat-2@s.whatsapp.net"
	p.Add(testUser, a, b)
	_, messages, _ := p.Stats()
	assert.Equal(t, 2, messages)
}

func TestAdd_IgnoresMissingIDOrChat(t *testing.T) {
	t.Parallel()

	p, clock := newPool(t, Config{})
	p.Add(testUser, msg("", clock.Now(), "x"), Message{ID: "1", Time: clock.Now()})
	_, messages, _ := p.Stats()
	assert.Zero(t, messages)
}

func TestMessages_BeforeCursorPages(t *testing.T) {
	t.Parallel()

	p, clock := newPool(t, Config{})

	base := clock.Now()
	for i := range 10 {
		p.Add(testUser, msg(fmt.Sprintf("m%d", i), base.Add(time.Duration(i)*time.Second), "x"))
	}

	page1 := p.Messages(testUser, testChat, Cursor{}, 4)
	assert.Equal(t, []string{"m9", "m8", "m7", "m6"}, ids(page1), "newest first")
	page2 := p.Messages(testUser, testChat, CursorOf(page1[len(page1)-1]), 4)
	assert.Equal(t, []string{"m5", "m4", "m3", "m2"}, ids(page2), "no overlap")
	page3 := p.Messages(testUser, testChat, CursorOf(page2[len(page2)-1]), 4)
	assert.Equal(t, []string{"m1", "m0"}, ids(page3))
	assert.Empty(t, p.Messages(testUser, testChat, CursorOf(page3[len(page3)-1]), 4))
}

func TestMessages_CursorTieBrokenByID(t *testing.T) {
	t.Parallel()

	p, clock := newPool(t, Config{})
	at := clock.Now()
	p.Add(testUser, msg("a", at, "x"), msg("b", at, "x"), msg("c", at, "x"))
	all := p.Messages(testUser, testChat, Cursor{}, 10)
	assert.Equal(t, []string{"c", "b", "a"}, ids(all))
	assert.Equal(t, []string{"a"}, ids(p.Messages(testUser, testChat, Cursor{ID: "b", Unix: at.Unix()}, 10)))
}

func TestMessages_FiltersByChatAndLimit(t *testing.T) {
	t.Parallel()

	p, clock := newPool(t, Config{})
	other := msg("o", clock.Now(), "x")
	other.ChatJID = "chat-2@s.whatsapp.net"
	p.Add(testUser, msg("1", clock.Now(), "x"), other)
	assert.Equal(t, []string{"1"}, ids(p.Messages(testUser, testChat, Cursor{}, 10)))
	assert.Nil(t, p.Messages(testUser, testChat, Cursor{}, 0))
	assert.Nil(t, p.Messages(testUser, testChat, Cursor{}, -1))
}

func TestMessages_UnknownUserEmpty(t *testing.T) {
	t.Parallel()

	p, _ := newPool(t, Config{})
	assert.Nil(t, p.Messages("nobody", testChat, Cursor{}, 10))
	assert.Nil(t, p.Chats("nobody", 10))
	assert.False(t, p.Filled("nobody"))
	users, _, _ := p.Stats()
	assert.Zero(t, users, "reads never create a user")
}

func TestMessages_EmptyChatJIDReturnsNil(t *testing.T) {
	t.Parallel()

	p, clock := newPool(t, Config{})
	p.Add(testUser, msg("1", clock.Now(), "x"))
	assert.NotPanics(t, func() { assert.Nil(t, p.Messages(testUser, "", Cursor{}, 10)) })
}

func TestChats_OrderedAndCapped(t *testing.T) {
	t.Parallel()

	p, clock := newPool(t, Config{MaxChatsPerUser: 3})

	base := clock.Now()
	for i := range 5 {
		p.PutChats(testUser, Chat{JID: fmt.Sprintf("c%d", i), Title: "t", LastMessageAt: base.Add(time.Duration(i) * time.Minute)})
	}

	got := p.Chats(testUser, 10)
	require.Len(t, got, 3)
	assert.Equal(t, []string{"c4", "c3", "c2"}, []string{got[0].JID, got[1].JID, got[2].JID})
	assert.Len(t, p.Chats(testUser, 2), 2)
	p.PutChats(testUser, Chat{JID: "c4", Title: "renamed", LastMessageAt: base.Add(time.Hour)})
	assert.Equal(t, "renamed", p.Chats(testUser, 1)[0].Title, "upsert replaces")
}

func TestDrop_ClearsUserAndFilled(t *testing.T) {
	t.Parallel()

	p, clock := newPool(t, Config{})
	p.Add(testUser, msg("1", clock.Now(), "x"))
	p.PutChats(testUser, Chat{JID: testChat})
	p.MarkFilled(testUser)
	require.True(t, p.Filled(testUser))
	p.Drop(testUser)
	assert.False(t, p.Filled(testUser))
	assert.Nil(t, p.Messages(testUser, testChat, Cursor{}, 10))
	assert.Nil(t, p.Chats(testUser, 10))
	users, messages, bytes := p.Stats()
	assert.Zero(t, users+messages+bytes)
	assert.NotPanics(t, func() { p.Drop("nobody") })
}

func TestUsersIsolated(t *testing.T) {
	t.Parallel()

	p, clock := newPool(t, Config{})
	p.Add("user-a", msg("1", clock.Now(), "secret a"))
	p.Add("user-b", msg("2", clock.Now(), "secret b"))
	p.PutChats("user-a", Chat{JID: "only-a"})
	assert.Equal(t, []string{"1"}, ids(p.Messages("user-a", testChat, Cursor{}, 10)))
	assert.Equal(t, []string{"2"}, ids(p.Messages("user-b", testChat, Cursor{}, 10)))
	assert.Empty(t, p.Chats("user-b", 10))
	p.MarkFilled("user-a")
	assert.False(t, p.Filled("user-b"))
	p.Drop("user-a")
	assert.Equal(t, []string{"2"}, ids(p.Messages("user-b", testChat, Cursor{}, 10)))
}

func TestNew_RefusesBadConfig(t *testing.T) {
	t.Parallel()

	now := time.Now

	assert.Panics(t, func() { New(Config{Retention: 0}, now) })
	assert.Panics(t, func() { New(Config{Retention: -time.Second}, now) })
	assert.Panics(t, func() { New(Config{Retention: MaxRetention + time.Nanosecond}, now) })
	assert.Panics(t, func() { New(Config{Retention: time.Hour}, nil) })
	assert.NotPanics(t, func() { New(Config{Retention: MaxRetention}, now) })
	assert.Panics(t, func() { New(Config{Retention: time.Nanosecond}, now) })
	assert.Panics(t, func() { New(Config{Retention: minRetention - time.Nanosecond}, now) })
	assert.Panics(t, func() { New(Config{Retention: 119 * time.Second}, now) })
	assert.NotPanics(t, func() { New(Config{Retention: minRetention}, now) })
}

// chatMsg builds a message of chat whose WhatsApp time is unix second ts.
func chatMsg(chat, id string, ts int64) Message {
	return Message{ID: id, ChatJID: chat, SenderJID: "s@s.whatsapp.net", Time: time.Unix(ts, 0), Kind: "text", Text: "x"}
}

func TestChatWindow_ExpiresTogetherAfterLastAdd(t *testing.T) {
	t.Parallel()

	p, clock := newPool(t, Config{})
	p.Add(testUser, chatMsg(testChat, "1", 1000))
	clock.Advance(3 * time.Hour)
	p.Add(testUser, chatMsg(testChat, "2", 2000))
	clock.Advance(testRetention - time.Nanosecond)
	assert.Equal(t, []string{"2", "1"}, ids(p.Messages(testUser, testChat, Cursor{}, 10)))
	clock.Advance(time.Nanosecond)
	assert.Empty(t, p.Messages(testUser, testChat, Cursor{}, 10))
}

func TestPagedBackOlderKeepsRecentAlive(t *testing.T) {
	t.Parallel()

	p, clock := newPool(t, Config{})
	p.Add(testUser, chatMsg(testChat, "recent", 5000))
	clock.Advance(5 * time.Hour)
	p.Add(testUser, chatMsg(testChat, "older", 1000))
	clock.Advance(2 * time.Hour)
	assert.Equal(t, []string{"recent", "older"}, ids(p.Messages(testUser, testChat, Cursor{}, 10)))
	clock.Advance(4*time.Hour - time.Nanosecond)
	assert.Len(t, p.Messages(testUser, testChat, Cursor{}, 10), 2)
	clock.Advance(time.Nanosecond)
	assert.Empty(t, p.Messages(testUser, testChat, Cursor{}, 10))
}

func TestReadDoesNotExtendWindow(t *testing.T) {
	t.Parallel()

	p, clock := newPool(t, Config{})
	p.Add(testUser, chatMsg(testChat, "1", 1000))
	clock.Advance(5 * time.Hour)
	assert.Len(t, p.Messages(testUser, testChat, Cursor{}, 10), 1)
	p.Chats(testUser, 10)
	p.Stats()
	clock.Advance(time.Hour)
	assert.Empty(t, p.Messages(testUser, testChat, Cursor{}, 10))
}

func TestRecentNeverEvictedBeforeOlder(t *testing.T) {
	t.Parallel()

	const capacity = 5

	p, clock := newPool(t, Config{MaxMessagesPerUser: capacity})
	for i := range capacity {
		p.Add(testUser, chatMsg(testChat, fmt.Sprintf("new%d", i), int64(1000+i)))
		clock.Advance(time.Minute)
	}

	// Older history fetched later must not push out the newer messages.
	for i := range 3 {
		p.Add(testUser, chatMsg(testChat, fmt.Sprintf("old%d", i), int64(10+i)))
		clock.Advance(time.Minute)
	}

	assert.Equal(t, []string{"new4", "new3", "new2", "new1", "new0"}, ids(p.Messages(testUser, testChat, Cursor{}, 20)))
}

func TestCountCap_EvictsOldestAcrossChats(t *testing.T) {
	t.Parallel()

	p, clock := newPool(t, Config{MaxMessagesPerUser: 3})
	p.Add(testUser, chatMsg("a", "a1", 100), chatMsg("b", "b1", 50), chatMsg("a", "a2", 300))
	clock.Advance(time.Minute)
	p.Add(testUser, chatMsg("b", "b2", 200))
	assert.Equal(t, []string{"b2"}, ids(p.Messages(testUser, "b", Cursor{}, 10)))
	assert.Equal(t, []string{"a2", "a1"}, ids(p.Messages(testUser, "a", Cursor{}, 10)))
}

func TestByteCapEvictsOldestByDate(t *testing.T) {
	t.Parallel()

	big := chatMsg(testChat, "n0", 100)
	big.Text = strings.Repeat("a", 1000)
	capBytes := 3*entrySize(big) + 50

	p, clock := newPool(t, Config{MaxBytesPerUser: capBytes})

	for i := range 3 {
		m := big
		m.ID = fmt.Sprintf("n%d", i)
		m.Time = time.Unix(int64(100+i), 0)
		p.Add(testUser, m)
		clock.Advance(time.Minute)
	}

	for i := range 2 {
		m := big
		m.ID = fmt.Sprintf("o%d", i)
		m.Time = time.Unix(int64(1+i), 0)
		p.Add(testUser, m)
		clock.Advance(time.Minute)
	}

	assert.Equal(t, []string{"n2", "n1", "n0"}, ids(p.Messages(testUser, testChat, Cursor{}, 10)))

	_, _, bytes := p.Stats()
	assert.LessOrEqual(t, bytes, capBytes)
}

const (
	randomSequences = 200
	randomSteps     = 80
	randomUsers     = 2
	randomChats     = 3
	randomCap       = 8
	randomTimeSpan  = 500
)

func TestSuffixInvariant_RandomOps(t *testing.T) {
	t.Parallel()

	for seed := range randomSequences {
		runRandomSequence(t, uint64(seed))
	}
}

type snapKey struct{ user, chat string }

// snapshot lists every visible message per user and chat.
func snapshot(p *Pool) map[snapKey]map[string]Message {
	out := map[snapKey]map[string]Message{}

	for u := range randomUsers {
		for c := range randomChats {
			k := snapKey{fmt.Sprintf("u%d", u), fmt.Sprintf("c%d", c)}
			set := map[string]Message{}

			for _, m := range p.Messages(k.user, k.chat, Cursor{}, 1<<20) {
				set[m.ID] = m
			}

			out[k] = set
		}
	}

	return out
}

func dateLess(a, b Message) bool {
	if a.Time.Unix() != b.Time.Unix() {
		return a.Time.Unix() < b.Time.Unix()
	}

	return a.ID < b.ID
}

// Constants of the splitmix64 generator: the standard increment and mixing
// multipliers and shifts. The sequences must be reproducible from a seed, so
// the tests use this fixed generator rather than a system source.
const (
	splitmixIncrement = 0x9E3779B97F4A7C15
	splitmixMulA      = 0xBF58476D1CE4E5B9
	splitmixMulB      = 0x94D049BB133111EB
	splitmixShiftA    = 30
	splitmixShiftB    = 27
	splitmixShiftC    = 31
)

type testRand struct{ state uint64 }

func (r *testRand) next() uint64 {
	r.state += splitmixIncrement
	z := r.state
	z = (z ^ (z >> splitmixShiftA)) * splitmixMulA
	z = (z ^ (z >> splitmixShiftB)) * splitmixMulB

	return z ^ (z >> splitmixShiftC)
}

// intN returns a number in [0, n).
func (r *testRand) intN(n int) int { return int(r.next()&math.MaxInt32) % n }

// randomSteps are the clock jumps a sequence picks from: around the retention
// and sweep boundaries and far beyond them.
var randomJumps = []time.Duration{
	time.Nanosecond, time.Minute, 59 * time.Minute, time.Hour, 3 * time.Hour,
	5*time.Hour + 59*time.Minute, testRetention, 12 * time.Hour, 25 * time.Hour,
}

// randomBaseUnix is the WhatsApp second the random timestamps start from.
const randomBaseUnix = 1_000_000

// refChat is the reference model of one chat entry: a naive restatement of
// the rules, used to check the buffer step by step.
type refChat struct {
	list     []Message // retained messages, ascending by date
	log      []Message // every message accepted since the chat entry appeared
	floor    Message   // newest message the caps evicted from this chat
	hasFloor bool
	lastAdd  time.Time
}

type refModel struct {
	limit int
	users map[string]map[string]*refChat
}

func newRefModel(limit int) *refModel {
	return &refModel{limit: limit, users: map[string]map[string]*refChat{}}
}

func (m *refModel) count(user string) int {
	n := 0
	for _, c := range m.users[user] {
		n += len(c.list)
	}

	return n
}

func (m *refModel) add(user string, msgs []Message, now time.Time) {
	chats := m.users[user]
	if chats == nil {
		chats = map[string]*refChat{}
		m.users[user] = chats
	}

	for _, msg := range msgs {
		c := chats[msg.ChatJID]
		if c != nil && c.hasFloor && !dateLess(c.floor, msg) {
			continue
		}

		if c != nil && containsID(c.list, msg.ID) {
			continue
		}

		if c == nil {
			c = &refChat{}
			chats[msg.ChatJID] = c
		}

		c.list = append(c.list, msg)
		sort.Slice(c.list, func(i, j int) bool { return dateLess(c.list[i], c.list[j]) })
		c.log = append(c.log, msg)
		c.lastAdd = now
	}

	for m.count(user) > m.limit {
		m.evictOldest(user)
	}
}

func containsID(list []Message, id string) bool {
	for _, m := range list {
		if m.ID == id {
			return true
		}
	}

	return false
}

// evictOldest removes the oldest message by date across the user's chats.
func (m *refModel) evictOldest(user string) {
	var (
		bestJID string
		best    *refChat
	)

	for jid, c := range m.users[user] {
		if len(c.list) == 0 {
			continue
		}

		if best == nil || dateLess(c.list[0], best.list[0]) ||
			(!dateLess(best.list[0], c.list[0]) && jid < bestJID) {
			bestJID, best = jid, c
		}
	}

	best.floor, best.hasFloor = best.list[0], true
	best.list = best.list[1:]
}

// purge drops every chat entry whose last add is at least window old.
func (m *refModel) purge(now time.Time, window time.Duration) {
	for _, chats := range m.users {
		for jid, c := range chats {
			if now.Sub(c.lastAdd) >= window {
				delete(chats, jid)
			}
		}
	}
}

// applyRandomOp performs one random operation on the buffer and the model.
func applyRandomOp(rng *testRand, p *Pool, clock *fakeClock, model *refModel, generated *[]Message, next *int) {
	user := fmt.Sprintf("u%d", rng.intN(randomUsers))
	chat := fmt.Sprintf("c%d", rng.intN(randomChats))

	switch op := rng.intN(10); {
	case op < 5:
		var batch []Message

		for range 1 + rng.intN(3) {
			if len(*generated) > 0 && rng.intN(3) == 0 {
				// Send an earlier message again: a duplicate, or older history.
				batch = append(batch, (*generated)[rng.intN(len(*generated))])

				continue
			}

			*next++
			msg := chatMsg(fmt.Sprintf("c%d", rng.intN(randomChats)), fmt.Sprintf("m%d", *next), randomBaseUnix+int64(rng.intN(randomTimeSpan)))
			*generated = append(*generated, msg)
			batch = append(batch, msg)
		}

		p.Add(user, batch...)
		model.add(user, batch, clock.Now())
	case op < 7:
		clock.Advance(randomJumps[rng.intN(len(randomJumps))])
	case op == 7:
		p.Sweep()
		model.purge(clock.Now(), testRetention-sweepPurgeMargin)
	case op == 8:
		p.Messages(user, chat, Cursor{}, 1+rng.intN(5))
	case rng.intN(4) == 0:
		p.Drop(user)
		delete(model.users, user)
	default:
		p.Stats()
	}
}

// checkVanished fails when a message that vanished between two snapshots left
// an older message of its chat visible.
func checkVanished(t *testing.T, seed uint64, step int, prev, cur map[snapKey]map[string]Message) {
	t.Helper()

	for k, was := range prev {
		for id, gone := range was {
			if _, ok := cur[k][id]; ok {
				continue
			}

			for _, kept := range cur[k] {
				if dateLess(kept, gone) {
					t.Fatalf("seed %d step %d: %s kept while newer %s vanished in %v", seed, step, kept.ID, gone.ID, k)
				}
			}
		}
	}
}

// checkModel fails when the visible messages differ from the model, or when
// they are not exactly the accepted messages of the chat from the oldest
// visible one on: no gap, no older message coming back.
func checkModel(t *testing.T, seed uint64, step int, model *refModel, cur map[snapKey]map[string]Message) {
	t.Helper()

	for k, visible := range cur {
		var c *refChat
		if chats := model.users[k.user]; chats != nil {
			c = chats[k.chat]
		}

		want := map[string]bool{}

		if c != nil {
			for _, m := range c.list {
				want[m.ID] = true
			}
		}

		if len(want) != len(visible) {
			t.Fatalf("seed %d step %d: %v holds %d messages, model %d", seed, step, k, len(visible), len(want))
		}

		for id := range visible {
			if !want[id] {
				t.Fatalf("seed %d step %d: %v shows %s, model does not", seed, step, k, id)
			}
		}

		if len(visible) == 0 {
			continue
		}

		checkNoGap(t, seed, step, k, c, visible)
	}
}

// checkNoGap fails when an accepted message of the chat that is not older than
// the oldest visible one is missing.
func checkNoGap(t *testing.T, seed uint64, step int, k snapKey, c *refChat, visible map[string]Message) {
	t.Helper()

	var oldest Message

	first := true

	for _, m := range visible {
		if first || dateLess(m, oldest) {
			oldest, first = m, false
		}
	}

	for _, m := range c.log {
		if !dateLess(m, oldest) && visible[m.ID].ID == "" {
			t.Fatalf("seed %d step %d: %v lost %s (gap above the oldest visible %s)", seed, step, k, m.ID, oldest.ID)
		}
	}
}

func runRandomSequence(t *testing.T, seed uint64) {
	t.Helper()

	rng := &testRand{state: seed}
	clock := newClock()
	p := New(Config{Retention: testRetention, MaxMessagesPerUser: randomCap}, clock.Now)
	model := newRefModel(randomCap)

	var generated []Message

	next := 0
	prev := snapshot(p)

	for step := range randomSteps {
		applyRandomOp(rng, p, clock, model, &generated, &next)
		model.purge(clock.Now(), testRetention)

		cur := snapshot(p)
		checkVanished(t, seed, step, prev, cur)
		checkModel(t, seed, step, model, cur)

		_, messages, bytes := p.Stats()

		wantMessages, wantBytes, err := recomputeErr(p)
		if err != nil || wantMessages != messages || wantBytes != bytes {
			t.Fatalf("seed %d step %d: counters: stats %d/%d recomputed %d/%d err %v", seed, step, messages, bytes, wantMessages, wantBytes, err)
		}

		prev = cur
	}
}

// capScenario builds the state where chat A lost its oldest messages to the
// cap while chat B, the only other chat, is about to expire: cap 3, A = 12,13
// (floor 11), B = 100. It returns the clock at t0+5h.
func capScenario(t *testing.T) (*Pool, *fakeClock) {
	t.Helper()

	p, clock := newPool(t, Config{MaxMessagesPerUser: 3})
	p.Add(testUser, chatMsg("A", "a10", 10), chatMsg("A", "a11", 11), chatMsg("A", "a12", 12), chatMsg("B", "b100", 100))
	clock.Advance(5 * time.Hour)
	p.Add(testUser, chatMsg("A", "a13", 13))

	return p, clock
}

func TestFloor_ReaddAfterEvictionLeavesNoGap(t *testing.T) {
	t.Parallel()

	p, clock := capScenario(t)
	assert.Equal(t, []string{"a13", "a12"}, ids(p.Messages(testUser, "A", Cursor{}, 10)))

	clock.Advance(time.Hour) // B expires, A (renewed at 5h) lives on
	assert.Empty(t, p.Messages(testUser, "B", Cursor{}, 10))

	// Room exists now, yet older history the caps evicted must not come back.
	p.Add(testUser, chatMsg("A", "a10", 10), chatMsg("A", "a11", 11))
	assert.Equal(t, []string{"a13", "a12"}, ids(p.Messages(testUser, "A", Cursor{}, 10)))

	_, messages, _ := p.Stats()
	assert.Equal(t, 2, messages, "ignored messages are not counted")
}

func TestFloor_NewerMessageIsStored(t *testing.T) {
	t.Parallel()

	p, clock := capScenario(t)
	clock.Advance(time.Hour) // B expires, so A has room
	p.Add(testUser, chatMsg("A", "a14", 14))
	assert.Equal(t, []string{"a14", "a13", "a12"}, ids(p.Messages(testUser, "A", Cursor{}, 10)))
}

func TestFloor_ClearedAfterWindowExpiry(t *testing.T) {
	t.Parallel()

	p, clock := capScenario(t)
	clock.Advance(testRetention) // A expires six hours after its last add
	p.Add(testUser, chatMsg("A", "a10", 10))
	assert.Equal(t, []string{"a10"}, ids(p.Messages(testUser, "A", Cursor{}, 10)))
}

func TestFloor_ClearedByDrop(t *testing.T) {
	t.Parallel()

	p, _ := capScenario(t)
	p.Drop(testUser)
	p.Add(testUser, chatMsg("A", "a10", 10))
	assert.Equal(t, []string{"a10"}, ids(p.Messages(testUser, "A", Cursor{}, 10)))
}

func TestFloor_NotAppliedWithoutCapEviction(t *testing.T) {
	t.Parallel()

	p, _ := newPool(t, Config{})
	p.Add(testUser, chatMsg("A", "a20", 20))
	p.Add(testUser, chatMsg("A", "a10", 10))
	assert.Equal(t, []string{"a20", "a10"}, ids(p.Messages(testUser, "A", Cursor{}, 10)))
}

func TestFloor_SurvivesChatEmptiedByCaps(t *testing.T) {
	t.Parallel()

	p, clock := newPool(t, Config{MaxMessagesPerUser: 1})
	p.Add(testUser, chatMsg("B", "b20", 20))
	clock.Advance(3 * time.Hour)
	p.Add(testUser, chatMsg("A", "a10", 10)) // the oldest: stored, then evicted at once
	assert.Empty(t, p.Messages(testUser, "A", Cursor{}, 10))

	clock.Advance(3 * time.Hour) // B expires, A's empty entry lives on
	p.Add(testUser, chatMsg("A", "a5", 5))
	assert.Empty(t, p.Messages(testUser, "A", Cursor{}, 10), "history older than the evicted message stays out")
}

func TestAdd_DuplicateOnlyDoesNotRenewWindow(t *testing.T) {
	t.Parallel()

	p, clock := newPool(t, Config{})
	p.Add(testUser, chatMsg("A", "a1", 1))
	clock.Advance(5 * time.Hour)
	p.Add(testUser, chatMsg("A", "a1", 1))
	clock.Advance(time.Hour)
	assert.Empty(t, p.Messages(testUser, "A", Cursor{}, 10))
}

func TestAdd_FloorIgnoredDoesNotRenewWindow(t *testing.T) {
	t.Parallel()

	p, clock := capScenario(t)
	clock.Advance(5 * time.Hour)
	p.Add(testUser, chatMsg("A", "a10", 10)) // at or before the floor: ignored
	clock.Advance(time.Hour)
	assert.Empty(t, p.Messages(testUser, "A", Cursor{}, 10), "A expires six hours after its last stored message")
}

func TestAdd_StoredThenEvictedRenewsWindow(t *testing.T) {
	t.Parallel()

	p, clock := newPool(t, Config{MaxMessagesPerUser: 2})
	p.Add(testUser, chatMsg("A", "a100", 100), chatMsg("B", "b200", 200))
	clock.Advance(5 * time.Hour)
	// A new message of chat A that the cap drops at once (it is the oldest).
	p.Add(testUser, chatMsg("A", "a5", 5))
	clock.Advance(testRetention - time.Nanosecond)
	assert.Equal(t, []string{"a100"}, ids(p.Messages(testUser, "A", Cursor{}, 10)))
	clock.Advance(time.Nanosecond)
	assert.Empty(t, p.Messages(testUser, "A", Cursor{}, 10))
}

// rawChats counts stored chat summaries without any lazy purge.
func rawChats(p *Pool) int {
	p.mu.RLock()
	defer p.mu.RUnlock()

	n := 0

	for _, u := range p.users {
		u.mu.Lock()

		n += len(u.summaries)

		u.mu.Unlock()
	}

	return n
}

// The three tests below call only the method under test after the clock
// passes Retention, then look at the raw heap: no Sweep, no other read.

func TestMessages_PurgesExpiredFromHeap(t *testing.T) {
	t.Parallel()

	p, clock := newPool(t, Config{})
	p.Add(testUser, msg("1", clock.Now(), "a"))
	clock.Advance(testRetention)
	p.Messages(testUser, testChat, Cursor{}, 10)
	assert.Zero(t, rawMessages(p))
}

func TestChats_PurgesExpiredFromHeap(t *testing.T) {
	t.Parallel()

	p, clock := newPool(t, Config{})
	p.PutChats(testUser, Chat{JID: testChat, Title: "t", LastMessageAt: clock.Now()})
	clock.Advance(testRetention)
	p.Chats(testUser, 10)
	assert.Zero(t, rawChats(p))
}

func TestPutChats_PurgesExpiredFromHeap(t *testing.T) {
	t.Parallel()

	p, clock := newPool(t, Config{})
	p.PutChats(testUser, Chat{JID: "old", Title: "t", LastMessageAt: clock.Now()})
	clock.Advance(testRetention)
	p.PutChats(testUser, Chat{JID: "new", Title: "t", LastMessageAt: clock.Now()})
	assert.Equal(t, 1, rawChats(p))
}

func TestRun_SweepsAndStopsOnCancel(t *testing.T) {
	t.Parallel()

	p, clock := newPool(t, Config{})
	p.interval = 5 * time.Millisecond
	p.Add(testUser, msg("1", clock.Now(), "x"))
	clock.Advance(testRetention)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})

	go func() { p.Run(ctx); close(done) }()

	assert.Eventually(t, func() bool { _, m, _ := p.Stats(); return m == 0 }, 2*time.Second, 5*time.Millisecond)
	cancel()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Run did not stop on cancel")
	}
}

func TestConcurrentAddRead(t *testing.T) {
	t.Parallel()

	p, clock := newPool(t, Config{MaxMessagesPerUser: 50})

	const workers, perWorker = 8, 300

	var wg sync.WaitGroup
	for w := range workers {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()

			user := fmt.Sprintf("u%d", w%3)
			for i := range perWorker {
				p.Add(user, msg(fmt.Sprintf("w%d-%d", w, i), clock.Now(), "x"))
				p.PutChats(user, Chat{JID: testChat, LastMessageAt: clock.Now()})
				p.Messages(user, testChat, Cursor{}, 10)
				p.Chats(user, 5)
				p.Stats()

				switch i % 100 {
				case 50:
					clock.Advance(testRetention)
					p.Sweep()
				case 99:
					p.Drop(user)
				}
			}
		}(w)
	}

	wg.Wait()

	_, messages, bytes := p.Stats()
	assert.LessOrEqual(t, messages, 3*50)

	wantMessages, wantBytes := recompute(p)
	assert.Equal(t, wantMessages, messages, "Stats messages match the stored entries")
	assert.Equal(t, wantBytes, bytes, "Stats bytes match the stored entries")
}

// recompute sums the stored entries of every user and checks each user's
// counters and duplicate index against them.
func recompute(p *Pool) (messages, bytes int) {
	messages, bytes, err := recomputeErr(p)
	if err != nil {
		panic(err)
	}

	return messages, bytes
}

func recomputeErr(p *Pool) (messages, bytes int, err error) {
	p.mu.RLock()
	defer p.mu.RUnlock()

	for _, u := range p.users {
		u.mu.Lock()

		sum, count := 0, 0

		for jid, th := range u.threads {
			if (len(th.msgs) == 0 && !th.hasFloor) || len(th.ids) != len(th.msgs) {
				err = fmt.Errorf("chat %s: %d messages, %d ids", jid, len(th.msgs), len(th.ids))
			}

			for i, e := range th.msgs {
				sum += entrySize(e.msg)
				count++

				if i > 0 && !dateLess(th.msgs[i-1].msg, e.msg) {
					err = fmt.Errorf("chat %s not sorted by date at %d", jid, i)
				}
			}
		}

		if sum != u.bytes || count != u.count {
			err = fmt.Errorf("inconsistent user: bytes %d vs %d, count %d vs %d", u.bytes, sum, u.count, count)
		}

		messages += count
		bytes += sum

		u.mu.Unlock()
	}

	return messages, bytes, err
}

func TestChats_AgeExactlyRetentionExpired(t *testing.T) {
	t.Parallel()

	p, clock := newPool(t, Config{})
	p.PutChats(testUser, Chat{JID: testChat, LastMessageAt: clock.Now()})
	clock.Advance(testRetention)
	assert.Empty(t, p.Chats(testUser, 10))
}

func TestChats_AgeJustUnderRetentionReturned(t *testing.T) {
	t.Parallel()

	p, clock := newPool(t, Config{})
	p.PutChats(testUser, Chat{JID: testChat, LastMessageAt: clock.Now()})
	clock.Advance(testRetention - time.Nanosecond)
	assert.Len(t, p.Chats(testUser, 10), 1)
}

func TestStats_ExcludesExpired(t *testing.T) {
	t.Parallel()

	p, clock := newPool(t, Config{})
	p.Add(testUser, msg("1", clock.Now(), "a"))
	clock.Advance(testRetention)

	_, messages, bytes := p.Stats()
	assert.Zero(t, messages)
	assert.Zero(t, bytes)
}

func TestAdd_ExpiredDuplicateIsReplaced(t *testing.T) {
	t.Parallel()

	p, clock := newPool(t, Config{})
	p.Add(testUser, msg("1", clock.Now(), "first"))
	clock.Advance(testRetention)
	p.Add(testUser, msg("1", clock.Now(), "second"))

	got := p.Messages(testUser, testChat, Cursor{}, 10)
	require.Len(t, got, 1)
	assert.Equal(t, "second", got[0].Text)

	// The fresh copy lives a full retention from its own reception.
	clock.Advance(testRetention - time.Nanosecond)
	assert.Len(t, p.Messages(testUser, testChat, Cursor{}, 10), 1)

	wantMessages, wantBytes := recompute(p)
	_, messages, bytes := p.Stats()

	assert.Equal(t, 1, wantMessages)
	assert.Equal(t, wantMessages, messages)
	assert.Equal(t, wantBytes, bytes)
}

func TestBytes_ExactAfterEvictionAndDuplicate(t *testing.T) {
	t.Parallel()

	p, clock := newPool(t, Config{MaxMessagesPerUser: 5})
	for i := range 12 {
		p.Add(testUser, msg(fmt.Sprintf("m%d", i), clock.Now(), strings.Repeat("a", i)))
		p.Add(testUser, msg(fmt.Sprintf("m%d", i), clock.Now(), "duplicate"))
	}

	wantMessages, wantBytes := recompute(p)
	_, messages, bytes := p.Stats()

	assert.Equal(t, 5, wantMessages)
	assert.Equal(t, wantMessages, messages)
	assert.Equal(t, wantBytes, bytes)

	// Byte-cap eviction keeps the counter exact too.
	big := strings.Repeat("b", maxStoredTextBytes)
	for i := range 200 {
		p.Add("big", msg(fmt.Sprintf("b%d", i), clock.Now(), big))
	}

	_, _, bytes = p.Stats()
	_, wantBytes = recompute(p)
	assert.Equal(t, wantBytes, bytes)
	assert.LessOrEqual(t, bytes, MaxBytesPerUser)
}

func TestSweep_PurgesOneIntervalEarly(t *testing.T) {
	t.Parallel()

	p, clock := newPool(t, Config{})
	p.PutChats(testUser, Chat{JID: testChat, LastMessageAt: clock.Now()})
	p.Add(testUser, msg("1", clock.Now(), "a"))

	purgeAge := testRetention - sweepInterval

	clock.Advance(purgeAge - time.Nanosecond)
	assert.Zero(t, p.Sweep(), "one nanosecond before the margin nothing is purged")
	assert.Len(t, p.Messages(testUser, testChat, Cursor{}, 10), 1)

	clock.Advance(time.Nanosecond)
	assert.Equal(t, 1, p.Sweep())
	assert.Empty(t, p.Chats(testUser, 10))
	assert.Zero(t, rawMessages(p), "gone from the heap, not only filtered")
}

// rawMessages counts stored entries without any lazy purge.
func rawMessages(p *Pool) int {
	messages, _ := recompute(p)

	return messages
}

func TestAdd_PurgesExpiredWithoutSweep(t *testing.T) {
	t.Parallel()

	p, clock := newPool(t, Config{})
	p.Add(testUser, msg("old", clock.Now(), "a"))
	clock.Advance(testRetention)
	p.Add(testUser, msg("new", clock.Now(), "b"))
	assert.Equal(t, 1, rawMessages(p), "Add dropped the expired entry")
}

func TestFilled_LapsesAfterRetention(t *testing.T) {
	t.Parallel()

	p, clock := newPool(t, Config{})
	p.MarkFilled(testUser)
	clock.Advance(testRetention - time.Nanosecond)
	assert.True(t, p.Filled(testUser))
	clock.Advance(time.Nanosecond)
	assert.False(t, p.Filled(testUser))
}

func TestSweep_UnlinksIdleUser(t *testing.T) {
	t.Parallel()

	p, clock := newPool(t, Config{})
	p.MarkFilled(testUser)
	assert.Zero(t, p.Sweep())

	users, _, _ := p.Stats()
	assert.Equal(t, 1, users, "filled user stays linked")

	clock.Advance(testRetention)
	p.Sweep()

	users, _, _ = p.Stats()
	assert.Zero(t, users, "idle user with a lapsed filled mark is unlinked")
}
