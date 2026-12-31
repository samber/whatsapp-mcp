package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"
)

// MaxAnchorsPerUser caps the anchors kept per user. It equals
// msgbuf.MaxChatsPerUser: an anchor exists for the chats the buffer can list.
const MaxAnchorsPerUser = 500

// MaxAnchorClockSkew is how far past the local clock an anchor time may be: the
// phone's clock and ours can differ. Any later time (a milliseconds value, for
// one) is refused, because a bogus future time would beat every correct time
// of that chat forever under the strictly-newer rule.
const MaxAnchorClockSkew = 24 * time.Hour

// Anchor is the newest known message of a chat: the coordinates a history
// request needs. It holds no text, name or media. ChatJID is personal data:
// never log it.
type Anchor struct {
	ChatJID, MsgID string
	FromMe         bool
	// TS is the message time in unix seconds.
	TS int64
}

// Validation messages name the field, never the value: values are JIDs.
var (
	errAnchorChatJID = errors.New("store: anchor: empty chat jid")
	errAnchorMsgID   = errors.New("store: anchor: empty message id")
	errAnchorTime    = errors.New("store: anchor: time must be unix seconds, positive and not far in the future")
)

// Statements. The upsert is one conditional statement, never read-then-write:
// two servers on one file can interleave their transactions, and the guard
// must hold whatever the order. On an equal time the stored row stays: the
// first commit wins, so a retried or duplicated anchor is a no-op write, and
// two writers can never flip a row between two messages of the same second.
const (
	upsertAnchorSQL = `INSERT INTO chat_anchors (user_id, chat_jid, msg_id, from_me, ts, updated_at)
VALUES (?, ?, ?, ?, ?, ?)
ON CONFLICT (user_id, chat_jid) DO UPDATE SET
    msg_id = excluded.msg_id, from_me = excluded.from_me, ts = excluded.ts, updated_at = excluded.updated_at
WHERE excluded.ts > chat_anchors.ts`
	// evictAnchorsSQL keeps the newest MaxAnchorsPerUser rows of a user
	// (ties broken by chat_jid so the outcome is deterministic).
	evictAnchorsSQL = `DELETE FROM chat_anchors WHERE user_id = ? AND chat_jid IN (
    SELECT chat_jid FROM chat_anchors WHERE user_id = ? ORDER BY ts DESC, chat_jid LIMIT -1 OFFSET ?)`
	// listAnchorsSQL and getAnchorSQL select the columns scanAnchor reads, in
	// its order.
	listAnchorsSQL = `SELECT chat_jid, msg_id, from_me, ts FROM chat_anchors WHERE user_id = ? ORDER BY ts DESC, chat_jid`
	getAnchorSQL   = `SELECT chat_jid, msg_id, from_me, ts FROM chat_anchors WHERE user_id = ? AND chat_jid = ?`
)

// Validate reports whether the anchor can be stored at now: a chat id with
// non-blank content, a message id, and a time in (0, now+MaxAnchorClockSkew].
// The store and every in-memory holder of anchors apply this one rule, so a
// holder never keeps what the store would refuse. Errors name the field, never
// the value.
func (a Anchor) Validate(now time.Time) error {
	switch {
	case strings.TrimSpace(a.ChatJID) == "":
		return errAnchorChatJID
	case a.MsgID == "":
		return errAnchorMsgID
	case a.TS <= 0 || a.TS > now.Add(MaxAnchorClockSkew).Unix():
		return errAnchorTime
	}

	return nil
}

// UpsertAnchors is UpsertAnchorsBatch for one user.
func (s *Store) UpsertAnchors(ctx context.Context, userID string, anchors []Anchor) (skipped []Anchor, err error) {
	if len(anchors) == 0 {
		return nil, nil
	}

	res, err := s.UpsertAnchorsBatch(ctx, map[string][]Anchor{userID: anchors})
	if err != nil {
		return nil, err
	}

	return res[userID], nil
}

// UpsertAnchorsBatch writes the anchors of many users in one transaction. A
// row only changes when its time is strictly newer than the stored one; the
// anchors that did not change a row (older or equal) are returned per user.
// An invalid anchor (empty chat id or message id, non-positive time) refuses
// the whole call before anything is written. A user without a row (deleted
// meanwhile) gets nothing written and nothing reported, so a late flush never
// resurrects data. Each written user is then trimmed to MaxAnchorsPerUser,
// oldest first.
func (s *Store) UpsertAnchorsBatch(ctx context.Context, byUser map[string][]Anchor) (skipped map[string][]Anchor, err error) {
	users, err := validatedUsers(byUser, s.now())
	if err != nil || len(users) == 0 {
		return nil, err
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("store: upsert anchors: begin: %w", err)
	}
	defer func() {
		if err != nil {
			skipped = nil
			err = errors.Join(err, tx.Rollback())
		}
	}()

	skipped = make(map[string][]Anchor)
	updatedAt := s.now().Unix()

	for _, id := range users {
		var stale []Anchor

		stale, err = upsertUserAnchors(ctx, tx, id, byUser[id], updatedAt)
		if err != nil {
			return nil, err
		}

		if len(stale) > 0 {
			skipped[id] = stale
		}
	}

	if err = tx.Commit(); err != nil {
		return nil, fmt.Errorf("store: upsert anchors: commit: %w", err)
	}

	return skipped, nil
}

// validatedUsers checks every anchor and returns, sorted, the ids of the users
// that have some: a fixed write order, and no write for an invalid call.
func validatedUsers(byUser map[string][]Anchor, now time.Time) ([]string, error) {
	users := make([]string, 0, len(byUser))

	for id, as := range byUser {
		for _, a := range as {
			if err := a.Validate(now); err != nil {
				return nil, err
			}
		}

		if len(as) > 0 {
			users = append(users, id)
		}
	}

	sort.Strings(users)

	return users, nil
}

// upsertUserAnchors writes one user's anchors inside tx and trims the user to
// MaxAnchorsPerUser. It returns the anchors that changed no row. A user with no
// row writes nothing.
func upsertUserAnchors(ctx context.Context, tx *sql.Tx, userID string, as []Anchor, updatedAt int64) ([]Anchor, error) {
	var exists int
	// The write lock is held since BEGIN (_txlock=immediate), so the user
	// cannot disappear between this check and the writes.
	if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM users WHERE id = ?`, userID).Scan(&exists); err != nil {
		return nil, fmt.Errorf("store: upsert anchors: %w", err)
	}

	if exists == 0 {
		return nil, nil
	}

	var skipped []Anchor

	for _, a := range as {
		res, err := tx.ExecContext(ctx, upsertAnchorSQL, userID, a.ChatJID, a.MsgID, a.FromMe, a.TS, updatedAt)
		if err != nil {
			return nil, fmt.Errorf("store: upsert anchors: %w", err)
		}

		n, err := res.RowsAffected()
		if err != nil {
			return nil, fmt.Errorf("store: upsert anchors: %w", err)
		}

		if n == 0 {
			skipped = append(skipped, a)
		}
	}

	if _, err := tx.ExecContext(ctx, evictAnchorsSQL, userID, userID, MaxAnchorsPerUser); err != nil {
		return nil, fmt.Errorf("store: upsert anchors: trim: %w", err)
	}

	return skipped, nil
}

// Anchors lists a user's anchors, newest first.
func (s *Store) Anchors(ctx context.Context, userID string) (anchors []Anchor, err error) {
	// listAnchorsSQL is a constant statement; the user id is a bound argument.
	// bearer:disable go_gosec_sql_concat_sqli
	rows, err := s.db.QueryContext(ctx,
		listAnchorsSQL, userID)
	if err != nil {
		return nil, fmt.Errorf("store: anchors: %w", err)
	}

	defer func() { err = errors.Join(err, rows.Close()) }()

	for rows.Next() {
		a, scanErr := scanAnchor(rows)
		if scanErr != nil {
			return nil, fmt.Errorf("store: anchors: %w", scanErr)
		}

		anchors = append(anchors, a)
	}

	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: anchors: %w", err)
	}

	return anchors, nil
}

// Anchor returns one chat's anchor of a user; ok is false when there is none.
func (s *Store) Anchor(ctx context.Context, userID, chatJID string) (Anchor, bool, error) {
	a, err := scanAnchor(s.db.QueryRowContext(ctx,
		getAnchorSQL, userID, chatJID))
	if errors.Is(err, sql.ErrNoRows) {
		return Anchor{}, false, nil
	}

	if err != nil {
		return Anchor{}, false, fmt.Errorf("store: anchor: %w", err)
	}

	return a, true, nil
}

// DeleteAnchors removes every anchor of a user.
func (s *Store) DeleteAnchors(ctx context.Context, userID string) error {
	// A literal statement with ? placeholders: no value is concatenated into the SQL.
	// bearer:disable go_gosec_sql_concat_sqli
	if _, err := s.db.ExecContext(ctx, `DELETE FROM chat_anchors WHERE user_id = ?`, userID); err != nil {
		return fmt.Errorf("store: delete anchors: %w", err)
	}

	return nil
}

// CountAnchors counts the stored anchors of all users (the anchors_stored gauge).
func (s *Store) CountAnchors(ctx context.Context) (int, error) {
	var n int
	if err := s.db.QueryRowContext(ctx, `SELECT count(*) FROM chat_anchors`).Scan(&n); err != nil {
		return 0, fmt.Errorf("store: count anchors: %w", err)
	}

	return n, nil
}

func scanAnchor(row rowScanner) (Anchor, error) {
	var a Anchor

	err := row.Scan(&a.ChatJID, &a.MsgID, &a.FromMe, &a.TS)

	return a, err
}
