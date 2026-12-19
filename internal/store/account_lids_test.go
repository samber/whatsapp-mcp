package store

import (
	"context"
	"path/filepath"
	"strconv"
	"testing"

	wastore "go.mau.fi/whatsmeow/store"
	"go.mau.fi/whatsmeow/types"
)

func lidJID(user string) types.JID { return types.JID{User: user, Server: types.HiddenUserServer} }
func pnJID(user string) types.JID  { return types.JID{User: user, Server: types.DefaultUserServer} }

func mustDevice(t *testing.T, s string) types.JID {
	t.Helper()

	j, err := types.ParseJID(s)
	if err != nil {
		t.Fatalf("ParseJID: %v", err)
	}

	return j
}

func TestAccountLIDs_PutAndGet(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	s := openTemp(t)
	a := s.AccountLIDs(mustDevice(t, testDeviceA))

	if err := a.PutLIDMapping(ctx, lidJID("l1"), pnJID("p1")); err != nil {
		t.Fatalf("PutLIDMapping: %v", err)
	}

	pn, err := a.GetPNForLID(ctx, types.JID{User: "l1", Device: 3, Server: types.HiddenUserServer})
	if err != nil || pn != (types.JID{User: "p1", Device: 3, Server: types.DefaultUserServer}) {
		t.Errorf("GetPNForLID = %v, %v; want p1:3 with the device part kept", pn, err)
	}

	lid, err := a.GetLIDForPN(ctx, pnJID("p1"))
	if err != nil || lid != lidJID("l1") {
		t.Errorf("GetLIDForPN = %v, %v", lid, err)
	}

	if got, err := a.GetPNForLID(ctx, lidJID("unknown")); err != nil || !got.IsEmpty() {
		t.Errorf("unknown lid = %v, %v; want zero JID, nil", got, err)
	}

	if _, err := a.GetPNForLID(ctx, pnJID("p1")); err == nil {
		t.Error("GetPNForLID with a phone-number JID: want error")
	}

	if _, err := a.GetLIDForPN(ctx, lidJID("l1")); err == nil {
		t.Error("GetLIDForPN with a LID JID: want error")
	}

	if err := a.PutLIDMapping(ctx, pnJID("x"), pnJID("y")); err == nil {
		t.Error("PutLIDMapping with bad servers: want error")
	}
}

func TestAccountLIDs_PutMovesPNAndManyIsChunked(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	s := openTemp(t)
	a := s.AccountLIDs(mustDevice(t, testDeviceA))

	// Remapping a number to a new lid drops the old lid's row.
	for _, l := range []string{"old", "new"} {
		if err := a.PutLIDMapping(ctx, lidJID(l), pnJID("p1")); err != nil {
			t.Fatalf("PutLIDMapping: %v", err)
		}
	}

	if got, _ := a.GetPNForLID(ctx, lidJID("old")); !got.IsEmpty() {
		t.Errorf("old lid still maps to %v", got)
	}

	if got, _ := a.GetLIDForPN(ctx, pnJID("p1")); got != lidJID("new") {
		t.Errorf("pn maps to %v, want new", got)
	}

	// More pairs than one IN list may hold, plus an invalid entry that is skipped.
	const n = lidQueryChunk*2 + 7

	maps := make([]wastore.LIDMapping, 0, n+1)
	pns := make([]types.JID, 0, n)

	for i := range n {
		pn := pnJID("pn" + itoa(i))
		pns = append(pns, types.JID{User: pn.User, Device: 2, Server: pn.Server})
		maps = append(maps, wastore.LIDMapping{LID: lidJID("lid" + itoa(i)), PN: pn})
	}

	maps = append(maps, wastore.LIDMapping{LID: pnJID("bad"), PN: pnJID("bad")})

	if err := a.PutManyLIDMappings(ctx, maps); err != nil {
		t.Fatalf("PutManyLIDMappings: %v", err)
	}

	got, err := a.GetManyLIDsForPNs(ctx, append(pns, lidJID("notapn")))
	if err != nil || len(got) != n {
		t.Fatalf("GetManyLIDsForPNs = %d entries, %v; want %d", len(got), err, n)
	}

	want := types.JID{User: "lid5", Device: 2, Server: types.HiddenUserServer}
	if got[pns[5]] != want {
		t.Errorf("entry 5 = %v, want %v", got[pns[5]], want)
	}

	if res, err := a.GetManyLIDsForPNs(ctx, nil); err != nil || res != nil {
		t.Errorf("empty input = %v, %v; want nil, nil", res, err)
	}
}

func TestAccountLIDs_AccountsAreIsolated(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	s := openTemp(t)
	a := s.AccountLIDs(mustDevice(t, testDeviceA))
	b := s.AccountLIDs(mustDevice(t, testDeviceB))

	if err := a.PutLIDMapping(ctx, lidJID("l1"), pnJID("pA")); err != nil {
		t.Fatal(err)
	}

	if got, _ := b.GetPNForLID(ctx, lidJID("l1")); !got.IsEmpty() {
		t.Errorf("B reads A's pair: %v", got)
	}

	if got, _ := b.GetLIDForPN(ctx, pnJID("pA")); !got.IsEmpty() {
		t.Errorf("B reads A's pair by number: %v", got)
	}

	if got, _ := b.GetManyLIDsForPNs(ctx, []types.JID{pnJID("pA")}); len(got) != 0 {
		t.Errorf("B reads A's pair in a batch: %v", got)
	}

	// B knows the same lid for another number and the same number for another lid.
	if err := b.PutLIDMapping(ctx, lidJID("l1"), pnJID("pB")); err != nil {
		t.Fatal(err)
	}

	if err := b.PutLIDMapping(ctx, lidJID("l2"), pnJID("pA")); err != nil {
		t.Fatal(err)
	}

	// A overwrites its own pair: B's answers do not move.
	if err := a.PutLIDMapping(ctx, lidJID("l1"), pnJID("pX")); err != nil {
		t.Fatal(err)
	}

	if got, _ := b.GetPNForLID(ctx, lidJID("l1")); got != pnJID("pB") {
		t.Errorf("B's l1 = %v after A's overwrite, want pB", got)
	}

	if got, _ := b.GetLIDForPN(ctx, pnJID("pA")); got != lidJID("l2") {
		t.Errorf("B's pA = %v, want l2", got)
	}

	if got, _ := a.GetLIDForPN(ctx, pnJID("pA")); !got.IsEmpty() {
		t.Errorf("A still maps pA: %v", got)
	}
}

func itoa(i int) string { return strconv.Itoa(i) }

func countRows(t *testing.T, s *Store, query string, args ...any) int {
	t.Helper()

	var n int
	if err := s.wmDB.QueryRowContext(context.Background(), query, args...).Scan(&n); err != nil {
		t.Fatalf("%s: %v", query, err)
	}

	return n
}

// TestWhatsmeowContainer_EmptiesSharedLIDMapAtStart: rows the shared table
// held cannot be attributed to an account and may be forged, so every start
// drops them; the account stores never write there.
func TestWhatsmeowContainer_EmptiesSharedLIDMapAtStart(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "db.sqlite")

	first, err := Open(ctx, path, mustKeyring(t, testKeyA))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	if _, err := first.WhatsmeowContainer(nil); err != nil {
		t.Fatalf("WhatsmeowContainer: %v", err)
	}

	if _, err := first.wmDB.ExecContext(ctx, `INSERT INTO whatsmeow_lid_map (lid, pn) VALUES ('l1', 'p1'), ('l2', 'p2')`); err != nil {
		t.Fatalf("seed: %v", err)
	}

	if err := first.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	s := openAt(t, path, testKeyA)

	if _, err := s.WhatsmeowContainer(nil); err != nil {
		t.Fatalf("WhatsmeowContainer: %v", err)
	}

	if n := countRows(t, s, `SELECT count(*) FROM whatsmeow_lid_map`); n != 0 {
		t.Fatalf("whatsmeow_lid_map holds %d rows after start, want 0", n)
	}

	for _, d := range []string{testDeviceA, testDeviceB} {
		if err := s.AccountLIDs(mustDevice(t, d)).PutLIDMapping(ctx, lidJID("l1"), pnJID("p1")); err != nil {
			t.Fatal(err)
		}
	}

	if n := countRows(t, s, `SELECT count(*) FROM whatsmeow_lid_map`); n != 0 {
		t.Errorf("whatsmeow_lid_map holds %d rows after puts, want 0", n)
	}
}

// TestDeleteDevice_RemovesOnlyItsAccountLIDRows: the rows of the deleted
// device go, the other device's stay; the sweep drops rows of a device that no
// longer exists.
func TestDeleteDevice_RemovesOnlyItsAccountLIDRows(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	s := newPurgeStore(t)

	for _, d := range []string{testDeviceA, testDeviceB} {
		if err := s.AccountLIDs(mustDevice(t, d)).PutLIDMapping(ctx, lidJID("l1"), pnJID("p1")); err != nil {
			t.Fatal(err)
		}
	}

	if err := s.DeleteDevice(ctx, testDeviceA); err != nil {
		t.Fatalf("DeleteDevice: %v", err)
	}

	if n := countRows(t, s, `SELECT count(*) FROM account_lid_map WHERE our_jid = ?`, testDeviceA); n != 0 {
		t.Errorf("deleted device keeps %d LID rows", n)
	}

	if n := countRows(t, s, `SELECT count(*) FROM account_lid_map WHERE our_jid = ?`, testDeviceB); n != 1 {
		t.Errorf("other device holds %d LID rows, want 1", n)
	}

	// A row left by a deletion that failed halfway is swept with the device gone.
	if _, err := s.wmDB.ExecContext(ctx, `INSERT INTO account_lid_map (our_jid, lid, pn) VALUES (?, 'x', 'y')`, testDeviceA); err != nil {
		t.Fatal(err)
	}

	if err := s.PurgeUnreferenced(ctx); err != nil {
		t.Fatalf("PurgeUnreferenced: %v", err)
	}

	if n := countRows(t, s, `SELECT count(*) FROM account_lid_map`); n != 1 {
		t.Errorf("after the sweep %d LID rows remain, want only the live device's 1", n)
	}
}
