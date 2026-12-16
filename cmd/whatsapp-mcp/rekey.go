package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"

	"github.com/samber/whatsapp-mcp/internal/config"
	"github.com/samber/whatsapp-mcp/internal/crypto"
	"github.com/samber/whatsapp-mcp/internal/store"
	"github.com/samber/whatsapp-mcp/internal/wa/securestore"
)

const (
	// lockSuffix names the lock file beside the database that serve and rekey
	// hold for their whole run, so rekey never rewrites secrets a running
	// server reads and writes.
	lockSuffix = ".lock"
	// lockFileMode keeps the lock file private like the database itself.
	lockFileMode = 0o600
	// lockDirMode matches the data directory mode internal/store creates.
	lockDirMode = 0o700
)

// errDatabaseInUse reports a database another serve or rekey holds.
var errDatabaseInUse = errors.New("the database is in use by a running serve or rekey; stop the service first")

// lockDatabase takes an exclusive, non-blocking lock on the lock file beside
// dbPath, creating its directory (0700) and the file (0600) when missing. The
// lock file is named after the resolved database path, so every spelling of
// one database (symlinked file or directory, dot segments) takes the same
// lock. It fails with errDatabaseInUse while another process, or another open
// of the same file, holds it. The kernel drops the lock when the process
// exits, so a crash leaves no stale lock; the file itself stays.
func lockDatabase(dbPath string) (release func() error, err error) {
	dir := filepath.Dir(dbPath)
	if err := os.MkdirAll(dir, lockDirMode); err != nil {
		return nil, fmt.Errorf("lock database: %w", err)
	}

	resolved, err := resolveDBPath(dbPath)
	if err != nil {
		return nil, fmt.Errorf("lock database: %w", err)
	}

	return lockFile(resolved + lockSuffix)
}

// resolveDBPath returns dbPath with every symlink resolved: the file itself
// when it exists, else its directory joined with the file name (the first
// serve creates the file later).
func resolveDBPath(dbPath string) (string, error) {
	resolved, err := filepath.EvalSymlinks(dbPath)
	if err == nil {
		return resolved, nil
	}

	if !errors.Is(err, fs.ErrNotExist) {
		return "", err
	}

	dir, err := filepath.EvalSymlinks(filepath.Dir(dbPath))
	if err != nil {
		return "", err
	}

	return filepath.Join(dir, filepath.Base(dbPath)), nil
}

// runRekey re-encrypts the stored session secrets under the active key.
func runRekey(ctx context.Context, cfg config.Config, stdout io.Writer) error {
	kr, err := crypto.ParseKeyring(cfg.EncryptionKeys)
	if err != nil {
		return err
	}

	n, err := rekeyDatabase(ctx, cfg.DBPath, kr, nil)
	if err != nil {
		return err
	}

	slog.InfoContext(ctx, "session secrets re-encrypted", slog.Int("values", n), slog.String("key_id", kr.ActiveID()))
	_, err = fmt.Fprintf(stdout, "re-encrypted %d values under key %s\n", n, kr.ActiveID())

	return err
}

// rekeyDatabase rewrites, in one transaction, every encrypted whatsmeow value
// not sealed by kr's active key, and returns how many it rewrote. It refuses a
// missing file (it never creates one) and a database serve holds. Any error,
// a value that does not decrypt included, rolls the transaction back and
// leaves the file as it was. beforeWrite is a test seam, nil in production.
func rekeyDatabase(ctx context.Context, dbPath string, kr *crypto.Keyring, beforeWrite func() error) (n int, err error) {
	if _, err := os.Stat(dbPath); err != nil {
		return 0, fmt.Errorf("rekey: %w", err)
	}

	release, err := lockDatabase(dbPath)
	if err != nil {
		return 0, fmt.Errorf("rekey: %w", err)
	}
	defer func() { err = errors.Join(err, release()) }()

	st, err := store.Open(ctx, dbPath, kr)
	if err != nil {
		return 0, err
	}
	defer func() { err = errors.Join(err, st.Close()) }()

	// Creates whatsmeow's tables on a database that never had a device, so
	// the run below finds them.
	if _, err := st.WhatsmeowContainer(nil); err != nil {
		return 0, err
	}

	err = st.MaintenanceTx(ctx, func(tx *sql.Tx) error {
		var rekeyErr error

		n, rekeyErr = securestore.Rekey(ctx, tx, kr, beforeWrite)

		return rekeyErr
	})
	if err != nil {
		return 0, fmt.Errorf("rekey: %w", err)
	}

	return n, nil
}
