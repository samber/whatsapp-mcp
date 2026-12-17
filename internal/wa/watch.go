package wa

import (
	"context"
	"sync"
)

// ActivityFunc receives one incoming message of userID's chat. It runs on
// whatsmeow's event goroutine while the session holds its event lock, so it
// must return at once: hand the work to another goroutine.
type ActivityFunc func(userID, chat string)

// Watch is one subscription of a user: while it is open, the user's session
// stays connected (no idle disconnect) and incoming messages reach the
// ActivityFunc. Close it when the subscription ends. Its methods are safe for
// concurrent use.
type Watch interface {
	// Done closes when the watch ended: the subscription then carries no more
	// events, and its stream should end so the client reopens it.
	Done() <-chan struct{}
	// Close ends the watch and lets the session go idle when no other watch of
	// the user remains. Closing twice is harmless.
	Close()
}

// watch is the Manager's Watch.
type watch struct {
	m      *Manager
	userID string
	// done closes once the watch ended, by Close or because the user's session
	// ended (death, unlink, replacement, shutdown).
	done chan struct{}
	once sync.Once
}

func (w *watch) Done() <-chan struct{} { return w.done }

func (w *watch) Close() {
	w.m.mu.Lock()

	if set := w.m.watches[w.userID]; set != nil {
		delete(set, w)

		if len(set) == 0 {
			delete(w.m.watches, w.userID)
		}
	}

	w.m.mu.Unlock()

	w.finish()
}

// finish closes done; it does not touch the manager, so a caller holding no
// lock can end many watches taken out of the manager at once.
func (w *watch) finish() { w.once.Do(func() { close(w.done) }) }

// Watch opens a subscription for userID and connects their session when it is
// not live. The watch is registered before the connection, so the idle sweep
// cannot disconnect the session in between. It returns the errors of Session
// (ErrNeedsPairing, ErrSessionCapReached, ErrShuttingDown...), with no watch
// left behind.
func (m *Manager) Watch(ctx context.Context, userID string) (Watch, error) {
	w := &watch{m: m, userID: userID, done: make(chan struct{})}

	m.mu.Lock()

	if m.closed {
		m.mu.Unlock()

		return nil, ErrShuttingDown
	}

	if m.watches[userID] == nil {
		m.watches[userID] = make(map[*watch]struct{})
	}

	m.watches[userID][w] = struct{}{}
	m.mu.Unlock()

	if _, err := m.Session(ctx, userID); err != nil {
		w.Close()

		return nil, err
	}

	return w, nil
}

// OnActivity sets the function called for each incoming message of a user who
// has an open watch. Set it before the first session starts; nil stops the
// calls.
func (m *Manager) OnActivity(fn ActivityFunc) {
	m.mu.Lock()
	defer m.mu.Unlock()

	m.activity = fn
}

// ActiveWatches is the number of open watches, all users together, for a gauge.
func (m *Manager) ActiveWatches() int {
	m.mu.Lock()
	defer m.mu.Unlock()

	n := 0
	for _, set := range m.watches {
		n += len(set)
	}

	return n
}

// watchedLocked reports whether userID has an open watch. Caller holds m.mu.
func (m *Manager) watchedLocked(userID string) bool { return len(m.watches[userID]) > 0 }

// noteActivity reports an incoming message to the ActivityFunc when the user
// has a watch: with none, nobody listens and the message costs nothing here.
func (m *Manager) noteActivity(userID, chat string) {
	m.mu.Lock()
	fn := m.activity
	watched := m.watchedLocked(userID)
	m.mu.Unlock()

	if fn != nil && watched {
		fn(userID, chat)
	}
}

// endWatches ends every watch of userID: their session ended, so the
// subscriptions carry nothing more.
func (m *Manager) endWatches(userID string) {
	m.mu.Lock()
	set := m.watches[userID]
	delete(m.watches, userID)
	m.mu.Unlock()

	for w := range set {
		w.finish()
	}
}
