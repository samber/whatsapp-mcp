package wa

import (
	"context"
	"log/slog"
	"slices"
	"sync"
	"testing"
	"time"
)

const (
	// offlineWaitLong is a wait no test reaches: only the marker or a cancel
	// can end it.
	offlineWaitLong = time.Minute
	// offlineWaitShort is the wait of the timeout tests.
	offlineWaitShort = 150 * time.Millisecond
	// offlineSettle is how long a test lets a blocked call prove it stays
	// blocked.
	offlineSettle = 50 * time.Millisecond
	// offlineEnds bounds the wait for a call that must end.
	offlineEnds = 5 * time.Second
)

// liveOf returns the live session behind s.
func liveOf(t *testing.T, s Session) *liveSession {
	t.Helper()

	ls, ok := s.(*liveSession)
	if !ok {
		t.Fatalf("session is %T, want *liveSession", s)
	}

	return ls
}

// runAwait runs awaitOfflineSync in a goroutine and returns a channel that
// closes when it returns.
func runAwait(ctx context.Context, ls *liveSession) <-chan struct{} {
	ended := make(chan struct{})

	go func() {
		defer close(ended)

		ls.awaitOfflineSync(ctx)
	}()

	return ended
}

func requireBlocked(t *testing.T, ended <-chan struct{}) {
	t.Helper()

	select {
	case <-ended:
		t.Fatal("awaitOfflineSync returned before the marker, want it blocked")
	case <-time.After(offlineSettle):
	}
}

func requireEnds(t *testing.T, ended <-chan struct{}) {
	t.Helper()

	select {
	case <-ended:
	case <-time.After(offlineEnds):
		t.Fatal("awaitOfflineSync still blocked, want it to end")
	}
}

// TestAwaitOfflineSync_BlocksUntilTheMarker: a call right after a connection
// waits for the end of the queued events, and the marker releases it.
func TestAwaitOfflineSync_BlocksUntilTheMarker(t *testing.T) {
	t.Parallel()

	f := newManagerFixture(t, withOfflineWait(offlineWaitLong))
	userID, _ := f.linkUser(t, "0001")
	s, c := f.live(t, userID)

	ended := runAwait(context.Background(), liveOf(t, s))
	requireBlocked(t, ended)

	c.Emit(offlineCompletedEvent{Count: 3})
	requireEnds(t, ended)
}

// TestAwaitOfflineSync_DoneMarkerNeverBlocksAgain: once the marker came, later
// calls pass at once.
func TestAwaitOfflineSync_DoneMarkerNeverBlocksAgain(t *testing.T) {
	t.Parallel()

	f := newManagerFixture(t, withOfflineWait(offlineWaitLong))
	userID, _ := f.linkUser(t, "0001")
	s, c := f.live(t, userID)

	c.Emit(offlineCompletedEvent{})
	// A second marker must not panic on the closed channel.
	c.Emit(offlineCompletedEvent{})

	requireEnds(t, runAwait(context.Background(), liveOf(t, s)))
}

// TestAwaitOfflineSync_GivesUpAfterTheWait: a marker that never comes holds a
// call for the wait, not longer.
func TestAwaitOfflineSync_GivesUpAfterTheWait(t *testing.T) {
	t.Parallel()

	f := newManagerFixture(t, withOfflineWait(offlineWaitShort))
	userID, _ := f.linkUser(t, "0001")
	s, _ := f.live(t, userID)

	start := time.Now()

	requireEnds(t, runAwait(context.Background(), liveOf(t, s)))

	if elapsed := time.Since(start); elapsed < offlineWaitShort {
		t.Errorf("returned after %v, want at least the wait %v", elapsed, offlineWaitShort)
	}
}

func TestAwaitOfflineSync_CallContextEndsTheWait(t *testing.T) {
	t.Parallel()

	f := newManagerFixture(t, withOfflineWait(offlineWaitLong))
	userID, _ := f.linkUser(t, "0001")
	s, _ := f.live(t, userID)

	ctx, cancel := context.WithCancel(context.Background())
	ended := runAwait(ctx, liveOf(t, s))

	requireBlocked(t, ended)
	cancel()
	requireEnds(t, ended)
}

// TestAwaitOfflineSync_ReconnectionWaitsAgain: the marker of the first
// connection says nothing about the queue of the second.
func TestAwaitOfflineSync_ReconnectionWaitsAgain(t *testing.T) {
	t.Parallel()

	f := newManagerFixture(t, withOfflineWait(offlineWaitLong))
	userID, _ := f.linkUser(t, "0001")
	s, c := f.live(t, userID)

	// The first Connected event only opens the first connection.
	c.Emit(connectedEvent{})
	c.Emit(offlineCompletedEvent{})
	requireEnds(t, runAwait(context.Background(), liveOf(t, s)))

	c.Emit(connectedEvent{})

	ended := runAwait(context.Background(), liveOf(t, s))
	requireBlocked(t, ended)

	c.Emit(offlineCompletedEvent{})
	requireEnds(t, ended)
}

// TestChatCalls_WaitForTheOfflineQueue: list_chats and read_chat both wait for
// the end of the queued events before they answer.
func TestChatCalls_WaitForTheOfflineQueue(t *testing.T) {
	t.Parallel()

	calls := map[string]func(ctx context.Context, s Session) error{
		"Chats": func(ctx context.Context, s Session) error {
			_, err := s.Chats(ctx, DefaultChatsLimit)
			return err
		},
		"ReadChat": func(ctx context.Context, s Session) error {
			_, err := s.ReadChat(ctx, testChatJID().String(), "", DefaultReadLimit)
			return err
		},
	}

	for name, call := range calls {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			f := newManagerFixture(t, withOfflineWait(offlineWaitShort))
			userID, _ := f.linkUser(t, "0001")
			s, c := f.live(t, userID)

			// The phone answers at once, so only the wait for the marker can
			// make the call last.
			answerRecent(c, historyChat{JID: testChatJID().String(), Msgs: []Message{chatMsg("m1", testNowTS, "hi")}, RawCount: 1})
			answerHistory(c, chatMsg("m0", testNowTS-60, "older"))

			start := time.Now()

			if err := call(context.Background(), s); err != nil {
				t.Fatalf("%s: %v", name, err)
			}

			if elapsed := time.Since(start); elapsed < offlineWaitShort {
				t.Errorf("%s returned after %v, want it to wait at least %v for the marker", name, elapsed, offlineWaitShort)
			}
		})
	}
}

// TestUndecryptable_FlagsTheChatForTheSession: a lost message makes the chat's
// first page say its newest messages may be missing, also after later
// messages arrived, and leaves other chats alone.
func TestUndecryptable_FlagsTheChatForTheSession(t *testing.T) {
	t.Parallel()

	f := newManagerFixture(t)
	userID, _ := f.linkUser(t, "0001")
	ctx := context.Background()

	var (
		mu    sync.Mutex
		kinds []string
	)

	f.m.hooks.Undecryptable = func(kind string) {
		mu.Lock()
		defer mu.Unlock()

		kinds = append(kinds, kind)
	}

	s, c := f.live(t, userID)
	answerRecent(c, historyChat{JID: testChatJID().String(), Msgs: []Message{chatMsg("m1", testNowTS, "hi")}, RawCount: 1})

	c.Emit(undecryptableEvent{Chat: testChatJID().String(), Unavailable: true})
	// A later readable message of the same chat must not hide the loss.
	c.Emit(liveEvent{Msg: chatMsg("m2", testNowTS+1, "later")})
	c.Emit(undecryptableEvent{Chat: testOtherChat})

	page, err := s.ReadChat(ctx, testChatJID().String(), "", DefaultReadLimit)
	if err != nil {
		t.Fatalf("ReadChat: %v", err)
	}

	if !page.MayBeStale {
		t.Errorf("page = %+v, want MayBeStale after an unreadable message", page)
	}

	mu.Lock()
	defer mu.Unlock()

	if want := []string{UndecryptableUnavailable, UndecryptableFailed}; !slices.Equal(kinds, want) {
		t.Errorf("hook kinds = %v, want %v", kinds, want)
	}
}

// TestUndecryptable_OtherChatNotFlagged: the flag is per chat.
func TestUndecryptable_OtherChatNotFlagged(t *testing.T) {
	t.Parallel()

	f := newManagerFixture(t)
	userID, _ := f.linkUser(t, "0001")

	s, c := f.live(t, userID)
	answerRecent(c, historyChat{JID: testChatJID().String(), Msgs: []Message{chatMsg("m1", testNowTS, "hi")}, RawCount: 1})

	c.Emit(undecryptableEvent{Chat: testOtherChat})

	page, err := s.ReadChat(context.Background(), testChatJID().String(), "", DefaultReadLimit)
	if err != nil {
		t.Fatalf("ReadChat: %v", err)
	}

	if page.MayBeStale {
		t.Errorf("page = %+v, want no MayBeStale: the lost message was in another chat", page)
	}
}

// TestNewClient_AcknowledgesAfterTheHandlers: WhatsApp drops a queued message
// once it is acknowledged, so the acknowledgement waits for the handlers.
func TestNewClient_AcknowledgesAfterTheHandlers(t *testing.T) {
	t.Parallel()

	kr := testKeyring(t)
	st := openTestStore(t, kr)

	devices, err := OpenContainer(st, kr, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatalf("OpenContainer: %v", err)
	}

	cli, err := NewClient(devices.NewDevice(), kr, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}

	if !cli.SynchronousAck {
		t.Error("SynchronousAck = false, want true: queued messages must stay queued until the session holds them")
	}
}
