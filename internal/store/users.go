package store

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"
)

const (
	// userIDBytes random bytes give a 32-hex-char user id, unguessable and
	// stable across re-pairing.
	userIDBytes = 16
	// userJIDSuffix ends the JID of a phone-number account; the operator looks
	// a user up by E.164 number, which is the JID's user part.
	userJIDSuffix = "@s.whatsapp.net"
	// e164Prefix starts an E.164 number as people type it.
	e164Prefix = "+"
)

// userColumns is the column list scanned by scanUser, in order.
const userColumns = `id, wa_jid, device_jid, created_at, last_seen_at`

// User is a person who linked their WhatsApp account. ID is our own id; it
// keys every per-user row and never changes, while WAJID is the account's JID
// and DeviceJID the linked device's (empty until a device is linked). Both JIDs
// are personal data: never log them.
type User struct {
	ID, WAJID, DeviceJID  string
	CreatedAt, LastSeenAt time.Time
}

type rowScanner interface {
	Scan(dest ...any) error
}

func scanUser(row rowScanner) (User, error) {
	var (
		u                 User
		device            sql.NullString
		created, lastSeen int64
	)
	if err := row.Scan(&u.ID, &u.WAJID, &device, &created, &lastSeen); err != nil {
		return User{}, err
	}

	u.DeviceJID = device.String
	u.CreatedAt = time.Unix(created, 0)
	u.LastSeenAt = time.Unix(lastSeen, 0)

	return u, nil
}

func newUserID() (string, error) {
	b := make([]byte, userIDBytes)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("store: read user id: %w", err)
	}

	return hex.EncodeToString(b), nil
}

// UpsertUser creates the user for a WhatsApp account JID, or finds it if it
// exists, keeping our user id. Both cases mark the user as seen now.
func (s *Store) UpsertUser(ctx context.Context, waJID string) (User, error) {
	waJID = strings.TrimSpace(waJID)
	if waJID == "" {
		return User{}, errors.New("store: empty whatsapp jid")
	}

	id, err := newUserID()
	if err != nil {
		return User{}, err
	}

	now := s.now().Unix()

	u, err := scanUser(s.db.QueryRowContext(ctx, `
		INSERT INTO users (id, wa_jid, created_at, last_seen_at)
		VALUES (?, ?, ?, ?)
		ON CONFLICT (wa_jid) DO UPDATE SET last_seen_at = excluded.last_seen_at
		RETURNING `+userColumns,
		id, waJID, now, now))
	if err != nil {
		return User{}, fmt.Errorf("store: upsert user: %w", err)
	}

	s.rememberUser(u)

	return u, nil
}

// SetDevice records the linked device JID of a user and returns the one it
// replaces ("" when none was linked). It returns ErrNotFound for an unknown id.
func (s *Store) SetDevice(ctx context.Context, userID, deviceJID string) (previous string, err error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return "", fmt.Errorf("store: set device: begin: %w", err)
	}
	defer func() {
		if err != nil {
			err = errors.Join(err, tx.Rollback())
		}
	}()

	var prev sql.NullString

	err = tx.QueryRowContext(ctx, `SELECT device_jid FROM users WHERE id = ?`, userID).Scan(&prev)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrNotFound
	}

	if err != nil {
		return "", fmt.Errorf("store: set device: %w", err)
	}

	if _, err := tx.ExecContext(ctx, `UPDATE users SET device_jid = ? WHERE id = ?`, deviceJID, userID); err != nil {
		return "", fmt.Errorf("store: set device: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return "", fmt.Errorf("store: set device: commit: %w", err)
	}

	return prev.String, nil
}

// CompareAndSetDevice stores device for the user only while its linked
// device is still expected ("" for none), atomically: a device stored
// meanwhile by another path is kept. It reports whether it wrote, and
// returns ErrNotFound for an unknown id.
func (s *Store) CompareAndSetDevice(ctx context.Context, userID, expected, device string) (bool, error) {
	res, err := s.db.ExecContext(ctx,
		`UPDATE users SET device_jid = ? WHERE id = ? AND coalesce(device_jid, '') = ?`, device, userID, expected)
	if err != nil {
		return false, fmt.Errorf("store: compare and set device: %w", err)
	}

	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("store: compare and set device: count: %w", err)
	}

	if n == 1 {
		return true, nil
	}

	if _, err := s.Device(ctx, userID); err != nil {
		return false, err
	}

	return false, nil
}

// Device returns the linked device JID of a user, "" when none is linked, and
// ErrNotFound for an unknown id.
func (s *Store) Device(ctx context.Context, userID string) (string, error) {
	var device sql.NullString

	err := s.db.QueryRowContext(ctx, `SELECT device_jid FROM users WHERE id = ?`, userID).Scan(&device)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrNotFound
	}

	if err != nil {
		return "", fmt.Errorf("store: device: %w", err)
	}

	return device.String, nil
}

// AccountJID returns the WhatsApp account JID the user paired, by our user id
// only, and ErrNotFound for an unknown id. The JID is personal data: never log
// it.
func (s *Store) AccountJID(ctx context.Context, userID string) (string, error) {
	var waJID string

	err := s.db.QueryRowContext(ctx, `SELECT wa_jid FROM users WHERE id = ?`, userID).Scan(&waJID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrNotFound
	}

	if err != nil {
		return "", fmt.Errorf("store: account jid: %w", err)
	}

	return waJID, nil
}

// UserByJIDOrID finds a user by exact user id, else by account JID: q may be
// the JID itself or an E.164 number, with or without its leading plus.
func (s *Store) UserByJIDOrID(ctx context.Context, q string) (User, error) {
	q = strings.TrimSpace(q)
	if q == "" {
		return User{}, ErrNotFound
	}

	jid := q
	if !strings.Contains(q, "@") {
		jid = strings.TrimPrefix(q, e164Prefix) + userJIDSuffix
	}

	u, err := scanUser(s.db.QueryRowContext(ctx,
		`SELECT `+userColumns+` FROM users WHERE id = ? OR wa_jid = ?`, q, jid))
	if errors.Is(err, sql.ErrNoRows) {
		return User{}, ErrNotFound
	}

	if err != nil {
		return User{}, fmt.Errorf("store: user by jid or id: %w", err)
	}

	return u, nil
}

func collectUsers(rows *sql.Rows) (users []User, err error) {
	defer func() { err = errors.Join(err, rows.Close()) }()

	for rows.Next() {
		u, err := scanUser(rows)
		if err != nil {
			return nil, err
		}

		users = append(users, u)
	}

	return users, rows.Err()
}

// TouchUser records that the user was active now. It only updates memory:
// FlushTouches writes the accumulated times to the database, so a tool call
// costs no database write. It never fails; the error result keeps the
// signature the tools package depends on.
func (s *Store) TouchUser(_ context.Context, id string) error {
	now := s.now()
	s.touchMu.Lock()
	defer s.touchMu.Unlock()

	if last, ok := s.pendingTouches[id]; !ok || now.After(last) {
		s.pendingTouches[id] = now
	}

	return nil
}

// FlushTouches writes the pending activity times to users.last_seen_at in one
// transaction, so any number of users costs one commit. It does nothing, and
// touches no database file, when nothing is pending. A user's last_seen_at
// never moves backwards. On failure the times stay pending for the next call.
// A crash loses at most the activity since the last successful flush, which
// the day-scale inactivity purge cannot notice.
func (s *Store) FlushTouches(ctx context.Context) (err error) {
	batch := s.takePendingTouches()
	if len(batch) == 0 {
		return nil
	}
	defer func() {
		if err != nil {
			s.restoreTouches(batch)
		}
	}()

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("store: flush touches: begin: %w", err)
	}

	defer func() {
		if err != nil {
			err = errors.Join(err, tx.Rollback())
		}
	}()

	for id, seen := range batch {
		// max() keeps a newer value written meanwhile (UpsertUser on a reconnect).
		if _, err := tx.ExecContext(ctx,
			`UPDATE users SET last_seen_at = max(last_seen_at, ?) WHERE id = ?`, seen.Unix(), id); err != nil {
			return fmt.Errorf("store: flush touches: %w", err)
		}
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("store: flush touches: commit: %w", err)
	}

	return nil
}

// takePendingTouches hands the pending times to the caller and starts a new
// empty set. It returns nil when nothing is pending.
func (s *Store) takePendingTouches() map[string]time.Time {
	s.touchMu.Lock()
	defer s.touchMu.Unlock()

	if len(s.pendingTouches) == 0 {
		return nil
	}

	batch := s.pendingTouches
	s.pendingTouches = make(map[string]time.Time)

	return batch
}

// restoreTouches puts back the times of a failed flush, keeping any newer one
// recorded since.
func (s *Store) restoreTouches(batch map[string]time.Time) {
	s.touchMu.Lock()
	defer s.touchMu.Unlock()

	for id, seen := range batch {
		if cur, ok := s.pendingTouches[id]; !ok || seen.After(cur) {
			s.pendingTouches[id] = seen
		}
	}
}

// touchedSince reports whether the user has activity, not yet flushed, at or
// after cutoff.
func (s *Store) touchedSince(id string, cutoff time.Time) bool {
	s.touchMu.Lock()
	defer s.touchMu.Unlock()

	seen, ok := s.pendingTouches[id]

	return ok && !seen.Before(cutoff)
}

// forgetTouch drops the pending activity of a deleted user.
func (s *Store) forgetTouch(id string) {
	s.touchMu.Lock()
	delete(s.pendingTouches, id)
	s.touchMu.Unlock()
}

// deleteUserChildren removes every row of the app's tables owned by a user,
// run before the user row itself so the foreign keys never see an orphan. The
// shared authorization server's rows go through its DeleteUserRows
// (deleteChildRows).
var deleteUserChildren = []string{
	`DELETE FROM chat_anchors WHERE user_id = ?`,
	`DELETE FROM group_names WHERE user_id = ?`,
	`DELETE FROM group_members WHERE user_id = ?`,
	`DELETE FROM user_clients WHERE user_id = ?`,
	`DELETE FROM scheduled_messages WHERE user_id = ?`,
}

// DeleteUser removes a user with every token the
// authorization server issued them, in one transaction. It returns the user's
// linked device JID ("" when none), so the caller can delete the whatsmeow
// device after the commit (DeleteDevice): that store has its own connection and
// cannot join this transaction. It returns ErrNotFound for an unknown id.
func (s *Store) DeleteUser(ctx context.Context, userID string) (deviceJID string, err error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return "", fmt.Errorf("store: delete user: begin: %w", err)
	}
	defer func() {
		if err != nil {
			deviceJID = ""
			err = errors.Join(err, tx.Rollback())
		}
	}()

	var device sql.NullString

	err = tx.QueryRowContext(ctx, `SELECT device_jid FROM users WHERE id = ?`, userID).Scan(&device)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrNotFound
	}

	if err != nil {
		return "", fmt.Errorf("store: delete user: %w", err)
	}

	if err := s.deleteChildRows(ctx, tx, userID); err != nil {
		return "", err
	}

	if _, err := tx.ExecContext(ctx, `DELETE FROM users WHERE id = ?`, userID); err != nil {
		return "", fmt.Errorf("store: delete user: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return "", fmt.Errorf("store: delete user: commit: %w", err)
	}

	s.forgetTouch(userID)
	s.retireUser(userID)

	return device.String, nil
}

// DeleteUserIfInactive deletes the user like DeleteUser, but only while they
// are still last seen strictly before cutoff, and reports whether it did, with
// the deleted user's device JID (empty when nothing was deleted or none was
// linked). The inactivity purge lists users, then deletes: a user who
// reconnected in between (new last_seen_at) must keep their account. The check
// and the delete run in one immediate transaction.
func (s *Store) DeleteUserIfInactive(ctx context.Context, userID string, cutoff time.Time) (deleted bool, deviceJID string, err error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, "", fmt.Errorf("store: delete inactive user: begin: %w", err)
	}
	defer func() {
		if err != nil || !deleted {
			err = errors.Join(err, tx.Rollback())
		}
	}()

	var (
		lastSeen int64
		device   sql.NullString
	)

	err = tx.QueryRowContext(ctx, `SELECT last_seen_at, device_jid FROM users WHERE id = ?`, userID).Scan(&lastSeen, &device)
	if errors.Is(err, sql.ErrNoRows) {
		return false, "", nil
	}

	if err != nil {
		return false, "", fmt.Errorf("store: delete inactive user: %w", err)
	}
	// Activity still waiting in memory for FlushTouches counts as seen: the
	// purge must not delete a user who called a tool in the last minute.
	if lastSeen >= cutoff.Unix() || s.touchedSince(userID, cutoff) {
		return false, "", nil
	}

	if err := s.deleteChildRows(ctx, tx, userID); err != nil {
		return false, "", err
	}

	if _, err := tx.ExecContext(ctx, `DELETE FROM users WHERE id = ?`, userID); err != nil {
		return false, "", fmt.Errorf("store: delete inactive user: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return false, "", fmt.Errorf("store: delete inactive user: commit: %w", err)
	}

	s.forgetTouch(userID)
	s.retireUser(userID)

	return true, device.String, nil
}

// deleteChildRows removes every row owned by userID inside tx: the app's
// (deleteUserChildren) and the authorization server's (DeleteUserRows).
func (s *Store) deleteChildRows(ctx context.Context, tx *sql.Tx, userID string) error {
	for _, query := range deleteUserChildren {
		if _, err := tx.ExecContext(ctx, query, userID); err != nil {
			return fmt.Errorf("store: delete user rows: %w", err)
		}
	}

	if err := s.auth.DeleteUserRows(ctx, tx, userID); err != nil {
		return fmt.Errorf("store: %w", err)
	}

	return nil
}

// InactiveUsers lists users last seen strictly before the cutoff.
func (s *Store) InactiveUsers(ctx context.Context, before time.Time) ([]User, error) {
	rows, err := s.db.QueryContext(ctx,
		// Literal column list (same order as userColumns): no string concatenation in SQL.
		`SELECT id, wa_jid, device_jid, created_at, last_seen_at FROM users WHERE last_seen_at < ? ORDER BY last_seen_at`, before.Unix())
	if err != nil {
		return nil, fmt.Errorf("store: inactive users: %w", err)
	}

	users, err := collectUsers(rows)
	if err != nil {
		return nil, fmt.Errorf("store: inactive users: %w", err)
	}

	return users, nil
}

const (
	// ScopeRead lets the assistant read chats, contacts and groups.
	ScopeRead = "read"
	// ScopeWrite lets the assistant send messages. The server's read-only
	// mode and allowlist still apply on top of it.
	ScopeWrite = "write"
	// scopeSeparator splits the stored scopes, as in an OAuth scope string.
	scopeSeparator = " "
)

// ErrUnknownScope refuses a scope other than ScopeRead and ScopeWrite.
var ErrUnknownScope = errors.New("store: unknown scope")

// ErrEmptyClient refuses to store scopes for no client: every token the
// server issues names its client.
var ErrEmptyClient = errors.New("store: empty client id")

// SetScopes records what the user allowed the MCP client clientID, replacing
// that client's earlier choice and no other client's. Each scope must be
// ScopeRead or ScopeWrite; duplicates collapse and the order is fixed. An
// empty list allows nothing. It returns ErrNotFound for an unknown user id,
// ErrUnknownScope for any other scope and ErrEmptyClient for no client id.
func (s *Store) SetScopes(ctx context.Context, userID, clientID string, scopes []string) error {
	if clientID == "" {
		return ErrEmptyClient
	}

	var read, write bool

	for _, sc := range scopes {
		switch sc {
		case ScopeRead:
			read = true
		case ScopeWrite:
			write = true
		default:
			return ErrUnknownScope
		}
	}

	var kept []string
	if read {
		kept = append(kept, ScopeRead)
	}

	if write {
		kept = append(kept, ScopeWrite)
	}

	// The SELECT yields no row for an unknown user, so nothing is inserted and
	// no row is affected: that is how an unknown user id is told apart.
	now := s.now().Unix()

	res, err := s.db.ExecContext(ctx, `
		INSERT INTO user_clients (user_id, client_id, scopes, created_at, updated_at)
		SELECT id, ?, ?, ?, ? FROM users WHERE id = ?
		ON CONFLICT (user_id, client_id) DO UPDATE SET scopes = excluded.scopes, updated_at = excluded.updated_at`,
		clientID, strings.Join(kept, scopeSeparator), now, now, userID)
	if err != nil {
		return fmt.Errorf("store: set scopes: %w", err)
	}

	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("store: set scopes: %w", err)
	}

	if n == 0 {
		return ErrNotFound
	}

	return nil
}

// Scopes returns what the user allowed the client (see SetScopes): nil for a
// client with no saved choice. It returns ErrNotFound for an unknown user id.
func (s *Store) Scopes(ctx context.Context, userID, clientID string) ([]string, error) {
	var raw string

	err := s.db.QueryRowContext(ctx, `
		SELECT coalesce(c.scopes, '') FROM users u
		LEFT JOIN user_clients c ON c.user_id = u.id AND c.client_id = ?
		WHERE u.id = ?`, clientID, userID).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}

	if err != nil {
		return nil, fmt.Errorf("store: scopes: %w", err)
	}

	return strings.Fields(raw), nil
}

// DeleteClientScopes removes what the user allowed the client. Deleting
// nothing is not an error.
func (s *Store) DeleteClientScopes(ctx context.Context, userID, clientID string) error {
	if _, err := s.db.ExecContext(ctx,
		`DELETE FROM user_clients WHERE user_id = ? AND client_id = ?`, userID, clientID); err != nil {
		return fmt.Errorf("store: delete client scopes: %w", err)
	}

	return s.DeleteClientScheduled(ctx, userID, clientID)
}

// DeleteUserIfAbandoned deletes the user like DeleteUser, but only while no
// client other than exceptClientID keeps them linked, and reports whether it
// did, with the deleted user's device JID (empty when nothing was deleted or
// none was linked). Another client keeps the user linked while it holds a live
// token, or paired less than grace ago and has not exchanged its code yet:
// the grace stops the end of the last client from unlinking a phone another
// client has just paired. The check and the delete run in one immediate
// transaction, so a client that pairs in between is never wiped.
func (s *Store) DeleteUserIfAbandoned(ctx context.Context, userID, exceptClientID string, grace time.Duration) (deleted bool, deviceJID string, err error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, "", fmt.Errorf("store: delete abandoned user: begin: %w", err)
	}
	defer func() {
		if err != nil || !deleted {
			err = errors.Join(err, tx.Rollback())
		}
	}()

	var device sql.NullString

	err = tx.QueryRowContext(ctx, `SELECT device_jid FROM users WHERE id = ?`, userID).Scan(&device)
	if errors.Is(err, sql.ErrNoRows) {
		return false, "", nil
	}

	if err != nil {
		return false, "", fmt.Errorf("store: delete abandoned user: %w", err)
	}

	live, err := s.auth.HoldsLiveTokenTx(ctx, tx, userID, exceptClientID)
	if err != nil {
		return false, "", fmt.Errorf("store: delete abandoned user: %w", err)
	}

	if live {
		return false, "", nil
	}

	var pairing bool

	err = tx.QueryRowContext(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM user_clients WHERE user_id = ? AND client_id <> ? AND updated_at > ?)`,
		userID, exceptClientID, s.now().Add(-grace).Unix()).Scan(&pairing)
	if err != nil {
		return false, "", fmt.Errorf("store: delete abandoned user: %w", err)
	}

	if pairing {
		return false, "", nil
	}

	if err := s.deleteChildRows(ctx, tx, userID); err != nil {
		return false, "", err
	}

	if _, err := tx.ExecContext(ctx, `DELETE FROM users WHERE id = ?`, userID); err != nil {
		return false, "", fmt.Errorf("store: delete abandoned user: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return false, "", fmt.Errorf("store: delete abandoned user: commit: %w", err)
	}

	s.forgetTouch(userID)
	s.retireUser(userID)

	return true, device.String, nil
}

// ErrTokensNotRevoked is wrapped by EndOtherClients when the other clients'
// scope rows are gone but a token revoke failed: every scoped tool refuses
// those clients, yet they may still hold tokens.
var ErrTokensNotRevoked = errors.New("store: tokens of other clients not revoked")

// EndOtherClients ends every MCP client of userID except exceptClientID, as if
// the owner had removed each grant: its scope row goes and its tokens are
// revoked (mcpauth's RevokeUserClient). It reports how many clients it ended.
// The clients are those with a scope row and those holding a live token
// without one.
//
// The scope rows go first, in one statement: the registry refuses a client
// with no scope row, so the clients are cut off even if a revoke then fails.
// A failed delete returns its error with the tokens untouched. A failed
// revoke does not stop the others and is returned wrapping ErrTokensNotRevoked.
// Running it again finishes what failed; ending nothing is not an error. No
// transaction is held across the calls into mcpauth, which shares the single
// connection.
func (s *Store) EndOtherClients(ctx context.Context, userID, exceptClientID string) (int, error) {
	ids, err := s.otherClientIDs(ctx, userID, exceptClientID)
	if err != nil {
		return 0, err
	}

	if _, err := s.db.ExecContext(ctx,
		`DELETE FROM user_clients WHERE user_id = ? AND client_id <> ?`, userID, exceptClientID); err != nil {
		return 0, fmt.Errorf("store: end other clients: %w", err)
	}

	if _, err := s.db.ExecContext(ctx,
		`DELETE FROM scheduled_messages WHERE user_id = ? AND client_id <> ?`, userID, exceptClientID); err != nil {
		return 0, fmt.Errorf("store: end other clients: scheduled messages: %w", err)
	}

	var failed error

	for _, id := range ids {
		if err := s.auth.RevokeUserClient(ctx, userID, id); err != nil {
			failed = errors.Join(failed, err)
		}
	}

	if failed != nil {
		return len(ids), fmt.Errorf("%w: %w", ErrTokensNotRevoked, failed)
	}

	return len(ids), nil
}

// otherClientIDs lists, sorted and without duplicates, the clients of userID
// other than exceptClientID that have a scope row or a live token.
func (s *Store) otherClientIDs(ctx context.Context, userID, exceptClientID string) ([]string, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT client_id FROM user_clients WHERE user_id = ? AND client_id <> ?`, userID, exceptClientID)
	if err != nil {
		return nil, fmt.Errorf("store: other clients: %w", err)
	}

	defer func() { _ = rows.Close() }()

	seen := map[string]struct{}{}

	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("store: other clients: scan: %w", err)
		}

		seen[id] = struct{}{}
	}

	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: other clients: %w", err)
	}

	// The rows are closed before the call into mcpauth: one connection.
	if err := rows.Close(); err != nil {
		return nil, fmt.Errorf("store: other clients: close: %w", err)
	}

	live, err := s.auth.UserClients(ctx, userID)
	if err != nil {
		return nil, fmt.Errorf("store: other clients: %w", err)
	}

	for _, c := range live {
		if c.ID != exceptClientID {
			seen[c.ID] = struct{}{}
		}
	}

	return slices.Sorted(maps.Keys(seen)), nil
}
