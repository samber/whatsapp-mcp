package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// MaxWaitlistRows bounds the waitlist table: anyone holding a pairing page
// can submit an email, so the file must not grow without limit.
const MaxWaitlistRows = 100000

// ErrWaitlistFull reports a new email refused because the waitlist holds
// MaxWaitlistRows rows. An email already listed never gets it.
var ErrWaitlistFull = errors.New("store: waitlist full")

// AddWaitlist lists email (already normalized by the caller) with time now. A
// listed email is left as it was and succeeds, so the answer reveals nothing.
// The email is personal data: never log it.
func (s *Store) AddWaitlist(ctx context.Context, email string, now time.Time) (err error) {
	if email == "" {
		return errors.New("store: empty waitlist email")
	}

	// One transaction: the existence check, the count and the insert see the
	// same rows (the pool has one connection, so writers queue).
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("store: add waitlist: begin: %w", err)
	}
	defer func() {
		if err != nil {
			err = errors.Join(err, tx.Rollback())
		}
	}()

	var one int

	err = tx.QueryRowContext(ctx, `SELECT 1 FROM waitlist WHERE email = ?`, email).Scan(&one)
	if err == nil {
		return tx.Commit()
	}

	if !errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("store: add waitlist: %w", err)
	}

	var n int
	if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM waitlist`).Scan(&n); err != nil {
		return fmt.Errorf("store: add waitlist: count: %w", err)
	}

	if n >= s.waitlistCap {
		return ErrWaitlistFull
	}

	if _, err := tx.ExecContext(ctx,
		`INSERT INTO waitlist (email, created_at) VALUES (?, ?) ON CONFLICT (email) DO NOTHING`,
		email, now.Unix()); err != nil {
		return fmt.Errorf("store: add waitlist: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("store: add waitlist: commit: %w", err)
	}

	return nil
}

// PurgeWaitlist deletes the rows created strictly before cutoff and returns
// how many went.
func (s *Store) PurgeWaitlist(ctx context.Context, cutoff time.Time) (int, error) {
	// A literal statement with ? placeholders: no value is concatenated into the SQL.
	// bearer:disable go_gosec_sql_concat_sqli
	res, err := s.db.ExecContext(ctx, `DELETE FROM waitlist WHERE created_at < ?`, cutoff.Unix())
	if err != nil {
		return 0, fmt.Errorf("store: purge waitlist: %w", err)
	}

	n, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("store: purge waitlist: count: %w", err)
	}

	return int(n), nil
}
