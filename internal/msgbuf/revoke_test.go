package msgbuf

import (
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const testOtherChat = "chat-2@s.whatsapp.net"

func TestRevoke_RemovesBufferedMessage(t *testing.T) {
	t.Parallel()

	p, clock := newPool(t, Config{})
	now := clock.Now()
	p.Add(testUser, msg("a", now, "keep"), msg("b", now.Add(time.Second), "secret"))

	_, _, before := p.Stats()

	assert.True(t, p.Revoke(testUser, testChat, "b", nil))

	got := p.Messages(testUser, testChat, Cursor{}, 10)
	require.Len(t, got, 1)
	assert.Equal(t, "a", got[0].ID)

	users, count, after := p.Stats()
	assert.Equal(t, 1, users)
	assert.Equal(t, 1, count)
	assert.Less(t, after, before, "the revoked message's bytes are released")

	// The same id coming back (a history answer) is not stored again.
	p.Add(testUser, msg("b", now.Add(time.Second), "secret"))
	assert.Len(t, p.Messages(testUser, testChat, Cursor{}, 10), 1)
}

func TestRevoke_UnknownIsNoop(t *testing.T) {
	t.Parallel()

	p, clock := newPool(t, Config{})
	p.Add(testUser, msg("a", clock.Now(), "keep"))

	assert.False(t, p.Revoke(testUser, testChat, "missing", nil))
	assert.False(t, p.Revoke(testUser, testOtherChat, "a", nil))
	assert.False(t, p.Revoke("nobody", testChat, "a", nil))
	assert.False(t, p.Revoke(testUser, "", "", nil))
	assert.Len(t, p.Messages(testUser, testChat, Cursor{}, 10), 1)
}

func TestEdit_ReplacesTextOfBufferedMessage(t *testing.T) {
	t.Parallel()

	p, clock := newPool(t, Config{})
	p.Add(testUser, msg("a", clock.Now(), "old"))

	assert.True(t, p.Edit(testUser, testChat, "a", "new text", nil))

	got := p.Messages(testUser, testChat, Cursor{}, 10)
	require.Len(t, got, 1)
	assert.Equal(t, "new text", got[0].Text)

	_, _, bytes := p.Stats()
	assert.Equal(t, entrySize(got[0]), bytes, "bytes follow the new text")
}

func TestEdit_OtherChatOrUnknownHasNoEffect(t *testing.T) {
	t.Parallel()

	p, clock := newPool(t, Config{})
	p.Add(testUser, msg("a", clock.Now(), "old"))

	assert.False(t, p.Edit(testUser, testOtherChat, "a", "hijack", nil))
	assert.False(t, p.Edit(testUser, testChat, "missing", "x", nil))
	assert.False(t, p.Edit("nobody", testChat, "a", "x", nil))

	got := p.Messages(testUser, testChat, Cursor{}, 10)
	require.Len(t, got, 1)
	assert.Equal(t, "old", got[0].Text)
	assert.Empty(t, p.Messages(testUser, testOtherChat, Cursor{}, 10), "no message is created")
}

func TestRevokeAndEdit_RefusedByCheck(t *testing.T) {
	t.Parallel()

	p, clock := newPool(t, Config{})
	p.Add(testUser, msg("a", clock.Now(), "original"))

	refuse := func(Message) bool { return false }

	assert.False(t, p.Revoke(testUser, testChat, "a", refuse))
	assert.False(t, p.Edit(testUser, testChat, "a", "forged", refuse))

	got := p.Messages(testUser, testChat, Cursor{}, 10)
	require.Len(t, got, 1)
	assert.Equal(t, "original", got[0].Text)

	var seen Message

	assert.True(t, p.Edit(testUser, testChat, "a", "fixed", func(m Message) bool { seen = m; return true }))
	assert.Equal(t, "original", seen.Text, "the check sees the stored message")
}

func TestRevoke_RevokedIDsCapped(t *testing.T) {
	t.Parallel()

	p, clock := newPool(t, Config{})
	now := clock.Now()

	total := maxRevokedPerChat + 1
	for i := range total {
		p.Add(testUser, msg(fmt.Sprintf("m%04d", i), now.Add(time.Duration(i)*time.Second), "x"))
	}

	for i := range total {
		require.True(t, p.Revoke(testUser, testChat, fmt.Sprintf("m%04d", i), nil))
	}

	u := p.lock(testUser, false)
	held := len(u.threads[testChat].revoked)
	u.mu.Unlock()

	assert.Equal(t, maxRevokedPerChat, held)

	// The oldest revoked id was forgotten: a copy of it is stored again; the
	// newest is still refused.
	p.Add(testUser, msg("m0000", now, "x"), msg(fmt.Sprintf("m%04d", total-1), now.Add(time.Duration(total-1)*time.Second), "x"))

	got := p.Messages(testUser, testChat, Cursor{}, 10)
	require.Len(t, got, 1)
	assert.Equal(t, "m0000", got[0].ID)
}

func TestRevokedCapConstant(t *testing.T) {
	t.Parallel()

	assert.Equal(t, 256, maxRevokedPerChat)
}
