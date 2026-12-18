package store

import (
	"context"
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
)

const (
	// equivSeeds is how many random databases the equivalence test builds.
	equivSeeds = 20
	// equivNames is the size of the name pool: small enough that accounts
	// share contacts and pairs are named by several rows.
	equivNames = 60
	// equivRows is the number of reference rows drawn per table and account.
	equivRows = 25
)

// equivForms are the spellings whatsmeow and the app write a name in.
var equivForms = []string{"%s@s.whatsapp.net", "%s:5@s.whatsapp.net", "%s@lid", "%s:9@lid", "%s_1:0", "%s:0", "%s"}

// equivStatements draws, from seed, the statements that fill a database:
// two devices, a pair per name, and random references to the names from every
// table the purge reads, whatsmeow's and the app's.
func equivStatements(seed uint64) []string {
	r := rand.New(rand.NewPCG(seed, seed+1)) //nolint:gosec // G404: seeded test data, not a secret

	name := func() string {
		i := r.IntN(equivNames)

		// Half of the names are phone numbers, half LIDs, as in the map.
		if r.IntN(2) == 0 {
			return fmt.Sprintf("1555555%04d", i)
		}

		return fmt.Sprintf("9000000%05d", i)
	}
	form := func() string { return fmt.Sprintf(equivForms[r.IntN(len(equivForms))], name()) }

	var out []string

	for i := range equivNames {
		// Not every name has a pair, and a few pairs have both sides drawn apart.
		if r.IntN(5) > 0 {
			out = append(out, fmt.Sprintf(`INSERT OR IGNORE INTO whatsmeow_lid_map (lid, pn) VALUES ('9000000%05d', '1555555%04d')`, i, i))
		}
	}

	for _, dev := range []string{testDeviceA, testDeviceB} {
		out = append(out, fmt.Sprintf(`UPDATE whatsmeow_device SET lid = '%s' WHERE jid = '%s'`, form(), dev))

		for range equivRows {
			out = append(out,
				fmt.Sprintf(`INSERT OR IGNORE INTO whatsmeow_sessions VALUES ('%s', '%s', x'00')`, dev, form()),
				fmt.Sprintf(`INSERT OR IGNORE INTO whatsmeow_identity_keys VALUES ('%s', '%s', zeroblob(32))`, dev, form()),
				fmt.Sprintf(`INSERT OR IGNORE INTO whatsmeow_sender_keys VALUES ('%s', '%s', '%s', x'00')`, dev, form(), form()),
				fmt.Sprintf(`INSERT OR IGNORE INTO whatsmeow_contacts (our_jid, their_jid) VALUES ('%s', '%s')`, dev, form()),
				fmt.Sprintf(`INSERT OR IGNORE INTO whatsmeow_chat_settings (our_jid, chat_jid) VALUES ('%s', '%s')`, dev, form()),
				fmt.Sprintf(`INSERT OR IGNORE INTO whatsmeow_message_secrets VALUES ('%s', '%s', '%s', 'm%d', x'00')`, dev, form(), form(), r.IntN(1000)),
				fmt.Sprintf(`INSERT OR IGNORE INTO whatsmeow_privacy_tokens (our_jid, their_jid, token, timestamp) VALUES ('%s', '%s', x'00', 1)`, dev, form()),
				fmt.Sprintf(`INSERT OR IGNORE INTO whatsmeow_retry_buffer VALUES ('%s', '%s', 'm%d', 'proto', x'00', 1)`, dev, form(), r.IntN(1000)),
			)
		}
	}

	// The legacy spelling of device A's token, and a few app rows.
	out = append(out, fmt.Sprintf(`INSERT OR IGNORE INTO whatsmeow_privacy_tokens (our_jid, their_jid, token, timestamp) VALUES ('15555550001.0:7@s.whatsapp.net', '%s', x'00', 1)`, form()))

	for i := range 3 {
		out = append(out,
			fmt.Sprintf(`INSERT INTO users (id, wa_jid, created_at, last_seen_at) VALUES ('u%d', '%s', 1, 1)`, i, form()),
			fmt.Sprintf(`INSERT INTO chat_anchors (user_id, chat_jid, msg_id, from_me, ts, updated_at) VALUES ('u%d', '%s', 'm', 0, 1, 1)`, i, form()),
		)
	}

	return out
}

func newEquivStore(t *testing.T, seed uint64) *Store {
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

	// The users are inserted first: chat_anchors references them.
	stmts := equivStatements(seed)
	slices.SortStableFunc(stmts, func(a, b string) int {
		return strings.Compare(strconvRank(a), strconvRank(b))
	})

	execAll(t, s, stmts...)

	return s
}

// strconvRank orders the user inserts before the anchor inserts that need them.
func strconvRank(stmt string) string {
	if strings.HasPrefix(stmt, "INSERT INTO users") {
		return "0"
	}

	return "1"
}

// tableCounts is the row count of every whatsmeow table but the LID map.
func tableCounts(t *testing.T, s *Store) map[string]int {
	t.Helper()

	counts := map[string]int{}

	for _, table := range purgeWhatsmeowTables {
		if table == "whatsmeow_lid_map" || table == "whatsmeow_version" {
			continue
		}

		var n int
		if err := s.wmDB.QueryRowContext(context.Background(), fmt.Sprintf(`SELECT count(*) FROM "%s"`, table)).Scan(&n); err != nil {
			t.Fatalf("count %s: %v", table, err)
		}

		counts[table] = n
	}

	return counts
}

// TestDeleteDevice_MatchesFullPurge: on random databases, DeleteDevice leaves
// every table but the LID map exactly as the full purge does, never deletes a
// pair the full purge keeps, and deletes every pair the full purge deletes
// that a row of the account named. What it leaves besides is a pair no row
// named before the deletion, which the sweep removes.
func TestDeleteDevice_MatchesFullPurge(t *testing.T) {
	t.Parallel()

	ctx := context.Background()

	for seed := range uint64(equivSeeds) {
		t.Run(fmt.Sprintf("seed%d", seed), func(t *testing.T) {
			t.Parallel()

			full, sliced, before := newEquivStore(t, seed), newEquivStore(t, seed), newEquivStore(t, seed)

			// The pairs no row names before any deletion.
			if err := before.PurgeUnreferenced(ctx); err != nil {
				t.Fatalf("PurgeUnreferenced before: %v", err)
			}

			// The full purge: delete the device, then purge everything.
			execAll(t, full, fmt.Sprintf(`DELETE FROM whatsmeow_device WHERE jid = '%s'`, testDeviceA))

			if err := full.PurgeUnreferenced(ctx); err != nil {
				t.Fatalf("PurgeUnreferenced: %v", err)
			}

			if err := sliced.DeleteDevice(ctx, testDeviceA); err != nil {
				t.Fatalf("DeleteDevice: %v", err)
			}

			fullPairs, slicedPairs := lidPairs(t, full), lidPairs(t, sliced)

			for _, p := range fullPairs {
				if !slices.Contains(slicedPairs, p) {
					t.Errorf("pair %s kept by the full purge and deleted by DeleteDevice", p)
				}
			}

			// A pair only DeleteDevice kept was unnamed before the deletion.
			for _, p := range slicedPairs {
				if !slices.Contains(fullPairs, p) && slices.Contains(lidPairs(t, before), p) {
					t.Errorf("pair %s named by a row before the deletion, deleted by the full purge, kept by DeleteDevice", p)
				}
			}

			if got, want := tableCounts(t, sliced), tableCounts(t, full); fmt.Sprint(got) != fmt.Sprint(want) {
				t.Errorf("tables after DeleteDevice = %v, full purge = %v", got, want)
			}
		})
	}
}

// TestDeleteDevice_EachRowOrphansItsPair: a row of the deleted account in
// any one table names a pair, and nothing else does: the pair goes with the
// account. A pair another account's session names stays.
func TestDeleteDevice_EachRowOrphansItsPair(t *testing.T) {
	t.Parallel()

	pnJID, lidJID := refPN+purgeServerPN, refLID+purgeServerLID

	cases := map[string]string{
		"whatsmeow_device.lid":                 fmt.Sprintf(`UPDATE whatsmeow_device SET lid = '%s' WHERE jid = '%s'`, refLID+":9@lid", testDeviceA),
		"whatsmeow_identity_keys.their_id":     fmt.Sprintf(`INSERT INTO whatsmeow_identity_keys VALUES ('%s', '%s', zeroblob(32))`, testDeviceA, refLID+purgeSignalAgent),
		"whatsmeow_sessions.their_id":          fmt.Sprintf(`INSERT INTO whatsmeow_sessions VALUES ('%s', '%s', x'00')`, testDeviceA, refPN+":0"),
		"whatsmeow_sender_keys.chat_id":        fmt.Sprintf(`INSERT INTO whatsmeow_sender_keys VALUES ('%s', '%s', 'x', x'00')`, testDeviceA, pnJID),
		"whatsmeow_sender_keys.sender_id":      fmt.Sprintf(`INSERT INTO whatsmeow_sender_keys VALUES ('%s', '%s', '%s', x'00')`, testDeviceA, purgeGroup, refPN+":0"),
		"whatsmeow_contacts.their_jid":         fmt.Sprintf(`INSERT INTO whatsmeow_contacts (our_jid, their_jid) VALUES ('%s', '%s')`, testDeviceA, lidJID),
		"whatsmeow_chat_settings.chat_jid":     fmt.Sprintf(`INSERT INTO whatsmeow_chat_settings (our_jid, chat_jid) VALUES ('%s', '%s')`, testDeviceA, pnJID),
		"whatsmeow_message_secrets.chat_jid":   fmt.Sprintf(`INSERT INTO whatsmeow_message_secrets VALUES ('%s', '%s', 'x', 'm', x'00')`, testDeviceA, lidJID),
		"whatsmeow_message_secrets.sender_jid": fmt.Sprintf(`INSERT INTO whatsmeow_message_secrets VALUES ('%s', 'x', '%s', 'm', x'00')`, testDeviceA, pnJID),
		"whatsmeow_privacy_tokens.their_jid":   fmt.Sprintf(`INSERT INTO whatsmeow_privacy_tokens (our_jid, their_jid, token, timestamp) VALUES ('%s', '%s', x'00', 1)`, testDeviceA, lidJID),
		"whatsmeow_retry_buffer.chat_jid":      fmt.Sprintf(`INSERT INTO whatsmeow_retry_buffer VALUES ('%s', '%s', 'm', 'proto', x'00', 1)`, testDeviceA, pnJID),
	}

	for name, stmt := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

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

			execAll(t, s, stmt)
			execAll(t, s, fmt.Sprintf(`INSERT INTO whatsmeow_lid_map (lid, pn) VALUES ('%s', '%s')`, refLID, refPN))

			if err := s.DeleteDevice(ctx, testDeviceA); err != nil {
				t.Fatalf("DeleteDevice: %v", err)
			}

			if got := lidPairs(t, s); len(got) != 0 {
				t.Errorf("lid pairs = %v, want none: the account's row was the pair's only reference", got)
			}
		})
	}
}

// TestDeleteDevice_ScansEverySlice: the reference that keeps a pair sits past
// the first slices of a table that holds several, and keeps it.
func TestDeleteDevice_ScansEverySlice(t *testing.T) {
	t.Parallel()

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

	rows := 2*lidScanSlice + lidScanSlice/2

	// Account B holds many filler sessions, then the one naming the pair last.
	execAll(t, s,
		fmt.Sprintf(`WITH RECURSIVE c(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM c WHERE i < %d)
			INSERT INTO whatsmeow_sessions SELECT '%s', 'filler' || i || '_1:0', x'00' FROM c`, rows, testDeviceB),
		fmt.Sprintf(`INSERT INTO whatsmeow_sessions VALUES ('%s', '%s', x'00')`, testDeviceB, refPN+":0"),
		fmt.Sprintf(`INSERT INTO whatsmeow_sessions VALUES ('%s', '%s', x'00')`, testDeviceA, refPN+":0"),
		fmt.Sprintf(`INSERT INTO whatsmeow_sessions VALUES ('%s', '%s', x'00')`, testDeviceA, purgePNOnlyA+":0"),
		fmt.Sprintf(`INSERT INTO whatsmeow_lid_map (lid, pn) VALUES ('%s', '%s'), ('%s', '%s')`, refLID, refPN, purgeLIDOnlyA, purgePNOnlyA),
	)

	if err := s.DeleteDevice(ctx, testDeviceA); err != nil {
		t.Fatalf("DeleteDevice: %v", err)
	}

	if got := lidPairs(t, s); !slices.Equal(got, []string{pair(refLID, refPN)}) {
		t.Errorf("lid pairs = %v, want only the pair B's last session names", got)
	}
}

// TestDeleteDevice_DeletesInBatches: more pairs than one delete batch all go.
func TestDeleteDevice_DeletesInBatches(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	s := openTemp(t)

	if _, err := s.WhatsmeowContainer(nil); err != nil {
		t.Fatalf("WhatsmeowContainer: %v", err)
	}

	if err := insertDevice(ctx, s, testDeviceA); err != nil {
		t.Fatalf("insertDevice: %v", err)
	}

	n := 2*lidDeleteBatch + 7

	execAll(t, s,
		fmt.Sprintf(`WITH RECURSIVE c(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM c WHERE i < %d)
			INSERT INTO whatsmeow_sessions SELECT '%s', (7000000 + i) || '_1:0', x'00' FROM c`, n, testDeviceA),
		fmt.Sprintf(`WITH RECURSIVE c(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM c WHERE i < %d)
			INSERT INTO whatsmeow_lid_map SELECT (8000000 + i), (7000000 + i) FROM c`, n),
	)

	if err := s.DeleteDevice(ctx, testDeviceA); err != nil {
		t.Fatalf("DeleteDevice: %v", err)
	}

	if got := lidPairs(t, s); len(got) != 0 {
		t.Errorf("%d pairs left, want none", len(got))
	}
}
