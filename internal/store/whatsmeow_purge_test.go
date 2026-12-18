package store

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
)

// Fictional accounts and contacts of the purge tests. Each name is a phone
// number user part (PN) or a LID user part, as whatsmeow_lid_map stores them.
const (
	purgePNA         = "15555550001"
	purgeLIDA        = "900000000001"
	purgePNB         = "15555550002"
	purgeLIDB        = "900000000002"
	purgePNShared    = "15555550100"
	purgeLIDShared   = "900000000100"
	purgePNOnlyA     = "15555550200"
	purgeLIDOnlyA    = "900000000200"
	purgePNUnused    = "15555550300"
	purgeLIDUnused   = "900000000300"
	purgePNGone      = "15555550400"
	purgePNOnlyB     = "15555550500"
	purgeLIDOnlyB    = "900000000500"
	purgeDeviceGone  = purgePNGone + ":3@s.whatsapp.net"
	purgeLegacyA     = purgePNA + ".0:7@s.whatsapp.net"
	purgeLIDDeviceA  = purgeLIDA + ":7@lid"
	purgeLIDDeviceB  = purgeLIDB + ":9@lid"
	purgeGroup       = "120363000000000001@g.us"
	purgeHashLen     = 128
	purgeServerPN    = "@s.whatsapp.net"
	purgeServerLID   = "@lid"
	purgeTokenTS     = 1_760_000_000
	purgeSignalAgent = "_1:0"
)

// purgeWhatsmeowTables is every table whatsmeow's pinned schema creates. The
// account test checks each of them: a table a whatsmeow upgrade adds fails the
// list check until its fate after DeleteDevice is decided.
var purgeWhatsmeowTables = []string{
	"whatsmeow_app_state_mutation_macs",
	"whatsmeow_app_state_sync_keys",
	"whatsmeow_app_state_version",
	"whatsmeow_chat_settings",
	"whatsmeow_contacts",
	"whatsmeow_device",
	"whatsmeow_event_buffer",
	"whatsmeow_identity_keys",
	"whatsmeow_lid_map",
	"whatsmeow_message_secrets",
	"whatsmeow_nct_salt",
	"whatsmeow_pre_keys",
	"whatsmeow_privacy_tokens",
	"whatsmeow_retry_buffer",
	"whatsmeow_sender_keys",
	"whatsmeow_sessions",
	"whatsmeow_version",
}

func execAll(t *testing.T, s *Store, stmts ...string) {
	t.Helper()

	for _, q := range stmts {
		if _, err := s.wmDB.ExecContext(context.Background(), q); err != nil {
			t.Fatalf("exec %q: %v", q, err)
		}
	}
}

// fillAccountA writes account A's rows in every whatsmeow table that takes
// them. A knows the shared contact by phone number and its own contact by both
// forms; its privacy tokens include one in the pre-v5 JID form.
func fillAccountA(t *testing.T, s *Store) {
	t.Helper()

	dev := testDeviceA
	key := "zeroblob(32)"

	execAll(t, s,
		fmt.Sprintf(`UPDATE whatsmeow_device SET lid = '%s' WHERE jid = '%s'`, purgeLIDDeviceA, dev),
		fmt.Sprintf(`INSERT INTO whatsmeow_identity_keys VALUES ('%s', '%s', %s)`, dev, purgeLIDOnlyA+purgeSignalAgent, key),
		fmt.Sprintf(`INSERT INTO whatsmeow_sessions VALUES ('%s', '%s', x'00')`, dev, purgePNOnlyA+":0"),
		fmt.Sprintf(`INSERT INTO whatsmeow_pre_keys VALUES ('%s', 1, %s, true)`, dev, key),
		fmt.Sprintf(`INSERT INTO whatsmeow_sender_keys VALUES ('%s', '%s', '%s', x'00')`, dev, purgeGroup, purgePNOnlyA+":0"),
		fmt.Sprintf(`INSERT INTO whatsmeow_app_state_sync_keys VALUES ('%s', x'01', x'00', 1, x'00')`, dev),
		fmt.Sprintf(`INSERT INTO whatsmeow_app_state_version VALUES ('%s', 'regular', 1, zeroblob(%d))`, dev, purgeHashLen),
		fmt.Sprintf(`INSERT INTO whatsmeow_app_state_mutation_macs VALUES ('%s', 'regular', 1, %s, %s)`, dev, key, key),
		fmt.Sprintf(`INSERT INTO whatsmeow_contacts (our_jid, their_jid, full_name) VALUES ('%s', '%s', 'Shared'), ('%s', '%s', 'Only A')`,
			dev, purgePNShared+purgeServerPN, dev, purgeLIDOnlyA+purgeServerLID),
		fmt.Sprintf(`INSERT INTO whatsmeow_chat_settings (our_jid, chat_jid) VALUES ('%s', '%s')`, dev, purgePNOnlyA+purgeServerPN),
		fmt.Sprintf(`INSERT INTO whatsmeow_message_secrets VALUES ('%s', '%s', '%s', 'm1', x'00')`,
			dev, purgePNOnlyA+purgeServerPN, purgePNOnlyA+purgeServerPN),
		fmt.Sprintf(`INSERT INTO whatsmeow_privacy_tokens (our_jid, their_jid, token, timestamp) VALUES
			('%s', '%s', x'00', %d), ('%s', '%s', x'00', %d)`,
			dev, purgePNOnlyA+purgeServerPN, purgeTokenTS, purgeLegacyA, purgePNShared+purgeServerPN, purgeTokenTS),
		fmt.Sprintf(`INSERT INTO whatsmeow_nct_salt VALUES ('%s', x'00')`, dev),
		fmt.Sprintf(`INSERT INTO whatsmeow_event_buffer VALUES ('%s', %s, NULL, 1, 1)`, dev, key),
		fmt.Sprintf(`INSERT INTO whatsmeow_retry_buffer VALUES ('%s', '%s', 'm1', 'proto', x'00', 1)`, dev, purgePNOnlyA+purgeServerPN),
	)
}

// fillAccountB writes account B's rows: it knows the shared contact by LID
// only, so the shared pair is referenced through its lid column, and its own
// contact only through a Signal session address with the LID agent suffix.
func fillAccountB(t *testing.T, s *Store) {
	t.Helper()

	execAll(t, s,
		fmt.Sprintf(`UPDATE whatsmeow_device SET lid = '%s' WHERE jid = '%s'`, purgeLIDDeviceB, testDeviceB),
		fmt.Sprintf(`INSERT INTO whatsmeow_contacts (our_jid, their_jid, full_name) VALUES ('%s', '%s', 'Shared')`,
			testDeviceB, purgeLIDShared+purgeServerLID),
		fmt.Sprintf(`INSERT INTO whatsmeow_privacy_tokens (our_jid, their_jid, token, timestamp) VALUES ('%s', '%s', x'00', %d)`,
			testDeviceB, purgeLIDShared+purgeServerLID, purgeTokenTS),
		fmt.Sprintf(`INSERT INTO whatsmeow_sessions VALUES ('%s', '%s', x'00')`, testDeviceB, purgeLIDOnlyB+purgeSignalAgent),
	)
}

func fillLIDMap(t *testing.T, s *Store) {
	t.Helper()

	execAll(t, s, fmt.Sprintf(`INSERT INTO whatsmeow_lid_map (lid, pn) VALUES
		('%s', '%s'), ('%s', '%s'), ('%s', '%s'), ('%s', '%s'), ('%s', '%s'), ('%s', '%s')`,
		purgeLIDA, purgePNA, purgeLIDB, purgePNB, purgeLIDShared, purgePNShared,
		purgeLIDOnlyA, purgePNOnlyA, purgeLIDUnused, purgePNUnused, purgeLIDOnlyB, purgePNOnlyB))
}

// queryStrings returns the single text column of q's rows.
func queryStrings(t *testing.T, s *Store, q string, args ...any) []string {
	t.Helper()

	rows, err := s.wmDB.QueryContext(context.Background(), q, args...)
	if err != nil {
		t.Fatalf("%s: %v", q, err)
	}

	defer func() {
		if err := rows.Close(); err != nil {
			t.Errorf("close: %v", err)
		}
	}()

	var got []string

	for rows.Next() {
		var v string
		if err := rows.Scan(&v); err != nil {
			t.Fatalf("scan: %v", err)
		}

		got = append(got, v)
	}

	if err := rows.Err(); err != nil {
		t.Fatalf("rows: %v", err)
	}

	return got
}

func lidPairs(t *testing.T, s *Store) []string {
	t.Helper()

	return queryStrings(t, s, `SELECT lid || '=' || pn FROM whatsmeow_lid_map ORDER BY lid`)
}

func pair(lid, pn string) string { return lid + "=" + pn }

// whatsmeowTables lists the whatsmeow tables of the database.
func whatsmeowTables(t *testing.T, s *Store) []string {
	t.Helper()

	return queryStrings(t, s,
		`SELECT name FROM sqlite_master WHERE type = 'table' AND name LIKE 'whatsmeow\_%' ESCAPE '\' ORDER BY name`)
}

// rowsNaming counts, per table, the rows with a column whose text holds needle.
func rowsNaming(t *testing.T, s *Store, needle string) map[string]int {
	t.Helper()

	found := map[string]int{}

	for _, table := range whatsmeowTables(t, s) {
		var conds []string

		for _, c := range queryStrings(t, s, `SELECT name FROM pragma_table_info(?)`, table) {
			conds = append(conds, fmt.Sprintf(`instr(CAST("%s" AS TEXT), ?) > 0`, c))
		}

		args := make([]any, len(conds))
		for i := range args {
			args[i] = needle
		}

		var n int

		// Table and column names come from sqlite_master, not from input.
		q := fmt.Sprintf(`SELECT count(*) FROM "%s" WHERE %s`, table, strings.Join(conds, " OR ")) //nolint:gosec // G201: names read from the schema
		if err := s.wmDB.QueryRowContext(context.Background(), q, args...).Scan(&n); err != nil {
			t.Fatalf("count %s: %v", table, err)
		}

		if n > 0 {
			found[table] = n
		}
	}

	return found
}

// requireEmptyTables fails for each whatsmeow table, but the schema version,
// that still holds a row.
func requireEmptyTables(t *testing.T, s *Store) {
	t.Helper()

	for _, table := range purgeWhatsmeowTables {
		if table == "whatsmeow_version" {
			continue
		}

		var n int
		if err := s.wmDB.QueryRowContext(context.Background(), fmt.Sprintf(`SELECT count(*) FROM "%s"`, table)).Scan(&n); err != nil || n != 0 {
			t.Errorf("%s holds %d rows (%v) after every account's deletion, want 0", table, n, err)
		}
	}
}

func newPurgeStore(t *testing.T) *Store {
	t.Helper()

	ctx := context.Background()
	s := openTemp(t)

	if _, err := s.WhatsmeowContainer(nil); err != nil {
		t.Fatalf("WhatsmeowContainer: %v", err)
	}

	for _, d := range []string{testDeviceA, testDeviceB} {
		if err := insertDevice(ctx, s, d); err != nil {
			t.Fatalf("insertDevice: %v", err)
		}
	}

	fillAccountA(t, s)
	fillAccountB(t, s)
	fillLIDMap(t, s)

	return s
}

// TestDeleteDevice_LeavesNoAccountRow: after DeleteDevice of account A, no
// whatsmeow table holds a row naming A, A's LID or a contact only A knew; the
// contact both accounts know keeps its LID pair while B exists, and loses it
// once B is deleted too. A pair no account's row ever named is not
// DeleteDevice's to remove: the sweep (PurgeUnreferenced) does.
func TestDeleteDevice_LeavesNoAccountRow(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	s := newPurgeStore(t)

	if got := whatsmeowTables(t, s); !slices.Equal(got, purgeWhatsmeowTables) {
		t.Fatalf("whatsmeow tables = %v\nwant %v (decide the fate of every new table after DeleteDevice)", got, purgeWhatsmeowTables)
	}

	if err := s.DeleteDevice(ctx, testDeviceA); err != nil {
		t.Fatalf("DeleteDevice A: %v", err)
	}

	for _, needle := range []string{purgePNA, purgeLIDA, purgePNOnlyA, purgeLIDOnlyA} {
		if got := rowsNaming(t, s, needle); len(got) != 0 {
			t.Errorf("rows naming %s after A's deletion: %v", needle, got)
		}
	}

	want := []string{
		pair(purgeLIDB, purgePNB), pair(purgeLIDShared, purgePNShared), pair(purgeLIDUnused, purgePNUnused),
		pair(purgeLIDOnlyB, purgePNOnlyB),
	}
	if got := lidPairs(t, s); !slices.Equal(got, want) {
		t.Errorf("lid pairs after A's deletion = %v, want %v (B's own, the shared contact's, the unnamed one, B's contact's)", got, want)
	}

	if got := rowsNaming(t, s, purgePNB); got["whatsmeow_privacy_tokens"] != 1 || got["whatsmeow_device"] != 1 {
		t.Errorf("B's rows after A's deletion = %v, want its device and privacy token kept", got)
	}

	if err := s.DeleteDevice(ctx, testDeviceB); err != nil {
		t.Fatalf("DeleteDevice B: %v", err)
	}

	// Only the pair no row ever named is left, for the sweep.
	if got := lidPairs(t, s); !slices.Equal(got, []string{pair(purgeLIDUnused, purgePNUnused)}) {
		t.Errorf("lid pairs after B's deletion = %v, want only the unnamed pair", got)
	}

	if err := s.PurgeUnreferenced(ctx); err != nil {
		t.Fatalf("PurgeUnreferenced: %v", err)
	}

	requireEmptyTables(t, s)
}

// TestDeleteDevice_PairKeptByAppRows: a pair an app row still names (a user's
// account or a chat anchor) stays.
func TestDeleteDevice_PairKeptByAppRows(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	s := newPurgeStore(t)

	u, err := s.UpsertUser(ctx, purgePNOnlyA+purgeServerPN)
	if err != nil {
		t.Fatalf("UpsertUser: %v", err)
	}

	if err := s.DeleteDevice(ctx, testDeviceA); err != nil {
		t.Fatalf("DeleteDevice: %v", err)
	}

	// The user has no device yet: its NULL device_jid must not stop the purge.
	if got := lidPairs(t, s); !slices.Contains(got, pair(purgeLIDOnlyA, purgePNOnlyA)) {
		t.Errorf("lid pairs = %v, want the user's own pair kept", got)
	}

	if _, err := s.DeleteUser(ctx, u.ID); err != nil {
		t.Fatalf("DeleteUser: %v", err)
	}

	if err := s.PurgeUnreferenced(ctx); err != nil {
		t.Fatalf("PurgeUnreferenced: %v", err)
	}

	if got := lidPairs(t, s); slices.Contains(got, pair(purgeLIDOnlyA, purgePNOnlyA)) {
		t.Errorf("lid pairs = %v, want the pair gone once no row names it", got)
	}
}

// TestPurgeUnreferenced_RemovesLeftovers: rows an earlier version left behind
// (privacy tokens of a device already deleted, pairs nothing names) go at the
// next purge; rows of existing devices stay.
func TestPurgeUnreferenced_RemovesLeftovers(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	s := newPurgeStore(t)

	execAll(t, s, fmt.Sprintf(`INSERT INTO whatsmeow_privacy_tokens (our_jid, their_jid, token, timestamp) VALUES ('%s', '%s', x'00', %d)`,
		purgeDeviceGone, purgePNShared+purgeServerPN, purgeTokenTS))

	if err := s.PurgeUnreferenced(ctx); err != nil {
		t.Fatalf("PurgeUnreferenced: %v", err)
	}

	if got := rowsNaming(t, s, purgePNGone); len(got) != 0 {
		t.Errorf("rows of the deleted device = %v, want none", got)
	}

	if got := rowsNaming(t, s, purgePNUnused); len(got) != 0 {
		t.Errorf("unreferenced pair kept: %v", got)
	}

	// The legacy-form token of A names no existing device: it goes too.
	if got := rowsNaming(t, s, purgeLegacyA); len(got) != 0 {
		t.Errorf("legacy-form token kept: %v", got)
	}

	want := []string{
		pair(purgeLIDA, purgePNA), pair(purgeLIDB, purgePNB), pair(purgeLIDShared, purgePNShared),
		pair(purgeLIDOnlyA, purgePNOnlyA), pair(purgeLIDOnlyB, purgePNOnlyB),
	}
	slices.Sort(want)

	if got := lidPairs(t, s); !slices.Equal(got, want) {
		t.Errorf("lid pairs = %v, want %v", got, want)
	}

	if got := rowsNaming(t, s, testDeviceA); got["whatsmeow_privacy_tokens"] != 1 {
		t.Errorf("A's current-form privacy token = %v, want kept", got)
	}
}

// TestPurgeUnreferenced_NoTables: before whatsmeow's tables exist, the purge
// does nothing and creates nothing.
func TestPurgeUnreferenced_NoTables(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	s := openTemp(t)

	if err := s.PurgeUnreferenced(ctx); err != nil {
		t.Fatalf("PurgeUnreferenced: %v", err)
	}

	var n int
	if err := s.db.QueryRowContext(ctx, `SELECT count(*) FROM sqlite_master WHERE name LIKE 'whatsmeow%'`).Scan(&n); err != nil || n != 0 {
		t.Errorf("whatsmeow objects = %d, %v; want none created", n, err)
	}
}

// TestDeleteDevice_ErrorNamesNoJID: a malformed device id is refused without
// quoting it, since callers log the error.
func TestDeleteDevice_ErrorNamesNoJID(t *testing.T) {
	t.Parallel()

	s := openTemp(t)

	err := s.DeleteDevice(context.Background(), "15555550999:notanumber@s.whatsapp.net")
	if err == nil {
		t.Fatal("DeleteDevice accepted a malformed JID")
	}

	if strings.Contains(err.Error(), "15555550999") || strings.Contains(err.Error(), "notanumber") {
		t.Errorf("error quotes the device id: %v", err)
	}
}

// Fictional pair of the per-column test.
const (
	refPN  = "15555550700"
	refLID = "900000000700"
)

// TestPurgeUnreferenced_EachReferenceKeepsPair: each column the purge reads
// as a reference keeps a pair on its own, in the spelling whatsmeow writes.
func TestPurgeUnreferenced_EachReferenceKeepsPair(t *testing.T) {
	t.Parallel()

	pnJID, lidJID := refPN+purgeServerPN, refLID+purgeServerLID
	refDevice := refPN + ":1@s.whatsapp.net"

	cases := map[string]string{
		"whatsmeow_device.jid":                 fmt.Sprintf(`UPDATE whatsmeow_device SET jid = '%s'`, refDevice),
		"whatsmeow_device.lid":                 fmt.Sprintf(`UPDATE whatsmeow_device SET lid = '%s'`, refLID+":9@lid"),
		"whatsmeow_identity_keys.their_id":     fmt.Sprintf(`INSERT INTO whatsmeow_identity_keys VALUES ('%s', '%s', zeroblob(32))`, testDeviceB, refLID+purgeSignalAgent),
		"whatsmeow_sessions.their_id":          fmt.Sprintf(`INSERT INTO whatsmeow_sessions VALUES ('%s', '%s', x'00')`, testDeviceB, refPN+":0"),
		"whatsmeow_sender_keys.chat_id":        fmt.Sprintf(`INSERT INTO whatsmeow_sender_keys VALUES ('%s', '%s', 'x', x'00')`, testDeviceB, pnJID),
		"whatsmeow_sender_keys.sender_id":      fmt.Sprintf(`INSERT INTO whatsmeow_sender_keys VALUES ('%s', '%s', '%s', x'00')`, testDeviceB, purgeGroup, refPN+":0"),
		"whatsmeow_contacts.their_jid":         fmt.Sprintf(`INSERT INTO whatsmeow_contacts (our_jid, their_jid) VALUES ('%s', '%s')`, testDeviceB, lidJID),
		"whatsmeow_chat_settings.chat_jid":     fmt.Sprintf(`INSERT INTO whatsmeow_chat_settings (our_jid, chat_jid) VALUES ('%s', '%s')`, testDeviceB, pnJID),
		"whatsmeow_message_secrets.chat_jid":   fmt.Sprintf(`INSERT INTO whatsmeow_message_secrets VALUES ('%s', '%s', 'x', 'm', x'00')`, testDeviceB, lidJID),
		"whatsmeow_message_secrets.sender_jid": fmt.Sprintf(`INSERT INTO whatsmeow_message_secrets VALUES ('%s', 'x', '%s', 'm', x'00')`, testDeviceB, pnJID),
		"whatsmeow_privacy_tokens.their_jid":   fmt.Sprintf(`INSERT INTO whatsmeow_privacy_tokens (our_jid, their_jid, token, timestamp) VALUES ('%s', '%s', x'00', 1)`, testDeviceB, lidJID),
		"whatsmeow_retry_buffer.chat_jid":      fmt.Sprintf(`INSERT INTO whatsmeow_retry_buffer VALUES ('%s', '%s', 'm', 'proto', x'00', 1)`, testDeviceB, pnJID),
		"users.wa_jid":                         fmt.Sprintf(`INSERT INTO users (id, wa_jid, created_at, last_seen_at) VALUES ('u1', '%s', 1, 1)`, pnJID),
		"users.device_jid":                     fmt.Sprintf(`INSERT INTO users (id, wa_jid, device_jid, created_at, last_seen_at) VALUES ('u1', 'x', '%s', 1, 1)`, refDevice),
		"chat_anchors.chat_jid": fmt.Sprintf(`INSERT INTO users (id, wa_jid, created_at, last_seen_at) VALUES ('u1', 'x', 1, 1);
			INSERT INTO chat_anchors (user_id, chat_jid, msg_id, from_me, ts, updated_at) VALUES ('u1', '%s', 'm', 0, 1, 1)`, lidJID),
	}

	for name, stmt := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			ctx := context.Background()
			s := openTemp(t)

			if _, err := s.WhatsmeowContainer(nil); err != nil {
				t.Fatalf("WhatsmeowContainer: %v", err)
			}

			if err := insertDevice(ctx, s, testDeviceB); err != nil {
				t.Fatalf("insertDevice: %v", err)
			}

			execAll(t, s, strings.Split(stmt, ";")...)
			execAll(t, s, fmt.Sprintf(`INSERT INTO whatsmeow_lid_map (lid, pn) VALUES ('%s', '%s'), ('%s', '%s')`,
				refLID, refPN, purgeLIDUnused, purgePNUnused))

			if err := s.PurgeUnreferenced(ctx); err != nil {
				t.Fatalf("PurgeUnreferenced: %v", err)
			}

			if got := lidPairs(t, s); !slices.Equal(got, []string{pair(refLID, refPN)}) {
				t.Errorf("lid pairs = %v, want only the referenced pair", got)
			}
		})
	}
}
