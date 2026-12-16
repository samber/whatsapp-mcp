package store

import (
	"context"
	"errors"
	"testing"
	"time"
)

// waitlistCount returns the number of waitlist rows.
func waitlistCount(t *testing.T, s *Store) int {
	t.Helper()

	var n int
	if err := s.db.QueryRowContext(context.Background(), `SELECT count(*) FROM waitlist`).Scan(&n); err != nil {
		t.Fatalf("count waitlist: %v", err)
	}

	return n
}

func TestWaitlist_AddStoresOneRowPerEmail(t *testing.T) {
	t.Parallel()

	s := openTemp(t)
	ctx := context.Background()
	now := time.Unix(1_700_000_000, 0)

	for range 2 {
		if err := s.AddWaitlist(ctx, "a@b.co", now); err != nil {
			t.Fatalf("AddWaitlist: %v", err)
		}
	}

	if n := waitlistCount(t, s); n != 1 {
		t.Errorf("rows = %d, want 1 (a duplicate stores nothing)", n)
	}

	var created int64
	if err := s.db.QueryRowContext(ctx, `SELECT created_at FROM waitlist WHERE email = ?`, "a@b.co").Scan(&created); err != nil {
		t.Fatalf("read row: %v", err)
	}

	if created != now.Unix() {
		t.Errorf("created_at = %d, want %d", created, now.Unix())
	}
}

func TestWaitlist_EmptyEmailRefused(t *testing.T) {
	t.Parallel()

	s := openTemp(t)
	if err := s.AddWaitlist(context.Background(), "", time.Now()); err == nil {
		t.Error("AddWaitlist(\"\") = nil, want an error")
	}

	if n := waitlistCount(t, s); n != 0 {
		t.Errorf("rows = %d, want 0", n)
	}
}

// TestWaitlist_RowCapRefusesNewButConfirmsExisting: at the cap a new email is
// refused with ErrWaitlistFull, while an email already listed still succeeds.
func TestWaitlist_RowCapRefusesNewButConfirmsExisting(t *testing.T) {
	t.Parallel()

	s := openTemp(t)
	s.waitlistCap = 2
	ctx := context.Background()
	now := time.Now()

	for _, e := range []string{"a@b.co", "c@d.co"} {
		if err := s.AddWaitlist(ctx, e, now); err != nil {
			t.Fatalf("AddWaitlist(%s): %v", e, err)
		}
	}

	if err := s.AddWaitlist(ctx, "e@f.co", now); !errors.Is(err, ErrWaitlistFull) {
		t.Errorf("new email past the cap: err = %v, want ErrWaitlistFull", err)
	}

	if err := s.AddWaitlist(ctx, "a@b.co", now); err != nil {
		t.Errorf("listed email at the cap: err = %v, want nil", err)
	}

	if n := waitlistCount(t, s); n != 2 {
		t.Errorf("rows = %d, want 2", n)
	}
}

// TestWaitlist_DefaultCap: a store starts with the documented cap.
func TestWaitlist_DefaultCap(t *testing.T) {
	t.Parallel()

	if s := openTemp(t); s.waitlistCap != MaxWaitlistRows || MaxWaitlistRows != 100000 {
		t.Errorf("cap = %d (MaxWaitlistRows %d), want 100000", s.waitlistCap, MaxWaitlistRows)
	}
}

func TestWaitlist_PurgeOlderThan365Days(t *testing.T) {
	t.Parallel()

	s := openTemp(t)
	ctx := context.Background()
	now := time.Unix(1_800_000_000, 0)
	cutoff := now.Add(-365 * 24 * time.Hour)

	rows := map[string]time.Time{
		"old@x.co":    cutoff.Add(-time.Second),
		"edge@x.co":   cutoff,
		"young@x.co":  cutoff.Add(time.Second),
		"recent@x.co": now,
	}
	for e, at := range rows {
		if err := s.AddWaitlist(ctx, e, at); err != nil {
			t.Fatalf("AddWaitlist(%s): %v", e, err)
		}
	}

	n, err := s.PurgeWaitlist(ctx, cutoff)
	if err != nil {
		t.Fatalf("PurgeWaitlist: %v", err)
	}

	if n != 1 || waitlistCount(t, s) != 3 {
		t.Errorf("purged %d, left %d; want 1 purged (strictly older than the cutoff), 3 left", n, waitlistCount(t, s))
	}

	var left int
	if err := s.db.QueryRowContext(ctx, `SELECT count(*) FROM waitlist WHERE email = 'old@x.co'`).Scan(&left); err != nil || left != 0 {
		t.Errorf("old row still present (%d, %v)", left, err)
	}
}

// TestWaitlist_ColumnsExactly: the table holds the email and its date, never a
// user id or a WhatsApp id.
func TestWaitlist_ColumnsExactly(t *testing.T) {
	t.Parallel()

	s := openTemp(t)

	rows, err := s.db.QueryContext(context.Background(), `SELECT name FROM pragma_table_info('waitlist') ORDER BY cid`)
	if err != nil {
		t.Fatalf("table info: %v", err)
	}

	defer func() { _ = rows.Close() }()

	var cols []string

	for rows.Next() {
		var c string
		if err := rows.Scan(&c); err != nil {
			t.Fatalf("scan: %v", err)
		}

		cols = append(cols, c)
	}

	if err := rows.Err(); err != nil {
		t.Fatalf("rows: %v", err)
	}

	if len(cols) != 2 || cols[0] != "email" || cols[1] != "created_at" {
		t.Errorf("columns = %v, want [email created_at]", cols)
	}
}
