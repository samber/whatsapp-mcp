package store

import (
	"cmp"
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
)

const (
	// scheduledTable and scheduledTextColumn name the sealed column: the
	// keyring binds each ciphertext to them, so a blob copied into another
	// column does not open.
	scheduledTable      = "scheduled_messages"
	scheduledTextColumn = "text"

	// scheduledIDPrefix starts every id, so an assistant never mistakes it for
	// a chat or a message id.
	scheduledIDPrefix = "sm_"
	// scheduledIDBytes random bytes give 128 bits: the ids are not guessable
	// across users, though every call also filters on the user.
	scheduledIDBytes = 16

	// ScheduledPending is the state of a message waiting for its time.
	ScheduledPending = "pending"
	// ScheduledSending is the state of a message the sender claimed: its
	// outcome is unknown until the row is deleted.
	ScheduledSending = "sending"
)

var (
	// ErrScheduledLimit means the user already has the most scheduled messages
	// allowed.
	ErrScheduledLimit = errors.New("store: scheduled messages: too many for this user")
	// ErrScheduledDuplicate means a message with this ref is already scheduled;
	// the existing one is returned with it.
	ErrScheduledDuplicate = errors.New("store: scheduled messages: ref already used")

	errScheduledFields = errors.New("store: scheduled message: missing id, user, chat, text or time")
)

// ScheduledMessage is one message waiting for its time. ChatJID and Text are
// personal data: never log them.
type ScheduledMessage struct {
	ID       string
	UserID   string
	ClientID string
	ChatJID  string
	Text     string
	// Ref is the caller's idempotency key, empty when none.
	Ref       string
	SendAt    time.Time
	CreatedAt time.Time
	// Unreadable is set, with an empty Text, on a claimed message whose sealed
	// text does not open (a key no longer in the keyring): the sender deletes
	// it. Listings leave such rows out.
	Unreadable bool
}

// String hides the personal data of the message.
func (ScheduledMessage) String() string { return "ScheduledMessage{[redacted]}" }

// GoString hides the personal data of the message.
func (m ScheduledMessage) GoString() string { return m.String() }

// complete reports whether m holds every field a stored message needs. The
// client id and the ref may be empty.
func (m ScheduledMessage) complete() bool {
	return m.ID != "" && m.UserID != "" && m.ChatJID != "" && m.Text != "" && !m.SendAt.IsZero()
}

// NewScheduledID returns a fresh message id.
func NewScheduledID() (string, error) {
	b := make([]byte, scheduledIDBytes)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("store: scheduled id: %w", err)
	}

	return scheduledIDPrefix + hex.EncodeToString(b), nil
}

// AddScheduled stores m (its ID, UserID, ClientID, ChatJID, Text and SendAt
// set) sealed, unless the user already holds maxPerUser messages
// (ErrScheduledLimit) or m.Ref is in use (ErrScheduledDuplicate, with the
// existing message). The count and the insert run in one immediate
// transaction, so two calls cannot pass the cap together.
func (s *Store) AddScheduled(ctx context.Context, m ScheduledMessage, maxPerUser int) (existing ScheduledMessage, err error) {
	if !m.complete() {
		return ScheduledMessage{}, errScheduledFields
	}

	sealed, err := s.kr.EncryptBlob([]byte(m.Text), scheduledTable, scheduledTextColumn)
	if err != nil {
		return ScheduledMessage{}, fmt.Errorf("store: seal scheduled message: %w", err)
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return ScheduledMessage{}, fmt.Errorf("store: add scheduled: begin: %w", err)
	}

	defer func() {
		if err != nil {
			err = errors.Join(err, tx.Rollback())
		}
	}()

	if m.Ref != "" {
		found, ok, ferr := s.scheduledByRef(ctx, tx, m.UserID, m.Ref)
		if ferr != nil {
			return ScheduledMessage{}, ferr
		}

		if ok {
			return found, ErrScheduledDuplicate
		}
	}

	if err = s.insertScheduled(ctx, tx, m, sealed, maxPerUser); err != nil {
		return ScheduledMessage{}, err
	}

	if err = tx.Commit(); err != nil {
		return ScheduledMessage{}, fmt.Errorf("store: add scheduled: commit: %w", err)
	}

	return ScheduledMessage{}, nil
}

// insertScheduled enforces the cap of maxPerUser waiting messages and stores m
// with its sealed text, in the caller's transaction.
func (s *Store) insertScheduled(ctx context.Context, tx *sql.Tx, m ScheduledMessage, sealed []byte, maxPerUser int) error {
	var n int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM scheduled_messages WHERE user_id = ?`, m.UserID).Scan(&n); err != nil {
		return fmt.Errorf("store: add scheduled: count: %w", err)
	}

	if n >= maxPerUser {
		return ErrScheduledLimit
	}

	if _, err := tx.ExecContext(ctx,
		`INSERT INTO scheduled_messages (id, user_id, client_id, chat_jid, text, ref, send_at, created_at, state)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		m.ID, m.UserID, m.ClientID, m.ChatJID, sealed, m.Ref, m.SendAt.Unix(), s.now().Unix(), ScheduledPending); err != nil {
		return fmt.Errorf("store: add scheduled: insert: %w", err)
	}

	return nil
}

// scheduledByRef reads the message of userID holding ref, without its text.
func (s *Store) scheduledByRef(ctx context.Context, tx *sql.Tx, userID, ref string) (ScheduledMessage, bool, error) {
	var (
		m          ScheduledMessage
		sendAt, at int64
	)

	err := tx.QueryRowContext(ctx,
		`SELECT id, client_id, chat_jid, send_at, created_at FROM scheduled_messages WHERE user_id = ? AND ref = ?`,
		userID, ref).Scan(&m.ID, &m.ClientID, &m.ChatJID, &sendAt, &at)
	if errors.Is(err, sql.ErrNoRows) {
		return ScheduledMessage{}, false, nil
	}

	if err != nil {
		return ScheduledMessage{}, false, fmt.Errorf("store: scheduled by ref: %w", err)
	}

	m.UserID, m.Ref, m.SendAt, m.CreatedAt = userID, ref, time.Unix(sendAt, 0).UTC(), time.Unix(at, 0).UTC()

	return m, true, nil
}

// ListScheduled returns the user's scheduled messages, soonest first, with
// their text.
func (s *Store) ListScheduled(ctx context.Context, userID string) ([]ScheduledMessage, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT `+scheduledColumns+` FROM scheduled_messages WHERE user_id = ? ORDER BY send_at, id`, userID)
	if err != nil {
		return nil, fmt.Errorf("store: list scheduled: %w", err)
	}

	return s.collectScheduled(rows, false)
}

// CountScheduled counts the scheduled messages of all users (the census gauge).
func (s *Store) CountScheduled(ctx context.Context) (int, error) {
	var n int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM scheduled_messages`).Scan(&n); err != nil {
		return 0, fmt.Errorf("store: count scheduled: %w", err)
	}

	return n, nil
}

// CancelScheduled deletes the pending messages of userID named by ids and
// returns the ids it deleted. A message the sender already claimed (sending) is
// not deleted: it is on its way. Unknown ids, other users' ids and sent
// messages are simply absent from the result.
func (s *Store) CancelScheduled(ctx context.Context, userID string, ids []string) ([]string, error) {
	var cancelled []string

	for _, id := range ids {
		res, err := s.db.ExecContext(ctx,
			`DELETE FROM scheduled_messages WHERE user_id = ? AND id = ? AND state = ?`, userID, id, ScheduledPending)
		if err != nil {
			return cancelled, fmt.Errorf("store: cancel scheduled: %w", err)
		}

		if n, err := res.RowsAffected(); err == nil && n > 0 {
			cancelled = append(cancelled, id)
		}
	}

	return cancelled, nil
}

// ClaimDueScheduled marks up to limit pending messages due at now as sending
// and returns them with their text, oldest first. The claim is one statement,
// so two senders cannot claim the same row.
func (s *Store) ClaimDueScheduled(ctx context.Context, now time.Time, limit int) ([]ScheduledMessage, error) {
	rows, err := s.db.QueryContext(ctx,
		`UPDATE scheduled_messages SET state = ? WHERE id IN (
		     SELECT id FROM scheduled_messages WHERE state = ? AND send_at <= ? ORDER BY send_at, id LIMIT ?)
		 RETURNING `+scheduledColumns,
		ScheduledSending, ScheduledPending, now.Unix(), limit)
	if err != nil {
		return nil, fmt.Errorf("store: claim scheduled: %w", err)
	}

	claimed, err := s.collectScheduled(rows, true)
	if err != nil {
		return nil, err
	}

	slices.SortFunc(claimed, func(a, b ScheduledMessage) int {
		return cmp.Or(a.SendAt.Compare(b.SendAt), strings.Compare(a.ID, b.ID))
	})

	return claimed, nil
}

// ReleaseScheduled puts a claimed message back to pending, for a failure that
// a later try can fix. It reports whether the row was still there: a message
// deleted meanwhile (user gone, client ended) stays deleted.
func (s *Store) ReleaseScheduled(ctx context.Context, id string) (bool, error) {
	res, err := s.db.ExecContext(ctx,
		`UPDATE scheduled_messages SET state = ? WHERE id = ? AND state = ?`, ScheduledPending, id, ScheduledSending)
	if err != nil {
		return false, fmt.Errorf("store: release scheduled: %w", err)
	}

	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("store: release scheduled: %w", err)
	}

	return n > 0, nil
}

// FinishScheduled deletes a message the sender is done with, whatever the
// outcome: its text must not outlive the attempt.
func (s *Store) FinishScheduled(ctx context.Context, id string) error {
	if _, err := s.db.ExecContext(ctx, `DELETE FROM scheduled_messages WHERE id = ?`, id); err != nil {
		return fmt.Errorf("store: finish scheduled: %w", err)
	}

	return nil
}

// DeleteClientScheduled deletes the messages one client scheduled: they go
// with the client's access.
func (s *Store) DeleteClientScheduled(ctx context.Context, userID, clientID string) error {
	if _, err := s.db.ExecContext(ctx,
		`DELETE FROM scheduled_messages WHERE user_id = ? AND client_id = ?`, userID, clientID); err != nil {
		return fmt.Errorf("store: delete client scheduled: %w", err)
	}

	return nil
}

// DiscardInterruptedScheduled deletes the messages left in the sending state
// by a process that stopped mid-send and returns how many. Whether WhatsApp got
// them is unknown, so they are never sent again. Run once at start, before the
// sender.
func (s *Store) DiscardInterruptedScheduled(ctx context.Context) (int, error) {
	res, err := s.db.ExecContext(ctx, `DELETE FROM scheduled_messages WHERE state = ?`, ScheduledSending)
	if err != nil {
		return 0, fmt.Errorf("store: discard interrupted scheduled: %w", err)
	}

	n, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("store: discard interrupted scheduled: %w", err)
	}

	return int(n), nil
}

// scheduledColumns is the column list collectScheduled scans, in order.
const scheduledColumns = `id, user_id, client_id, chat_jid, text, ref, send_at, created_at`

// collectScheduled reads and unseals the rows, closing rows. A text that does
// not open is never returned as is: the row comes back Unreadable with no text
// when keepUnreadable, else it is left out.
func (s *Store) collectScheduled(rows *sql.Rows, keepUnreadable bool) (out []ScheduledMessage, err error) {
	defer func() { err = errors.Join(err, rows.Close()) }()

	for rows.Next() {
		var (
			m          ScheduledMessage
			sealed     []byte
			sendAt, at int64
		)

		if err := rows.Scan(&m.ID, &m.UserID, &m.ClientID, &m.ChatJID, &sealed, &m.Ref, &sendAt, &at); err != nil {
			return nil, fmt.Errorf("store: scheduled: scan: %w", err)
		}

		m.SendAt, m.CreatedAt = time.Unix(sendAt, 0).UTC(), time.Unix(at, 0).UTC()

		text, derr := s.kr.DecryptBlob(sealed, scheduledTable, scheduledTextColumn)
		switch {
		case derr == nil:
			m.Text = string(text)
		case keepUnreadable:
			m.Unreadable = true
		default:
			continue
		}

		out = append(out, m)
	}

	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: scheduled: %w", err)
	}

	return out, nil
}
