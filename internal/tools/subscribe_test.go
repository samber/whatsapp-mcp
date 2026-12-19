package tools

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/samber/whatsapp-mcp/internal/wa"
)

const (
	// subWait bounds every wait of these tests: far above a local round trip.
	subWait = 5 * time.Second
	// subPoll is the pause between two checks of a condition.
	subPoll = 5 * time.Millisecond

	testOtherUserID = "user-2"
	testOtherChat   = "15555550124@s.whatsapp.net"

	metricSubscriptionsOpened = "whatsapp_mcp_subscriptions_opened_total"
	metricSubNotifications    = "whatsapp_mcp_subscription_notifications_total"

	// labelResultKey and labelKindKey are the metric label names read back.
	labelResultKey = "result"
	labelKindKey   = "kind"
)

// fakeWatch is the wa.Watch of the tests.
type fakeWatch struct {
	done   chan struct{}
	once   sync.Once
	closed chan struct{}
	cOnce  sync.Once
}

func newFakeWatch() *fakeWatch {
	return &fakeWatch{done: make(chan struct{}), closed: make(chan struct{})}
}

func (w *fakeWatch) Done() <-chan struct{} { return w.done }
func (w *fakeWatch) Close()                { w.cOnce.Do(func() { close(w.closed) }) }

// end simulates the session ending under the watch.
func (w *fakeWatch) end() { w.once.Do(func() { close(w.done) }) }

func (w *fakeWatch) isClosed() bool {
	select {
	case <-w.closed:
		return true
	default:
		return false
	}
}

// fakeWatcher is the Watcher of the tests.
type fakeWatcher struct {
	mu      sync.Mutex
	err     error
	users   []string
	watches []*fakeWatch
	fn      wa.ActivityFunc
}

func (f *fakeWatcher) Watch(_ context.Context, userID string) (wa.Watch, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	if f.err != nil {
		return nil, f.err
	}

	w := newFakeWatch()

	f.users = append(f.users, userID)
	f.watches = append(f.watches, w)

	return w, nil
}

func (f *fakeWatcher) OnActivity(fn wa.ActivityFunc) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.fn = fn
}

func (f *fakeWatcher) opened() int {
	f.mu.Lock()
	defer f.mu.Unlock()

	return len(f.watches)
}

func (f *fakeWatcher) watch(i int) *fakeWatch {
	f.mu.Lock()
	defer f.mu.Unlock()

	return f.watches[i]
}

// message plays an incoming message of userID's chat, as the session reports it.
func (f *fakeWatcher) message(t *testing.T, userID, chat string) {
	t.Helper()

	f.mu.Lock()
	fn := f.fn
	f.mu.Unlock()

	if fn == nil {
		t.Fatal("no ActivityFunc registered")
	}

	fn(userID, chat)
}

// timers holds the notification timers the server scheduled, so a test runs
// them by hand.
type timers struct {
	mu      sync.Mutex
	pending []func()
}

func (ts *timers) after(_ time.Duration, f func()) {
	ts.mu.Lock()
	defer ts.mu.Unlock()

	ts.pending = append(ts.pending, f)
}

func (ts *timers) count() int {
	ts.mu.Lock()
	defer ts.mu.Unlock()

	return len(ts.pending)
}

// run fires the scheduled timers, in the order they were set.
func (ts *timers) run() {
	ts.mu.Lock()
	run := ts.pending
	ts.pending = nil
	ts.mu.Unlock()

	for _, f := range run {
		f()
	}
}

func withWatcher(w Watcher, ts *timers) harnessOption {
	return func(c *harnessConfig) {
		c.deps.Watches = w
		c.deps.notifyAfter = ts.after
	}
}

// updates is a client's received resource updates.
type updates struct {
	ch chan *mcp.ResourceUpdatedNotificationParams
}

// connectListening opens a client session of token that records resource updates.
func (h *harness) connectListening(token string) (*mcp.ClientSession, *updates) {
	h.t.Helper()

	u := &updates{ch: make(chan *mcp.ResourceUpdatedNotificationParams, 16)}
	client := mcp.NewClient(&mcp.Implementation{Name: "listening-client", Version: "1"}, &mcp.ClientOptions{
		ResourceUpdatedHandler: func(_ context.Context, r *mcp.ResourceUpdatedNotificationRequest) {
			u.ch <- r.Params
		},
	})

	cs, err := client.Connect(context.Background(), &mcp.StreamableClientTransport{
		Endpoint:             h.srv.URL,
		HTTPClient:           &http.Client{Transport: bearerTransport{token: token}},
		MaxRetries:           -1,
		DisableStandaloneSSE: true,
	}, nil)
	if err != nil {
		h.t.Fatalf("connect: %v", err)
	}

	h.t.Cleanup(func() { _ = cs.Close() })

	return cs, u
}

// next returns the next update, failing the test when none comes.
func (u *updates) next(t *testing.T) *mcp.ResourceUpdatedNotificationParams {
	t.Helper()

	select {
	case p := <-u.ch:
		return p
	case <-time.After(subWait):
		t.Fatal("no resource update received")

		return nil
	}
}

// none fails the test when an update is waiting.
func (u *updates) none(t *testing.T) {
	t.Helper()

	select {
	case p := <-u.ch:
		t.Fatalf("unexpected resource update: %+v", p)
	default:
	}
}

// eventually waits until cond holds.
func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()

	deadline := time.Now().Add(subWait)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}

		time.Sleep(subPoll)
	}
}

func (h *harness) subscribe(cs *mcp.ClientSession, uri string) {
	h.t.Helper()

	if err := cs.Subscribe(context.Background(), &mcp.SubscribeParams{URI: uri}); err != nil {
		h.t.Fatalf("Subscribe: %v", err)
	}
}

// subscribeAcked subscribes and waits for the server to acknowledge the
// stream: from then on a notification reaches it.
func (h *harness) subscribeAcked(cs *mcp.ClientSession, uri string) {
	h.t.Helper()

	before := h.acks.Load()

	h.subscribe(cs, uri)
	eventually(h.t, "the stream acknowledgment", func() bool { return h.acks.Load() > before })
}

// openSubscriptions is the number of subscriptions the server holds for userID.
func (h *harness) openSubscriptions(userID string) int {
	h.server.subs.mu.Lock()
	defer h.server.subs.mu.Unlock()

	return len(h.server.subs.byUser[userID])
}

func (h *harness) slots(userID string) int {
	h.server.subs.mu.Lock()
	defer h.server.subs.mu.Unlock()

	return h.server.subs.slots[userID]
}

func (h *harness) refusedSubscriptions(kind string) float64 {
	return metricValue(h.t, h.reg, metricSubscriptionsOpened, map[string]string{labelKindKey: kind, labelResultKey: "refused"})
}

func TestSubscribe_AllChatsGetsTheChatInMeta(t *testing.T) {
	t.Parallel()

	fw, ts := &fakeWatcher{}, &timers{}
	h := newHarness(t, withWatcher(fw, ts))
	cs, got := h.connectListening(testToken)

	h.subscribeAcked(cs, uriAllChats)
	eventually(t, "the subscription", func() bool { return h.openSubscriptions(testUserID) == 1 })

	fw.message(t, testUserID, testChatID)
	ts.run()

	p := got.next(t)
	if p.URI != uriAllChats || p.Meta[metaKeyChat] != testChatID {
		t.Errorf("update = %+v, want %s with the chat in _meta", p, uriAllChats)
	}

	if fw.users[0] != testUserID {
		t.Errorf("watch opened for %q, want the caller %q", fw.users[0], testUserID)
	}
}

func TestSubscribe_OneChatOnlyThatChat(t *testing.T) {
	t.Parallel()

	fw, ts := &fakeWatcher{}, &timers{}
	h := newHarness(t, withWatcher(fw, ts))
	cs, got := h.connectListening(testToken)

	h.subscribeAcked(cs, chatURI(testChatID))
	eventually(t, "the subscription", func() bool { return h.openSubscriptions(testUserID) == 1 })

	// The other chat comes first: its update must never arrive.
	fw.message(t, testUserID, testOtherChat)
	fw.message(t, testUserID, testChatID)
	ts.run()

	// Notifications are written inside run: one chat of two means one write.
	if v := metricValue(t, h.reg, metricSubNotifications, map[string]string{labelResultKey: "sent"}); v != 1 {
		t.Errorf("notifications sent = %v for two chats, one followed, want 1", v)
	}

	p := got.next(t)
	if p.URI != chatURI(testChatID) {
		t.Errorf("update URI = %q, want the subscribed chat", p.URI)
	}

	if _, has := p.Meta[metaKeyChat]; has {
		t.Errorf("single-chat update carries the chat in _meta: %v", p.Meta)
	}

	fw.message(t, testUserID, testChatID)
	ts.run()
	got.next(t)
	got.none(t)
}

// A message of one user never reaches another user's listener, even on the same
// URI: the registry is keyed by the user of the bearer token.
func TestSubscribe_NeverReachesAnotherUser(t *testing.T) {
	t.Parallel()

	fw, ts := &fakeWatcher{}, &timers{}
	h := newHarness(t, withWatcher(fw, ts))
	a, gotA := h.connectListening(testToken)
	b, gotB := h.connectListening(userTokenPrefix + testOtherUserID)

	h.subscribeAcked(a, uriAllChats)
	h.subscribeAcked(b, uriAllChats)
	eventually(t, "both subscriptions", func() bool {
		return h.openSubscriptions(testUserID) == 1 && h.openSubscriptions(testOtherUserID) == 1
	})

	fw.message(t, testUserID, testChatID)
	ts.run()

	if p := gotA.next(t); p.Meta[metaKeyChat] != testChatID {
		t.Errorf("user A update = %+v", p)
	}

	// B's first update is its own message, so A's never went to B.
	fw.message(t, testOtherUserID, testOtherChat)
	ts.run()

	if p := gotB.next(t); p.Meta[metaKeyChat] != testOtherChat {
		t.Errorf("user B's first update = %+v, want its own chat", p)
	}

	gotA.none(t)
	gotB.none(t)
}

func TestSubscribe_BurstInOneChatIsOneNotification(t *testing.T) {
	t.Parallel()

	fw, ts := &fakeWatcher{}, &timers{}
	h := newHarness(t, withWatcher(fw, ts))
	cs, got := h.connectListening(testToken)

	h.subscribeAcked(cs, uriAllChats)
	eventually(t, "the subscription", func() bool { return h.openSubscriptions(testUserID) == 1 })

	for range 3 {
		fw.message(t, testUserID, testChatID)
	}

	if ts.count() != 1 {
		t.Fatalf("%d timers scheduled for a burst of one chat, want 1", ts.count())
	}

	fw.message(t, testUserID, testOtherChat)
	ts.run()

	got.next(t)
	got.next(t)
	got.none(t)

	if v := metricValue(t, h.reg, metricSubNotifications, map[string]string{labelResultKey: "coalesced"}); v != 2 {
		t.Errorf("coalesced = %v, want 2", v)
	}

	if v := metricValue(t, h.reg, metricSubNotifications, map[string]string{labelResultKey: "sent"}); v != 2 {
		t.Errorf("sent = %v, want 2", v)
	}

	// The window is over: the next message schedules a new notification.
	fw.message(t, testUserID, testChatID)

	if ts.count() != 1 {
		t.Errorf("%d timers after the window, want 1", ts.count())
	}
}

func TestSubscribe_UnsubscribeClosesTheWatch(t *testing.T) {
	t.Parallel()

	fw, ts := &fakeWatcher{}, &timers{}
	h := newHarness(t, withWatcher(fw, ts))
	cs, got := h.connectListening(testToken)

	h.subscribeAcked(cs, uriAllChats)
	eventually(t, "the subscription", func() bool { return h.openSubscriptions(testUserID) == 1 })

	if err := cs.Unsubscribe(context.Background(), &mcp.UnsubscribeParams{URI: uriAllChats}); err != nil {
		t.Fatalf("Unsubscribe: %v", err)
	}

	eventually(t, "the watch to close", func() bool { return fw.watch(0).isClosed() })
	eventually(t, "the registry to empty", func() bool { return h.openSubscriptions(testUserID) == 0 && h.slots(testUserID) == 0 })

	fw.message(t, testUserID, testChatID)
	ts.run()
	got.none(t)
}

func TestSubscribe_ClientLeavingClosesTheWatch(t *testing.T) {
	t.Parallel()

	fw, ts := &fakeWatcher{}, &timers{}
	h := newHarness(t, withWatcher(fw, ts))
	cs, _ := h.connectListening(testToken)

	h.subscribeAcked(cs, uriAllChats)
	eventually(t, "the subscription", func() bool { return h.openSubscriptions(testUserID) == 1 })

	if err := cs.Close(); err != nil {
		t.Logf("Close: %v", err)
	}

	eventually(t, "the watch to close", func() bool { return fw.watch(0).isClosed() })
	eventually(t, "the registry to empty", func() bool { return h.openSubscriptions(testUserID) == 0 && h.slots(testUserID) == 0 })
}

// A watch that ends (session death, unlink...) ends its stream, so no
// subscription stays registered on a session that cannot deliver.
func TestSubscribe_EndedWatchEndsTheSubscription(t *testing.T) {
	t.Parallel()

	fw, ts := &fakeWatcher{}, &timers{}
	h := newHarness(t, withWatcher(fw, ts))
	cs, _ := h.connectListening(testToken)

	h.subscribeAcked(cs, uriAllChats)
	eventually(t, "the subscription", func() bool { return h.openSubscriptions(testUserID) == 1 })

	fw.watch(0).end()

	eventually(t, "the subscription to end", func() bool { return h.openSubscriptions(testUserID) == 0 && h.slots(testUserID) == 0 })
	eventually(t, "the watch to close", func() bool { return fw.watch(0).isClosed() })
}

func TestSubscribe_Refusals(t *testing.T) {
	t.Parallel()

	t.Run("unknown or non-canonical URIs", func(t *testing.T) {
		t.Parallel()

		fw, ts := &fakeWatcher{}, &timers{}
		h := newHarness(t, withWatcher(fw, ts))
		cs, _ := h.connectListening(testToken)

		bad := []string{
			"whatsapp://other",
			"whatsapp://chats/",
			"whatsapp://chats/12345",
			"whatsapp://chats/12345%40s.whatsapp.net/extra",
			"whatsapp://chats/" + testChatID, // "@" must be %40
			"whatsapp://chats/%zz",
			"https://example.com/chats",
		}

		for _, uri := range bad {
			h.subscribe(cs, uri)
		}

		eventually(t, "every refusal", func() bool { return h.refusedSubscriptions("other") == float64(len(bad)) })

		if fw.opened() != 0 || h.slots(testUserID) != 0 {
			t.Errorf("watches opened %d, slots %d; want none", fw.opened(), h.slots(testUserID))
		}
	})

	t.Run("no session", func(t *testing.T) {
		t.Parallel()

		fw, ts := &fakeWatcher{err: wa.ErrNeedsPairing}, &timers{}
		h := newHarness(t, withWatcher(fw, ts))
		cs, _ := h.connectListening(testToken)

		h.subscribe(cs, uriAllChats)
		eventually(t, "the refusal", func() bool { return h.refusedSubscriptions("all") == 1 })

		if h.slots(testUserID) != 0 || h.openSubscriptions(testUserID) != 0 {
			t.Errorf("slots %d, open %d after a refused watch; want none", h.slots(testUserID), h.openSubscriptions(testUserID))
		}
	})

	t.Run("no read scope", func(t *testing.T) {
		t.Parallel()

		fw, ts := &fakeWatcher{}, &timers{}
		h := newHarness(t, withWatcher(fw, ts), withScopes(fakeScopes{testUserID: scopesWrite}))
		cs, _ := h.connectListening(testToken)

		h.subscribe(cs, uriAllChats)
		eventually(t, "the refusal", func() bool { return h.refusedSubscriptions("all") == 1 })

		if fw.opened() != 0 {
			t.Error("a watch opened without the read scope")
		}
	})

	t.Run("per-user cap", func(t *testing.T) {
		t.Parallel()

		fw, ts := &fakeWatcher{}, &timers{}
		h := newHarness(t, withWatcher(fw, ts))
		cs, _ := h.connectListening(testToken)

		for i := range maxSubscriptionsPerUser + 1 {
			h.subscribe(cs, chatURI(fmt.Sprintf("1555555%04d@s.whatsapp.net", i)))
		}

		eventually(t, "the refusal past the cap", func() bool { return h.refusedSubscriptions("chat") == 1 })

		if got := h.slots(testUserID); got != maxSubscriptionsPerUser {
			t.Errorf("slots = %d, want the cap %d", got, maxSubscriptionsPerUser)
		}

		// Another user keeps their own budget.
		other, _ := h.connectListening(userTokenPrefix + testOtherUserID)
		h.subscribeAcked(other, uriAllChats)
		eventually(t, "the other user's subscription", func() bool { return h.openSubscriptions(testOtherUserID) == 1 })
	})
}

func TestSubscribe_LegacyMethodRefused(t *testing.T) {
	t.Parallel()

	fw, ts := &fakeWatcher{}, &timers{}
	h := newHarness(t, withWatcher(fw, ts))
	cs := h.connect("2025-06-18")

	err := cs.Subscribe(context.Background(), &mcp.SubscribeParams{URI: uriAllChats})
	if err == nil || !strings.Contains(err.Error(), "method not found") {
		t.Fatalf("Subscribe on the legacy protocol: err = %v, want method not found", err)
	}

	if fw.opened() != 0 {
		t.Error("a watch opened by resources/subscribe")
	}
}

func TestSubscribe_CapabilityOnlyWithWatcher(t *testing.T) {
	t.Parallel()

	with := newHarness(t, withWatcher(&fakeWatcher{}, &timers{}))
	if r := with.session.InitializeResult().Capabilities.Resources; r == nil || !r.Subscribe {
		t.Errorf("resources capability = %+v, want subscribe", r)
	}

	without := newHarness(t)
	if r := without.session.InitializeResult().Capabilities.Resources; r != nil {
		t.Errorf("resources capability = %+v without a watcher, want none", r)
	}
}

func TestSubscribe_ReadAnswersNoteNeverText(t *testing.T) {
	t.Parallel()

	h := newHarness(t, withWatcher(&fakeWatcher{}, &timers{}))

	for _, uri := range []string{uriAllChats, chatURI(testChatID)} {
		res, err := h.session.ReadResource(context.Background(), &mcp.ReadResourceParams{URI: uri})
		if err != nil {
			t.Fatalf("ReadResource(%s): %v", uri, err)
		}

		if len(res.Contents) != 1 || res.Contents[0].Text != msgSignalResource {
			t.Errorf("ReadResource(%s) = %+v, want the signal note", uri, res.Contents)
		}
	}

	if _, err := h.session.ReadResource(context.Background(), &mcp.ReadResourceParams{URI: "whatsapp://chats/nope"}); err == nil {
		t.Error("ReadResource of a non-canonical chat succeeded")
	}
}

// The SDK logs each subscription's URI, which holds a chat id.
func TestSubscribe_LogsNeverHoldTheChatID(t *testing.T) {
	t.Parallel()

	fw, ts := &fakeWatcher{}, &timers{}
	h := newHarness(t, withWatcher(fw, ts))
	cs, _ := h.connectListening(testToken)

	h.subscribeAcked(cs, chatURI(testChatID))
	eventually(t, "the subscription", func() bool { return h.openSubscriptions(testUserID) == 1 })

	if err := cs.Unsubscribe(context.Background(), &mcp.UnsubscribeParams{URI: chatURI(testChatID)}); err != nil {
		t.Fatalf("Unsubscribe: %v", err)
	}

	eventually(t, "the unsubscribe log", func() bool { return len(h.logs.lines(t, "resource unsubscribed")) > 0 })

	logs := h.logs.String()

	if strings.Contains(logs, "120363012345678901") {
		t.Errorf("the chat id reached the logs:\n%s", logs)
	}

	if subscribed := h.logs.lines(t, "resource subscribed"); len(subscribed) == 0 || subscribed[0][logKeyURI] != redactedValue {
		t.Errorf("subscription log = %v, want the URI redacted", subscribed)
	}
}

func TestRedactingHandler(t *testing.T) {
	t.Parallel()

	var buf bytes.Buffer

	log := sdkLogger(slog.New(slog.NewTextHandler(&buf, nil)))
	log.Info("direct", "uri", "whatsapp://chats/secret", "keep", "visible")
	log.With("uri", "whatsapp://chats/secret-with").WithGroup("g").Info("grouped", "other", 1)

	out := buf.String()
	if strings.Contains(out, "secret") {
		t.Errorf("a URI reached the output: %s", out)
	}

	if !strings.Contains(out, "keep=visible") || !strings.Contains(out, "other=1") {
		t.Errorf("other attributes were dropped: %s", out)
	}
}

func TestParseSubscriptionURI(t *testing.T) {
	t.Parallel()

	cases := []struct {
		uri      string
		wantChat string
		wantOK   bool
	}{
		{uriAllChats, "", true},
		{chatURI(testChatID), testChatID, true},
		{chatURI(testOtherChat), testOtherChat, true},
		{"", "", false},
		{uriAllChats + "/", "", false},
		{uriAllChats + "?x=1", "", false},
		{uriChatPrefix + "123", "", false},                      // no server: the canonical form has one
		{uriChatPrefix + "123%40s.whatsapp.net:5", "", false},   // a device, not a chat
		{uriChatPrefix + "%40s.whatsapp.net", "", false},        // no user
		{uriChatPrefix + "123%40S.WHATSAPP.NET", "", false},     // not the canonical case
		{uriChatPrefix + "123@s.whatsapp.net", "", false},       // "@" not escaped
		{uriChatPrefix + "123%40s.whatsapp.net%2Fx", "", false}, // escaped slash
		{"whatsapp://chat/123%40s.whatsapp.net", "", false},     // wrong path
		{"WhatsApp://chats/123%40s.whatsapp.net", "", false},    // wrong scheme case
	}

	for _, c := range cases {
		chat, ok := parseSubscriptionURI(c.uri)
		if ok != c.wantOK || chat != c.wantChat {
			t.Errorf("parseSubscriptionURI(%.60q) = %q, %v; want %q, %v", c.uri, chat, ok, c.wantChat, c.wantOK)
		}
	}
}

func TestNotifier_RunsOncePerWindow(t *testing.T) {
	t.Parallel()

	var fired []notifyKey

	ts := &timers{}
	n := &notifier{
		after:   ts.after,
		fire:    func(userID, chat string) { fired = append(fired, notifyKey{userID, chat}) },
		pending: make(map[notifyKey]struct{}),
	}

	if !n.add("u", "c") || n.add("u", "c") {
		t.Fatal("add: first must schedule, second must ride on it")
	}

	// Another user's same chat is its own window.
	if !n.add("v", "c") {
		t.Fatal("add of another user's chat did not schedule")
	}

	ts.run()

	if len(fired) != 2 {
		t.Fatalf("fired %v, want one per user", fired)
	}

	if !n.add("u", "c") {
		t.Error("add after the window did not schedule")
	}
}

func TestSubscriptions_ReserveCap(t *testing.T) {
	t.Parallel()

	r := newSubscriptions()

	for range maxSubscriptionsPerUser {
		if !r.reserve("u") {
			t.Fatal("reserve refused under the cap")
		}
	}

	if r.reserve("u") {
		t.Error("reserve accepted past the cap")
	}

	r.unreserve("u")

	if !r.reserve("u") {
		t.Error("reserve refused after a slot was given back")
	}

	// Removing an unknown subscription frees nothing.
	if r.remove("u", &subscription{}) {
		t.Error("remove of an unregistered subscription reported true")
	}

	if got := r.slots["u"]; got != maxSubscriptionsPerUser {
		t.Errorf("slots = %d after a no-op remove, want %d", got, maxSubscriptionsPerUser)
	}
}

func TestSubscribe_InstructionsMentionSubscriptionOnlyWithWatcher(t *testing.T) {
	t.Parallel()

	with := newHarness(t, withWatcher(&fakeWatcher{}, &timers{}))
	if got := with.session.InitializeResult().Instructions; !strings.HasSuffix(got, instructionsSubscribe) || !strings.Contains(got, uriAllChats) {
		t.Errorf("instructions with a watcher do not end with the subscription text:\n%s", got)
	}

	without := newHarness(t)
	if strings.Contains(without.session.InitializeResult().Instructions, "subscriptions/listen") {
		t.Error("instructions mention subscriptions without a watcher")
	}
}

// A subscription ends after --max-stream-lifetime: the instructions tell the
// assistant to subscribe again and read the chat once, as after any
// subscribe.
func TestSubscribe_InstructionsSayASubscriptionEnds(t *testing.T) {
	t.Parallel()

	h := newHarness(t, withWatcher(&fakeWatcher{}, &timers{}))
	got := h.session.InitializeResult().Instructions

	for _, want := range []string{
		"A subscription ends after a while (1 hour by default, a server may set another)",
		"subscribe again, then call read_chat once",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("instructions lack %q:\n%s", want, got)
		}
	}
}
