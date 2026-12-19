package securestore_test

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"go.mau.fi/whatsmeow/proto/waAdv"
	wastore "go.mau.fi/whatsmeow/store"
	"go.mau.fi/whatsmeow/types"

	"github.com/samber/whatsapp-mcp/internal/wa/securestore"
)

const (
	// testDeviceUserB is the second account's number (a reserved 555 number).
	testDeviceUserB = "15555550200"
	// testLIDOne, testPNOne and testPNTwo are fictional ids of two contacts.
	testLIDOne = "99990000201"
	testPNOne  = "15555550201"
	testPNTwo  = "15555550202"
	testLIDTwo = "99990000202"
)

func lid(user string) types.JID { return types.JID{User: user, Server: types.HiddenUserServer} }
func pn(user string) types.JID  { return types.JID{User: user, Server: types.DefaultUserServer} }

func deviceJIDB() types.JID {
	return types.JID{User: testDeviceUserB, Device: testDeviceID, Server: types.DefaultUserServer}
}

// saveDeviceAs creates and saves a device with the given JID through c.
func saveDeviceAs(t *testing.T, c *securestore.Container, jid types.JID) *wastore.Device {
	t.Helper()

	dev := c.NewDevice()
	dev.ID = &jid
	dev.Account = &waAdv.ADVSignedDeviceIdentity{
		Details:             []byte("details"),
		AccountSignature:    make([]byte, signatureLen),
		AccountSignatureKey: make([]byte, keyLen),
		DeviceSignature:     make([]byte, signatureLen),
	}

	if err := dev.Save(context.Background()); err != nil {
		t.Fatalf("Save: %v", err)
	}

	return dev
}

// twoAccounts returns the wrapper container and two saved devices on one file.
func twoAccounts(t *testing.T) (c *securestore.Container, a, b *wastore.Device, path string) {
	t.Helper()

	inner, path := openInner(t)
	c = wrapTest(inner, testKeyring(t, newKey(t)))

	return c, saveDeviceAs(t, c, deviceJID()), saveDeviceAs(t, c, deviceJIDB()), path
}

func rawCount(t *testing.T, path, query string, args ...any) int {
	t.Helper()

	db, err := sql.Open("sqlite", "file:"+path+"?mode=ro")
	if err != nil {
		t.Fatalf("open raw: %v", err)
	}

	defer func() { _ = db.Close() }()

	var n int
	if err := db.QueryRowContext(context.Background(), query, args...).Scan(&n); err != nil {
		t.Fatalf("%s: %v", query, err)
	}

	return n
}

func mustPut(t *testing.T, dev *wastore.Device, l, p types.JID) {
	t.Helper()

	if err := dev.LIDs.PutLIDMapping(context.Background(), l, p); err != nil {
		t.Fatalf("PutLIDMapping: %v", err)
	}
}

// TestLIDs_AccountsAreIsolated is the cross-account control of audit finding
// WA-1: a pair one account learns never answers another account's lookup, and
// two accounts may hold different pairs for the same id.
func TestLIDs_AccountsAreIsolated(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	c, a, b, path := twoAccounts(t)

	mustPut(t, a, lid(testLIDOne), pn(testPNOne))

	if got, err := b.LIDs.GetPNForLID(ctx, lid(testLIDOne)); err != nil || !got.IsEmpty() {
		t.Errorf("B GetPNForLID = %v, %v; want zero JID", got, err)
	}

	if got, err := b.LIDs.GetLIDForPN(ctx, pn(testPNOne)); err != nil || !got.IsEmpty() {
		t.Errorf("B GetLIDForPN = %v, %v; want zero JID", got, err)
	}

	if got, err := b.LIDs.GetManyLIDsForPNs(ctx, []types.JID{pn(testPNOne)}); err != nil || len(got) != 0 {
		t.Errorf("B GetManyLIDsForPNs = %v, %v; want none", got, err)
	}

	// B knows the same LID for another number, and the same number for another LID.
	mustPut(t, b, lid(testLIDOne), pn(testPNTwo))
	mustPut(t, b, lid(testLIDTwo), pn(testPNOne))

	// A overwrites its pair of that LID: B's answers stay.
	mustPut(t, a, lid(testLIDOne), pn(testPNTwo))

	if got, _ := b.LIDs.GetPNForLID(ctx, lid(testLIDOne)); got != pn(testPNTwo) {
		t.Errorf("B's LID one = %v after A's overwrite, want PN two", got)
	}

	if got, _ := b.LIDs.GetLIDForPN(ctx, pn(testPNOne)); got != lid(testLIDTwo) {
		t.Errorf("B's PN one = %v, want LID two", got)
	}

	if got, _ := a.LIDs.GetLIDForPN(ctx, pn(testPNOne)); !got.IsEmpty() {
		t.Errorf("A's PN one = %v after its own overwrite, want none", got)
	}

	// whatsmeow's shared table is never written.
	if n := rawCount(t, path, `SELECT count(*) FROM whatsmeow_lid_map`); n != 0 {
		t.Errorf("whatsmeow_lid_map holds %d rows, want 0", n)
	}

	_ = c
}

// accountStoreCheck returns a checker that fails unless a device holds its
// account's own LID store: not whatsmeow's shared map, and one whose pairs land
// in account_lid_map under the device's own JID.
func accountStoreCheck(t *testing.T, c *securestore.Container, path string) func(label string, dev *wastore.Device) {
	t.Helper()

	shared := wastore.LIDStore(c.LIDMap)

	return func(label string, dev *wastore.Device) {
		t.Helper()

		if dev.LIDs == nil || dev.LIDs == shared {
			t.Fatalf("%s: dev.LIDs = %T, want the account's store", label, dev.LIDs)
		}

		if err := dev.LIDs.PutLIDMapping(context.Background(), lid(label+"1"), pn(label+"2")); err != nil {
			t.Fatalf("%s: put: %v", label, err)
		}

		if n := rawCount(t, path, `SELECT count(*) FROM account_lid_map WHERE our_jid = ? AND lid = ?`, dev.ID.String(), label+"1"); n != 1 {
			t.Errorf("%s: pair not stored under the device's own JID", label)
		}
	}
}

// TestLIDs_EveryPathHandsOutTheAccountStore: no way of getting a device
// returns whatsmeow's shared map, not after the first save, a second save or
// a reload.
func TestLIDs_EveryPathHandsOutTheAccountStore(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	c, a, _, path := twoAccounts(t)
	check := accountStoreCheck(t, c, path)

	check("saved", a)

	if err := a.Save(ctx); err != nil {
		t.Fatalf("second Save: %v", err)
	}

	check("resaved", a)

	got, err := c.GetDevice(ctx, deviceJID())
	if err != nil || got == nil {
		t.Fatalf("GetDevice = %v, %v", got, err)
	}

	check("get", got)

	all, err := c.GetAllDevices(ctx)
	if err != nil || len(all) != 2 {
		t.Fatalf("GetAllDevices = %d, %v", len(all), err)
	}

	for i, d := range all {
		check("all"+string(rune('a'+i)), d)
	}

	first, err := c.GetFirstDevice(ctx)
	if err != nil {
		t.Fatalf("GetFirstDevice: %v", err)
	}

	check("first", first)
}

// TestLIDs_ApplyAndUnpairedDevice: Apply gives a device of the wrapper's
// container its account store; a device not yet paired has none, as in
// whatsmeow itself, and never the shared map.
func TestLIDs_ApplyAndUnpairedDevice(t *testing.T) {
	t.Parallel()

	c, _, _, path := twoAccounts(t)

	bare, err := c.Container.GetDevice(context.Background(), deviceJID())
	if err != nil || bare == nil {
		t.Fatalf("bare GetDevice = %v, %v", bare, err)
	}

	bare.Container = c

	if err := securestore.Apply(bare, testKeyring(t, newKey(t))); err != nil {
		t.Fatalf("Apply: %v", err)
	}

	accountStoreCheck(t, c, path)("apply", bare)

	if fresh := c.NewDevice(); fresh.LIDs != nil {
		t.Errorf("unpaired device LIDs = %T, want nil", fresh.LIDs)
	}
}

// TestLIDs_SecondDeviceSavedThroughWrapper: the first save of a device
// re-runs whatsmeow's initializeDevice, which installs the shared map; the
// wrapper puts the account store back before Save returns.
func TestLIDs_FirstSaveReplacesTheSharedMap(t *testing.T) {
	t.Parallel()

	c, _, b, _ := twoAccounts(t)

	if b.LIDs == wastore.LIDStore(c.LIDMap) {
		t.Fatal("device saved for the first time holds the shared map")
	}
}

// TestLIDs_MessageSecretAlternateLookup: whatsmeow's own fallback reads the
// shared table; the wrapper resolves the alternate id through the account's
// own pairs, and never through another account's.
func TestLIDs_MessageSecretAlternateLookup(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	_, a, b, _ := twoAccounts(t)

	chatPN, senderPN := pn(testPNOne), pn(testPNTwo)
	chatLID, senderLID := lid(testLIDOne), lid(testLIDTwo)

	if err := a.MsgSecrets.PutMessageSecret(ctx, chatPN, senderPN, "MSG1", []byte("secret-a")); err != nil {
		t.Fatalf("PutMessageSecret: %v", err)
	}

	mustPut(t, a, chatLID, chatPN)
	mustPut(t, a, senderLID, senderPN)

	// B holds the pairs of A's ids, but not the secret: B's own table has no row anyway.
	mustPut(t, b, chatLID, chatPN)

	for name, q := range map[string][2]types.JID{
		"exact":       {chatPN, senderPN},
		"chat lid":    {chatLID, senderPN},
		"sender lid":  {chatPN, senderLID},
		"both lid":    {chatLID, senderLID},
		"with device": {{User: testLIDOne, Device: 4, Server: types.HiddenUserServer}, senderLID},
	} {
		got, realSender, err := a.MsgSecrets.GetMessageSecret(ctx, q[0], q[1], "MSG1")
		if err != nil || string(got) != "secret-a" {
			t.Errorf("A %s: secret = %q, %v; want secret-a", name, got, err)
		}

		if realSender != senderPN {
			t.Errorf("A %s: real sender = %v, want the stored one", name, realSender)
		}
	}

	if got, _, err := a.MsgSecrets.GetMessageSecret(ctx, chatLID, senderLID, "OTHER"); err != nil || got != nil {
		t.Errorf("unknown message id = %q, %v; want nil", got, err)
	}

	// Cross-account control: only B holds the pair that would bridge the ids.
	if err := b.MsgSecrets.PutMessageSecret(ctx, pn("15555550301"), pn("15555550302"), "MSG2", []byte("secret-b")); err != nil {
		t.Fatalf("PutMessageSecret: %v", err)
	}

	mustPut(t, a, lid("99990000301"), pn("15555550301"))

	if got, _, _ := b.MsgSecrets.GetMessageSecret(ctx, lid("99990000301"), pn("15555550302"), "MSG2"); got != nil {
		t.Errorf("B resolved an id through A's pair: %q", got)
	}

	mustPut(t, b, lid("99990000301"), pn("15555550301"))

	if got, _, _ := b.MsgSecrets.GetMessageSecret(ctx, lid("99990000301"), pn("15555550302"), "MSG2"); string(got) != "secret-b" {
		t.Errorf("B through its own pair = %q, want secret-b", got)
	}
}

// TestLIDs_PrivacyTokenAlternateLookup: the token stored under either id is
// found through the account's own pair; with both, the newer wins.
func TestLIDs_PrivacyTokenAlternateLookup(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	_, a, b, _ := twoAccounts(t)

	old := time.Unix(1_700_000_000, 0)
	newer := old.Add(time.Hour)

	if err := a.PrivacyTokens.PutPrivacyTokens(ctx, wastore.PrivacyToken{User: pn(testPNOne), Token: []byte("tok-pn"), Timestamp: old}); err != nil {
		t.Fatalf("PutPrivacyTokens: %v", err)
	}

	// Another account holds the pair, not A: no bridge.
	mustPut(t, b, lid(testLIDOne), pn(testPNOne))

	if tok, err := a.PrivacyTokens.GetPrivacyToken(ctx, lid(testLIDOne)); err != nil || tok != nil {
		t.Fatalf("A through B's pair = %v, %v; want none", tok, err)
	}

	mustPut(t, a, lid(testLIDOne), pn(testPNOne))

	tok, err := a.PrivacyTokens.GetPrivacyToken(ctx, lid(testLIDOne))
	if err != nil || tok == nil || string(tok.Token) != "tok-pn" {
		t.Fatalf("A through its pair = %v, %v; want the PN token", tok, err)
	}

	if tok.User != lid(testLIDOne) {
		t.Errorf("token user = %v, want the id asked", tok.User)
	}

	if err := a.PrivacyTokens.PutPrivacyTokens(ctx, wastore.PrivacyToken{User: lid(testLIDOne), Token: []byte("tok-lid"), Timestamp: newer}); err != nil {
		t.Fatalf("PutPrivacyTokens: %v", err)
	}

	for _, who := range []types.JID{lid(testLIDOne), pn(testPNOne)} {
		got, err := a.PrivacyTokens.GetPrivacyToken(ctx, who)
		if err != nil || got == nil || string(got.Token) != "tok-lid" {
			t.Errorf("both stored, asked %v: %v, %v; want the newer (LID) token", who, got, err)
		}
	}

	newerPNToken(t, a, newer)
}

// newerPNToken stores a token under the PN newer than the LID one and checks the
// lookup by LID returns it, then that another kind of id is looked up as is.
func newerPNToken(t *testing.T, a *wastore.Device, newer time.Time) {
	t.Helper()

	ctx := context.Background()

	// The PN token is the newer one now.
	if err := a.PrivacyTokens.PutPrivacyTokens(ctx, wastore.PrivacyToken{User: pn(testPNOne), Token: []byte("tok-pn2"), Timestamp: newer.Add(time.Hour)}); err != nil {
		t.Fatalf("PutPrivacyTokens: %v", err)
	}

	if got, _ := a.PrivacyTokens.GetPrivacyToken(ctx, lid(testLIDOne)); got == nil || string(got.Token) != "tok-pn2" {
		t.Errorf("asked by LID after a newer PN token: %v, want tok-pn2", got)
	}

	// An id of another kind is looked up as is.
	grp := types.JID{User: "120363000000000001", Server: types.GroupServer}
	if got, err := a.PrivacyTokens.GetPrivacyToken(ctx, grp); err != nil || got != nil {
		t.Errorf("group id = %v, %v; want none", got, err)
	}
}
