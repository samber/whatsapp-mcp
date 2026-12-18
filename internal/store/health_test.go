package store

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"testing"
	"time"
)

const (
	// lockedProbeBound is the longest the locked-database test waits: the
	// busy timeout (5 s) plus margin.
	lockedProbeBound = 15 * time.Second
	// shortProbeBound ends a probe that waits for the pool's only connection.
	shortProbeBound = 50 * time.Millisecond
)

func TestHealth_OK(t *testing.T) {
	t.Parallel()

	if err := openTemp(t).Health(context.Background()); err != nil {
		t.Fatalf("Health: %v", err)
	}
}

// TestHealth_LockedByAnotherWriter holds the write lock from a second
// connection to the same file, as rekey or a stale network lock would.
func TestHealth_LockedByAnotherWriter(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "db.sqlite")
	s := openAt(t, path, testKeyA)

	other, err := sql.Open(driverName, path+dsnPragmas)
	if err != nil {
		t.Fatalf("open second connection: %v", err)
	}

	t.Cleanup(func() { _ = other.Close() })

	tx, err := other.BeginTx(context.Background(), nil)
	if err != nil {
		t.Fatalf("take the write lock: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), lockedProbeBound)
	defer cancel()

	if err := s.Health(ctx); !errors.Is(err, ErrLocked) {
		t.Fatalf("Health while locked: err = %v, want ErrLocked", err)
	}

	if err := tx.Rollback(); err != nil {
		t.Fatalf("release the lock: %v", err)
	}

	if err := s.Health(context.Background()); err != nil {
		t.Errorf("Health after release: %v", err)
	}
}

// TestHealth_PoolHeld ends on the context, never as a lock error: the
// service's only connection is busy in-process, which is a different fault.
func TestHealth_PoolHeld(t *testing.T) {
	t.Parallel()

	s := openTemp(t)

	conn, err := s.db.Conn(context.Background())
	if err != nil {
		t.Fatalf("hold the connection: %v", err)
	}

	t.Cleanup(func() { _ = conn.Close() })

	ctx, cancel := context.WithTimeout(context.Background(), shortProbeBound)
	defer cancel()

	err = s.Health(ctx)
	if !errors.Is(err, context.DeadlineExceeded) || errors.Is(err, ErrLocked) {
		t.Fatalf("Health with the pool held: err = %v, want the context's deadline", err)
	}
}
