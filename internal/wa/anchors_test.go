package wa

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/samber/whatsapp-mcp/internal/msgbuf"
	"github.com/samber/whatsapp-mcp/internal/store"
)

const (
	// testAnchorTS is the unix-second time of the oldest test anchor.
	testAnchorTS = int64(1_800_000_000)
	// testAnchorUserA, testAnchorUserB and testAnchorUserC are app user ids.
	testAnchorUserA = "user-a"
	testAnchorUserB = "user-b"
	testAnchorUserC = "user-c"
	// testAnchorChat is a fictional chat JID.
	testAnchorChat = "16666660001@s.whatsapp.net"
	// testSpecInterval is the documented 3 minutes between anchor writes,
	// spelled out so a changed constant cannot hide inside the test's own steps.
	testSpecInterval = 3 * time.Minute
)

// fakeAnchorStore is an in-memory anchorStore applying the strictly-newer rule.
type fakeAnchorStore struct {
	mu     sync.Mutex
	rows   map[string]map[string]store.Anchor
	calls  []map[string][]store.Anchor
	failed error
}

func newFakeAnchorStore() *fakeAnchorStore {
	return &fakeAnchorStore{rows: make(map[string]map[string]store.Anchor)}
}

func (f *fakeAnchorStore) UpsertAnchorsBatch(_ context.Context, byUser map[string][]store.Anchor) (map[string][]store.Anchor, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.calls = append(f.calls, byUser)

	if f.failed != nil {
		return nil, f.failed
	}

	skipped := make(map[string][]store.Anchor)

	for user, as := range byUser {
		for _, a := range as {
			if f.rows[user] == nil {
				f.rows[user] = make(map[string]store.Anchor)
			}

			if cur, ok := f.rows[user][a.ChatJID]; ok && a.TS <= cur.TS {
				skipped[user] = append(skipped[user], a)
				continue
			}

			f.rows[user][a.ChatJID] = a
		}
	}

	return skipped, nil
}

func (f *fakeAnchorStore) Anchor(_ context.Context, userID, chatJID string) (store.Anchor, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	a, ok := f.rows[userID][chatJID]

	return a, ok, nil
}

func (f *fakeAnchorStore) Anchors(_ context.Context, userID string) ([]store.Anchor, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	var out []store.Anchor
	for _, a := range f.rows[userID] {
		out = append(out, a)
	}

	return out, nil
}

// seed puts a row straight into the fake, as another server would.
func (f *fakeAnchorStore) seed(user string, a store.Anchor) {
	f.mu.Lock()
	defer f.mu.Unlock()

	if f.rows[user] == nil {
		f.rows[user] = make(map[string]store.Anchor)
	}

	f.rows[user][a.ChatJID] = a
}

func (f *fakeAnchorStore) callCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()

	return len(f.calls)
}

func (f *fakeAnchorStore) setFailure(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.failed = err
}

// fakeClock is a settable clock.
type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()

	return c.now
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.now = c.now.Add(d)
}

func newBatcherFixture() (*anchorBatcher, *fakeAnchorStore, *fakeClock) {
	st := newFakeAnchorStore()
	clock := &fakeClock{now: time.Unix(testAnchorTS, 0)}

	return newAnchorBatcher(st, clock.Now), st, clock
}

func testAnchor(msg string, ts int64) store.Anchor {
	return store.Anchor{ChatJID: testAnchorChat, MsgID: msg, TS: ts}
}

func TestAnchorFlush_ThrottledToInterval(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	b, st, clock := newBatcherFixture()

	for i := range 50 {
		b.Note(testAnchorUserA, testAnchor("m", testAnchorTS+int64(i)))
	}

	if st.callCount() != 0 {
		t.Fatalf("Note wrote: %d calls, want 0", st.callCount())
	}

	if err := b.Tick(ctx); err != nil {
		t.Fatalf("Tick: %v", err)
	}

	if st.callCount() != 1 {
		t.Fatalf("calls after first tick = %d, want 1", st.callCount())
	}

	// The spec fixes the interval; asserting it keeps the literal steps below honest.
	if anchorFlushInterval != testSpecInterval {
		t.Fatalf("anchorFlushInterval = %v, want %v", anchorFlushInterval, testSpecInterval)
	}

	// More notes and ticks inside the interval: nothing is written.
	b.Note(testAnchorUserA, testAnchor("m2", testAnchorTS+100))
	clock.Advance(testSpecInterval - time.Second)

	if err := b.Tick(ctx); err != nil {
		t.Fatalf("Tick: %v", err)
	}

	if st.callCount() != 1 {
		t.Fatalf("calls inside the interval = %d, want 1", st.callCount())
	}

	// At the interval the dirty anchor is written.
	clock.Advance(time.Second)

	if err := b.Tick(ctx); err != nil {
		t.Fatalf("Tick: %v", err)
	}

	if st.callCount() != 2 {
		t.Fatalf("calls at the interval = %d, want 2", st.callCount())
	}

	// A tick with nothing dirty writes nothing.
	clock.Advance(2 * anchorFlushInterval)

	if err := b.Tick(ctx); err != nil {
		t.Fatalf("Tick: %v", err)
	}

	if st.callCount() != 2 {
		t.Errorf("calls with nothing dirty = %d, want 2", st.callCount())
	}
}

func TestAnchorBatcher_KeepsNewestPerChat(t *testing.T) {
	t.Parallel()

	b, _, _ := newBatcherFixture()

	b.Note(testAnchorUserA, testAnchor("new", testAnchorTS+5))
	b.Note(testAnchorUserA, testAnchor("old", testAnchorTS+4))
	b.Note(testAnchorUserA, testAnchor("tie", testAnchorTS+5))

	got, ok, err := b.Lookup(context.Background(), testAnchorUserA, testAnchorChat)
	if err != nil || !ok || got.MsgID != "new" {
		t.Errorf("Lookup = %+v, %v, %v; want the first newest (new)", got, ok, err)
	}
}

func TestAnchorBatcher_DropsInvalidNotes(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	b, st, _ := newBatcherFixture()

	// One bad anchor would make the store refuse every later batch.
	b.Note(testAnchorUserA, store.Anchor{ChatJID: "", MsgID: "m", TS: testAnchorTS})
	b.Note(testAnchorUserA, store.Anchor{ChatJID: testAnchorChat, MsgID: "", TS: testAnchorTS})
	b.Note(testAnchorUserA, store.Anchor{ChatJID: testAnchorChat, MsgID: "m", TS: 0})

	if err := b.FlushAll(ctx); err != nil {
		t.Fatalf("FlushAll: %v", err)
	}

	if st.callCount() != 0 {
		t.Errorf("invalid notes reached the store: %d calls", st.callCount())
	}
}

func TestAnchorBatcher_FlushAllOneBatchAllUsers(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	b, st, clock := newBatcherFixture()

	for _, u := range []string{testAnchorUserA, testAnchorUserB, testAnchorUserC} {
		b.Note(u, testAnchor("m-"+u, testAnchorTS))
	}

	// FlushAll ignores the interval, even right after a write.
	if err := b.Tick(ctx); err != nil {
		t.Fatalf("Tick: %v", err)
	}

	b.Note(testAnchorUserA, testAnchor("later", testAnchorTS+1))
	clock.Advance(time.Second)

	if err := b.FlushAll(ctx); err != nil {
		t.Fatalf("FlushAll: %v", err)
	}

	if st.callCount() != 2 {
		t.Fatalf("calls = %d, want 1 (tick, 3 users) + 1 (flush all)", st.callCount())
	}

	if got := len(st.calls[0]); got != 3 {
		t.Errorf("first batch users = %d, want 3 in one call", got)
	}

	if st.rows[testAnchorUserA][testAnchorChat].MsgID != "later" {
		t.Error("FlushAll did not write the newer anchor")
	}
}

func TestAnchorBatcher_StaleSkipAdoptsStored(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	b, st, _ := newBatcherFixture()

	stored := testAnchor("stored-newer", testAnchorTS+10)
	st.seed(testAnchorUserA, stored)

	b.Note(testAnchorUserA, testAnchor("ours-older", testAnchorTS+5))

	if err := b.FlushAll(ctx); err != nil {
		t.Fatalf("FlushAll: %v", err)
	}

	got, ok, err := b.Lookup(ctx, testAnchorUserA, testAnchorChat)
	if err != nil || !ok || got != stored {
		t.Errorf("Lookup = %+v, %v, %v; want the stored newer %+v", got, ok, err, stored)
	}
}

func TestAnchorBatcher_NewerNoteDuringFlushStaysDirty(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	b, st, _ := newBatcherFixture()
	b.Note(testAnchorUserA, testAnchor("first", testAnchorTS))

	// The fake store sees one flush in flight; a newer Note lands before it returns.
	hold := make(chan struct{})
	entered := make(chan struct{})
	gated := &gateStore{fakeAnchorStore: st, entered: entered, hold: hold}
	b.st = gated

	done := make(chan error, 1)

	go func() { done <- b.FlushAll(ctx) }()

	<-entered
	b.Note(testAnchorUserA, testAnchor("second", testAnchorTS+1))
	close(hold)

	if err := <-done; err != nil {
		t.Fatalf("FlushAll: %v", err)
	}

	b.st = st

	if err := b.FlushAll(ctx); err != nil {
		t.Fatalf("second FlushAll: %v", err)
	}

	if got := st.rows[testAnchorUserA][testAnchorChat].MsgID; got != "second" {
		t.Errorf("stored msg = %q, want the newer note written by the next flush", got)
	}
}

// gateStore blocks UpsertAnchorsBatch until hold closes.
type gateStore struct {
	*fakeAnchorStore
	entered chan struct{}
	hold    chan struct{}
}

func (g *gateStore) UpsertAnchorsBatch(ctx context.Context, byUser map[string][]store.Anchor) (map[string][]store.Anchor, error) {
	close(g.entered)
	<-g.hold

	return g.fakeAnchorStore.UpsertAnchorsBatch(ctx, byUser)
}

func TestAnchorBatcher_FailedFlushStaysDirty(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	b, st, clock := newBatcherFixture()
	b.Note(testAnchorUserA, testAnchor("m", testAnchorTS))

	boom := errors.New("disk full")
	st.setFailure(boom)

	if err := b.Tick(ctx); !errors.Is(err, boom) {
		t.Fatalf("Tick err = %v, want the store error", err)
	}

	// A newer note during the outage must survive the retry.
	b.Note(testAnchorUserA, testAnchor("newer", testAnchorTS+1))
	st.setFailure(nil)
	clock.Advance(time.Second) // far inside the interval: a failed write does not start it

	if err := b.Tick(ctx); err != nil {
		t.Fatalf("retry Tick: %v", err)
	}

	if got := st.rows[testAnchorUserA][testAnchorChat].MsgID; got != "newer" {
		t.Errorf("stored msg = %q, want newer", got)
	}
}

func TestAnchorBatcher_ForgetDropsPending(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	b, st, _ := newBatcherFixture()

	b.Note(testAnchorUserA, testAnchor("m", testAnchorTS))
	b.Note(testAnchorUserB, testAnchor("m", testAnchorTS))
	b.Forget(testAnchorUserA)

	if err := b.FlushAll(ctx); err != nil {
		t.Fatalf("FlushAll: %v", err)
	}

	if _, written := st.rows[testAnchorUserA]; written {
		t.Error("forgotten user's anchor was written")
	}

	if _, written := st.rows[testAnchorUserB]; !written {
		t.Error("other user's anchor was not written")
	}
}

func TestAnchorBatcher_FlushUserOnlyThatUser(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	b, st, _ := newBatcherFixture()

	b.Note(testAnchorUserA, testAnchor("m", testAnchorTS))
	b.Note(testAnchorUserB, testAnchor("m", testAnchorTS))

	if err := b.FlushUser(ctx, testAnchorUserA); err != nil {
		t.Fatalf("FlushUser: %v", err)
	}

	if _, written := st.rows[testAnchorUserB]; written {
		t.Error("FlushUser wrote another user")
	}

	if _, written := st.rows[testAnchorUserA]; !written {
		t.Error("FlushUser did not write the user")
	}

	if err := b.FlushUser(ctx, "nobody"); err != nil {
		t.Errorf("FlushUser(unknown) = %v, want nil", err)
	}
}

func TestAnchorBatcher_LookupFallsBackToStore(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	b, st, _ := newBatcherFixture()

	if _, ok, err := b.Lookup(ctx, testAnchorUserA, testAnchorChat); err != nil || ok {
		t.Fatalf("Lookup of nothing: ok %v, err %v", ok, err)
	}

	stored := testAnchor("stored", testAnchorTS)
	st.seed(testAnchorUserA, stored)

	got, ok, err := b.Lookup(ctx, testAnchorUserA, testAnchorChat)
	if err != nil || !ok || got != stored {
		t.Errorf("Lookup = %+v, %v, %v; want %+v", got, ok, err, stored)
	}

	// A RAM anchor wins over the store's.
	b.Note(testAnchorUserA, testAnchor("ram", testAnchorTS+1))

	if got, _, _ := b.Lookup(ctx, testAnchorUserA, testAnchorChat); got.MsgID != "ram" {
		t.Errorf("Lookup msg = %q, want the RAM anchor", got.MsgID)
	}
}

func TestAnchorBatcher_RunFlushesAndStops(t *testing.T) {
	t.Parallel()

	b, st, clock := newBatcherFixture()
	b.pollEvery = time.Millisecond

	b.Note(testAnchorUserA, testAnchor("m", testAnchorTS))

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})

	go func() {
		defer close(done)

		b.Run(ctx)
	}()

	deadline := time.Now().Add(5 * time.Second)
	for st.callCount() == 0 {
		if time.Now().After(deadline) {
			t.Fatal("Run did not flush")
		}

		time.Sleep(time.Millisecond)
	}

	// Run only polls: the interval throttle still applies.
	b.Note(testAnchorUserA, testAnchor("m2", testAnchorTS+1))
	time.Sleep(20 * time.Millisecond)

	if st.callCount() != 1 {
		t.Errorf("Run wrote inside the interval: %d calls", st.callCount())
	}

	clock.Advance(anchorFlushInterval)

	for st.callCount() < 2 {
		if time.Now().After(deadline) {
			t.Fatal("Run did not flush after the interval")
		}

		time.Sleep(time.Millisecond)
	}

	cancel()

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not stop on cancel")
	}
}

// TestMaxAnchorsMatchesBufferChats: an anchor exists for every chat the buffer
// can list, no more.
func TestMaxAnchorsMatchesBufferChats(t *testing.T) {
	t.Parallel()

	if store.MaxAnchorsPerUser != msgbuf.MaxChatsPerUser {
		t.Errorf("store.MaxAnchorsPerUser = %d, msgbuf.MaxChatsPerUser = %d", store.MaxAnchorsPerUser, msgbuf.MaxChatsPerUser)
	}
}

// TestAnchorBatcher_NoteRejectsWhatStoreRejects: Note and the store share one
// validity rule, so nothing Note keeps can make the store refuse a batch.
func TestAnchorBatcher_NoteRejectsWhatStoreRejects(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	b, st, clock := newBatcherFixture()
	limit := clock.Now().Add(store.MaxAnchorClockSkew).Unix()

	const msValue = int64(1_700_000_000_000)

	bad := []store.Anchor{
		{ChatJID: " \t", MsgID: "m", TS: testAnchorTS},
		{ChatJID: testAnchorChat, MsgID: "", TS: testAnchorTS},
		{ChatJID: testAnchorChat, MsgID: "m", TS: -1},
		{ChatJID: testAnchorChat, MsgID: "ms", TS: msValue},
		{ChatJID: testAnchorChat, MsgID: "over", TS: limit + 1},
	}

	for _, a := range bad {
		b.Note(testAnchorUserA, a)
	}

	if got := b.Dropped(); got != uint64(len(bad)) {
		t.Errorf("Dropped = %d, want %d", got, len(bad))
	}

	if _, ok, _ := b.Lookup(ctx, testAnchorUserA, testAnchorChat); ok {
		t.Error("an invalid anchor reached pending")
	}

	// now+skew is the last accepted time; a seconds value still lands after the refused ms value.
	b.Note(testAnchorUserA, testAnchor("edge", limit))

	if got, ok, _ := b.Lookup(ctx, testAnchorUserA, testAnchorChat); !ok || got.MsgID != "edge" {
		t.Fatalf("now+skew refused: %+v, %v", got, ok)
	}

	if b.Dropped() != uint64(len(bad)) {
		t.Errorf("a valid note was counted as dropped: %d", b.Dropped())
	}

	other := store.Anchor{ChatJID: "16666660002@s.whatsapp.net", MsgID: "sec", TS: testAnchorTS}
	b.Note(testAnchorUserA, other)

	if err := b.FlushAll(ctx); err != nil {
		t.Fatalf("FlushAll: %v", err)
	}

	if got := st.rows[testAnchorUserA][other.ChatJID]; got != other {
		t.Errorf("stored = %+v, want %+v", got, other)
	}
}

// TestAnchorBatcher_PendingCappedWhileStoreDown: with the store down, memory
// holds at most MaxAnchorsPerUser anchors per user, the newest ones.
func TestAnchorBatcher_PendingCappedWhileStoreDown(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	b, st, _ := newBatcherFixture()
	st.setFailure(errors.New("store down"))

	total := store.MaxAnchorsPerUser + 20
	chat := func(i int) string { return fmt.Sprintf("1666%07d@s.whatsapp.net", i) }

	for i := range total {
		b.Note(testAnchorUserA, store.Anchor{ChatJID: chat(i), MsgID: "m", TS: testAnchorTS + int64(i)})
	}

	// An anchor older than every held one is not kept.
	b.Note(testAnchorUserA, store.Anchor{ChatJID: chat(total + 1), MsgID: "old", TS: testAnchorTS - 1})

	if err := b.FlushAll(ctx); err == nil {
		t.Fatal("FlushAll succeeded against a failing store")
	}

	b.mu.Lock()
	held := len(b.pending[testAnchorUserA])
	b.mu.Unlock()

	if held != store.MaxAnchorsPerUser {
		t.Fatalf("pending = %d, want %d", held, store.MaxAnchorsPerUser)
	}

	st.setFailure(nil)

	if err := b.FlushAll(ctx); err != nil {
		t.Fatalf("FlushAll: %v", err)
	}

	rows := st.rows[testAnchorUserA]
	if _, ok := rows[chat(0)]; ok {
		t.Error("the oldest anchor survived the cap")
	}

	if _, ok := rows[chat(total-1)]; !ok {
		t.Error("the newest anchor was evicted")
	}

	if _, ok := rows[chat(total+1)]; ok {
		t.Error("an anchor older than all held ones was kept")
	}

	if len(rows) != store.MaxAnchorsPerUser {
		t.Errorf("stored = %d, want %d", len(rows), store.MaxAnchorsPerUser)
	}
}
