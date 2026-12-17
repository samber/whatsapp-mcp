package wa

import (
	"context"
	"log/slog"
	"time"
)

// OfflineSyncTimeout bounds how long a chat call waits for the server to finish
// delivering the events queued while the device was offline. WhatsApp ends that
// delivery with one marker event; the bound keeps a marker that never comes
// from holding a call, well under the clients' 60 second timeout, and the call
// then answers with what the session holds, as before the wait existed.
const OfflineSyncTimeout = 5 * time.Second

// awaitOfflineSync waits until the server finished delivering the queued events
// of this connection, the call's context ends, the session ends, or
// ManagerConfig.OfflineSyncWait passes. Reading a chat right after a connection,
// before its queued messages arrived, would show an older state of the chat as
// current. It sends nothing to WhatsApp.
func (s *liveSession) awaitOfflineSync(ctx context.Context) {
	s.mu.Lock()
	done := s.offlineDone
	s.mu.Unlock()

	select {
	case <-done:
		return
	default:
	}

	timer := time.NewTimer(s.m.cfg.OfflineSyncWait)
	defer timer.Stop()

	select {
	case <-done:
	case <-timer.C:
		s.m.log.DebugContext(ctx, "offline sync not confirmed in time", slog.String("user_id", s.userID))
	case <-ctx.Done():
	case <-s.done:
	}
}

// onOfflineCompleted marks the queued events of this connection as delivered.
// count is how many the server sent: it is logged, never compared with what
// the session buffered, because most queued events are not messages.
func (s *liveSession) onOfflineCompleted(count int) {
	s.mu.Lock()
	if !s.offlineClosed {
		s.offlineClosed = true
		close(s.offlineDone)
	}
	s.mu.Unlock()

	s.m.log.Debug("offline sync completed", slog.String("user_id", s.userID), slog.Int("count", count))
}

// onUndecryptable records that a message of a chat was lost to this session:
// the chat's next first page says its newest messages may be missing. The log
// and the metric carry the kind only, never the chat.
func (s *liveSession) onUndecryptable(e undecryptableEvent) {
	kind := UndecryptableFailed
	if e.Unavailable {
		kind = UndecryptableUnavailable
	}

	s.mu.Lock()
	s.gaps[e.Chat] = true
	s.mu.Unlock()

	s.m.log.Warn("message not readable", slog.String("user_id", s.userID), slog.String("kind", kind))

	if s.m.hooks.Undecryptable != nil {
		s.m.hooks.Undecryptable(kind)
	}
}
