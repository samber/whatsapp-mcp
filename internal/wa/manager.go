package wa

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"go.mau.fi/whatsmeow"
	wastore "go.mau.fi/whatsmeow/store"
	"go.mau.fi/whatsmeow/types"

	"github.com/samber/whatsapp-mcp/internal/crypto"
	"github.com/samber/whatsapp-mcp/internal/logerr"
	"github.com/samber/whatsapp-mcp/internal/msgbuf"
	"github.com/samber/whatsapp-mcp/internal/store"
	"github.com/samber/whatsapp-mcp/internal/wa/securestore"
)

const (
	// defaultMaxLiveSessions caps the connected users: each holds a socket and
	// up to msgbuf.MaxBytesPerUser of buffered text (1000 x 2 MiB = 2 GiB at
	// worst; sessions are far smaller in practice, but size the host for it).
	defaultMaxLiveSessions = 1000
	// defaultIdleTimeout disconnects a user idle that long: it frees sockets,
	// and a reconnect costs one handshake. A user with an open Watch is never
	// idle: their subscription needs the connection to see messages arrive.
	defaultIdleTimeout = 30 * time.Minute
	// idleSweepInterval is how often idle sessions are looked for; a session
	// lives at most this much past its idle timeout.
	idleSweepInterval = time.Minute
	// sessionEventTimeout bounds the store writes a session event triggers
	// (death, replaced stream): they run on whatsmeow's event goroutine, which
	// has no caller context.
	sessionEventTimeout = 30 * time.Second
	// offlineLogoutTimeout bounds the logout of a device with no live session
	// at unlink (connect, login, logout): a reconnect took under half a second
	// in the spike, and unlink must still answer within an MCP tool timeout.
	offlineLogoutTimeout = 15 * time.Second
	// deathDeleteAttempts bounds the user deletions tried at a session death: a
	// locked or busy database usually clears within seconds, and each wait
	// holds whatsmeow's event goroutine. Past it, the rows wait for the next
	// purge.
	deathDeleteAttempts = 3
	// deathDeleteBackoff is the first wait between those attempts, doubled each
	// time: 1 s then 2 s, well inside sessionEventTimeout.
	deathDeleteBackoff = time.Second
)

// Status is the state of a user's WhatsApp link.
type Status string

// Link states.
const (
	StatusLinked            Status = "linked"
	StatusConnecting        Status = "connecting"
	StatusNeedsPairing      Status = "needs_pairing"
	StatusTemporarilyBanned Status = "temporarily_banned"
)

// TemporaryBanError means WhatsApp banned the account for a while; the session
// is kept. Until is zero when WhatsApp gave no end time.
type TemporaryBanError struct{ Until time.Time }

func (e *TemporaryBanError) Error() string {
	if e.Until.IsZero() {
		return "wa: account temporarily banned"
	}

	return "wa: account temporarily banned until " + e.Until.UTC().Format(time.RFC3339)
}

var (
	// ErrInvalidChat means the chat id is empty or not a WhatsApp id.
	ErrInvalidChat = errors.New("wa: invalid chat id")
	// ErrInvalidCursor means the before cursor is malformed or belongs to
	// another chat.
	ErrInvalidCursor = errors.New("wa: invalid cursor")
	// ErrClientOutdated means WhatsApp refuses this server's client version:
	// the server must be updated before the account can be used again.
	ErrClientOutdated = errors.New("wa: whatsapp refuses this server's client version, the server needs an update")
	// ErrDeviceAlreadyUnlinked means the phone had already removed the device:
	// there was nothing left to log out.
	ErrDeviceAlreadyUnlinked = errors.New("wa: device already unlinked on the phone")
	// errLogoutTimeout reports a device logout that did not finish in time.
	errLogoutTimeout = errors.New("wa: device logout timed out")
	// errSessionGone marks a session handle that left the manager without the
	// user being unlinked (idle, replaced): the caller gets a fresh session.
	errSessionGone = errors.New("wa: session closed")
)

// DeviceSource loads a whatsmeow device; *securestore.Container is the
// production one. Nil, nil means no such device.
type DeviceSource interface {
	GetDevice(ctx context.Context, jid types.JID) (*wastore.Device, error)
}

// Hooks are the Manager's metric callbacks; nil fields are skipped. They carry
// fixed label values only, never a user or chat id.
type Hooks struct {
	// SessionDeath runs once per session death with ReasonLoggedOut,
	// ReasonBanned or ReasonOther.
	SessionDeath func(reason string)
	// UpstreamRequest runs after each request the sessions make to WhatsApp,
	// with an Op* and a Result* constant.
	UpstreamRequest func(op, result string)
	// AnchorsFlushed runs after each successful anchor write, outside the
	// batcher's locks; ctx is the flush's.
	AnchorsFlushed func(ctx context.Context)
	// Undecryptable runs for each message that reached a session unreadable,
	// with UndecryptableFailed or UndecryptableUnavailable.
	Undecryptable func(kind string)
	// HistorySystemEntries runs for each System* type found in a history
	// answer to a request, with how many entries of it the answer held.
	HistorySystemEntries func(typ string, n int)
}

// ManagerConfig sets the Manager's limits; zero values select the defaults.
type ManagerConfig struct {
	MaxLiveSessions int
	IdleTimeout     time.Duration
	// Draining closes when the server starts stopping: no new connection
	// starts after it. Nil never closes.
	Draining <-chan struct{}
	// HistoryWait bounds the wait for the phone's answer; zero selects
	// HistoryWaitTimeout.
	HistoryWait time.Duration
	// LogoutWait bounds a device logout at unlink; zero selects
	// offlineLogoutTimeout.
	LogoutWait time.Duration
	// OfflineSyncWait bounds the wait for the end of the queued events after a
	// connection; zero selects OfflineSyncTimeout.
	OfflineSyncWait time.Duration
}

// ManagerDeps are the Manager's collaborators. Store, Devices, Keyring and
// Buffer are required.
type ManagerDeps struct {
	Store *store.Store
	// Anchors is where chat anchors persist; nil (nullable) uses Store.
	Anchors anchorStore
	// Devices loads devices; every device it returns is wrapped again with
	// Keyring before a client is built.
	Devices DeviceSource
	Keyring *crypto.Keyring
	Buffer  *msgbuf.Pool
	// NewClient builds a client for a device; nil (nullable) builds whatsmeow's.
	NewClient func(*wastore.Device) (client, error)
	Hooks     Hooks
	// Log is nullable: nil discards.
	Log *slog.Logger
	// Now is nullable: nil uses time.Now.
	Now func() time.Time
}

// Manager holds one live WhatsApp client per connected user. It connects a
// user lazily on the first Session call, disconnects idle users, and handles
// session death: a device logged out from the phone deletes the user's data
// and revokes their tokens.
type Manager struct {
	cfg       ManagerConfig
	st        *store.Store
	anchorSt  anchorStore
	anchors   *anchorBatcher
	devices   DeviceSource
	kr        *crypto.Keyring
	buf       *msgbuf.Pool
	newClient func(*wastore.Device) (client, error)
	hooks     Hooks
	log       *slog.Logger
	now       func() time.Time
	// deleteUser deletes a user's rows at session death; tests replace it to
	// make the store fail.
	deleteUser func(ctx context.Context, userID string) (string, error)
	// after waits between deletion attempts; tests replace it to skip the waits.
	after func(time.Duration) <-chan time.Time

	mu   sync.Mutex
	live map[string]*liveSession
	// dead holds the users whose session died while their rows still exist (a
	// deletion in progress, or one that failed every attempt): they need
	// pairing again, whatever the store says. Unlink, the purge's Release and a
	// new pairing (Adopt) clear the mark.
	dead map[string]struct{}
	// watches holds each user's open subscriptions. A user with one is not
	// swept as idle, and an incoming message of theirs reaches activity.
	watches  map[string]map[*watch]struct{}
	activity ActivityFunc
	closed   bool
	// events counts the session event handlers running; Close waits for them,
	// so a session death never reaches the store after it closed. Add happens
	// under mu and only while not closed.
	events sync.WaitGroup
}

var _ Provider = (*Manager)(nil)

// withDefaults returns c with every zero or negative limit set to its default.
func (c ManagerConfig) withDefaults() ManagerConfig {
	if c.MaxLiveSessions <= 0 {
		c.MaxLiveSessions = defaultMaxLiveSessions
	}

	if c.IdleTimeout <= 0 {
		c.IdleTimeout = defaultIdleTimeout
	}

	if c.HistoryWait <= 0 {
		c.HistoryWait = HistoryWaitTimeout
	}

	if c.OfflineSyncWait <= 0 {
		c.OfflineSyncWait = OfflineSyncTimeout
	}

	if c.LogoutWait <= 0 {
		c.LogoutWait = offlineLogoutTimeout
	}

	return c
}

// NewManager builds a Manager. It panics when a required dependency is nil: a
// wiring bug, better caught at startup than as a nil dereference later.
func NewManager(cfg ManagerConfig, deps ManagerDeps) *Manager {
	switch {
	case deps.Store == nil:
		panic("wa: NewManager requires a store")
	case deps.Buffer == nil:
		panic("wa: NewManager requires a message buffer")
	case deps.Devices == nil:
		panic("wa: NewManager requires a device source")
	case deps.Keyring == nil:
		panic("wa: NewManager requires a keyring")
	}

	cfg = cfg.withDefaults()

	if deps.Log == nil {
		deps.Log = slog.New(slog.DiscardHandler)
	}

	if deps.Now == nil {
		deps.Now = time.Now
	}

	if deps.Anchors == nil {
		deps.Anchors = deps.Store
	}

	if deps.NewClient == nil {
		deps.NewClient = whatsmeowClients(deps.Keyring, deps.Log)
	}

	deps.NewClient = meterClients(deps.NewClient, deps.Hooks.UpstreamRequest)

	anchors := newAnchorBatcher(deps.Anchors, deps.Now)
	anchors.onFlush = deps.Hooks.AnchorsFlushed

	setupSignalLogger(deps.Log)

	return &Manager{
		cfg:        cfg,
		st:         deps.Store,
		anchorSt:   deps.Anchors,
		anchors:    anchors,
		devices:    deps.Devices,
		kr:         deps.Keyring,
		buf:        deps.Buffer,
		newClient:  deps.NewClient,
		hooks:      deps.Hooks,
		log:        deps.Log,
		now:        deps.Now,
		deleteUser: deps.Store.DeleteUser,
		after:      time.After,
		live:       make(map[string]*liveSession),
		dead:       make(map[string]struct{}),
		watches:    make(map[string]map[*watch]struct{}),
	}
}

func (m *Manager) draining() bool {
	select {
	case <-m.cfg.Draining:
		return true
	default:
		return false
	}
}

// Session returns the user's live session, connecting it on first use.
// Concurrent first calls share one connection attempt; a failed attempt is
// not cached.
func (m *Manager) Session(ctx context.Context, userID string) (Session, error) {
	if m.draining() {
		return nil, ErrShuttingDown
	}

	if m.isDead(userID) {
		return nil, ErrNeedsPairing
	}

	s, created, evicted, err := m.reserve(userID)
	m.closeIdle(ctx, evicted)

	if err != nil {
		return nil, err
	}

	if created {
		m.connect(ctx, s)
	}

	select {
	case <-s.ready:
	case <-ctx.Done():
		return nil, ctx.Err()
	}

	if s.readyErr != nil {
		return nil, s.readyErr
	}

	s.touch()

	return s, nil
}

// reserve returns the user's session, or a new unconnected one (created). At
// the cap it evicts sessions idle past the timeout (returned for closing
// outside the lock); with none it refuses.
func (m *Manager) reserve(userID string) (s *liveSession, created bool, evicted []*liveSession, err error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	if m.closed {
		return nil, false, nil, ErrShuttingDown
	}

	if s := m.live[userID]; s != nil {
		return s, false, nil, nil
	}

	if len(m.live) >= m.cfg.MaxLiveSessions {
		evicted = m.takeIdleLocked()
		if len(m.live) >= m.cfg.MaxLiveSessions {
			return nil, false, evicted, ErrSessionCapReached
		}
	}

	s = newLiveSession(m, userID)
	m.live[userID] = s

	return s, true, evicted, nil
}

// connect dials s and closes its ready channel with the outcome. A failed
// session leaves the manager so the next call retries.
func (m *Manager) connect(ctx context.Context, s *liveSession) {
	c, err := m.dial(context.WithoutCancel(ctx), s.userID)
	if err != nil {
		m.remove(s)
		s.fail(err)

		return
	}

	s.attach(c, 0)

	// The session's connection lives until disconnected: its context is never
	// canceled (whatsmeow's own Connect does the same).
	if err := c.Connect(context.WithoutCancel(ctx)); err != nil {
		m.remove(s)
		s.fail(fmt.Errorf("wa: connect: %w", err))

		return
	}

	// Unlinked, replaced or shut down while connecting: the connection is not
	// wanted.
	if !m.isLive(s) {
		c.Disconnect()

		if m.isClosed() {
			s.fail(ErrShuttingDown)
		} else {
			s.fail(ErrNeedsPairing)
		}

		return
	}

	s.succeed()
	m.log.InfoContext(ctx, "whatsapp session connected", slog.String("user_id", s.userID))
}

// dial loads the user's device, makes it seal through the wrapper and builds
// its client.
func (m *Manager) dial(ctx context.Context, userID string) (client, error) {
	devJID, err := m.st.Device(ctx, userID)
	if errors.Is(err, store.ErrNotFound) || (err == nil && devJID == "") {
		return nil, ErrNeedsPairing
	}

	if err != nil {
		return nil, fmt.Errorf("wa: load device: %w", err)
	}

	return loadClient(ctx, m.devices, m.kr, m.newClient, devJID)
}

// loadClient loads device devJID, makes it seal through the wrapper and builds
// its client. A missing device is ErrNeedsPairing.
func loadClient(ctx context.Context, devices DeviceSource, kr *crypto.Keyring, newClient func(*wastore.Device) (client, error), devJID string) (client, error) {
	jid, err := types.ParseJID(devJID)
	if err != nil {
		return nil, fmt.Errorf("wa: stored device id: %w", err)
	}

	dev, err := devices.GetDevice(ctx, jid)
	if err != nil {
		return nil, fmt.Errorf("wa: load device: %w", err)
	}

	if dev == nil {
		return nil, ErrNeedsPairing
	}

	if err := securestore.Apply(dev, kr); err != nil {
		return nil, fmt.Errorf("wa: wrap device store: %w", err)
	}

	return newClient(dev)
}

// logoutDevice connects c, waits for the login, then logs the device out of
// the account, all within ctx's deadline: the connect runs aside, so a dial or
// handshake that ignores ctx (whatsmeow bounds its handshake on its own clock)
// still cannot hold the caller past the deadline. A device the phone already
// removed answers the login with a logout: ErrDeviceAlreadyUnlinked.
//
// Connecting a device with no live session drains WhatsApp's offline queue for
// it: whatsmeow then sends its automatic delivery receipts (never read
// receipts) for the queued messages, which are dropped unread.
func logoutDevice(ctx context.Context, c client) error {
	login := make(chan bool, 1) // true: logged in; false: the phone removed the device

	c.AddEventHandler(func(evt any) {
		var ok bool

		switch evt.(type) {
		case connectedEvent:
			ok = true
		case loggedOutEvent:
		default:
			return
		}

		select {
		case login <- ok:
		default:
		}
	})

	connected := make(chan error, 1)

	go func() { connected <- c.Connect(ctx) }()

	select {
	case err := <-connected:
		if err != nil {
			return fmt.Errorf("wa: connect: %w", err)
		}
	case <-ctx.Done():
		// The dial may still finish: close the connection whenever it does.
		go func() {
			// A dial that failed leaves nothing to close, and no caller is left
			// to report its error to.
			if err := <-connected; err == nil {
				c.Disconnect()
			}
		}()

		return errLogoutTimeout
	}

	defer c.Disconnect()

	select {
	case ok := <-login:
		if !ok {
			return ErrDeviceAlreadyUnlinked
		}
	case <-ctx.Done():
		return errLogoutTimeout
	}

	if err := c.Logout(ctx); err != nil {
		return fmt.Errorf("wa: logout: %w", err)
	}

	return nil
}

// LogoutDevice logs device devJID out of the WhatsApp account without a
// manager (the disconnect command), within offlineLogoutTimeout. It runs
// beside the server: a session the server holds for that device is replaced.
func LogoutDevice(ctx context.Context, st *store.Store, kr *crypto.Keyring, log *slog.Logger, devJID string) error {
	if devJID == "" {
		return nil
	}

	ctx, cancel := context.WithTimeout(ctx, offlineLogoutTimeout)
	defer cancel()

	devices, err := OpenContainer(st, kr, log)
	if err != nil {
		return err
	}

	c, err := loadClient(ctx, devices, kr, whatsmeowClients(kr, log), devJID)
	if err != nil {
		return err
	}

	return logoutDevice(ctx, c)
}

func (m *Manager) isClosed() bool {
	m.mu.Lock()
	defer m.mu.Unlock()

	return m.closed
}

// beginEvent counts a running event handler; false once closed.
func (m *Manager) beginEvent() bool {
	m.mu.Lock()
	defer m.mu.Unlock()

	if m.closed {
		return false
	}

	m.events.Add(1)

	return true
}

func (m *Manager) endEvent() { m.events.Done() }

func (m *Manager) isLive(s *liveSession) bool {
	m.mu.Lock()
	defer m.mu.Unlock()

	return m.live[s.userID] == s
}

// remove takes s out of the live map; it reports whether s was there.
func (m *Manager) remove(s *liveSession) bool {
	m.mu.Lock()
	defer m.mu.Unlock()

	if m.live[s.userID] != s {
		return false
	}

	delete(m.live, s.userID)

	return true
}

// takeLive removes and returns the user's session, nil when none.
func (m *Manager) takeLive(userID string) *liveSession {
	m.mu.Lock()
	defer m.mu.Unlock()

	s := m.live[userID]
	delete(m.live, userID)

	return s
}

// LiveSessions is the number of sessions the manager holds, connecting ones
// included, for a gauge.
func (m *Manager) LiveSessions() int { return m.liveCount() }

func (m *Manager) liveCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()

	return len(m.live)
}

// takeIdleLocked removes and returns the connected sessions with no call in
// flight, idle for at least the idle timeout. A session whose user has an open
// watch is never taken. Caller holds m.mu.
func (m *Manager) takeIdleLocked() []*liveSession {
	now := m.now()

	var idle []*liveSession

	for id, s := range m.live {
		if m.watchedLocked(id) {
			continue
		}

		if s.idleSince(now) >= m.cfg.IdleTimeout {
			idle = append(idle, s)

			delete(m.live, id)
		}
	}

	return idle
}

// sweepIdle disconnects the idle sessions.
func (m *Manager) sweepIdle(ctx context.Context) {
	m.mu.Lock()
	idle := m.takeIdleLocked()
	m.mu.Unlock()

	m.closeIdle(ctx, idle)
}

// closeIdle writes each session's pending anchors, disconnects it (no logout)
// and drops its buffer: a reconnect starts empty and fills from the phone.
func (m *Manager) closeIdle(ctx context.Context, sessions []*liveSession) {
	for _, s := range sessions {
		m.disconnect(ctx, s, errSessionGone)
		m.log.InfoContext(ctx, "whatsapp session disconnected", slog.String("user_id", s.userID), slog.String("reason", "idle"))
	}
}

// disconnect ends a session that stays linked. The session ends and its
// client disconnects first, so no event lands after the buffer drop; then its
// pending anchors are written.
func (m *Manager) disconnect(ctx context.Context, s *liveSession, reason error) {
	s.end(reason)
	s.quiesce()

	if c := s.client(); c != nil {
		c.Disconnect()
	}

	if err := m.anchors.FlushUser(ctx, s.userID); err != nil {
		m.log.WarnContext(ctx, "anchor flush at disconnect failed, kept for the next tick",
			slog.String("user_id", s.userID), slog.String("error_type", logerr.Type(err)))
	}

	// The buffer is per user: once a newer session of the user exists (a
	// caller reconnected meanwhile), it holds that session's messages and
	// stays. The check and the drop share m.mu, so no session starts between.
	m.mu.Lock()
	defer m.mu.Unlock()

	if m.live[s.userID] == nil {
		m.buf.Drop(s.userID)
	}
}

// Status reports the state of the user's link without connecting.
func (m *Manager) Status(ctx context.Context, userID string) (Status, error) {
	m.mu.Lock()
	s := m.live[userID]
	_, dead := m.dead[userID]
	m.mu.Unlock()

	if s != nil {
		return s.status(), nil
	}

	if dead {
		return StatusNeedsPairing, nil
	}

	devJID, err := m.st.Device(ctx, userID)
	if errors.Is(err, store.ErrNotFound) || (err == nil && devJID == "") {
		return StatusNeedsPairing, nil
	}

	if err != nil {
		return "", fmt.Errorf("wa: status: %w", err)
	}

	return StatusLinked, nil
}

// Adopt takes over a client the pairing flow connected, replacing the user's
// live session if any: the older device is logged out of the account, so two
// pairings of one account keep only the newer device. It may exceed the live
// cap: refusing would waste a pairing the user just completed.
func (m *Manager) Adopt(ctx context.Context, userID string, c client) error {
	_, err := m.adopt(ctx, userID, "", c)
	return err
}

// AdoptResult tells what an adoption learned about the device it replaced.
type AdoptResult struct {
	// PreviousDeviceRemoved: the previous device had no live session and the
	// login of its stored keys was answered with a logout, so the phone had
	// already removed it from its Linked devices while the server saw nothing.
	// It is false for every other outcome: a device logged out normally, one
	// that could not be reached, one whose rows are gone, a first pairing.
	PreviousDeviceRemoved bool
}

// adopt is Adopt plus prevDevice, the device the user paired before ("" for
// none). With no live session to replace, that device is logged out by
// connecting it, so the phone's Linked devices list keeps only the new one.
func (m *Manager) adopt(ctx context.Context, userID, prevDevice string, c client) (AdoptResult, error) {
	var res AdoptResult

	if m.draining() {
		return res, ErrShuttingDown
	}

	c = meter(c, m.hooks.UpstreamRequest)

	s := newLiveSession(m, userID)
	// The pairing client is connected already: its next Connected event is a
	// reconnect.
	s.attach(c, 1)
	s.succeed()

	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return res, ErrShuttingDown
	}

	old := m.live[userID]
	m.live[userID] = s
	delete(m.dead, userID)
	m.mu.Unlock()

	s.touch()

	if old != nil {
		old.end(ErrNeedsPairing)
		old.quiesce()

		if oc := old.client(); oc != nil {
			if err := oc.Logout(ctx); err != nil {
				// Only the error's type: whatsmeow's errors can name the device.
				m.log.WarnContext(ctx, "logout of the replaced device failed", slog.String("user_id", userID), slog.String("error_type", logerr.Type(err)))
			}

			oc.Disconnect()
		}
	} else if prevDevice != "" {
		res.PreviousDeviceRemoved = m.logoutIdleDevice(ctx, userID, prevDevice)
	}

	return res, nil
}

// logoutIdleDevice logs out device devJID, which has no live session (idle
// disconnect, server restart), within LogoutWait. A failure is only logged:
// the new pairing already succeeded, and the phone may keep listing the old
// device until the user removes it. It reports whether the phone had already
// removed the device (ErrDeviceAlreadyUnlinked), which is a session death the
// server missed. Rows already gone (ErrNeedsPairing), a failed dial and a
// timeout prove nothing about the phone: false.
func (m *Manager) logoutIdleDevice(ctx context.Context, userID, devJID string) (removedOnPhone bool) {
	logoutCtx, cancel := context.WithTimeout(ctx, m.cfg.LogoutWait)
	defer cancel()

	c, err := loadClient(logoutCtx, m.devices, m.kr, m.newClient, devJID)
	if err == nil {
		err = logoutDevice(logoutCtx, c)
	}

	// The phone already removed it, or its rows are gone: nothing is listed.
	if errors.Is(err, ErrDeviceAlreadyUnlinked) {
		return true
	}

	if err == nil || errors.Is(err, ErrNeedsPairing) {
		return false
	}

	// Only the error's type: whatsmeow's errors can name the device.
	m.log.WarnContext(ctx, "logout of the replaced idle device failed, the phone may still list it",
		slog.String("user_id", userID), slog.String("error_type", logerr.Type(err)))

	return false
}

// AdoptWhatsmeow is Adopt for a client built with NewClient. prevDevice is the
// device JID the user paired before, "" for none.
func (m *Manager) AdoptWhatsmeow(ctx context.Context, userID, prevDevice string, cli *whatsmeow.Client) (AdoptResult, error) {
	return m.adopt(ctx, userID, prevDevice, whatsmeowClient{cli: cli})
}

// UnlinkResult tells what unlink could do on WhatsApp's side. With neither
// field set, the device could not be logged out (no connection, timeout): the
// phone may still list it, though its data here is deleted.
type UnlinkResult struct {
	// DeviceLoggedOut: this unlink logged the device out of the account.
	DeviceLoggedOut bool
	// AlreadyUnlinked: the phone had already removed the device.
	AlreadyUnlinked bool
}

// Unlink deletes the user's rows (tokens and anchors included) first, then
// ends the session, logs the device out of the account (connecting it first
// when no session is live, within LogoutWait) and deletes its session rows. A
// failed logout is reported in the result, not as an error: the data is
// deleted regardless. An already deleted user is not an error.
func (m *Manager) Unlink(ctx context.Context, userID string) (UnlinkResult, error) {
	devJID, err := m.st.DeleteUser(ctx, userID)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return UnlinkResult{}, fmt.Errorf("wa: unlink: %w", err)
	}

	return m.release(ctx, userID, devJID, true)
}

// UnlinkIfAbandoned is Unlink for the end of one MCP client: it unlinks the
// user only while no client other than exceptClientID keeps them linked (see
// store.DeleteUserIfAbandoned for what keeps one, and for grace). The check
// and the row deletion are one transaction, so a client that pairs
// meanwhile keeps its phone. It reports whether it unlinked; an already
// deleted user is not an error and unlinks nothing.
func (m *Manager) UnlinkIfAbandoned(ctx context.Context, userID, exceptClientID string, grace time.Duration) (UnlinkResult, bool, error) {
	deleted, devJID, err := m.st.DeleteUserIfAbandoned(ctx, userID, exceptClientID, grace)
	if err != nil {
		return UnlinkResult{}, false, fmt.Errorf("wa: unlink abandoned user: %w", err)
	}

	if !deleted {
		return UnlinkResult{}, false, nil
	}

	res, err := m.release(ctx, userID, devJID, true)

	return res, true, err
}

// Release ends a user whose rows were already deleted (the inactivity purge's
// DeleteUserIfInactive) with the device JID they returned. A live session is
// logged out; an idle device is not connected for it, since a device unused
// for the purge window has expired on WhatsApp's side. Its rows are deleted.
func (m *Manager) Release(ctx context.Context, userID, deviceJID string) error {
	_, err := m.release(ctx, userID, deviceJID, false)
	return err
}

// errNotLoggedOut marks a release with nothing logged out: no live client and
// no offline logout attempted.
var errNotLoggedOut = errors.New("wa: device not logged out")

// release ends the live session first (no event lands after it), logs the
// device out, then forgets anchors, drops the buffer and deletes the device
// rows. connectIdle logs out a device with no connected client (no session, or
// one still dialing) by connecting it.
func (m *Manager) release(ctx context.Context, userID, deviceJID string, connectIdle bool) (UnlinkResult, error) {
	logoutCtx, cancel := context.WithTimeout(ctx, m.cfg.LogoutWait)
	defer cancel()

	var live client

	m.endWatches(userID)

	if s := m.takeLive(userID); s != nil {
		s.end(ErrNeedsPairing)
		s.quiesce()

		// A session still dialing has no client yet, or one not logged in.
		if s.isConnected() {
			live = s.client()
		}
	}

	logoutErr := errNotLoggedOut

	switch {
	case live != nil:
		if logoutErr = live.Logout(logoutCtx); logoutErr != nil {
			logoutErr = fmt.Errorf("wa: logout: %w", logoutErr)
		}

		live.Disconnect()
	case connectIdle && deviceJID != "":
		c, err := loadClient(logoutCtx, m.devices, m.kr, m.newClient, deviceJID)
		if err == nil {
			err = logoutDevice(logoutCtx, c)
		}

		logoutErr = err
	}

	res := UnlinkResult{DeviceLoggedOut: logoutErr == nil, AlreadyUnlinked: errors.Is(logoutErr, ErrDeviceAlreadyUnlinked)}
	if !res.DeviceLoggedOut && !res.AlreadyUnlinked && !errors.Is(logoutErr, errNotLoggedOut) {
		m.log.WarnContext(ctx, "device logout failed, the phone may still list it",
			slog.String("user_id", userID), slog.String("error_type", logerr.Type(logoutErr)))
	}

	m.anchors.Forget(userID)
	m.buf.Drop(userID)
	m.setDead(userID, false)

	return res, m.st.DeleteDevice(ctx, deviceJID)
}

// die handles a session death (logged out, banned, device removed): the user
// must pair again and their data goes. Order: user marked dead (Status and
// Session answer needs pairing from then on), session ended and client
// disconnected (no event lands after), buffer dropped, user row with tokens
// and anchors deleted (retried, see deleteDeadUser), pending anchors
// forgotten, device rows deleted. A failed device delete is left to the
// orphan sweep.
func (m *Manager) die(s *liveSession, reason string) {
	if !s.end(ErrNeedsPairing) {
		return
	}

	m.setDead(s.userID, true)
	m.remove(s)
	m.endWatches(s.userID)
	s.quiesce()

	if c := s.client(); c != nil {
		c.Disconnect()
	}

	m.buf.Drop(s.userID)

	ctx, cancel := context.WithTimeout(context.Background(), sessionEventTimeout)
	defer cancel()

	devJID, deleted := m.deleteDeadUser(ctx, s.userID)
	if deleted {
		m.setDead(s.userID, false)
	}

	m.anchors.Forget(s.userID)

	if err := m.st.DeleteDevice(ctx, devJID); err != nil {
		m.log.WarnContext(ctx, "device delete at session death failed, left to the orphan sweep",
			slog.String("user_id", s.userID), slog.String("error_type", logerr.Type(err)))
	}

	if m.hooks.SessionDeath != nil {
		m.hooks.SessionDeath(reason)
	}

	m.log.InfoContext(ctx, "user disconnected", slog.String("user_id", s.userID), slog.String("reason", reason))
}

// deleteDeadUser deletes a dead session's user rows, trying up to
// deathDeleteAttempts times with a doubling backoff. It reports the device
// JID and whether the rows are gone (an already deleted user counts). When
// every attempt fails, the failure is logged by error type only (a database
// error can quote a JID) and the rows stay for the next purge; the user keeps
// its dead mark meanwhile.
func (m *Manager) deleteDeadUser(ctx context.Context, userID string) (deviceJID string, deleted bool) {
	var err error

	wait := deathDeleteBackoff

	for attempt := 1; ; attempt++ {
		deviceJID, err = m.deleteUser(ctx, userID)
		if err == nil || errors.Is(err, store.ErrNotFound) {
			return deviceJID, true
		}

		if attempt == deathDeleteAttempts {
			break
		}

		select {
		case <-m.after(wait):
		case <-ctx.Done():
		}

		if ctx.Err() != nil {
			break
		}

		wait *= 2
	}

	m.log.ErrorContext(ctx, "delete user at session death failed, left for the next purge",
		slog.String("user_id", userID), slog.String("error_type", logerr.Type(err)))

	return "", false
}

// setDead marks or unmarks a user whose session died before their rows were
// deleted.
func (m *Manager) setDead(userID string, dead bool) {
	m.mu.Lock()
	defer m.mu.Unlock()

	if dead {
		m.dead[userID] = struct{}{}
	} else {
		delete(m.dead, userID)
	}
}

func (m *Manager) isDead(userID string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()

	_, ok := m.dead[userID]

	return ok
}

// replaced handles another client connecting with the same keys: disconnect
// without deleting anything, anchors written first.
func (m *Manager) replaced(s *liveSession) {
	if !m.remove(s) {
		return
	}

	// The connection is gone and nothing reconnects it until a call comes: the
	// subscriptions end, so their clients reopen them.
	m.endWatches(s.userID)

	ctx, cancel := context.WithTimeout(context.Background(), sessionEventTimeout)
	defer cancel()

	m.disconnect(ctx, s, errSessionGone)
	m.log.WarnContext(ctx, "whatsapp session replaced by another connection", slog.String("user_id", s.userID))
}

// Run sweeps idle sessions every idleSweepInterval and runs the anchor
// batcher, until ctx ends.
func (m *Manager) Run(ctx context.Context) {
	var wg sync.WaitGroup
	wg.Go(func() { m.anchors.Run(ctx) })

	t := time.NewTicker(idleSweepInterval)
	defer t.Stop()

	for {
		select {
		case <-ctx.Done():
			wg.Wait()
			return
		case <-t.C:
			m.sweepIdle(ctx)
		}
	}
}

// FlushAnchors writes every pending anchor now; graceful stop calls it before
// the store closes.
func (m *Manager) FlushAnchors(ctx context.Context) error {
	return m.anchors.FlushAll(ctx)
}

// AnchorsDropped counts the invalid anchors refused since start, for a metric.
func (m *Manager) AnchorsDropped() uint64 { return m.anchors.Dropped() }

// errCloseDeadline reports sessions still disconnecting at Close's deadline.
var errCloseDeadline = errors.New("wa: sessions still disconnecting at the deadline")

// Close disconnects every session without logging out, refuses new ones and
// waits, until deadline, for the event handlers already running. Flush the
// anchors before and after it.
func (m *Manager) Close(deadline time.Time) error {
	m.mu.Lock()
	m.closed = true
	all := make([]*liveSession, 0, len(m.live))
	watches := m.watches
	m.watches = make(map[string]map[*watch]struct{})

	for id, s := range m.live {
		all = append(all, s)

		delete(m.live, id)
	}
	m.mu.Unlock()

	for _, set := range watches {
		for w := range set {
			w.finish()
		}
	}

	var wg sync.WaitGroup

	for _, s := range all {
		s.end(ErrShuttingDown)

		if c := s.client(); c != nil {
			wg.Go(c.Disconnect)
		}
	}

	// Session deaths and other event handlers already running finish before
	// the store may close.
	waited := make(chan struct{})

	go func() {
		wg.Wait()
		m.events.Wait()
		close(waited)
	}()

	select {
	case <-waited:
		return nil
	case <-time.After(time.Until(deadline)):
		return errCloseDeadline
	}
}
