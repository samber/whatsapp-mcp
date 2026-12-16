package store

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// removedTables are tables an earlier incarnation of this codebase created and
// no current migration may bring back.
var removedTables = []string{"trakt_tokens", "oauth_clients", "oauth_tokens", "pending_authorizations", "oauth_client_assertions"}

// tableNames lists the tables of the database behind db.
func tableNames(ctx context.Context, t *testing.T, db *sql.DB) []string {
	t.Helper()

	rows, err := db.QueryContext(ctx, `SELECT name FROM sqlite_master WHERE type = 'table' ORDER BY name`)
	if err != nil {
		t.Fatalf("list tables: %v", err)
	}

	defer func() {
		if err := rows.Close(); err != nil {
			t.Errorf("close rows: %v", err)
		}
	}()

	var names []string

	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatalf("scan table name: %v", err)
		}

		names = append(names, name)
	}

	if err := rows.Err(); err != nil {
		t.Fatalf("list tables: %v", err)
	}

	return names
}

// TestOpen_FreshDatabaseSchema: a new database holds the users table of this
// product and the authorization server's tables, and none of the previous
// product's.
func TestOpen_FreshDatabaseSchema(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	s := openTemp(t)

	tables := tableNames(ctx, t, s.db)
	if !slices.Contains(tables, "users") {
		t.Fatalf("tables = %v, want users", tables)
	}

	for _, gone := range removedTables {
		if slices.Contains(tables, gone) {
			t.Errorf("table %s exists, want it absent", gone)
		}
	}

	authTables := 0

	for _, name := range tables {
		if strings.HasPrefix(name, "auth_") {
			authTables++
		}
	}

	if authTables == 0 {
		t.Errorf("tables = %v, want the authorization server's auth_ tables", tables)
	}

	applied, err := s.appliedVersions(ctx)
	if err != nil {
		t.Fatalf("appliedVersions: %v", err)
	}

	for _, want := range []string{"001_init.sql", "mcpauth/001_init.sql"} {
		if !slices.Contains(applied, want) {
			t.Errorf("schema_migrations = %v, want %s recorded", applied, want)
		}
	}
}

// TestUsersTableColumns pins the users columns: the JIDs are the only
// personal data the table holds.
func TestUsersTableColumns(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	s := openTemp(t)

	rows, err := s.db.QueryContext(ctx, `SELECT name FROM pragma_table_info('users') ORDER BY cid`)
	if err != nil {
		t.Fatalf("table_info: %v", err)
	}

	defer func() {
		if err := rows.Close(); err != nil {
			t.Errorf("close rows: %v", err)
		}
	}()

	var got []string

	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatalf("scan: %v", err)
		}

		got = append(got, name)
	}

	if err := rows.Err(); err != nil {
		t.Fatalf("table_info: %v", err)
	}

	want := []string{"id", "wa_jid", "device_jid", "created_at", "last_seen_at", "scopes"}
	if !slices.Equal(got, want) {
		t.Errorf("users columns = %v, want %v", got, want)
	}
}

// TestStore_UnknownAuthMigrationRefused: a database recording an mcpauth/
// migration this binary does not embed is refused like an app one, and left
// as it was.
func TestStore_UnknownAuthMigrationRefused(t *testing.T) {
	t.Parallel()

	const newerMigration = "mcpauth/999_future.sql"

	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "data", "db.sqlite")

	s, err := Open(ctx, path, mustKeyring(t, testKeyA))
	if err != nil {
		t.Fatalf("first Open: %v", err)
	}

	if _, err := s.db.ExecContext(ctx,
		`INSERT INTO schema_migrations (version, applied_at) VALUES (?, 1)`, newerMigration); err != nil {
		t.Fatalf("record migration: %v", err)
	}

	before, err := s.appliedVersions(ctx)
	if err != nil {
		t.Fatalf("appliedVersions: %v", err)
	}

	if err := s.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	_, err = Open(ctx, path, mustKeyring(t, testKeyA))
	if !errors.Is(err, ErrUnknownMigration) || !strings.Contains(err.Error(), newerMigration) {
		t.Fatalf("err = %v, want ErrUnknownMigration naming %s", err, newerMigration)
	}

	raw, err := sql.Open(driverName, path)
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}

	t.Cleanup(func() {
		if err := raw.Close(); err != nil {
			t.Errorf("close raw: %v", err)
		}
	})

	got, err := (&Store{db: raw}).appliedVersions(ctx)
	if err != nil {
		t.Fatalf("appliedVersions after refusal: %v", err)
	}

	if !slices.Equal(got, before) {
		t.Errorf("schema_migrations after refusal = %v, want unchanged %v", got, before)
	}
}

// TestOpen_UnknownMigrationRefusedBeforeAnyMigration: a database that records
// an unknown mcpauth/ version is refused before mcpauth.Migrate runs, so the
// refused file gains no auth_ table and no other mcpauth/ version.
func TestOpen_UnknownMigrationRefusedBeforeAnyMigration(t *testing.T) {
	t.Parallel()

	const (
		// authVersionPrefix starts every version mcpauth.Migrate records.
		authVersionPrefix = "mcpauth/"
		// futureAuthMigration stands for a version only a newer build embeds.
		futureAuthMigration = authVersionPrefix + "999_future.sql"
	)

	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "db.sqlite")

	raw, err := sql.Open(driverName, path+dsnPragmas)
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}

	t.Cleanup(func() {
		if err := raw.Close(); err != nil {
			t.Errorf("close raw: %v", err)
		}
	})

	if _, err := raw.ExecContext(ctx, `CREATE TABLE schema_migrations (
		version    TEXT    PRIMARY KEY,
		applied_at INTEGER NOT NULL
	) STRICT`); err != nil {
		t.Fatalf("create schema_migrations: %v", err)
	}

	if _, err := raw.ExecContext(ctx,
		`INSERT INTO schema_migrations (version, applied_at) VALUES (?, 1)`, futureAuthMigration); err != nil {
		t.Fatalf("record migration: %v", err)
	}

	if _, err := Open(ctx, path, mustKeyring(t, testKeyA)); !errors.Is(err, ErrUnknownMigration) {
		t.Fatalf("err = %v, want ErrUnknownMigration", err)
	}

	var authTables int
	if err := raw.QueryRowContext(ctx,
		`SELECT count(*) FROM sqlite_master WHERE type = 'table' AND name LIKE 'auth\_%' ESCAPE '\'`).Scan(&authTables); err != nil {
		t.Fatalf("count auth tables: %v", err)
	}

	if authTables != 0 {
		t.Errorf("refused database holds %d auth_ tables, want 0", authTables)
	}

	// appliedVersions reads only the store's db, here the raw connection.
	applied, err := (&Store{db: raw}).appliedVersions(ctx)
	if err != nil {
		t.Fatalf("appliedVersions: %v", err)
	}

	if !slices.Equal(applied, []string{futureAuthMigration}) {
		t.Errorf("schema_migrations = %v, want only %s", applied, futureAuthMigration)
	}
}
