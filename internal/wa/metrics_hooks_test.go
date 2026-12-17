package wa

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.mau.fi/whatsmeow/types"

	"github.com/samber/whatsapp-mcp/internal/wa/watest"
)

// requestLog records the upstream request hook's calls.
type requestLog struct {
	mu    sync.Mutex
	calls []string
}

func (r *requestLog) report(op, result string) {
	r.mu.Lock()
	defer r.mu.Unlock()

	r.calls = append(r.calls, op+":"+result)
}

func (r *requestLog) got() []string {
	r.mu.Lock()
	defer r.mu.Unlock()

	return slices.Clone(r.calls)
}

// TestMeteredClient_ReportsEveryUpstreamRequest: each request to WhatsApp is
// reported once with its op and result; local reads are not requests.
func TestMeteredClient_ReportsEveryUpstreamRequest(t *testing.T) {
	t.Parallel()

	var log requestLog

	ctx := context.Background()
	group := types.NewJID("120363000000000009", types.GroupServer)
	fake := &watest.Client{SendID: "id-1", GroupInfos: map[types.JID]*types.GroupInfo{group: {JID: group}}}
	c := meter(fake, log.report)

	require.NoError(t, c.Connect(ctx))
	_, _, err := c.SendText(ctx, types.NewJID("15555550100", types.DefaultUserServer), "x", nil)
	require.NoError(t, err)
	require.NoError(t, c.RequestHistory(ctx, &types.MessageInfo{}, 1))
	require.NoError(t, c.RequestRecentChats(ctx, 1))
	_, err = c.JoinedGroups(ctx)
	require.NoError(t, err)
	_, err = c.GroupInfo(ctx, group)
	require.NoError(t, err)
	require.NoError(t, c.Logout(ctx))

	_, err = c.Contacts(ctx)
	require.NoError(t, err)
	_, err = c.PhoneForLID(ctx, types.JID{})
	require.NoError(t, err)
	c.Disconnect()

	assert.Equal(t, []string{
		OpConnect + ":ok", OpSend + ":ok", OpHistory + ":ok", OpRecentChats + ":ok", OpGroups + ":ok", OpGroups + ":ok", OpLogout + ":ok",
	}, log.got())
}

func TestMeteredClient_ReportsFailures(t *testing.T) {
	t.Parallel()

	var log requestLog

	boom := errors.New("down")
	fake := &watest.Client{ConnectErr: boom, LogoutErr: boom, GroupsErr: boom, RequestErr: boom, SendErr: boom}
	c := meter(fake, log.report)
	ctx := context.Background()

	require.ErrorIs(t, c.Connect(ctx), boom)
	require.ErrorIs(t, c.Logout(ctx), boom)
	require.ErrorIs(t, c.RequestHistory(ctx, &types.MessageInfo{}, 1), boom)
	require.ErrorIs(t, c.RequestRecentChats(ctx, 1), boom)

	_, err := c.JoinedGroups(ctx)
	require.ErrorIs(t, err, boom)

	_, _, err = c.SendText(ctx, types.JID{}, "x", nil)
	require.ErrorIs(t, err, boom)

	want := []string{OpConnect, OpLogout, OpHistory, OpRecentChats, OpGroups, OpSend}
	for i := range want {
		want[i] += ":error"
	}

	assert.Equal(t, want, log.got())
}

// TestMeter_NilReporterReturnsClient: without a hook the client is not wrapped.
func TestMeter_NilReporterReturnsClient(t *testing.T) {
	t.Parallel()

	fake := &watest.Client{}
	assert.Same(t, fake, meter(fake, nil))
}

// TestManager_ReportsConnectThroughHook: a session's connection counts as one
// upstream request, and the manager's live count follows it.
func TestManager_ReportsConnectThroughHook(t *testing.T) {
	t.Parallel()

	var log requestLog

	f := newManagerFixture(t, func(_ *ManagerConfig, d *ManagerDeps, _ *managerFixture) {
		d.Hooks.UpstreamRequest = log.report
	})

	assert.Zero(t, f.m.LiveSessions())

	userID, _ := f.linkUser(t, "01")
	f.live(t, userID)

	assert.Equal(t, 1, f.m.LiveSessions())
	assert.Equal(t, []string{OpConnect + ":ok"}, log.got())
}

// TestManager_AdoptedClientIsMetered: the client a pairing hands over reports
// like one the manager built.
func TestManager_AdoptedClientIsMetered(t *testing.T) {
	t.Parallel()

	var log requestLog

	f := newManagerFixture(t, func(_ *ManagerConfig, d *ManagerDeps, _ *managerFixture) {
		d.Hooks.UpstreamRequest = log.report
	})

	userID, _ := f.linkUser(t, "02")
	require.NoError(t, f.m.Adopt(context.Background(), userID, &watest.Client{}))

	f.m.mu.Lock()
	s := f.m.live[userID]
	f.m.mu.Unlock()

	require.NotNil(t, s)
	require.NoError(t, s.client().Logout(context.Background()))
	assert.Equal(t, []string{OpLogout + ":ok"}, log.got())
}

// TestAnchorFlush_HookRunsAfterWrite: the hook runs once per write that
// reached the store, never for a failed or empty one.
func TestAnchorFlush_HookRunsAfterWrite(t *testing.T) {
	t.Parallel()

	b, st, _ := newBatcherFixture()
	runs := 0

	b.onFlush = func(context.Context) { runs++ }

	require.NoError(t, b.FlushAll(context.Background()))
	assert.Zero(t, runs, "nothing to write")

	b.Note("u1", testAnchor("m1", testAnchorTS))

	st.failed = errors.New("disk full")

	require.Error(t, b.FlushAll(context.Background()))
	assert.Zero(t, runs, "failed write")

	st.failed = nil

	require.NoError(t, b.FlushAll(context.Background()))
	assert.Equal(t, 1, runs)
}

// TestShutdown_FlushesDirtyAnchorsImmediately: a graceful stop writes a dirty
// anchor at once, though the batcher's interval since its last write has not
// passed and the store is still open.
func TestShutdown_FlushesDirtyAnchorsImmediately(t *testing.T) {
	t.Parallel()

	f := newManagerFixture(t)
	userID, _ := f.linkUser(t, "0003")
	_, c := f.live(t, userID)
	ctx := context.Background()

	c.Emit(liveEvent{Msg: chatMsg("m1", testNowTS, "a")})
	require.NoError(t, f.m.anchors.Tick(ctx), "a first write starts the interval")

	c.Emit(liveEvent{Msg: chatMsg("m2", testNowTS+5, "b")})
	require.NoError(t, f.m.anchors.Tick(ctx), "the interval has not passed: nothing is written")

	stored, err := f.st.Anchors(ctx, userID)
	require.NoError(t, err)
	require.Len(t, stored, 1)
	require.Equal(t, "m1", stored[0].MsgID)

	require.NoError(t, f.m.FlushAnchors(ctx))

	stored, err = f.st.Anchors(ctx, userID)
	require.NoError(t, err)
	require.Len(t, stored, 1)
	assert.Equal(t, "m2", stored[0].MsgID)
}
