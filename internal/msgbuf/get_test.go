package msgbuf

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestGet_FindsHeldMessageOfThatChatOnly(t *testing.T) {
	t.Parallel()

	p, clock := newPool(t, Config{})
	p.Add(testUser, msg("a", clock.Now(), "hello"))

	got, ok := p.Get(testUser, testChat, "a")
	require.True(t, ok)
	assert.Equal(t, "hello", got.Text)

	_, ok = p.Get(testUser, testOtherChat, "a")
	assert.False(t, ok, "another chat never answers")

	_, ok = p.Get("user-b", testChat, "a")
	assert.False(t, ok, "another user never answers")

	for _, tc := range []struct{ chat, id string }{{testChat, "missing"}, {testChat, ""}, {"", "a"}} {
		_, ok = p.Get(testUser, tc.chat, tc.id)
		assert.False(t, ok, "chat %q id %q", tc.chat, tc.id)
	}
}

func TestGet_ExpiredAndRevokedAreGoneAndWindowIsNotExtended(t *testing.T) {
	t.Parallel()

	p, clock := newPool(t, Config{})
	p.Add(testUser, msg("a", clock.Now(), "hello"), msg("b", clock.Now(), "bye"))

	assert.True(t, p.Revoke(testUser, testChat, "b", nil))

	_, ok := p.Get(testUser, testChat, "b")
	assert.False(t, ok)

	clock.Advance(testRetention - time.Second)

	_, ok = p.Get(testUser, testChat, "a")
	assert.True(t, ok)

	// The read above did not restart the window.
	clock.Advance(time.Second)

	_, ok = p.Get(testUser, testChat, "a")
	assert.False(t, ok)
}
