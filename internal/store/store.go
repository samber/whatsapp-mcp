// Package store persists users in a single SQLite file, which also holds the tables of the shared authorization server
// (internal/mcpauth): its migrations run from here, and user deletion removes
// its rows in the same transaction.
package store

import (
	"context"
	"database/sql"
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	// Registers the pure-Go "sqlite" driver, so builds stay CGO_ENABLED=0.
	_ "modernc.org/sqlite"

	"go.mau.fi/whatsmeow/store/sqlstore"

	"github.com/samber/whatsapp-mcp/internal/crypto"
	"github.com/samber/whatsapp-mcp/internal/mcpauth"
)

const (
	// driverName is the database/sql name registered by modernc.org/sqlite.
	driverName = "sqlite"
	// dsnPragmas apply to every pooled connection: the rollback journal
	// (DELETE) instead of WAL, because the database file may sit on a network
	// volume and WAL needs a shared-memory file that network filesystems do
	// not support; enforced foreign keys so no child row outlives its user; a
	// 5 s wait on a locked file; secure_delete so freed pages are
	// zeroed; and _txlock=immediate so a write transaction
	// takes the write lock at BEGIN, waiting on busy_timeout instead of
	// failing with SQLITE_BUSY when another process (disconnect beside serve)
	// committed after its snapshot.
	dsnPragmas = "?_pragma=foreign_keys(1)&_pragma=journal_mode(DELETE)&_pragma=busy_timeout(5000)" +
		"&_pragma=secure_delete(1)&_txlock=immediate"
	// dsnQuerySep starts the DSN query string, so it cannot appear in the path.
	dsnQuerySep = "?"
	// dirMode keeps the data directory private to the service user.
	dirMode = 0o700
	// fileMode keeps the database private; SQLite gives the -journal file the same mode.
	fileMode = 0o600
	// maxOpenConns is 1 because SQLite allows one writer: a single connection
	// serializes writes in Go instead of failing with SQLITE_BUSY.
	maxOpenConns = 1
	// closeFlushTimeout bounds the last_seen_at flush in Close; it matches the
	// busy_timeout, the longest a write waits for another writer.
	closeFlushTimeout = 5 * time.Second
	// migrationsDir is the embedded directory holding NNN_name.sql files.
	migrationsDir = "migrations"
	// migrationExt filters embedded migration files.
	migrationExt = ".sql"
	// authMigrationGlob matches the versions mcpauth.Migrate records: the
	// package's file names under its mcpauth/ namespace.
	authMigrationGlob = "mcpauth/*" + migrationExt
)

//go:embed migrations/*.sql
var migrationsFS embed.FS

var (
	// ErrNotFound reports a missing user or token.
	ErrNotFound = errors.New("store: not found")
	// ErrUnknownMigration reports a database recording a migration this
	// binary does not embed: most likely an older binary opened a database a
	// newer build migrated. Open wraps it with the file path; the file must
	// not be deleted.
	ErrUnknownMigration = errors.New("store: database written by another build")
	// ErrClosed reports a call that needs the database after Close.
	ErrClosed = errors.New("store: closed")
)

// Store is the SQLite-backed persistence layer.
type Store struct {
	db *sql.DB
	// path is the database file, which the whatsmeow pool opens a second time.
	path string
	// kr is the keyring Open receives; no column is encrypted yet.
	kr *crypto.Keyring
	// auth is the shared authorization server's store on db; user deletion
	// removes its rows inside its own transaction.
	auth *mcpauth.Store
	// now is replaced in tests.
	now func() time.Time
	// waitlistCap bounds the waitlist rows: MaxWaitlistRows, lowered in tests.
	waitlistCap int

	touchMu sync.Mutex
	// pendingTouches holds, per user id, the latest activity time not yet
	// written to users.last_seen_at. FlushTouches drains it.
	pendingTouches map[string]time.Time

	// labels holds the log label of every user, in memory (labels.go).
	labels userLabels

	wmMu sync.Mutex
	// wmDB is the whatsmeow pool on the same file, nil until WhatsmeowContainer
	// first runs; wmContainer is the container built on it.
	wmDB        *sql.DB
	wmContainer *sqlstore.Container
	// closed is set by Close, so WhatsmeowContainer never reopens a pool on a
	// closed Store. Guarded by wmMu.
	closed bool
}

// Open is OpenWithLogger logging to slog.Default().
func Open(ctx context.Context, path string, kr *crypto.Keyring) (*Store, error) {
	return OpenWithLogger(ctx, path, kr, slog.Default())
}

// OpenWithLogger opens (creating if needed) the database at path, applies
// pending migrations and returns a Store encrypting with kr.
//
// A missing data directory is created with mode 0700 and the database file
// with 0600 (an existing file is tightened to 0600 before SQLite opens it). An
// existing directory is never changed, since the operator owns it: when its
// mode is wider than 0700, Open logs one path-free warning to log and goes on.
// The file stays private either way.
func OpenWithLogger(ctx context.Context, path string, kr *crypto.Keyring, log *slog.Logger) (*Store, error) {
	if kr == nil {
		return nil, errors.New("store: nil keyring")
	}

	if strings.Contains(path, dsnQuerySep) {
		return nil, fmt.Errorf("store: db path %q must not contain %q", path, dsnQuerySep)
	}

	if err := ensureDataDir(filepath.Dir(path), log); err != nil {
		return nil, err
	}

	if err := createPrivateFile(path); err != nil {
		return nil, err
	}

	db, err := sql.Open(driverName, path+dsnPragmas)
	if err != nil {
		return nil, fmt.Errorf("store: open: %w", err)
	}

	db.SetMaxOpenConns(maxOpenConns)

	s := &Store{
		db: db, path: path, kr: kr, auth: mcpauth.OpenStore(db, nil), now: time.Now, waitlistCap: MaxWaitlistRows,
		pendingTouches: make(map[string]time.Time), labels: userLabels{m: make(map[string]labelEntry)},
	}
	if err := s.init(ctx, path); err != nil {
		return nil, errors.Join(err, db.Close())
	}

	if err := s.loadLabels(ctx); err != nil {
		return nil, errors.Join(err, db.Close())
	}

	return s, nil
}

func (s *Store) init(ctx context.Context, path string) error {
	if err := s.db.PingContext(ctx); err != nil {
		return fmt.Errorf("store: open %s: %w", path, err)
	}

	return s.migrate(ctx, path)
}

// ensureDataDir creates dir (and missing parents) with dirMode. An existing
// directory is never changed: when it is more permissive than dirMode, one
// warning, without the path, tells the operator to tighten it.
func ensureDataDir(dir string, log *slog.Logger) error {
	info, err := os.Stat(dir)

	switch {
	case err == nil:
		if info.Mode().Perm()&^dirMode != 0 {
			log.Warn("database directory is more permissive than 0700; restrict it to the service user")
		}

		return nil
	case errors.Is(err, fs.ErrNotExist):
		if err := os.MkdirAll(dir, dirMode); err != nil {
			return fmt.Errorf("store: create db dir: %w", err)
		}

		return nil
	default:
		return fmt.Errorf("store: stat db dir: %w", err)
	}
}

// createPrivateFile creates path with fileMode when it is missing and
// tightens an existing file to fileMode, before SQLite opens it: SQLite would
// create a missing file with a wider mode, and an existing wide file would stay
// readable until a later chmod.
func createPrivateFile(path string) error {
	f, err := openInDir(path, os.O_RDWR|os.O_CREATE, fileMode)
	if err != nil {
		return fmt.Errorf("store: create db file: %w", err)
	}

	if err := errors.Join(f.Chmod(fileMode), f.Close()); err != nil {
		return fmt.Errorf("store: restrict db file: %w", err)
	}

	return nil
}

// openInDir opens the file at path through an os.Root on its directory, so the
// open can only reach that directory: the name cannot climb out of it, nor
// follow a symlink out of it. The path comes from the operator's own
// configuration, never from a request.
func openInDir(path string, flag int, perm fs.FileMode) (*os.File, error) {
	root, err := os.OpenRoot(filepath.Dir(path))
	if err != nil {
		return nil, err
	}

	f, openErr := root.OpenFile(filepath.Base(path), flag, perm)
	if closeErr := root.Close(); closeErr != nil {
		if f != nil {
			closeErr = errors.Join(closeErr, f.Close())
		}

		return nil, closeErr
	}

	if openErr != nil {
		return nil, openErr
	}

	return f, nil
}

// AuthStore returns the shared authorization server's store on this database,
// reading now as its clock (nil selects time.Now). Its calls share the
// database's single connection: never make one while holding a transaction of
// this store, except DeleteUserRows, which takes that transaction.
func (s *Store) AuthStore(now func() time.Time) *mcpauth.Store {
	return mcpauth.OpenStore(s.db, now)
}

// Close writes the pending last_seen_at updates, then closes the database.
// A failed flush does not prevent the close; both errors are returned.
func (s *Store) Close() error {
	ctx, cancel := context.WithTimeout(context.Background(), closeFlushTimeout)
	defer cancel()

	s.wmMu.Lock()
	wm := s.wmDB
	s.closed = true
	s.wmMu.Unlock()

	var wmErr error
	if wm != nil {
		wmErr = wm.Close()
	}

	return errors.Join(s.FlushTouches(ctx), wmErr, s.db.Close())
}

// migrate applies the shared authorization server's migrations, then every
// embedded app migration not yet listed in schema_migrations, in filename
// order, each in its own transaction. The package's run first, so app
// migrations can rely on its tables. A database recording a migration of
// either set that this binary does not embed fails with ErrUnknownMigration
// before any migration runs, so its file is left as it was.
func (s *Store) migrate(ctx context.Context, path string) error {
	names, err := embeddedMigrations()
	if err != nil {
		return err
	}

	authNames, err := fs.Glob(mcpauth.Migrations(), authMigrationGlob)
	if err != nil {
		return fmt.Errorf("store: list auth migrations: %w", err)
	}

	if err := s.checkSchemaVersions(ctx, path, slices.Concat(names, authNames)); err != nil {
		return err
	}

	if _, err := s.db.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS schema_migrations (
		version    TEXT    PRIMARY KEY,
		applied_at INTEGER NOT NULL
	) STRICT`); err != nil {
		return fmt.Errorf("store: create schema_migrations: %w", err)
	}

	if err := mcpauth.Migrate(ctx, s.db); err != nil {
		return fmt.Errorf("store: %w", err)
	}

	for _, name := range names {
		if err := s.applyMigration(ctx, name); err != nil {
			return err
		}
	}

	return nil
}

// embeddedMigrations lists the embedded migration files in filename order.
func embeddedMigrations() ([]string, error) {
	entries, err := fs.ReadDir(migrationsFS, migrationsDir)
	if err != nil {
		return nil, fmt.Errorf("store: list migrations: %w", err)
	}

	names := make([]string, 0, len(entries))
	for _, e := range entries {
		if !e.IsDir() && strings.HasSuffix(e.Name(), migrationExt) {
			names = append(names, e.Name())
		}
	}

	sort.Strings(names)

	return names, nil
}

// checkSchemaVersions refuses a database recording a migration that is not in
// known, the versions this binary embeds (ErrUnknownMigration). It reads only,
// and runs before any write; a new file (no schema_migrations table) passes.
func (s *Store) checkSchemaVersions(ctx context.Context, path string, known []string) error {
	var tables int
	if err := s.db.QueryRowContext(ctx,
		`SELECT count(*) FROM sqlite_master WHERE type = 'table' AND name = 'schema_migrations'`).Scan(&tables); err != nil {
		return fmt.Errorf("store: check schema: %w", err)
	}

	if tables == 0 {
		return nil
	}

	applied, err := s.appliedVersions(ctx)
	if err != nil {
		return err
	}

	for _, v := range applied {
		if !slices.Contains(known, v) {
			return fmt.Errorf("%w: database %s records migration %s, which this binary does not have; "+
				"run the build that wrote it or restore a backup made with this one", ErrUnknownMigration, path, v)
		}
	}

	return nil
}

// appliedVersions lists the versions recorded in schema_migrations.
func (s *Store) appliedVersions(ctx context.Context) (versions []string, err error) {
	rows, err := s.db.QueryContext(ctx, `SELECT version FROM schema_migrations ORDER BY version`)
	if err != nil {
		return nil, fmt.Errorf("store: list applied migrations: %w", err)
	}

	defer func() { err = errors.Join(err, rows.Close()) }()

	for rows.Next() {
		var v string
		if err := rows.Scan(&v); err != nil {
			return nil, fmt.Errorf("store: list applied migrations: %w", err)
		}

		versions = append(versions, v)
	}

	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: list applied migrations: %w", err)
	}

	return versions, nil
}

func (s *Store) applyMigration(ctx context.Context, name string) (err error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("store: migration %s: begin: %w", name, err)
	}
	defer func() {
		if err != nil {
			err = errors.Join(err, tx.Rollback())
		}
	}()

	var n int
	if err := tx.QueryRowContext(ctx,
		`SELECT count(*) FROM schema_migrations WHERE version = ?`, name).Scan(&n); err != nil {
		return fmt.Errorf("store: migration %s: check: %w", name, err)
	}

	if n > 0 {
		return tx.Rollback()
	}

	body, err := migrationsFS.ReadFile(migrationsDir + "/" + name)
	if err != nil {
		return fmt.Errorf("store: migration %s: read: %w", name, err)
	}

	if _, err := tx.ExecContext(ctx, string(body)); err != nil {
		return fmt.Errorf("store: migration %s: %w", name, err)
	}

	if _, err := tx.ExecContext(ctx,
		`INSERT INTO schema_migrations (version, applied_at) VALUES (?, ?)`, name, s.now().Unix()); err != nil {
		return fmt.Errorf("store: migration %s: record: %w", name, err)
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("store: migration %s: commit: %w", name, err)
	}

	return nil
}
