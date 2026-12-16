package msgbuf

import (
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// recount derives the gauge fields from the buffer's contents, walking every
// user and chat under its lock: the reference TotalStats must agree with.
func recount(p *Pool) (s TotalStats) {
	p.mu.RLock()
	defer p.mu.RUnlock()

	for _, u := range p.users {
		u.mu.Lock()

		if u.count > 0 {
			s.Users++
		}

		for _, t := range u.threads {
			if len(t.msgs) > 0 {
				s.Chats++
			}

			for _, e := range t.msgs {
				s.Messages++
				s.Bytes += int64(e.size)
			}
		}

		u.mu.Unlock()
	}

	return s
}

// requireTotals checks the gauge fields against a recount and the invariant
// added - dropped == messages.
func requireTotals(t *testing.T, p *Pool) TotalStats {
	t.Helper()

	got, want := p.TotalStats(), recount(p)
	assert.Equal(t, want.Bytes, got.Bytes, "bytes")
	assert.Equal(t, want.Messages, got.Messages, "messages")
	assert.Equal(t, want.Chats, got.Chats, "chats")
	assert.Equal(t, want.Users, got.Users, "users")
	assert.Equal(t, got.Messages, got.Added-got.Dropped, "added - dropped")
	assert.GreaterOrEqual(t, got.BytesMax, got.Bytes, "bytes max")

	return got
}

func tsMsg(chat, id string, at time.Time, text string) Message {
	m := msg(id, at, text)
	m.ChatJID = chat

	return m
}

func TestTotalStats_ExactAfterEveryMutation(t *testing.T) {
	t.Parallel()

	p, clock := newPool(t, Config{MaxMessagesPerUser: 4})
	now := clock.Now()

	// Add across two chats and two users.
	p.Add("u1", tsMsg("c1", "1", now, "aa"), tsMsg("c1", "2", now.Add(time.Second), "bb"), tsMsg("c2", "3", now.Add(2*time.Second), "cc"))
	p.Add("u2", tsMsg("c1", "1", now, "dd"))
	s := requireTotals(t, p)
	assert.EqualValues(t, 4, s.Messages)
	assert.EqualValues(t, 3, s.Chats)
	assert.EqualValues(t, 2, s.Users)
	assert.EqualValues(t, 4, s.Added)

	// A duplicate is not counted.
	p.Add("u1", tsMsg("c1", "1", now, "aa"))
	assert.EqualValues(t, 4, p.TotalStats().Added)

	// Edit changes the bytes only.
	before := p.TotalStats().Bytes
	require.True(t, p.Edit("u1", "c1", "1", "aaaaaaaaaa", nil))
	s = requireTotals(t, p)
	assert.Equal(t, before+8, s.Bytes)
	assert.EqualValues(t, 4, s.Messages)

	// Count cap: the fifth message of u1 evicts the oldest.
	p.Add("u1", tsMsg("c2", "4", now.Add(3*time.Second), "ee"), tsMsg("c2", "5", now.Add(4*time.Second), "ff"))
	s = requireTotals(t, p)
	assert.EqualValues(t, 1, s.EvictedCount)
	assert.EqualValues(t, 0, s.EvictedBytes)

	// Revoke drops one message, without an eviction.
	require.True(t, p.Revoke("u1", "c2", "5", nil))
	s = requireTotals(t, p)
	assert.EqualValues(t, 1, s.EvictedCount)

	// Drop removes the whole user.
	p.Drop("u2")
	s = requireTotals(t, p)
	assert.EqualValues(t, 1, s.Users)

	// Window expiry removes the rest.
	clock.Advance(testRetention)
	p.Sweep()
	s = requireTotals(t, p)
	assert.Zero(t, s.Messages)
	assert.Zero(t, s.Bytes)
	assert.Zero(t, s.Chats)
	assert.Zero(t, s.Users)
	assert.Positive(t, s.EvictedWindow)
	assert.Equal(t, s.Added, s.Dropped)
}

func TestTotalStats_ByteCapEvictionCountedAsBytes(t *testing.T) {
	t.Parallel()

	p, clock := newPool(t, Config{MaxBytesPerUser: 3 * (entryOverheadBytes + 200)})
	now := clock.Now()

	for i := range 6 {
		p.Add(testUser, msg(fmt.Sprintf("m%d", i), now.Add(time.Duration(i)*time.Second), string(make([]byte, 100))))
	}

	s := requireTotals(t, p)
	assert.Positive(t, s.EvictedBytes)
	assert.Zero(t, s.EvictedCount)
	assert.Equal(t, s.EvictedBytes, s.Dropped)
}

func TestTotalStats_BytesMaxKeepsPeak(t *testing.T) {
	t.Parallel()

	p, clock := newPool(t, Config{})
	p.Add(testUser, msg("1", clock.Now(), "hello"), msg("2", clock.Now().Add(time.Second), "world"))

	peak := p.TotalStats().Bytes
	require.Positive(t, peak)

	require.True(t, p.Revoke(testUser, testChat, "1", nil))
	s := p.TotalStats()
	assert.Less(t, s.Bytes, peak)
	assert.Equal(t, peak, s.BytesMax)

	clock.Advance(testRetention)
	p.Sweep()

	s = p.TotalStats()
	assert.Zero(t, s.Bytes)
	assert.Equal(t, peak, s.BytesMax)
}

func TestTotalStats_BytesMaxFollowsEditGrowth(t *testing.T) {
	t.Parallel()

	p, clock := newPool(t, Config{})
	p.Add(testUser, msg("1", clock.Now(), "a"))
	require.True(t, p.Edit(testUser, testChat, "1", "aaaaaaaaaaaa", nil))

	s := p.TotalStats()
	assert.Equal(t, s.Bytes, s.BytesMax)
}

func TestTotalStats_ChatsAndUsersTransitions(t *testing.T) {
	t.Parallel()

	// One message allowed: the chat emptied by the cap keeps its floor entry
	// but holds no message, so it is not counted.
	p, clock := newPool(t, Config{MaxMessagesPerUser: 1})
	now := clock.Now()

	p.Add("u1", tsMsg("c1", "1", now, "a"))
	p.Add("u1", tsMsg("c2", "2", now.Add(time.Second), "b"))

	s := requireTotals(t, p)
	assert.EqualValues(t, 1, s.Chats)
	assert.EqualValues(t, 1, s.Users)

	// A user whose only message is revoked is not counted.
	p.Add("u2", tsMsg("c1", "9", now, "z"))
	assert.EqualValues(t, 2, p.TotalStats().Users)
	require.True(t, p.Revoke("u2", "c1", "9", nil))

	s = requireTotals(t, p)
	assert.EqualValues(t, 1, s.Users)
	assert.EqualValues(t, 1, s.Chats)

	// A user holding only chat summaries or the filled flag is not counted.
	p.PutChats("u3", Chat{JID: "c1"})
	p.MarkFilled("u3")
	assert.EqualValues(t, 1, p.TotalStats().Users)
}

func TestTotalStats_FloorIgnoredAddNotCounted(t *testing.T) {
	t.Parallel()

	p, clock := newPool(t, Config{MaxMessagesPerUser: 1})
	now := clock.Now()

	p.Add(testUser, msg("2", now.Add(time.Second), "b"))
	p.Add(testUser, msg("3", now.Add(2*time.Second), "c")) // evicts "2", floor at "2"
	added := p.TotalStats().Added

	p.Add(testUser, msg("1", now, "old")) // at or before the floor: ignored
	assert.Equal(t, added, p.TotalStats().Added)
}

func TestTotalStats_Race(t *testing.T) {
	t.Parallel()

	p, clock := newPool(t, Config{MaxMessagesPerUser: 50})
	now := clock.Now()

	const (
		workers = 8
		rounds  = 300
	)

	var wg sync.WaitGroup

	for w := range workers {
		user := fmt.Sprintf("u%d", w%3)
		chat := fmt.Sprintf("c%d", w%4)

		wg.Go(func() {
			for i := range rounds {
				id := fmt.Sprintf("w%d-%d", w, i)
				p.Add(user, tsMsg(chat, id, now.Add(time.Duration(i)*time.Second), "text"))

				switch i % 5 {
				case 0:
					p.Revoke(user, chat, id, nil)
				case 1:
					p.Edit(user, chat, id, "edited text", nil)
				case 2:
					p.Sweep()
				case 3:
					_ = p.TotalStats()
				}
			}
		})
	}

	wg.Go(func() {
		for range rounds {
			p.Drop("u1")
		}
	})

	wg.Wait()
	requireTotals(t, p)
}
