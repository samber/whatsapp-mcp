package store

import (
	"context"
	"database/sql"
	"path/filepath"
	"slices"
	"strconv"
	"testing"

	"github.com/samber/whatsapp-mcp/internal/mcpauth"
)

// migrationUserClients is the migration under test.
const migrationUserClients = "006_user_clients.sql"

// execMigration runs one embedded app migration file on db.
func execMigration(t *testing.T, db *sql.DB, name string) {
	t.Helper()

	body, err := migrationsFS.ReadFile(migrationsDir + "/" + name)
	if err != nil {
		t.Fatalf("read %s: %v", name, err)
	}

	if _, err := db.ExecContext(context.Background(), string(body)); err != nil {
		t.Fatalf("exec %s: %v", name, err)
	}
}

// openBefore opens a new database migrated up to, not including, the app
// migration named stop.
func openBefore(t *testing.T, stop string) *sql.DB {
	t.Helper()

	db, err := sql.Open(driverName, filepath.Join(t.TempDir(), "old.db")+dsnPragmas)
	if err != nil {
		t.Fatalf("open: %v", err)
	}

	t.Cleanup(func() { _ = db.Close() })

	if err := mcpauth.Migrate(context.Background(), db); err != nil {
		t.Fatalf("mcpauth.Migrate: %v", err)
	}

	names, err := embeddedMigrations()
	if err != nil {
		t.Fatalf("embeddedMigrations: %v", err)
	}

	for _, name := range names {
		if name == stop {
			break
		}

		execMigration(t, db, name)
	}

	return db
}

// userClientRows lists user_clients as "user|client|scopes|created|updated",
// in key order.
func userClientRows(t *testing.T, db *sql.DB) []string {
	t.Helper()

	rows, err := db.QueryContext(context.Background(),
		`SELECT user_id, client_id, scopes, created_at, updated_at FROM user_clients ORDER BY user_id, client_id`)
	if err != nil {
		t.Fatalf("select user_clients: %v", err)
	}

	defer func() { _ = rows.Close() }()

	var got []string

	for rows.Next() {
		var user, client, scopes string

		var created, updated int64
		if err := rows.Scan(&user, &client, &scopes, &created, &updated); err != nil {
			t.Fatalf("scan: %v", err)
		}

		got = append(got, user+"|"+client+"|"+scopes+"|"+strconv.FormatInt(created, 10)+"|"+strconv.FormatInt(updated, 10))
	}

	if err := rows.Err(); err != nil {
		t.Fatalf("rows: %v", err)
	}

	return got
}

// TestMigration006_BackfillsClientsFromTokens pins the upgrade of a database
// that holds the user-wide scopes column: every client with a token keeps its
// user's choice, a user without a token gets no row, and the column is gone.
func TestMigration006_BackfillsClientsFromTokens(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	db := openBefore(t, migrationUserClients)

	mustExec := func(query string, args ...any) {
		t.Helper()

		if _, err := db.ExecContext(ctx, query, args...); err != nil {
			t.Fatalf("exec %q: %v", query, err)
		}
	}

	// u1 holds tokens of two clients and chose read only; u2 chose both but
	// holds no token; u3 holds a token with no client id (never issued).
	mustExec(`INSERT INTO users (id, wa_jid, device_jid, created_at, last_seen_at, scopes) VALUES
		('u1', 'a@s.whatsapp.net', NULL, 10, 20, 'read'),
		('u2', 'b@s.whatsapp.net', NULL, 11, 21, 'read write'),
		('u3', 'c@s.whatsapp.net', NULL, 12, 22, 'read')`)
	mustExec(`INSERT INTO auth_tokens (signature, kind, request_id, user_id, client_id, data, expires_at, created_at) VALUES
		('s1', 'access',  'r1', 'u1', 'client-a', x'00', 100, 1),
		('s2', 'refresh', 'r1', 'u1', 'client-a', x'00', 100, 1),
		('s3', 'refresh', 'r2', 'u1', 'client-b', x'00', 100, 1),
		('s4', 'refresh', 'r3', 'u3', '',         x'00', 100, 1)`)

	execMigration(t, db, migrationUserClients)

	want := []string{"u1|client-a|read|10|20", "u1|client-b|read|10|20"}
	if got := userClientRows(t, db); !slices.Equal(got, want) {
		t.Fatalf("user_clients = %v, want %v", got, want)
	}

	var hasScopes int
	if err := db.QueryRowContext(ctx, `SELECT count(*) FROM pragma_table_info('users') WHERE name = 'scopes'`).Scan(&hasScopes); err != nil || hasScopes != 0 {
		t.Fatalf("users.scopes column count = %d, %v; want 0", hasScopes, err)
	}
}
