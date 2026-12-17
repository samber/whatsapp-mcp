package mcpauth

import (
	"context"
	"database/sql"
	"fmt"
	"time"
)

// UserClient is an MCP client holding a live token of one user, as an app's
// dashboard lists it.
type UserClient struct {
	// ID is the client id: a CIMD document URL or a DCR id.
	ID string
	// Name is the client's self-chosen name under the consent page's display
	// rules; empty when the client row is gone or nothing visible is left.
	Name string
	// FirstUsed and LastUsed are the earliest and latest creation of the
	// user's live tokens of the client.
	FirstUsed, LastUsed time.Time
}

// UserClients lists the clients holding a live access or refresh token of
// userID, oldest first use first, ties by id. A token is live while active
// and expiring at or after the store clock, as fosite and DeleteExpired read
// it. The list is empty, never nil, when the user holds no live token.
func (s *Store) UserClients(ctx context.Context, userID string) ([]UserClient, error) {
	// Named conn, not db: bearer's go_gosec_sql_concat_sqli reads the bind
	// values of a QueryContext on a receiver named like a database as query
	// text, and userID comes from a parameter.
	conn, err := s.outsideTx(ctx)
	if err != nil {
		return nil, err
	}

	// The client row may be gone (a CIMD document dropped from the cache)
	// while its tokens live: the LEFT JOIN keeps the client, unnamed.
	rows, err := conn.QueryContext(ctx, `
		SELECT t.client_id, coalesce(c.name, ''), min(t.created_at), max(t.created_at)
		FROM auth_tokens t LEFT JOIN auth_clients c ON c.id = t.client_id
		WHERE t.user_id = ? AND t.kind IN (?, ?) AND t.active = 1 AND t.expires_at >= ?
		GROUP BY t.client_id
		ORDER BY min(t.created_at), t.client_id`,
		userID, kindAccess, kindRefresh, s.now().Unix())
	if err != nil {
		return nil, fmt.Errorf("mcpauth: user clients: %w", err)
	}

	defer func() { _ = rows.Close() }()

	out := []UserClient{}

	for rows.Next() {
		var (
			c           UserClient
			name        string
			first, last int64
		)

		if err := rows.Scan(&c.ID, &name, &first, &last); err != nil {
			return nil, fmt.Errorf("mcpauth: user clients: scan: %w", err)
		}

		c.Name = displayClientName(name)
		c.FirstUsed, c.LastUsed = time.Unix(first, 0), time.Unix(last, 0)
		out = append(out, c)
	}

	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("mcpauth: user clients: %w", err)
	}

	return out, nil
}

// HoldsLiveTokenTx reports, inside the caller's transaction, whether userID
// holds a live access or refresh token of a client other than exceptClientID,
// read as UserClients reads them. An app runs it before it deletes a user, in
// the transaction that deletes them, so a client that signs in between the
// check and the delete is never wiped.
func (s *Store) HoldsLiveTokenTx(ctx context.Context, tx *sql.Tx, userID, exceptClientID string) (bool, error) {
	var live bool

	err := tx.QueryRowContext(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM auth_tokens
			WHERE user_id = ? AND client_id <> ? AND kind IN (?, ?) AND active = 1 AND expires_at >= ?)`,
		userID, exceptClientID, kindAccess, kindRefresh, s.now().Unix()).Scan(&live)
	if err != nil {
		return false, fmt.Errorf("mcpauth: live token check: %w", err)
	}

	return live, nil
}

// RevokeUserClient deletes every token row binding userID to clientID, codes
// included, and nothing of another user. Deleting nothing is not an error, so
// the call is idempotent and tells nothing about other users. The client row
// stays: other users may hold tokens of it.
func (s *Store) RevokeUserClient(ctx context.Context, userID, clientID string) error {
	// Named conn, not db: bearer's go_gosec_sql_concat_sqli reads the bind
	// values of an ExecContext on a receiver named like a database as query
	// text, and both ids come from parameters.
	conn, err := s.outsideTx(ctx)
	if err != nil {
		return err
	}

	if _, err := conn.ExecContext(ctx,
		`DELETE FROM auth_tokens WHERE user_id = ? AND client_id = ?`, userID, clientID); err != nil {
		return fmt.Errorf("mcpauth: revoke user client: %w", err)
	}

	return nil
}
