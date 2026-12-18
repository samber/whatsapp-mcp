package store

import (
	"context"
	"errors"
	"fmt"

	"modernc.org/sqlite"
	sqlitelib "modernc.org/sqlite/lib"
)

const (
	// resultCodeMask keeps the primary SQLite result code: extended codes
	// (SQLITE_BUSY_RECOVERY, SQLITE_BUSY_SNAPSHOT...) add their detail above
	// the low byte.
	resultCodeMask = 0xff
	// probeQuery reads the schema table, which forces SQLite to open and read
	// the database file: SELECT 1 would succeed against a file that cannot be read.
	probeQuery = "SELECT count(*) FROM sqlite_master"
)

// ErrLocked reports a database that stayed locked past the busy timeout: a
// writer (another process on the file, such as rekey, or a network volume
// holding a stale lock) did not let go.
var ErrLocked = errors.New("store: database is locked")

// Health probes the database as the service uses it: it takes the write lock
// (the pool's transactions start with BEGIN IMMEDIATE, so a lock held by
// another writer shows here after the busy timeout), reads the schema table,
// and rolls back without changing anything. A lock error is wrapped in
// ErrLocked. A context that ends first (the single pooled connection is held
// by a long transaction, or the volume hangs) returns the context's error.
func (s *Store) Health(ctx context.Context) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return classifyHealth(err)
	}

	var tables int
	if err := tx.QueryRowContext(ctx, probeQuery).Scan(&tables); err != nil {
		return errors.Join(classifyHealth(err), tx.Rollback())
	}

	if err := tx.Rollback(); err != nil {
		return classifyHealth(err)
	}

	return nil
}

// classifyHealth wraps a SQLite busy or locked error in ErrLocked and returns
// any other error as it is.
func classifyHealth(err error) error {
	if sqliteErr, ok := errors.AsType[*sqlite.Error](err); ok {
		switch sqliteErr.Code() & resultCodeMask {
		case sqlitelib.SQLITE_BUSY, sqlitelib.SQLITE_LOCKED:
			return fmt.Errorf("%w: %w", ErrLocked, err)
		}
	}

	return fmt.Errorf("store: health probe: %w", err)
}
