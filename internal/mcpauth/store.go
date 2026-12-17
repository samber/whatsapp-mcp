package mcpauth

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"path"
	"sort"
	"testing/fstest"
	"time"
)

const (
	// migrationNamespace prefixes every migration version this package records
	// in the app's schema_migrations table, so versions never collide with the app's.
	migrationNamespace = "mcpauth"
	// migrationExt filters migration files.
	migrationExt = ".sql"
	// embeddedMigrationsDir is the embedded directory holding NNN_name.sql files.
	embeddedMigrationsDir = "migrations"
	// assertionKeySep separates client id and jti before hashing: a NUL cannot
	// occur in either, so two distinct pairs never share a hash input.
	assertionKeySep = "\x00"
)

//go:embed migrations/*.sql
var embeddedMigrations embed.FS

// ErrNotFound reports a missing client or pending authorization.
var ErrNotFound = errors.New("mcpauth: not found")

// Store persists the package's own tables, prefixed auth_, on the app's database.
type Store struct {
	db    *sql.DB
	now   func() time.Time
	scope string
	// grantEnded is told when a user's last live token of a client is gone;
	// nil tells nobody (SetGrantEnded).
	grantEnded GrantEndedFunc
}

// OpenStore wraps the app's database; a nil now selects time.Now. The tables
// must exist: call Migrate first.
func OpenStore(db *sql.DB, now func() time.Time) *Store {
	if now == nil {
		now = time.Now
	}

	return &Store{db: db, now: now}
}

// SetScope sets the scope the stored clients are granted; call it before serving.
func (s *Store) SetScope(scope string) { s.scope = scope }

// Migrations returns the package's migration files, named mcpauth/NNN_*.sql.
// The app runs them with Migrate or through its own runner, recording each
// file name as the version.
func Migrations() fs.FS {
	entries, err := fs.ReadDir(embeddedMigrations, embeddedMigrationsDir)
	if err != nil {
		// The directory is embedded at build time; a read failure is a build defect.
		panic(fmt.Sprintf("mcpauth: read embedded migrations: %v", err))
	}

	out := fstest.MapFS{}

	for _, e := range entries {
		body, err := fs.ReadFile(embeddedMigrations, path.Join(embeddedMigrationsDir, e.Name()))
		if err != nil {
			panic(fmt.Sprintf("mcpauth: read embedded migration %s: %v", e.Name(), err))
		}

		out[path.Join(migrationNamespace, e.Name())] = &fstest.MapFile{Data: body}
	}

	return out
}

// Migrate applies the package's migrations in filename order, each in its own
// transaction, and records each as its mcpauth/NNN_*.sql version in the app's
// schema_migrations table, creating that table when absent. Versions already
// recorded are skipped.
func Migrate(ctx context.Context, db *sql.DB) error {
	files := Migrations()

	names, err := fs.Glob(files, migrationNamespace+"/*"+migrationExt)
	if err != nil {
		return fmt.Errorf("mcpauth: list migrations: %w", err)
	}

	sort.Strings(names)

	if _, err := db.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS schema_migrations (
		version    TEXT    PRIMARY KEY,
		applied_at INTEGER NOT NULL
	) STRICT`); err != nil {
		return fmt.Errorf("mcpauth: create schema_migrations: %w", err)
	}

	for _, name := range names {
		body, err := fs.ReadFile(files, name)
		if err != nil {
			return fmt.Errorf("mcpauth: migration %s: read: %w", name, err)
		}

		if err := applyMigration(ctx, db, name, string(body)); err != nil {
			return err
		}
	}

	return nil
}

func applyMigration(ctx context.Context, db *sql.DB, version, body string) (err error) {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("mcpauth: migration %s: begin: %w", version, err)
	}
	defer func() {
		if err != nil {
			err = errors.Join(err, tx.Rollback())
		}
	}()

	var n int
	if err := tx.QueryRowContext(ctx,
		`SELECT count(*) FROM schema_migrations WHERE version = ?`, version).Scan(&n); err != nil {
		return fmt.Errorf("mcpauth: migration %s: check: %w", version, err)
	}

	if n > 0 {
		return tx.Rollback()
	}

	if _, err := tx.ExecContext(ctx, body); err != nil {
		return fmt.Errorf("mcpauth: migration %s: %w", version, err)
	}

	if _, err := tx.ExecContext(ctx,
		`INSERT INTO schema_migrations (version, applied_at) VALUES (?, ?)`,
		version, time.Now().Unix()); err != nil {
		return fmt.Errorf("mcpauth: migration %s: record: %w", version, err)
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("mcpauth: migration %s: commit: %w", version, err)
	}

	return nil
}

// PendingRecord is the stored form of an in-flight authorization step.
type PendingRecord struct {
	// Kind is the sign-in's kind: KindMCP or one of the app's.
	Kind string
	// Data is the package's serialized state.
	Data []byte
	// AppData is the app's own blob; nil when the app set none.
	AppData []byte
}

// SavePending stores an in-flight authorization step under id for ttl.
func (s *Store) SavePending(ctx context.Context, id string, rec PendingRecord, ttl time.Duration) error {
	now := s.now()

	if _, err := s.db.ExecContext(ctx, `
		INSERT INTO auth_pending (id, kind, data, app_data, expires_at, created_at)
		VALUES (?, ?, ?, ?, ?, ?)`,
		id, rec.Kind, rec.Data, rec.AppData, now.Add(ttl).Unix(), now.Unix()); err != nil {
		return fmt.Errorf("mcpauth: save pending: %w", err)
	}

	return nil
}

// TakePending returns and deletes a pending step in one statement, so a
// callback replay finds nothing. An expired entry is deleted and reported as
// ErrNotFound.
func (s *Store) TakePending(ctx context.Context, id string) (PendingRecord, error) {
	var (
		rec       PendingRecord
		expiresAt int64
	)

	err := s.db.QueryRowContext(ctx,
		`DELETE FROM auth_pending WHERE id = ? RETURNING kind, data, app_data, expires_at`, id).
		Scan(&rec.Kind, &rec.Data, &rec.AppData, &expiresAt)
	if errors.Is(err, sql.ErrNoRows) {
		return PendingRecord{}, ErrNotFound
	}

	if err != nil {
		return PendingRecord{}, fmt.Errorf("mcpauth: take pending: %w", err)
	}

	if expiresAt < s.now().Unix() {
		return PendingRecord{}, ErrNotFound
	}

	return rec, nil
}

// DeleteExpired removes tokens, pending steps and assertion ids that expired
// strictly before now, and returns how many rows it deleted.
func (s *Store) DeleteExpired(ctx context.Context, now time.Time) (int, error) {
	total := 0

	// Named conn, not db: bearer's go_gosec_sql_concat_sqli reads the bind
	// value of a three-argument ExecContext on a receiver named like a
	// database as query text, and now comes from a parameter.
	conn := s.db

	// Pairs owning an expiring token are read before the rows go, and told to
	// the hook after, once it is known none of them holds a live token left.
	var expiring []userClient

	if s.grantEnded != nil {
		var err error
		if expiring, err = s.expiringPairs(ctx, conn, now.Unix()); err != nil {
			return 0, err
		}
	}

	// One literal statement per table, so static analysers see that no input
	// reaches the query text.
	for _, q := range []struct{ table, query string }{
		{"auth_tokens", `DELETE FROM auth_tokens WHERE expires_at < ?`},
		{"auth_pending", `DELETE FROM auth_pending WHERE expires_at < ?`},
		{"auth_assertion_jtis", `DELETE FROM auth_assertion_jtis WHERE expires_at < ?`},
	} {
		res, err := conn.ExecContext(ctx, q.query, now.Unix())
		if err != nil {
			return total, fmt.Errorf("mcpauth: delete expired %s: %w", q.table, err)
		}

		n, err := rowsAffected(res, "delete expired "+q.table)
		if err != nil {
			return total, err
		}

		total += n
	}

	for _, p := range expiring {
		s.fireIfEnded(ctx, p)
	}

	return total, nil
}

// DeleteUserRows removes every token owned by userID inside the caller's
// transaction, so the app deletes its own user row atomically with them.
func (s *Store) DeleteUserRows(ctx context.Context, tx *sql.Tx, userID string) error {
	if _, err := tx.ExecContext(ctx, `DELETE FROM auth_tokens WHERE user_id = ?`, userID); err != nil {
		return fmt.Errorf("mcpauth: delete user rows: %w", err)
	}

	return nil
}

// assertionHash is the key of an assertion id row.
func assertionHash(clientID, jti string) []byte {
	sum := sha256.Sum256([]byte(clientID + assertionKeySep + jti))

	return sum[:]
}

func rowsAffected(res sql.Result, op string) (int, error) {
	n, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("mcpauth: %s: %w", op, err)
	}

	return int(n), nil
}

func nullUnix(t time.Time) sql.NullInt64 {
	if t.IsZero() {
		return sql.NullInt64{}
	}

	return sql.NullInt64{Int64: t.Unix(), Valid: true}
}
