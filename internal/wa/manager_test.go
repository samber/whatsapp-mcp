package wa

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ory/fosite"
	wastore "go.mau.fi/whatsmeow/store"
	"go.mau.fi/whatsmeow/store/sqlstore"
	"go.mau.fi/whatsmeow/types"

	"github.com/samber/whatsapp-mcp/internal/crypto"
	"github.com/samber/whatsapp-mcp/internal/mcpauth"
	"github.com/samber/whatsapp-mcp/internal/msgbuf"
	"github.com/samber/whatsapp-mcp/internal/store"
	"github.com/samber/whatsapp-mcp/internal/wa/securestore"
	"github.com/samber/whatsapp-mcp/internal/wa/watest"
)

const (
	// testIdle is the fixture's idle timeout.
	testIdle = 30 * time.Minute
	// testShortWait is the phone wait of the timeout tests: long enough for a
	// synchronous fake answer, short enough to keep the suite fast.
	testShortWait = 200 * time.Millisecond
	// testOfflineWait is the fixture's wait for the end of the queued events: the
	// fake client never sends the marker, so the calls must not wait long for it.
	testOfflineWait = time.Millisecond
	// testCloseWait bounds the fixture's cleanup Close: far above any handler
	// the fakes run, so only a hung one trips it.
	testCloseWait = 10 * time.Second
	// testRetention is the buffer window of the fixture.
	testRetention = 6 * time.Hour
	// testNowTS is the fixture's clock and message time (unix seconds): in the
	// past, since the store refuses anchors from the future.
	testNowTS = int64(1_760_000_000)
	// testOtherChat is a second fictional chat JID.
	testOtherChat = "15555550124@s.whatsapp.net"
)

// managerFixture is a Manager on a real temp store and whatsmeow container,
// with fake WhatsApp clients.
type managerFixture struct {
	st       *store.Store
	kr       *crypto.Keyring
	raw      *sqlstore.Container
	wrapped  *securestore.Container
	buf      *msgbuf.Pool
	clock    *fakeClock
	draining chan struct{}
	m        *Manager

	mu      sync.Mutex
	clients []*watest.Client
	devices []*wastore.Device
	deaths  []string
	// configure runs on every new fake client before it is returned.
	configure func(*watest.Client)
}

type fixtureOption func(*ManagerConfig, *ManagerDeps, *managerFixture)

func withMaxLive(n int) fixtureOption {
	return func(c *ManagerConfig, _ *ManagerDeps, _ *managerFixture) { c.MaxLiveSessions = n }
}

// withOfflineWait sets how long chat calls wait for the end of the queued events.
func withOfflineWait(d time.Duration) fixtureOption {
	return func(c *ManagerConfig, _ *ManagerDeps, _ *managerFixture) { c.OfflineSyncWait = d }
}

func withWait(d time.Duration) fixtureOption {
	return func(c *ManagerConfig, _ *ManagerDeps, _ *managerFixture) { c.HistoryWait = d }
}

func withAnchors(a anchorStore) fixtureOption {
	return func(_ *ManagerConfig, d *ManagerDeps, _ *managerFixture) { d.Anchors = a }
}

// withRawDevices hands the Manager whatsmeow's unwrapped container, so only the
// Manager's own wrapping can make its devices encrypt.
func withRawDevices() fixtureOption {
	return func(_ *ManagerConfig, d *ManagerDeps, f *managerFixture) {
		d.Devices = rawDevices{raw: f.raw, wrapper: f.wrapped}
	}
}

// rawDevices loads devices through whatsmeow's own container, so their stores
// are whatsmeow's, not the wrapper's. They point at the wrapper's container, as
// securestore.Apply requires (a device on a bare whatsmeow container is
// refused: it has no per-account LID store to be given).
type rawDevices struct {
	raw     *sqlstore.Container
	wrapper *securestore.Container
}

func (r rawDevices) GetDevice(ctx context.Context, jid types.JID) (*wastore.Device, error) {
	dev, err := r.raw.GetDevice(ctx, jid)
	if err != nil || dev == nil {
		return dev, err
	}

	dev.Container = r.wrapper

	return dev, nil
}

func newManagerFixture(t *testing.T, opts ...fixtureOption) *managerFixture {
	t.Helper()

	f := &managerFixture{kr: testKeyring(t), clock: &fakeClock{now: time.Unix(testNowTS, 0)}, draining: make(chan struct{})}
	f.st = openTestStore(t, f.kr)

	var err error

	f.wrapped, err = OpenContainer(f.st, f.kr, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatalf("OpenContainer: %v", err)
	}

	f.raw = f.wrapped.Container
	f.buf = msgbuf.New(msgbuf.Config{Retention: testRetention}, f.clock.Now)

	cfg := ManagerConfig{IdleTimeout: testIdle, Draining: f.draining, HistoryWait: testShortWait, OfflineSyncWait: testOfflineWait}
	deps := ManagerDeps{
		Store:   f.st,
		Devices: f.wrapped,
		Keyring: f.kr,
		Buffer:  f.buf,
		Hooks:   Hooks{SessionDeath: f.recordDeath},
		Log:     slog.New(slog.DiscardHandler),
		Now:     f.clock.Now,
	}

	for _, o := range opts {
		o(&cfg, &deps, f)
	}

	deps.NewClient = f.newClient
	f.m = NewManager(cfg, deps)

	// Event handlers (a session death deleting rows, for one) may still be
	// writing when the test body returns; they must end before the cleanups
	// registered earlier (store close, TempDir removal) run.
	t.Cleanup(func() { _ = f.m.Close(time.Now().Add(testCloseWait)) })

	return f
}

func (f *managerFixture) recordDeath(reason string) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.deaths = append(f.deaths, reason)
}

func (f *managerFixture) newClient(dev *wastore.Device) (client, error) {
	c := &watest.Client{}

	f.mu.Lock()
	configure := f.configure
	f.clients = append(f.clients, c)
	f.devices = append(f.devices, dev)
	f.mu.Unlock()

	if configure != nil {
		configure(c)
	}

	return c, nil
}

func (f *managerFixture) clientCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()

	return len(f.clients)
}

func (f *managerFixture) lastClient(t *testing.T) *watest.Client {
	t.Helper()

	f.mu.Lock()
	defer f.mu.Unlock()

	if len(f.clients) == 0 {
		t.Fatal("no client was built")
	}

	return f.clients[len(f.clients)-1]
}

func (f *managerFixture) deathReasons() []string {
	f.mu.Lock()
	defer f.mu.Unlock()

	return append([]string(nil), f.deaths...)
}

// linkUser creates user n with a saved, linked device and returns the user
// id and device JID.
func (f *managerFixture) linkUser(t *testing.T, n string) (string, types.JID) {
	t.Helper()

	ctx := context.Background()

	u, err := f.st.UpsertUser(ctx, "1555555"+n+"@s.whatsapp.net")
	if err != nil {
		t.Fatalf("UpsertUser: %v", err)
	}

	dev := types.NewADJID("1555555"+n, 0, 1)
	saveDevice(t, f.wrapped, dev)

	if _, err := f.st.SetDevice(ctx, u.ID, dev.String()); err != nil {
		t.Fatalf("SetDevice: %v", err)
	}

	return u.ID, dev
}

// live opens a session for userID and returns it with its fake client.
func (f *managerFixture) live(t *testing.T, userID string) (Session, *watest.Client) {
	t.Helper()

	s, err := f.m.Session(context.Background(), userID)
	if err != nil {
		t.Fatalf("Session: %v", err)
	}

	return s, f.lastClient(t)
}

func chatMsg(id string, ts int64, text string) Message {
	return Message{ID: id, ChatJID: testChatJID().String(), SenderJID: testChatJID().String(), Time: time.Unix(ts, 0), Kind: KindText, Text: text}
}

// answerRecent makes the fake answer every recent-chats request with chats.
func answerRecent(c *watest.Client, chats ...historyChat) {
	c.OnRecent = func(int) { c.Emit(historyEvent{Kind: historyRecent, Chats: chats}) }
}

// answerHistory makes the fake answer every history request with msgs for the
// requested chat.
func answerHistory(c *watest.Client, msgs ...Message) {
	c.OnHistory = func(r watest.HistoryRequest) {
		c.Emit(historyEvent{Kind: historyOnDemand, Chats: []historyChat{{JID: r.Anchor.Chat.String(), Msgs: msgs, RawCount: len(msgs)}}})
	}
}

func TestManager_SessionNoDeviceNeedsPairing(t *testing.T) {
	t.Parallel()

	f := newManagerFixture(t)
	ctx := context.Background()

	if _, err := f.m.Session(ctx, "unknown-user"); !errors.Is(err, ErrNeedsPairing) {
		t.Errorf("unknown user: err = %v, want ErrNeedsPairing", err)
	}

	u, err := f.st.UpsertUser(ctx, "15555550001@s.whatsapp.net")
	if err != nil {
		t.Fatalf("UpsertUser: %v", err)
	}

	if _, err := f.m.Session(ctx, u.ID); !errors.Is(err, ErrNeedsPairing) {
		t.Errorf("no device: err = %v, want ErrNeedsPairing", err)
	}

	if _, err := f.st.SetDevice(ctx, u.ID, types.NewADJID("15555550001", 0, 2).String()); err != nil {
		t.Fatalf("SetDevice: %v", err)
	}

	if _, err := f.m.Session(ctx, u.ID); !errors.Is(err, ErrNeedsPairing) {
		t.Errorf("device row missing: err = %v, want ErrNeedsPairing", err)
	}

	if n := f.clientCount(); n != 0 {
		t.Errorf("clients built = %d, want 0", n)
	}
}

func TestManager_ConnectsLazilyOnce(t *testing.T) {
	t.Parallel()

	f := newManagerFixture(t)
	f.configure = func(c *watest.Client) { c.ConnectDelay = 50 * time.Millisecond }
	userID, _ := f.linkUser(t, "0001")

	var wg sync.WaitGroup

	for range 10 {
		wg.Go(func() {
			if _, err := f.m.Session(context.Background(), userID); err != nil {
				t.Errorf("Session: %v", err)
			}
		})
	}

	wg.Wait()

	if n := f.clientCount(); n != 1 {
		t.Fatalf("clients built = %d, want 1", n)
	}

	if n := f.lastClient(t).Count(watest.CallConnect); n != 1 {
		t.Errorf("Connect calls = %d, want 1", n)
	}
}

func TestManager_ConnectFailureIsRetried(t *testing.T) {
	t.Parallel()

	f := newManagerFixture(t)
	f.configure = func(c *watest.Client) { c.ConnectErr = errors.New("dial failed") }
	userID, _ := f.linkUser(t, "0001")

	if _, err := f.m.Session(context.Background(), userID); err == nil {
		t.Fatal("Session err = nil, want the connect error")
	}

	f.configure = nil
	if _, err := f.m.Session(context.Background(), userID); err != nil {
		t.Fatalf("second Session: %v", err)
	}

	if n := f.clientCount(); n != 2 {
		t.Errorf("clients built = %d, want 2 (a failed connect is not cached)", n)
	}
}

func TestManager_DefaultLimits(t *testing.T) {
	t.Parallel()

	if defaultMaxLiveSessions != 1000 || defaultIdleTimeout != 30*time.Minute || idleSweepInterval != time.Minute {
		t.Errorf("defaults = %d, %v, %v; want 1000, 30m, 1m", defaultMaxLiveSessions, defaultIdleTimeout, idleSweepInterval)
	}
}

func TestManager_CapReached(t *testing.T) {
	t.Parallel()

	f := newManagerFixture(t, withMaxLive(2))
	a, _ := f.linkUser(t, "0001")
	b, _ := f.linkUser(t, "0002")
	c, _ := f.linkUser(t, "0003")

	_, clientA := f.live(t, a)
	f.live(t, b)

	if _, err := f.m.Session(context.Background(), c); !errors.Is(err, ErrSessionCapReached) {
		t.Fatalf("third session: err = %v, want ErrSessionCapReached", err)
	}

	// a goes idle, b stays in use: the third user takes a's place.
	f.clock.Advance(testIdle)
	f.live(t, b)

	if _, err := f.m.Session(context.Background(), c); err != nil {
		t.Fatalf("third session after idle: %v", err)
	}

	if clientA.Count(watest.CallDisconnect) != 1 {
		t.Errorf("idle session of a not disconnected: calls %v", clientA.Calls())
	}

	if _, err := f.m.Session(context.Background(), a); !errors.Is(err, ErrSessionCapReached) {
		t.Errorf("evicted user back at cap: err = %v, want ErrSessionCapReached", err)
	}
}

func TestManager_IdleDisconnectsAndClearsBuffer(t *testing.T) {
	t.Parallel()

	f := newManagerFixture(t)
	userID, _ := f.linkUser(t, "0001")
	_, c := f.live(t, userID)

	c.Emit(liveEvent{Msg: chatMsg("m1", testNowTS, "hello")})

	if got := f.buf.Messages(userID, testChatJID().String(), msgbuf.Cursor{}, 10); len(got) != 1 {
		t.Fatalf("buffer holds %d messages, want 1", len(got))
	}

	f.clock.Advance(testIdle - time.Second)
	f.m.sweepIdle(context.Background())

	if c.Count(watest.CallDisconnect) != 0 {
		t.Fatal("disconnected before the idle timeout")
	}

	f.clock.Advance(time.Second)
	f.m.sweepIdle(context.Background())

	if c.Count(watest.CallDisconnect) != 1 || c.Count(watest.CallLogout) != 0 {
		t.Errorf("calls %v, want one Disconnect and no Logout", c.Calls())
	}

	if got := f.buf.Messages(userID, testChatJID().String(), msgbuf.Cursor{}, 10); len(got) != 0 {
		t.Errorf("buffer holds %d messages after idle disconnect, want 0", len(got))
	}

	f.live(t, userID)

	if n := f.clientCount(); n != 2 {
		t.Errorf("clients built = %d, want 2 (reconnect after idle)", n)
	}
}

func TestManager_ReconnectDoesNotFetch(t *testing.T) {
	t.Parallel()

	f := newManagerFixture(t)
	userID, _ := f.linkUser(t, "0001")
	s, c := f.live(t, userID)

	if n := c.Count(watest.CallRequestHistory) + c.Count(watest.CallRequestRecentChats); n != 0 {
		t.Fatalf("phone requests after connect = %d, want 0", n)
	}

	answerRecent(c, historyChat{JID: testChatJID().String(), Title: "Bob", LastAt: time.Unix(testNowTS, 0)})

	list, err := s.Chats(context.Background(), DefaultChatsLimit)
	if err != nil {
		t.Fatalf("Chats: %v", err)
	}

	if list.Partial || len(list.Chats) != 1 || list.Chats[0].Title != "Bob" {
		t.Errorf("Chats = %+v, want the phone's one chat", list)
	}

	if _, err := s.Chats(context.Background(), DefaultChatsLimit); err != nil {
		t.Fatalf("second Chats: %v", err)
	}

	if n := c.Count(watest.CallRequestRecentChats); n != 1 {
		t.Errorf("recent-chats requests = %d, want 1", n)
	}
}

func TestManager_ReconnectResetsFlags(t *testing.T) {
	t.Parallel()

	f := newManagerFixture(t)
	userID, _ := f.linkUser(t, "0001")
	s, c := f.live(t, userID)
	answerRecent(c)

	if _, err := s.Chats(context.Background(), DefaultChatsLimit); err != nil {
		t.Fatalf("Chats: %v", err)
	}

	c.Emit(connectedEvent{}) // the first Connected of the connection
	c.Emit(connectedEvent{}) // an automatic reconnect

	if _, err := s.Chats(context.Background(), DefaultChatsLimit); err != nil {
		t.Fatalf("Chats after reconnect: %v", err)
	}

	if n := c.Count(watest.CallRequestRecentChats); n != 2 {
		t.Errorf("recent-chats requests = %d, want 2 (the fill runs again after a reconnect)", n)
	}
}

// grantToken stores a live access token for userID.
func grantToken(t *testing.T, st *store.Store, userID string) {
	t.Helper()

	req := fosite.NewRequest()
	req.ID = "req-" + userID
	req.Client = &mcpauth.Client{ID: "client-1"}
	sess := &fosite.DefaultSession{Subject: userID}
	sess.SetExpiresAt(fosite.AccessToken, time.Now().Add(time.Hour))
	req.Session = sess

	sig := "sig-" + userID
	if err := st.AuthStore(nil).CreateAccessTokenSession(context.Background(), sig, req); err != nil {
		t.Fatalf("CreateAccessTokenSession: %v", err)
	}
}

// hasToken reports whether userID holds a live token.
func hasToken(t *testing.T, st *store.Store, userID string) bool {
	t.Helper()

	clients, err := st.AuthStore(nil).UserClients(context.Background(), userID)
	if err != nil {
		t.Fatalf("UserClients: %v", err)
	}

	return len(clients) > 0
}

func TestManager_LoggedOutRevokesGrant(t *testing.T) {
	t.Parallel()

	f := newManagerFixture(t)
	userID, dev := f.linkUser(t, "0001")
	other, _ := f.linkUser(t, "0002")
	grantToken(t, f.st, userID)
	grantToken(t, f.st, other)
	_, c := f.live(t, userID)

	c.Emit(liveEvent{Msg: chatMsg("m1", testNowTS, "hello")})
	c.Emit(loggedOutEvent{Reason: ReasonLoggedOut})

	ctx := context.Background()

	if _, err := f.st.Device(ctx, userID); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("user row: err = %v, want ErrNotFound", err)
	}

	if hasToken(t, f.st, userID) {
		t.Error("access token still stored after session death")
	}

	if !hasToken(t, f.st, other) {
		t.Error("other user's token deleted")
	}

	if got := f.buf.Messages(userID, testChatJID().String(), msgbuf.Cursor{}, 10); len(got) != 0 {
		t.Errorf("buffer holds %d messages, want 0", len(got))
	}

	if d, err := f.wrapped.GetDevice(ctx, dev); err != nil || d != nil {
		t.Errorf("whatsmeow device = %v, %v; want deleted", d, err)
	}

	if _, err := f.m.Session(ctx, userID); !errors.Is(err, ErrNeedsPairing) {
		t.Errorf("Session after death: err = %v, want ErrNeedsPairing", err)
	}

	if got := f.deathReasons(); len(got) != 1 || got[0] != ReasonLoggedOut {
		t.Errorf("death hook = %v, want [%s]", got, ReasonLoggedOut)
	}
}

func TestManager_LoggedOutMidCall(t *testing.T) {
	t.Parallel()

	f := newManagerFixture(t, withWait(time.Minute))
	userID, _ := f.linkUser(t, "0001")
	s, c := f.live(t, userID)
	answerRecent(c)

	c.Emit(liveEvent{Msg: chatMsg("m1", testNowTS, "hello")})
	c.OnHistory = func(watest.HistoryRequest) { go c.Emit(loggedOutEvent{Reason: ReasonLoggedOut}) }

	start := time.Now()

	_, err := s.ReadChat(context.Background(), testChatJID().String(), "", DefaultReadLimit)
	if !errors.Is(err, ErrNeedsPairing) {
		t.Fatalf("ReadChat err = %v, want ErrNeedsPairing", err)
	}

	if time.Since(start) > 10*time.Second {
		t.Error("ReadChat waited for the phone after the session died")
	}
}

func TestManager_TemporaryBanKeepsSession(t *testing.T) {
	t.Parallel()

	f := newManagerFixture(t)
	userID, _ := f.linkUser(t, "0001")
	s, c := f.live(t, userID)

	c.Emit(temporaryBanEvent{Expire: time.Hour})

	ctx := context.Background()

	if st, err := f.m.Status(ctx, userID); err != nil || st != StatusTemporarilyBanned {
		t.Errorf("Status = %v, %v; want %v", st, err, StatusTemporarilyBanned)
	}

	if _, err := f.st.Device(ctx, userID); err != nil {
		t.Errorf("user row gone after a temporary ban: %v", err)
	}

	var ban *TemporaryBanError

	_, err := s.ReadChat(ctx, testChatJID().String(), "", DefaultReadLimit)
	if !errors.As(err, &ban) || !ban.Until.Equal(time.Unix(testNowTS, 0).Add(time.Hour)) {
		t.Errorf("ReadChat err = %v, want TemporaryBanError until +1h", err)
	}

	if _, err := f.m.Session(ctx, userID); err != nil {
		t.Errorf("Session during the ban: %v", err)
	}

	if c.Count(watest.CallDisconnect)+c.Count(watest.CallLogout) != 0 || len(f.deathReasons()) != 0 {
		t.Errorf("ban ended the session: calls %v, deaths %v", c.Calls(), f.deathReasons())
	}
}

func TestManager_RepairSameJIDReplacesDevice(t *testing.T) {
	t.Parallel()

	f := newManagerFixture(t)
	ctx := context.Background()

	first, err := f.st.UpsertUser(ctx, "15555550001@s.whatsapp.net")
	if err != nil {
		t.Fatalf("UpsertUser: %v", err)
	}

	second, err := f.st.UpsertUser(ctx, "15555550001@s.whatsapp.net")
	if err != nil || second.ID != first.ID {
		t.Fatalf("second pairing of the same JID: id %q, err %v; want id %q", second.ID, err, first.ID)
	}

	older, newer := &watest.Client{}, &watest.Client{}

	if err := f.m.Adopt(ctx, first.ID, older); err != nil {
		t.Fatalf("Adopt older: %v", err)
	}

	if err := f.m.Adopt(ctx, first.ID, newer); err != nil {
		t.Fatalf("Adopt newer: %v", err)
	}

	if older.Count(watest.CallLogout) != 1 {
		t.Errorf("older client calls %v, want one Logout", older.Calls())
	}

	if newer.Count(watest.CallLogout)+newer.Count(watest.CallDisconnect) != 0 {
		t.Errorf("newer client calls %v, want it kept", newer.Calls())
	}

	if _, err := f.m.Session(ctx, first.ID); err != nil {
		t.Fatalf("Session: %v", err)
	}

	if n := f.clientCount() + newer.Count(watest.CallConnect); n != 0 {
		t.Errorf("Session after Adopt connected again (%d), want the adopted client reused", n)
	}

	if f.m.liveCount() != 1 {
		t.Errorf("live sessions = %d, want 1", f.m.liveCount())
	}
}

func TestManager_DrainingRefusesConnect(t *testing.T) {
	t.Parallel()

	f := newManagerFixture(t)
	userID, _ := f.linkUser(t, "0001")
	close(f.draining)

	if _, err := f.m.Session(context.Background(), userID); !errors.Is(err, ErrShuttingDown) {
		t.Errorf("Session: err = %v, want ErrShuttingDown", err)
	}

	if err := f.m.Adopt(context.Background(), userID, &watest.Client{}); !errors.Is(err, ErrShuttingDown) {
		t.Errorf("Adopt: err = %v, want ErrShuttingDown", err)
	}

	if n := f.clientCount(); n != 0 {
		t.Errorf("clients built = %d, want 0", n)
	}
}

func TestManager_CloseDisconnectsAll(t *testing.T) {
	t.Parallel()

	f := newManagerFixture(t)
	a, _ := f.linkUser(t, "0001")
	b, _ := f.linkUser(t, "0002")
	_, ca := f.live(t, a)
	_, cb := f.live(t, b)

	if err := f.m.Close(time.Now().Add(time.Second)); err != nil {
		t.Fatalf("Close: %v", err)
	}

	for _, c := range []*watest.Client{ca, cb} {
		if c.Count(watest.CallDisconnect) != 1 || c.Count(watest.CallLogout) != 0 {
			t.Errorf("calls %v, want one Disconnect and no Logout", c.Calls())
		}
	}

	if _, err := f.m.Session(context.Background(), a); !errors.Is(err, ErrShuttingDown) {
		t.Errorf("Session after Close: err = %v, want ErrShuttingDown", err)
	}

	if _, err := f.st.Device(context.Background(), a); err != nil {
		t.Errorf("Close deleted the user: %v", err)
	}
}

func TestManager_NilBufferOrStorePanicsAtNew(t *testing.T) {
	t.Parallel()

	f := newManagerFixture(t)
	full := ManagerDeps{Store: f.st, Devices: f.wrapped, Keyring: f.kr, Buffer: f.buf}

	cases := map[string]func(d *ManagerDeps){
		"nil buffer":  func(d *ManagerDeps) { d.Buffer = nil },
		"nil store":   func(d *ManagerDeps) { d.Store = nil },
		"nil devices": func(d *ManagerDeps) { d.Devices = nil },
		"nil keyring": func(d *ManagerDeps) { d.Keyring = nil },
	}

	for name, mutate := range cases {
		deps := full
		mutate(&deps)

		func() {
			defer func() {
				if r := recover(); r == nil {
					t.Errorf("%s: NewManager did not panic", name)
				}
			}()

			NewManager(ManagerConfig{}, deps)
		}()
	}
}

func TestManager_IncomingMessageNotesAnchor(t *testing.T) {
	t.Parallel()

	f := newManagerFixture(t)
	userID, _ := f.linkUser(t, "0001")
	_, c := f.live(t, userID)

	c.Emit(liveEvent{Msg: chatMsg("m1", testNowTS, "a")})
	c.Emit(liveEvent{Msg: chatMsg("m2", testNowTS+5, "b")})

	ctx := context.Background()

	got, ok, err := f.m.anchors.Lookup(ctx, userID, testChatJID().String())
	if err != nil || !ok || got.MsgID != "m2" {
		t.Errorf("Lookup = %+v, %v, %v; want m2 held", got, ok, err)
	}

	stored, err := f.st.Anchors(ctx, userID)
	if err != nil || len(stored) != 0 {
		t.Errorf("stored anchors = %v, %v; want none before the tick", stored, err)
	}

	if err := f.m.FlushAnchors(ctx); err != nil {
		t.Fatalf("FlushAnchors: %v", err)
	}

	if stored, err := f.st.Anchors(ctx, userID); err != nil || len(stored) != 1 || stored[0].MsgID != "m2" {
		t.Errorf("stored anchors after FlushAnchors = %v, %v; want m2", stored, err)
	}
}

func TestManager_AnchorsDroppedHook(t *testing.T) {
	t.Parallel()

	f := newManagerFixture(t)
	userID, _ := f.linkUser(t, "0001")
	_, c := f.live(t, userID)

	c.Emit(liveEvent{Msg: Message{ChatJID: testChatJID().String(), Time: time.Unix(testNowTS, 0)}})

	if n := f.m.AnchorsDropped(); n != 1 {
		t.Errorf("AnchorsDropped = %d, want 1", n)
	}
}

func TestSessionDisconnect_FlushesThatUsersAnchors(t *testing.T) {
	t.Parallel()

	f := newManagerFixture(t)
	a, _ := f.linkUser(t, "0001")
	b, _ := f.linkUser(t, "0002")
	_, ca := f.live(t, a)
	_, cb := f.live(t, b)

	ca.Emit(liveEvent{Msg: chatMsg("ma", testNowTS, "a")})
	cb.Emit(liveEvent{Msg: chatMsg("mb", testNowTS, "b")})

	f.clock.Advance(testIdle)
	f.live(t, b) // b stays in use
	f.m.sweepIdle(context.Background())

	ctx := context.Background()

	if got, err := f.st.Anchors(ctx, a); err != nil || len(got) != 1 {
		t.Errorf("a's stored anchors = %v, %v; want written at idle disconnect", got, err)
	}

	if got, err := f.st.Anchors(ctx, b); err != nil || len(got) != 0 {
		t.Errorf("b's stored anchors = %v, %v; want still pending", got, err)
	}
}

func TestManager_StreamReplacedDisconnectsAndFlushes(t *testing.T) {
	t.Parallel()

	f := newManagerFixture(t)
	userID, _ := f.linkUser(t, "0001")
	_, c := f.live(t, userID)

	c.Emit(liveEvent{Msg: chatMsg("m1", testNowTS, "a")})
	c.Emit(streamReplacedEvent{})

	ctx := context.Background()

	if c.Count(watest.CallDisconnect) != 1 || c.Count(watest.CallLogout) != 0 {
		t.Errorf("calls %v, want one Disconnect and no Logout", c.Calls())
	}

	if got, err := f.st.Anchors(ctx, userID); err != nil || len(got) != 1 {
		t.Errorf("stored anchors = %v, %v; want flushed", got, err)
	}

	if _, err := f.st.Device(ctx, userID); err != nil {
		t.Errorf("user deleted on stream replaced: %v", err)
	}
}

func TestManager_LoggedOutForgetsPendingAnchors(t *testing.T) {
	t.Parallel()

	// The fake store writes anchors of any user, even one with no row, so
	// only Forget keeps the dead user's anchors out of it.
	anchors := newFakeAnchorStore()
	f := newManagerFixture(t, withAnchors(anchors))
	userID, _ := f.linkUser(t, "0001")
	_, c := f.live(t, userID)

	c.Emit(liveEvent{Msg: chatMsg("m1", testNowTS, "a")})
	c.Emit(loggedOutEvent{Reason: ReasonLoggedOut})

	if err := f.m.FlushAnchors(context.Background()); err != nil {
		t.Fatalf("FlushAnchors: %v", err)
	}

	if got, _ := anchors.Anchors(context.Background(), userID); len(got) != 0 {
		t.Errorf("anchors written for the dead user: %v", got)
	}
}

func TestManager_ReconnectReadsStoredAnchor(t *testing.T) {
	t.Parallel()

	f := newManagerFixture(t)
	userID, _ := f.linkUser(t, "0001")
	ctx := context.Background()

	stored := store.Anchor{ChatJID: testChatJID().String(), MsgID: "stored-1", TS: testNowTS + 100}
	if _, err := f.st.UpsertAnchors(ctx, userID, []store.Anchor{stored}); err != nil {
		t.Fatalf("UpsertAnchors: %v", err)
	}

	s, c := f.live(t, userID)
	if n := c.Count(watest.CallRequestHistory); n != 0 {
		t.Fatalf("history requests before the first call = %d, want 0", n)
	}

	answerRecent(c)
	answerHistory(c, chatMsg("h1", testNowTS, "older"), chatMsg("h2", testNowTS+50, "old"))

	page, err := s.ReadChat(ctx, testChatJID().String(), "", DefaultReadLimit)
	if err != nil {
		t.Fatalf("ReadChat: %v", err)
	}

	checkStoredAnchorRequest(t, c, stored)

	if len(page.Messages) != 2 || page.Messages[0].ID != "h1" || page.Messages[1].ID != "h2" {
		t.Errorf("page messages = %+v, want h1, h2 oldest first", page.Messages)
	}

	if page.Source != SourcePhone || !page.MayBeStale || page.Incomplete || page.NextBefore == "" {
		t.Errorf("page = %+v, want phone source, MayBeStale, a cursor", page)
	}
}

// checkStoredAnchorRequest asserts c sent exactly one history request, anchored
// on the stored anchor, for a default page.
func checkStoredAnchorRequest(t *testing.T, c *watest.Client, stored store.Anchor) {
	t.Helper()

	reqs := c.HistoryRequests()
	if len(reqs) != 1 || reqs[0].Anchor.ID != stored.MsgID || reqs[0].Anchor.Timestamp.Unix() != stored.TS || reqs[0].Count != DefaultReadLimit {
		t.Fatalf("history requests = %+v, want one on the stored anchor for %d", reqs, DefaultReadLimit)
	}
}

func TestReadChat_FromBufferSendsNothing(t *testing.T) {
	t.Parallel()

	f := newManagerFixture(t)
	userID, _ := f.linkUser(t, "0001")
	s, c := f.live(t, userID)

	for i := range 3 {
		c.Emit(liveEvent{Msg: chatMsg("m"+string(rune('a'+i)), testNowTS+int64(i), "x")})
	}

	page, err := s.ReadChat(context.Background(), testChatJID().String(), "", 2)
	if err != nil {
		t.Fatalf("ReadChat: %v", err)
	}

	if len(page.Messages) != 2 || page.Messages[0].ID != "mb" || page.Messages[1].ID != "mc" || page.Source != SourceBuffer {
		t.Errorf("page = %+v, want mb, mc from the buffer", page)
	}

	if page.MayBeStale {
		t.Error("MayBeStale on a chat with a live message")
	}

	if n := c.Count(watest.CallRequestHistory) + c.Count(watest.CallRequestRecentChats); n != 0 {
		t.Errorf("phone requests = %d, want 0", n)
	}

	// The cursor pages back to the oldest message.
	older, err := s.ReadChat(context.Background(), testChatJID().String(), page.NextBefore, 1)
	if err != nil || len(older.Messages) != 1 || older.Messages[0].ID != "ma" {
		t.Errorf("older page = %+v, %v; want ma", older, err)
	}
}

func TestReadChat_TimeoutWithHeldIsIncomplete(t *testing.T) {
	t.Parallel()

	f := newManagerFixture(t)
	userID, _ := f.linkUser(t, "0001")
	s, c := f.live(t, userID)
	answerRecent(c)

	c.Emit(liveEvent{Msg: chatMsg("m1", testNowTS, "x")})

	page, err := s.ReadChat(context.Background(), testChatJID().String(), "", DefaultReadLimit)
	if err != nil {
		t.Fatalf("ReadChat: %v", err)
	}

	if !page.Incomplete || len(page.Messages) != 1 || page.NextBefore == "" {
		t.Errorf("page = %+v, want the held message, Incomplete, a cursor", page)
	}

	reqs := c.HistoryRequests()
	if len(reqs) != 1 || reqs[0].Anchor.ID != "m1" || reqs[0].Count != DefaultReadLimit-1 {
		t.Errorf("history requests = %+v, want one anchored on m1 for %d", reqs, DefaultReadLimit-1)
	}
}

func TestReadChat_TimeoutWithoutHeldIsPhoneUnavailable(t *testing.T) {
	t.Parallel()

	f := newManagerFixture(t)
	userID, _ := f.linkUser(t, "0001")
	s, c := f.live(t, userID)
	answerRecent(c)

	before := encodeCursor(cursor{Chat: testChatJID().String(), ID: "x", TS: testNowTS})

	if _, err := s.ReadChat(context.Background(), testChatJID().String(), before, DefaultReadLimit); !errors.Is(err, ErrPhoneUnavailable) {
		t.Errorf("err = %v, want ErrPhoneUnavailable", err)
	}
}

func TestReadChat_EmptyAnswerIsEmptyPage(t *testing.T) {
	t.Parallel()

	f := newManagerFixture(t)
	userID, _ := f.linkUser(t, "0001")
	s, c := f.live(t, userID)
	answerRecent(c)
	answerHistory(c)

	before := encodeCursor(cursor{Chat: testChatJID().String(), ID: "x", TS: testNowTS})

	page, err := s.ReadChat(context.Background(), testChatJID().String(), before, DefaultReadLimit)
	if err != nil {
		t.Fatalf("ReadChat: %v", err)
	}

	if len(page.Messages) != 0 || page.NextBefore != "" || page.Incomplete || page.MayBeStale || page.Source != SourcePhone {
		t.Errorf("page = %+v, want an empty phone page with no cursor", page)
	}
}

func TestReadChat_NotLoadedAndBadInput(t *testing.T) {
	t.Parallel()

	f := newManagerFixture(t)
	userID, _ := f.linkUser(t, "0001")
	s, c := f.live(t, userID)
	answerRecent(c)

	ctx := context.Background()

	if _, err := s.ReadChat(ctx, testChatJID().String(), "", DefaultReadLimit); !errors.Is(err, ErrChatNotLoaded) {
		t.Errorf("no anchor: err = %v, want ErrChatNotLoaded", err)
	}

	if n := c.Count(watest.CallRequestHistory); n != 0 {
		t.Errorf("history requests = %d, want 0", n)
	}

	if _, err := s.ReadChat(ctx, "", "", DefaultReadLimit); !errors.Is(err, ErrInvalidChat) {
		t.Errorf("empty chat: err = %v, want ErrInvalidChat", err)
	}

	other := encodeCursor(cursor{Chat: testOtherChat, ID: "x", TS: testNowTS})
	if _, err := s.ReadChat(ctx, testChatJID().String(), other, DefaultReadLimit); !errors.Is(err, ErrInvalidCursor) {
		t.Errorf("cursor of another chat: err = %v, want ErrInvalidCursor", err)
	}

	if _, err := s.ReadChat(ctx, testChatJID().String(), "not-base64!", DefaultReadLimit); !errors.Is(err, ErrInvalidCursor) {
		t.Errorf("garbage cursor: err = %v, want ErrInvalidCursor", err)
	}
}

func TestReadChat_OneOutstandingRequestPerUser(t *testing.T) {
	t.Parallel()

	f := newManagerFixture(t, withWait(5*time.Second))
	userID, _ := f.linkUser(t, "0001")
	s, c := f.live(t, userID)
	answerRecent(c)

	var outstanding, peak atomic.Int32

	c.OnHistory = func(r watest.HistoryRequest) {
		if n := outstanding.Add(1); n > peak.Load() {
			peak.Store(n)
		}

		go func() {
			time.Sleep(30 * time.Millisecond)
			outstanding.Add(-1)
			c.Emit(historyEvent{Kind: historyOnDemand, Chats: []historyChat{{JID: r.Anchor.Chat.String()}}})
		}()
	}

	var wg sync.WaitGroup

	for i, chat := range []string{testChatJID().String(), testOtherChat} {
		jid, err := types.ParseJID(chat)
		if err != nil {
			t.Fatalf("ParseJID: %v", err)
		}

		c.Emit(liveEvent{Msg: Message{ID: "m" + chat, ChatJID: jid.String(), Time: time.Unix(testNowTS+int64(i), 0), Kind: KindText}})

		wg.Go(func() {
			if _, err := s.ReadChat(context.Background(), chat, "", DefaultReadLimit); err != nil {
				t.Errorf("ReadChat: %v", err)
			}
		})
	}

	wg.Wait()

	if p := peak.Load(); p != 1 {
		t.Errorf("peak outstanding phone requests = %d, want 1", p)
	}
}

func TestChats_FillFailureReturnsPartial(t *testing.T) {
	t.Parallel()

	f := newManagerFixture(t)
	userID, _ := f.linkUser(t, "0001")
	ctx := context.Background()

	// No stored anchor and no buffered chat: the phone is asked, and when it
	// does not answer, the contacts stand in for the list.
	s, c := f.live(t, userID)
	c.ContactsMap = map[types.JID]types.ContactInfo{testChatJID(): {Found: true, FullName: "Carol"}}

	list, err := s.Chats(ctx, DefaultChatsLimit)
	if err != nil {
		t.Fatalf("Chats: %v", err)
	}

	if !list.Partial || list.Stored || len(list.Chats) != 1 {
		t.Fatalf("Chats = %+v, want a partial list of the contact, not a stored one", list)
	}

	if list.Chats[0].Title != "Carol" || c.Count(watest.CallRequestRecentChats) != 1 {
		t.Errorf("Chats = %+v, recent-chats requests = %d; want the contact and one request", list.Chats, c.Count(watest.CallRequestRecentChats))
	}
}

func TestChats_FillFailureNothingKnownIsError(t *testing.T) {
	t.Parallel()

	f := newManagerFixture(t)
	userID, _ := f.linkUser(t, "0001")
	s, _ := f.live(t, userID)

	if _, err := s.Chats(context.Background(), DefaultChatsLimit); !errors.Is(err, ErrPhoneUnavailable) {
		t.Errorf("err = %v, want ErrPhoneUnavailable", err)
	}
}

func TestManager_DevicesUseSecureStore(t *testing.T) {
	t.Parallel()

	f := newManagerFixture(t, withRawDevices())
	userID, _ := f.linkUser(t, "0001")
	f.live(t, userID)

	f.mu.Lock()
	dev := f.devices[0]
	f.mu.Unlock()

	if dev.LIDs == nil || dev.LIDs == wastore.LIDStore(f.raw.LIDMap) {
		t.Errorf("loaded device LIDs = %T, want the account's own store, not whatsmeow's shared map", dev.LIDs)
	}

	if _, ok := dev.Sessions.(*securestore.Store); !ok {
		t.Errorf("loaded device sessions = %T, want *securestore.Store", dev.Sessions)
	}

	if _, ok := dev.Container.(*securestore.Container); !ok {
		t.Errorf("loaded device container = %T, want *securestore.Container", dev.Container)
	}
}

func TestManager_UnlinkDeletesRowFirstThenLogsOut(t *testing.T) {
	t.Parallel()

	f := newManagerFixture(t)
	userID, dev := f.linkUser(t, "0001")
	grantToken(t, f.st, userID)
	_, c := f.live(t, userID)
	ctx := context.Background()

	c.Emit(liveEvent{Msg: chatMsg("m1", testNowTS, "a")})

	var rowGoneAtLogout, endedAtLogout bool

	c.OnLogout = func() {
		_, err := f.st.Device(ctx, userID)
		rowGoneAtLogout = errors.Is(err, store.ErrNotFound)

		// The session has ended: a message arriving now is dropped.
		c.Emit(liveEvent{Msg: Message{ID: "late", ChatJID: testOtherChat, Time: time.Unix(testNowTS, 0), Kind: KindText}})
		_, held, _ := f.m.anchors.Lookup(ctx, userID, testOtherChat)
		endedAtLogout = !held
	}

	if _, err := f.m.Unlink(ctx, userID); err != nil {
		t.Fatalf("Unlink: %v", err)
	}

	if c.Count(watest.CallLogout) != 1 || !rowGoneAtLogout || !endedAtLogout {
		t.Errorf("logout %d, row gone first %v, session ended first %v; want 1, true, true",
			c.Count(watest.CallLogout), rowGoneAtLogout, endedAtLogout)
	}

	if _, held, _ := f.m.anchors.Lookup(ctx, userID, testChatJID().String()); held {
		t.Error("pending anchor survives Unlink")
	}

	if hasToken(t, f.st, userID) {
		t.Error("token survives Unlink")
	}

	if d, err := f.wrapped.GetDevice(ctx, dev); err != nil || d != nil {
		t.Errorf("whatsmeow device = %v, %v; want deleted", d, err)
	}

	if got := f.buf.Messages(userID, testChatJID().String(), msgbuf.Cursor{}, 10); len(got) != 0 {
		t.Errorf("buffer holds %d messages, want 0", len(got))
	}
}

func TestManager_ReleaseAfterPurgeDeletesDevice(t *testing.T) {
	t.Parallel()

	f := newManagerFixture(t)
	userID, dev := f.linkUser(t, "0001")
	_, c := f.live(t, userID)
	ctx := context.Background()

	deleted, devJID, err := f.st.DeleteUserIfInactive(ctx, userID, time.Now().Add(24*time.Hour))
	if err != nil || !deleted || devJID != dev.String() {
		t.Fatalf("DeleteUserIfInactive = %v, %q, %v", deleted, devJID, err)
	}

	if err := f.m.Release(ctx, userID, devJID); err != nil {
		t.Fatalf("Release: %v", err)
	}

	if c.Count(watest.CallLogout) != 1 {
		t.Errorf("live client calls %v, want one Logout", c.Calls())
	}

	if d, err := f.wrapped.GetDevice(ctx, dev); err != nil || d != nil {
		t.Errorf("whatsmeow device = %v, %v; want deleted", d, err)
	}
}
