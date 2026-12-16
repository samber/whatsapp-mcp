package main

import (
	"context"
	"database/sql"
	"log/slog"
	"path/filepath"
	"testing"

	"modernc.org/sqlite"

	"github.com/samber/whatsapp-mcp/internal/wa"
)

const (
	// sqliteDriver is the database/sql driver name store.Open uses.
	sqliteDriver = "sqlite"
	// pragmaSyncOff stops SQLite from waiting for the disk at each commit.
	pragmaSyncOff = "PRAGMA synchronous = OFF"
	// syncLevelOff is what PRAGMA synchronous reads once pragmaSyncOff ran.
	syncLevelOff = 0
)

// TestMain turns off SQLite's disk sync on every connection this binary
// opens: newTestApp's stores and those the commands under test open
// themselves. Tests need no durability, and each commit would otherwise wait
// for about four fsyncs. A CI runner's disk can take over half a second per
// fsync, so a sign-in callback (five commits) can pass the conformance
// suite's 10 s request bound.
func TestMain(m *testing.M) {
	sqlite.RegisterConnectionHook(func(conn sqlite.ExecQuerierContext, _ string) error {
		_, err := conn.ExecContext(context.Background(), pragmaSyncOff, nil)

		return err
	})

	// libsignal sets its global logger lazily, without a lock, on the first key
	// signature; installing it here, before any test goroutine starts, keeps
	// every later device creation from racing with a concurrent install.
	wa.SetupSignalLogger(slog.New(slog.DiscardHandler))

	m.Run()
}

// TestDatabasesSkipDiskSync requires every SQLite connection of this test
// binary to run with PRAGMA synchronous=OFF, so no test waits on the disk.
func TestDatabasesSkipDiskSync(t *testing.T) {
	t.Parallel()

	db, err := sql.Open(sqliteDriver, filepath.Join(t.TempDir(), "probe.sqlite"))
	if err != nil {
		t.Fatalf("open: %v", err)
	}

	t.Cleanup(func() { _ = db.Close() })

	var level int
	if err := db.QueryRowContext(t.Context(), "PRAGMA synchronous").Scan(&level); err != nil {
		t.Fatalf("read PRAGMA synchronous: %v", err)
	}

	if level != syncLevelOff {
		t.Errorf("PRAGMA synchronous = %d, want %d (OFF)", level, syncLevelOff)
	}
}
