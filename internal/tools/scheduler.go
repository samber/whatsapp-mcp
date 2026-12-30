package tools

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"time"

	"github.com/samber/whatsapp-mcp/internal/logerr"
	"github.com/samber/whatsapp-mcp/internal/store"
	"github.com/samber/whatsapp-mcp/internal/wa"
)

// Messages of the sender's log lines.
const (
	msgScheduledEndedLog  = "scheduled message ended"
	msgScheduledRetryLog  = "scheduled message waits for a later try"
	msgScheduledStoreLog  = "scheduled messages: store failed"
	msgScheduledInterrupt = "scheduled messages: sends interrupted by a stop were discarded"
)

// Scheduler sends the scheduled messages at their time. It is a loop of the
// server, not a tool: Run it in the background for as long as the server
// serves.
type Scheduler struct{ s *Server }

// NewHandlerWithScheduler is NewHandler that also returns the Scheduler of the
// same server. Without a Schedule in deps the scheduler does nothing.
func NewHandlerWithScheduler(deps Deps) (http.Handler, *Scheduler) {
	s := newServer(deps, catalog)

	return serverHandler(deps, s), &Scheduler{s: s}
}

// Run sends due messages until ctx ends. First it discards the messages a
// stopped process left in the middle of a send: whether WhatsApp got them is
// unknown, so they are never sent again. A send in progress when ctx ends is
// finished, not cut, so a stop never turns a delivered message into an unknown
// one; the messages not yet started go back to waiting.
func (sc *Scheduler) Run(ctx context.Context) {
	st := sc.s.deps.Schedule
	if st == nil {
		return
	}

	sc.discardInterrupted(ctx)

	tick := time.NewTicker(schedulerTick)
	defer tick.Stop()

	for {
		sc.sendDue(ctx)

		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

// discardInterrupted deletes the messages a stopped process left mid-send.
func (sc *Scheduler) discardInterrupted(ctx context.Context) {
	n, err := sc.s.deps.Schedule.DiscardInterruptedScheduled(ctx)
	if err != nil {
		sc.s.deps.logger().ErrorContext(ctx, msgScheduledStoreLog, errorTypeAttr(err))
		return
	}

	if n > 0 {
		sc.s.deps.logger().WarnContext(ctx, msgScheduledInterrupt, slog.Int("count", n))

		for range n {
			sc.s.deps.Metrics.ScheduledMessage(outcomeInterrupted)
		}
	}
}

// sendDue claims the messages due now and handles each in turn.
func (sc *Scheduler) sendDue(ctx context.Context) {
	if ctx.Err() != nil {
		return
	}

	due, err := sc.s.deps.Schedule.ClaimDueScheduled(ctx, sc.s.deps.sendClock().Now(), scheduleDueBatch)
	if err != nil {
		if ctx.Err() == nil {
			sc.s.deps.logger().ErrorContext(ctx, msgScheduledStoreLog, errorTypeAttr(err))
		}

		return
	}

	for i, m := range due {
		if ctx.Err() != nil {
			// The stop came: the ones not started wait for the next process.
			for _, rest := range due[i:] {
				sc.release(ctx, rest)
			}

			return
		}

		sc.sendOne(ctx, m)
	}
}

// release puts a claimed message back to waiting, on a context that outlives
// the stop.
func (sc *Scheduler) release(ctx context.Context, m store.ScheduledMessage) {
	if _, err := sc.s.deps.Schedule.ReleaseScheduled(context.WithoutCancel(ctx), m.ID); err != nil {
		sc.s.deps.logger().ErrorContext(ctx, msgScheduledStoreLog, errorTypeAttr(err))
	}
}

// finish ends m: its row, text included, is deleted, and how it ended is kept
// in memory for list_scheduled_messages.
func (sc *Scheduler) finish(ctx context.Context, m store.ScheduledMessage, result, reason string) {
	if err := sc.s.deps.Schedule.FinishScheduled(context.WithoutCancel(ctx), m.ID); err != nil {
		// The row stays 'sending' and is discarded at the next start: it is
		// never sent twice.
		sc.s.deps.logger().ErrorContext(ctx, msgScheduledStoreLog, errorTypeAttr(err))
	}

	now := sc.s.deps.sendClock().Now()
	sc.s.outcomes.add(m, result, now)
	sc.s.deps.Metrics.ScheduledMessage(result)

	level := slog.LevelInfo
	if result == outcomeFailed || result == outcomeUnconfirmed {
		level = slog.LevelWarn
	}

	sc.s.deps.logger().LogAttrs(ctx, level, msgScheduledEndedLog,
		slog.String("user_id", m.UserID), slog.String("result", result), slog.String("reason", reason),
		slog.Int64("late_seconds", int64(max(0, now.Sub(m.SendAt)/time.Second))))
}

// wait puts m back to waiting for the next tick: the failure is one a later try
// can fix (phone unreachable, rate limit, server at capacity). It is logged at
// debug: it repeats every tick until the message goes or expires.
func (sc *Scheduler) wait(ctx context.Context, m store.ScheduledMessage, reason string) {
	sc.release(ctx, m)
	sc.s.deps.logger().DebugContext(ctx, msgScheduledRetryLog, slog.String("user_id", m.UserID), slog.String("reason", reason))
}

// Reasons of a scheduled message's end or wait, in logs only.
const (
	reasonLate         = "late"
	reasonNotAllowed   = "writes_not_allowed"
	reasonNotLinked    = "not_linked"
	reasonUnreadable   = "unreadable"
	reasonBadRecipient = "bad_recipient"
	reasonSent         = "sent"
	reasonCheckFailed  = "write_check_failed"
	reasonSessionFail  = "session_unavailable"
	reasonNotSentYet   = "not_sent_yet"
)

// sendOne handles one claimed message: the checks that can end it, then the
// send under the same rules as send_messages (the user's write lock, the
// spacing, the budgets and the quotas).
func (sc *Scheduler) sendOne(ctx context.Context, m store.ScheduledMessage) {
	d := sc.s.deps
	clock := d.sendClock()

	if m.Unreadable {
		sc.finish(ctx, m, outcomeFailed, reasonUnreadable)
		return
	}

	if clock.Now().Sub(m.SendAt) > scheduleLateGrace {
		sc.finish(ctx, m, outcomeExpired, reasonLate)
		return
	}

	allowed, err := d.writesEnabledFor(ctx, m.UserID, m.ClientID)
	if err != nil {
		sc.wait(ctx, m, reasonCheckFailed)
		return
	}

	if !allowed {
		sc.finish(ctx, m, outcomeRefused, reasonNotAllowed)
		return
	}

	rcpt, err := wa.ParseRecipient(m.ChatJID)
	if err != nil {
		sc.finish(ctx, m, outcomeFailed, reasonBadRecipient)
		return
	}

	// One send at a time per account, shared with the tool calls.
	unlock := d.Limiter.WriteLock(m.UserID)
	defer unlock()

	sess, err := d.Sessions.Session(ctx, m.UserID)
	if errors.Is(err, wa.ErrNeedsPairing) {
		sc.finish(ctx, m, outcomeFailed, reasonNotLinked)
		return
	}

	if err != nil {
		sc.wait(ctx, m, reasonSessionFail)
		return
	}

	sc.deliver(ctx, m, sess, rcpt)
}

// deliver sends m through one sendBatch of one item, so it follows every rule
// of send_messages. The send runs on a context that outlives the stop: a send
// cut by it would end as unconfirmed.
func (sc *Scheduler) deliver(ctx context.Context, m store.ScheduledMessage, sess wa.Session, rcpt wa.Recipient) {
	d := sc.s.deps
	clock := d.sendClock()
	sendCtx := wa.WithPhoneBudget(wa.WithGroupCache(context.WithoutCancel(ctx)), d.phoneBudget(m.UserID))

	b := &sendBatch{
		s: sc.s, sess: sess, userID: m.UserID, clock: clock,
		kind:    batchKind{tool: scheduledSendLabel, done: statusSent, callEnded: msgCallEnded},
		start:   clock.Now(),
		results: make([]sendItemResult, 1),
	}

	it := sendItemIn{To: m.ChatJID, Text: m.Text}

	jid := rcpt.JID

	b.paced(sendCtx, 0,
		func(itemCtx context.Context) (refused, goOn bool) {
			// The recipient is checked again: the user may have left the group.
			var err error
			if jid, err = sess.ResolveRecipient(itemCtx, rcpt); err != nil {
				return true, b.failure(sendCtx, 0, err, false)
			}

			return false, true
		},
		func(itemCtx context.Context) bool { return b.send(sendCtx, itemCtx, 0, it, jid, wa.SendOptions{}) })

	r := b.results[0]

	switch {
	case r.Status == statusSent:
		sc.finish(ctx, m, outcomeSent, reasonSent)
	case r.Status == statusFailed && r.Error == msgSendUnconfirmed:
		sc.finish(ctx, m, outcomeUnconfirmed, reasonSendUnconfirmed)
	case r.Status == statusFailed:
		b.logItemFailures(ctx)
		sc.finish(ctx, m, outcomeFailed, b.reasonOf(r.Error))
	default:
		// Not attempted: a rate limit, a time budget, a busy phone. Later.
		sc.wait(ctx, m, reasonNotSentYet)
	}
}

func errorTypeAttr(err error) slog.Attr { return slog.String(keyErrorType, logerr.Type(err)) }
