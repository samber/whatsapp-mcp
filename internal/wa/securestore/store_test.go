package securestore_test

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/binary"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"go.mau.fi/whatsmeow/proto/waAdv"
	wastore "go.mau.fi/whatsmeow/store"
	"go.mau.fi/whatsmeow/store/sqlstore"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/util/keys"

	"github.com/samber/whatsapp-mcp/internal/crypto"
	"github.com/samber/whatsapp-mcp/internal/store"
	"github.com/samber/whatsapp-mcp/internal/wa/securestore"
)

const (
	// testDeviceUser is the device's account number: a fictional number in the reserved 555 range.
	testDeviceUser = "15555550100"
	// testDeviceID is the linked-device index whatsmeow appends to the account JID.
	testDeviceID = 7
	// testPeer is a contact's Signal address user (a reserved 555 number).
	testPeer = "15555550111"
	// testPeerLID is the same contact's LID user.
	testPeerLID = "99990000111"
	// testGroup is a group chat id for sender keys.
	testGroup = "120363000000000001@g.us"
	// signatureLen and keyLen match the CHECK constraints of whatsmeow_device.
	signatureLen = 64
	keyLen       = 32
)

// TestMain signs once before any parallel test: libsignal sets its global
// logger lazily on the first signature without a lock, so the first
// concurrent NewDevice calls race on it.
func TestMain(m *testing.M) {
	keys.NewKeyPair().CreateSignedPreKey(1)
	os.Exit(m.Run())
}

// testKeyring parses a keyring of the given ids, each with a fresh random key,
// in order (the first is active).
func testKeyring(t *testing.T, entries ...string) *crypto.Keyring {
	t.Helper()

	kr, err := crypto.ParseKeyring(strings.Join(entries, ","))
	if err != nil {
		t.Fatalf("ParseKeyring: %v", err)
	}

	return kr
}

// newKey returns a random keyring entry.
func newKey(t *testing.T) string {
	t.Helper()

	entry, err := crypto.GenerateKey()
	if err != nil {
		t.Fatalf("GenerateKey: %v", err)
	}

	return entry
}

// openInner opens a fresh database and returns whatsmeow's unwrapped container
// on it, plus the file path.
func openInner(t *testing.T) (*sqlstore.Container, string) {
	t.Helper()

	path := filepath.Join(t.TempDir(), "db.sqlite")

	st, err := store.OpenWithLogger(context.Background(), path, testKeyring(t, newKey(t)), slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}

	t.Cleanup(func() {
		if err := st.Close(); err != nil {
			t.Errorf("store.Close: %v", err)
		}
	})

	c, err := st.WhatsmeowContainer(nil)
	if err != nil {
		t.Fatalf("WhatsmeowContainer: %v", err)
	}

	pool, err := st.WhatsmeowPool()
	if err != nil {
		t.Fatalf("WhatsmeowPool: %v", err)
	}

	testLIDs.Store(c, testWiring{lids: st.AccountLIDs, db: pool})

	return c, path
}

// testWiring is what wrapTest needs from the store a test container was opened
// on: its per-account LID store factory and its whatsmeow pool.
type testWiring struct {
	lids func(types.JID) wastore.LIDStore
	db   *sql.DB
}

// testLIDs maps a test container to its testWiring, so wrapTest wraps it the
// way OpenContainer does.
var testLIDs sync.Map

// wrapTest is securestore.WrapContainer with the account LID stores and pool of inner's database.
func wrapTest(inner *sqlstore.Container, kr *crypto.Keyring) *securestore.Container {
	v, ok := testLIDs.Load(inner)
	if !ok {
		panic("wrapTest: container not opened by openInner")
	}

	w, ok := v.(testWiring)
	if !ok {
		panic("wrapTest: registered wiring has an unexpected type")
	}

	return securestore.WrapContainer(inner, kr, w.lids, w.db)
}

func deviceJID() types.JID {
	return types.JID{User: testDeviceUser, Device: testDeviceID, Server: types.DefaultUserServer}
}

// saveNewDevice creates and saves a device through c, as pairing does.
func saveNewDevice(t *testing.T, c interface{ NewDevice() *wastore.Device }) *wastore.Device {
	t.Helper()

	dev := c.NewDevice()
	jid := deviceJID()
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

// wrappedDevice opens a database and returns a saved device whose stores go
// through the wrapper, with the wrapper's container and the file path.
func wrappedDevice(t *testing.T, kr *crypto.Keyring) (*wastore.Device, *securestore.Container, string) {
	t.Helper()

	inner, path := openInner(t)
	c := wrapTest(inner, kr)

	return saveNewDevice(t, c), c, path
}

// readDBFile reads the database file's bytes.
func readDBFile(path string) ([]byte, error) {
	return os.ReadFile(filepath.Clean(path))
}

// rawColumn reads every non-NULL value of table.column with a plain SQLite
// reader, bypassing whatsmeow and the wrapper.
func rawColumn(t *testing.T, path, table, column string) [][]byte {
	t.Helper()

	db, err := sql.Open("sqlite", "file:"+path+"?mode=ro")
	if err != nil {
		t.Fatalf("open raw: %v", err)
	}
	defer func() { _ = db.Close() }()

	rows, err := db.QueryContext(context.Background(), fmt.Sprintf("SELECT %s FROM %s WHERE %s IS NOT NULL", column, table, column))
	if err != nil {
		t.Fatalf("raw select %s.%s: %v", table, column, err)
	}
	defer func() { _ = rows.Close() }()

	var out [][]byte

	for rows.Next() {
		var v []byte
		if err := rows.Scan(&v); err != nil {
			t.Fatalf("raw scan: %v", err)
		}

		out = append(out, v)
	}

	if err := rows.Err(); err != nil {
		t.Fatalf("raw rows: %v", err)
	}

	return out
}

// rawExec runs a statement on the file with a plain SQLite writer.
func rawExec(t *testing.T, path, query string, args ...any) {
	t.Helper()

	db, err := sql.Open("sqlite", path+"?_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatalf("open raw: %v", err)
	}
	defer func() { _ = db.Close() }()

	if _, err := db.ExecContext(context.Background(), query, args...); err != nil {
		t.Fatalf("raw exec: %v", err)
	}
}

// assertSealed checks every stored value of table.column opens with kr under
// that table and column and none equals a plaintext.
func assertSealed(t *testing.T, kr *crypto.Keyring, path, table, column string, plaintexts ...[]byte) {
	t.Helper()

	values := rawColumn(t, path, table, column)
	if len(values) == 0 {
		t.Fatalf("%s.%s: no stored value", table, column)
	}

	for _, v := range values {
		for _, p := range plaintexts {
			if len(p) > 0 && bytes.Contains(v, p) {
				t.Errorf("%s.%s holds a plaintext", table, column)
			}
		}

		if _, err := kr.DecryptBlob(v, table, column); err != nil {
			t.Errorf("%s.%s: stored value does not open under its own table and column: %v", table, column, err)
		}
	}
}

func TestSecureStore_SessionRoundTrip(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	kr := testKeyring(t, newKey(t))
	dev, _, path := wrappedDevice(t, kr)

	one, two, empty := []byte("ratchet one"), []byte("ratchet two"), []byte{}
	if err := dev.Sessions.PutSession(ctx, testPeer+":0", one); err != nil {
		t.Fatalf("PutSession: %v", err)
	}

	if err := dev.Sessions.PutManySessions(ctx, map[string][]byte{testPeer + ":1": two, testPeer + ":2": empty}); err != nil {
		t.Fatalf("PutManySessions: %v", err)
	}

	got, err := dev.Sessions.GetSession(ctx, testPeer+":0")
	if err != nil || !bytes.Equal(got, one) {
		t.Fatalf("GetSession = %q, %v; want %q", got, err, one)
	}

	checkManySessions(t, dev, one, two)

	if has, err := dev.Sessions.HasSession(ctx, testPeer+":1"); err != nil || !has {
		t.Errorf("HasSession = %t, %v", has, err)
	}

	assertSealed(t, kr, path, "whatsmeow_sessions", "session", one, two)
}

// checkManySessions reads back the sessions the round-trip test stored at
// :0 (one), :1 (two) and :2 (empty), plus the missing :9.
func checkManySessions(t *testing.T, dev *wastore.Device, one, two []byte) {
	t.Helper()

	many, err := dev.Sessions.GetManySessions(context.Background(), []string{testPeer + ":0", testPeer + ":1", testPeer + ":2", testPeer + ":9"})
	if err != nil {
		t.Fatalf("GetManySessions: %v", err)
	}

	if !bytes.Equal(many[testPeer+":0"], one) || !bytes.Equal(many[testPeer+":1"], two) {
		t.Errorf("GetManySessions = %q", many)
	}

	if v, ok := many[testPeer+":2"]; !ok || v == nil || len(v) != 0 {
		t.Errorf("stored empty session = %q (present %t), want empty, not nil", v, ok)
	}

	if v, ok := many[testPeer+":9"]; !ok || v != nil {
		t.Errorf("missing session = %q (present %t), want nil entry", v, ok)
	}
}

func TestSecureStore_SenderKeyRoundTrip(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	kr := testKeyring(t, newKey(t))
	dev, _, path := wrappedDevice(t, kr)

	key := []byte("group chain key")
	if err := dev.SenderKeys.PutSenderKey(ctx, testGroup, testPeer+":0", key); err != nil {
		t.Fatalf("PutSenderKey: %v", err)
	}

	got, err := dev.SenderKeys.GetSenderKey(ctx, testGroup, testPeer+":0")
	if err != nil || !bytes.Equal(got, key) {
		t.Fatalf("GetSenderKey = %q, %v", got, err)
	}

	assertSealed(t, kr, path, "whatsmeow_sender_keys", "sender_key", key)
}

func sameSyncKey(a, b wastore.AppStateSyncKey) bool {
	return bytes.Equal(a.Data, b.Data) && bytes.Equal(a.Fingerprint, b.Fingerprint) && a.Timestamp == b.Timestamp
}

func TestSecureStore_AppStateSyncKeyRoundTrip(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	kr := testKeyring(t, newKey(t))
	dev, _, path := wrappedDevice(t, kr)

	older := wastore.AppStateSyncKey{Data: []byte("older sync key"), Fingerprint: []byte("fp1"), Timestamp: 1}
	newer := wastore.AppStateSyncKey{Data: []byte("newer sync key"), Fingerprint: []byte("fp2"), Timestamp: 2}

	if err := dev.AppStateKeys.PutAppStateSyncKey(ctx, []byte("id-1"), older); err != nil {
		t.Fatalf("PutAppStateSyncKey: %v", err)
	}

	if err := dev.AppStateKeys.PutAppStateSyncKey(ctx, []byte("id-2"), newer); err != nil {
		t.Fatalf("PutAppStateSyncKey: %v", err)
	}

	got, err := dev.AppStateKeys.GetAppStateSyncKey(ctx, []byte("id-1"))
	if err != nil || got == nil || !sameSyncKey(*got, older) {
		t.Fatalf("GetAppStateSyncKey = %+v, %v", got, err)
	}

	all, err := dev.AppStateKeys.GetAllAppStateSyncKeys(ctx)
	if err != nil || len(all) != 2 || !sameSyncKey(*all[0], newer) || !sameSyncKey(*all[1], older) {
		t.Fatalf("GetAllAppStateSyncKeys = %+v, %v", all, err)
	}

	if id, err := dev.AppStateKeys.GetLatestAppStateSyncKeyID(ctx); err != nil || string(id) != "id-2" {
		t.Errorf("GetLatestAppStateSyncKeyID = %q, %v", id, err)
	}

	assertSealed(t, kr, path, "whatsmeow_app_state_sync_keys", "key_data", older.Data, newer.Data)
}

func TestSecureStore_MessageSecretRoundTrip(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	kr := testKeyring(t, newKey(t))
	dev, _, path := wrappedDevice(t, kr)

	chat := types.NewJID(testPeer, types.DefaultUserServer)
	one, two := []byte("message secret one"), []byte("message secret two")

	if err := dev.MsgSecrets.PutMessageSecret(ctx, chat, chat, "MSG1", one); err != nil {
		t.Fatalf("PutMessageSecret: %v", err)
	}

	if err := dev.MsgSecrets.PutMessageSecrets(ctx, []wastore.MessageSecretInsert{
		{Chat: chat, Sender: chat, ID: "MSG2", Secret: two},
		{Chat: chat, Sender: chat, ID: "SKIPPED", Secret: nil},
	}); err != nil {
		t.Fatalf("PutMessageSecrets: %v", err)
	}

	for id, want := range map[types.MessageID][]byte{"MSG1": one, "MSG2": two} {
		got, sender, err := dev.MsgSecrets.GetMessageSecret(ctx, chat, chat, id)
		if err != nil || !bytes.Equal(got, want) || sender != chat {
			t.Errorf("GetMessageSecret(%s) = %q, %v, %v", id, got, sender, err)
		}
	}

	if got, _, err := dev.MsgSecrets.GetMessageSecret(ctx, chat, chat, "SKIPPED"); err != nil || got != nil {
		t.Errorf("an empty secret in a batch is skipped as whatsmeow does: got %q, %v", got, err)
	}

	assertSealed(t, kr, path, "whatsmeow_message_secrets", "key", one, two)
}

func TestSecureStore_PrivacyTokenRoundTrip(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	kr := testKeyring(t, newKey(t))
	dev, _, path := wrappedDevice(t, kr)

	peer := types.NewJID(testPeer, types.DefaultUserServer)
	other := types.NewJID(testPeerLID, types.DefaultUserServer)
	ts := time.Unix(1_700_000_000, 0)
	tok := []byte("privacy token")
	tok2 := []byte("second token")

	if err := dev.PrivacyTokens.PutPrivacyTokens(ctx,
		wastore.PrivacyToken{User: peer, Token: tok, Timestamp: ts},
		wastore.PrivacyToken{User: other, Token: tok2, Timestamp: ts, SenderTimestamp: ts}); err != nil {
		t.Fatalf("PutPrivacyTokens: %v", err)
	}

	got, err := dev.PrivacyTokens.GetPrivacyToken(ctx, peer)
	if err != nil || got == nil || !bytes.Equal(got.Token, tok) || !got.Timestamp.Equal(ts) || got.User != peer {
		t.Fatalf("GetPrivacyToken = %+v, %v", got, err)
	}

	got, err = dev.PrivacyTokens.GetPrivacyToken(ctx, other)
	if err != nil || got == nil || !bytes.Equal(got.Token, tok2) || !got.SenderTimestamp.Equal(ts) {
		t.Fatalf("GetPrivacyToken(other) = %+v, %v", got, err)
	}

	assertSealed(t, kr, path, "whatsmeow_privacy_tokens", "token", tok, tok2)
}

func TestSecureStore_NCTSaltRoundTrip(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	kr := testKeyring(t, newKey(t))
	dev, _, path := wrappedDevice(t, kr)

	salt := []byte("nct salt value")
	if err := dev.NCTSalt.PutNCTSalt(ctx, salt); err != nil {
		t.Fatalf("PutNCTSalt: %v", err)
	}

	got, err := dev.NCTSalt.GetNCTSalt(ctx)
	if err != nil || !bytes.Equal(got, salt) {
		t.Fatalf("GetNCTSalt = %q, %v", got, err)
	}

	assertSealed(t, kr, path, "whatsmeow_nct_salt", "salt", salt)

	if err := dev.NCTSalt.DeleteNCTSalt(ctx); err != nil {
		t.Fatalf("DeleteNCTSalt: %v", err)
	}

	if got, err := dev.NCTSalt.GetNCTSalt(ctx); err != nil || got != nil {
		t.Errorf("after delete: %q, %v", got, err)
	}
}

func TestSecureStore_MissingRowReturnsNil(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	dev, _, _ := wrappedDevice(t, testKeyring(t, newKey(t)))
	peer := types.NewJID(testPeer, types.DefaultUserServer)

	// Each read returns whether its result is empty (nil, or no entry).
	reads := map[string]func() (bool, error){
		"GetSession": func() (bool, error) { v, err := dev.Sessions.GetSession(ctx, "nobody:0"); return v == nil, err },
		"GetSenderKey": func() (bool, error) {
			v, err := dev.SenderKeys.GetSenderKey(ctx, testGroup, "nobody:0")
			return v == nil, err
		},
		"GetAppStateSyncKey": func() (bool, error) {
			v, err := dev.AppStateKeys.GetAppStateSyncKey(ctx, []byte("none"))
			return v == nil, err
		},
		"GetAllAppStateSyncKeys": func() (bool, error) {
			v, err := dev.AppStateKeys.GetAllAppStateSyncKeys(ctx)
			return len(v) == 0, err
		},
		"GetMessageSecret": func() (bool, error) {
			v, _, err := dev.MsgSecrets.GetMessageSecret(ctx, peer, peer, "none")
			return v == nil, err
		},
		"GetPrivacyToken": func() (bool, error) {
			v, err := dev.PrivacyTokens.GetPrivacyToken(ctx, peer)
			return v == nil, err
		},
		"GetNCTSalt": func() (bool, error) { v, err := dev.NCTSalt.GetNCTSalt(ctx); return v == nil, err },
		"GetManySessions(nil)": func() (bool, error) {
			v, err := dev.Sessions.GetManySessions(ctx, nil)
			return v == nil, err
		},
	}

	for name, read := range reads {
		if empty, err := read(); err != nil || !empty {
			t.Errorf("%s: empty = %t, err = %v; want empty, nil", name, empty, err)
		}
	}
}

func TestSecureStore_PlaintextValueRefused(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	our := deviceJID().String()
	peer := types.NewJID(testPeer, types.DefaultUserServer)
	secret := []byte("plaintext-secret-bytes")

	cases := []struct {
		table, column string
		insert        string
		args          []any
		read          func(*wastore.Device) error
	}{
		{
			"whatsmeow_sessions", "session",
			`INSERT INTO whatsmeow_sessions (our_jid, their_id, session) VALUES (?, ?, ?)`,
			[]any{our, testPeer + ":0", secret},
			func(d *wastore.Device) error { _, err := d.Sessions.GetSession(ctx, testPeer+":0"); return err },
		},
		{
			"whatsmeow_sessions", "session",
			`INSERT INTO whatsmeow_sessions (our_jid, their_id, session) VALUES (?, ?, ?)`,
			[]any{our, testPeer + ":0", secret},
			func(d *wastore.Device) error {
				_, err := d.Sessions.GetManySessions(ctx, []string{testPeer + ":0"})
				return err
			},
		},
		{
			"whatsmeow_sender_keys", "sender_key",
			`INSERT INTO whatsmeow_sender_keys (our_jid, chat_id, sender_id, sender_key) VALUES (?, ?, ?, ?)`,
			[]any{our, testGroup, testPeer + ":0", secret},
			func(d *wastore.Device) error {
				_, err := d.SenderKeys.GetSenderKey(ctx, testGroup, testPeer+":0")
				return err
			},
		},
		{
			"whatsmeow_app_state_sync_keys", "key_data",
			`INSERT INTO whatsmeow_app_state_sync_keys (jid, key_id, key_data, timestamp, fingerprint) VALUES (?, ?, ?, 1, x'00')`,
			[]any{our, []byte("id"), secret},
			func(d *wastore.Device) error {
				_, err := d.AppStateKeys.GetAppStateSyncKey(ctx, []byte("id"))
				return err
			},
		},
		{
			"whatsmeow_app_state_sync_keys", "key_data",
			`INSERT INTO whatsmeow_app_state_sync_keys (jid, key_id, key_data, timestamp, fingerprint) VALUES (?, ?, ?, 1, x'00')`,
			[]any{our, []byte("id"), secret},
			func(d *wastore.Device) error { _, err := d.AppStateKeys.GetAllAppStateSyncKeys(ctx); return err },
		},
		{
			"whatsmeow_message_secrets", "key",
			`INSERT INTO whatsmeow_message_secrets (our_jid, chat_jid, sender_jid, message_id, key) VALUES (?, ?, ?, 'M', ?)`,
			[]any{our, peer.String(), peer.String(), secret},
			func(d *wastore.Device) error {
				_, _, err := d.MsgSecrets.GetMessageSecret(ctx, peer, peer, "M")
				return err
			},
		},
		{
			"whatsmeow_privacy_tokens", "token",
			`INSERT INTO whatsmeow_privacy_tokens (our_jid, their_jid, token, timestamp) VALUES (?, ?, ?, 1)`,
			[]any{our, peer.String(), secret},
			func(d *wastore.Device) error { _, err := d.PrivacyTokens.GetPrivacyToken(ctx, peer); return err },
		},
		{
			"whatsmeow_nct_salt", "salt",
			`INSERT INTO whatsmeow_nct_salt (our_jid, salt) VALUES (?, ?)`,
			[]any{our, secret},
			func(d *wastore.Device) error { _, err := d.NCTSalt.GetNCTSalt(ctx); return err },
		},
	}

	for _, tc := range cases {
		t.Run(tc.table, func(t *testing.T) {
			t.Parallel()

			dev, _, path := wrappedDevice(t, testKeyring(t, newKey(t)))
			rawExec(t, path, tc.insert, tc.args...)

			err := tc.read(dev)
			if !errors.Is(err, securestore.ErrUnreadable) {
				t.Fatalf("err = %v, want ErrUnreadable", err)
			}

			msg := err.Error()
			if !strings.Contains(msg, tc.table+"."+tc.column) {
				t.Errorf("error %q does not name %s.%s", msg, tc.table, tc.column)
			}

			for _, leak := range []string{string(secret), testPeer, testDeviceUser} {
				if strings.Contains(msg, leak) {
					t.Errorf("error %q quotes a value or an address", msg)
				}
			}
		})
	}
}

func TestSecureStore_MigratePNToLIDStillDecrypts(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	kr := testKeyring(t, newKey(t))
	dev, _, _ := wrappedDevice(t, kr)

	pn := types.NewJID(testPeer, types.DefaultUserServer)
	lid := types.NewJID(testPeerLID, types.HiddenUserServer)
	pnAddr := pn.SignalAddressUser() + ":0"
	lidAddr := lid.SignalAddressUser() + ":0"
	session, senderKey := []byte("ratchet before migration"), []byte("chain before migration")

	if err := dev.Sessions.PutSession(ctx, pnAddr, session); err != nil {
		t.Fatalf("PutSession: %v", err)
	}

	if err := dev.SenderKeys.PutSenderKey(ctx, testGroup, pnAddr, senderKey); err != nil {
		t.Fatalf("PutSenderKey: %v", err)
	}

	if err := dev.Sessions.MigratePNToLID(ctx, pn, lid); err != nil {
		t.Fatalf("MigratePNToLID: %v", err)
	}

	if got, err := dev.Sessions.GetSession(ctx, pnAddr); err != nil || got != nil {
		t.Fatalf("phone-number session after migration = %q, %v; want moved", got, err)
	}

	if got, err := dev.Sessions.GetSession(ctx, lidAddr); err != nil || !bytes.Equal(got, session) {
		t.Errorf("LID session = %q, %v; want the migrated value", got, err)
	}

	if got, err := dev.SenderKeys.GetSenderKey(ctx, testGroup, lidAddr); err != nil || !bytes.Equal(got, senderKey) {
		t.Errorf("LID sender key = %q, %v; want the migrated value", got, err)
	}
}

func TestSecureStore_ConcurrentReadWrite(t *testing.T) {
	t.Parallel()

	const (
		workers = 8
		rounds  = 20
	)

	ctx := context.Background()
	dev, _, _ := wrappedDevice(t, testKeyring(t, newKey(t)))

	var wg sync.WaitGroup

	errs := make(chan error, workers)

	for w := range workers {
		wg.Go(func() {
			for i := range rounds {
				addr := fmt.Sprintf("%s:%d", testPeer, w)
				want := fmt.Appendf(nil, "session %d/%d", w, i)

				if err := dev.Sessions.PutSession(ctx, addr, want); err != nil {
					errs <- err
					return
				}

				got, err := dev.Sessions.GetSession(ctx, addr)
				if err != nil || !bytes.Equal(got, want) {
					errs <- fmt.Errorf("worker %d round %d: %q, %w", w, i, got, err)
					return
				}
			}
		})
	}

	wg.Wait()
	close(errs)

	for err := range errs {
		t.Error(err)
	}
}

// assertWrapped fails unless every store of dev goes through the wrapper.
func assertWrapped(t *testing.T, label string, dev *wastore.Device) {
	t.Helper()

	stores := map[string]any{
		"Identities": dev.Identities, "Sessions": dev.Sessions, "PreKeys": dev.PreKeys,
		"SenderKeys": dev.SenderKeys, "AppStateKeys": dev.AppStateKeys, "AppState": dev.AppState,
		"Contacts": dev.Contacts, "ChatSettings": dev.ChatSettings, "MsgSecrets": dev.MsgSecrets,
		"PrivacyTokens": dev.PrivacyTokens, "NCTSalt": dev.NCTSalt, "EventBuffer": dev.EventBuffer,
	}
	for name, s := range stores {
		if _, ok := s.(*securestore.Store); !ok {
			t.Errorf("%s: dev.%s is %T, want *securestore.Store", label, name, s)
		}
	}

	if _, ok := dev.Container.(*securestore.Container); !ok {
		t.Errorf("%s: dev.Container is %T, want *securestore.Container", label, dev.Container)
	}

	if dev.LIDs == nil {
		t.Errorf("%s: dev.LIDs is nil", label)
	}

	if wc, ok := dev.Container.(*securestore.Container); ok && dev.LIDs == wastore.LIDStore(wc.LIDMap) {
		t.Errorf("%s: dev.LIDs is whatsmeow's shared map", label)
	}
}

func TestContainer_ReappliesWrapperAfterLoadAndSave(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	kr := testKeyring(t, newKey(t))
	dev, c, _ := wrappedDevice(t, kr)

	assertWrapped(t, "after first save", dev)

	if err := dev.Save(ctx); err != nil {
		t.Fatalf("second Save: %v", err)
	}

	assertWrapped(t, "after second save", dev)

	got, err := c.GetDevice(ctx, deviceJID())
	if err != nil || got == nil {
		t.Fatalf("GetDevice = %v, %v", got, err)
	}

	assertWrapped(t, "GetDevice", got)

	all, err := c.GetAllDevices(ctx)
	if err != nil || len(all) != 1 {
		t.Fatalf("GetAllDevices = %v, %v", all, err)
	}

	assertWrapped(t, "GetAllDevices", all[0])

	first, err := c.GetFirstDevice(ctx)
	if err != nil {
		t.Fatalf("GetFirstDevice: %v", err)
	}

	assertWrapped(t, "GetFirstDevice", first)

	if missing, err := c.GetDevice(ctx, types.JID{User: "0", Server: types.DefaultUserServer}); err != nil || missing != nil {
		t.Errorf("GetDevice(missing) = %v, %v; want nil, nil", missing, err)
	}

	// A device loaded without the wrapper (inner container) but pointed at the
	// wrapper's container is wrapped by Apply.
	inner, err := c.Container.GetDevice(ctx, deviceJID())
	if err != nil || inner == nil {
		t.Fatalf("inner GetDevice = %v, %v", inner, err)
	}

	inner.Container = c

	requireSharedLIDs(t, c, inner)

	if err := securestore.Apply(inner, kr); err != nil {
		t.Fatalf("Apply: %v", err)
	}

	assertWrapped(t, "Apply", inner)

	if err := securestore.Apply(inner, kr); err != nil {
		t.Fatalf("second Apply: %v", err)
	}

	assertWrapped(t, "Apply twice", inner)
}

func TestContainer_NewDeviceUsesWrapper(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	inner, _ := openInner(t)
	c := wrapTest(inner, testKeyring(t, newKey(t)))

	fresh, err := c.GetFirstDevice(ctx)
	if err != nil {
		t.Fatalf("GetFirstDevice: %v", err)
	}

	if _, ok := fresh.Container.(*securestore.Container); !ok || fresh.ID != nil {
		t.Errorf("new device: Container %T, ID %v; want the wrapper and no id", fresh.Container, fresh.ID)
	}

	if err := securestore.Apply(&wastore.Device{}, testKeyring(t, newKey(t))); err == nil {
		t.Error("Apply on a device with no container: err = nil, want refusal")
	}
}

func TestOpen_WrongKeyFails(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	writer := testKeyring(t, newKey(t))
	dev, c, path := wrappedDevice(t, writer)

	if err := dev.Sessions.PutSession(ctx, testPeer+":0", []byte("ratchet")); err != nil {
		t.Fatalf("PutSession: %v", err)
	}

	before, err := readDBFile(path)
	if err != nil {
		t.Fatalf("read file: %v", err)
	}

	other := wrapTest(c.Container, testKeyring(t, newKey(t)))

	loaded, err := other.GetDevice(ctx, deviceJID())
	if err != nil || loaded == nil {
		t.Fatalf("GetDevice = %v, %v", loaded, err)
	}

	if _, err := loaded.Sessions.GetSession(ctx, testPeer+":0"); !errors.Is(err, securestore.ErrUnreadable) {
		t.Fatalf("GetSession under another keyring: err = %v, want ErrUnreadable", err)
	}

	after, err := readDBFile(path)
	if err != nil {
		t.Fatalf("read file: %v", err)
	}

	if !bytes.Equal(before, after) {
		t.Error("a failed read changed the database file")
	}
}

func TestContainer_ConcurrentSavesOnLiveDevice(t *testing.T) {
	t.Parallel()

	// saves is enough concurrent Device.Save calls for -race to see a write
	// to the shared device.
	const saves = 8

	ctx := context.Background()
	dev, _, _ := wrappedDevice(t, testKeyring(t, newKey(t)))

	var wg sync.WaitGroup

	errs := make(chan error, saves)

	for range saves {
		wg.Go(func() {
			if err := dev.Save(ctx); err != nil {
				errs <- err
			}
		})
	}

	wg.Wait()
	close(errs)

	for err := range errs {
		t.Errorf("Save: %v", err)
	}

	assertWrapped(t, "after concurrent saves", dev)
}

func TestApply_ForeignStoreLeavesDeviceUnchanged(t *testing.T) {
	t.Parallel()

	inner, _ := openInner(t)
	jid := deviceJID()
	foreign := &wastore.NoopStore{}
	dev := &wastore.Device{ID: &jid, Container: inner}
	dev.SetAllStores(foreign)

	if err := securestore.Apply(dev, testKeyring(t, newKey(t))); err == nil {
		t.Fatal("Apply on a device with foreign stores: err = nil, want refusal")
	}

	if dev.Container != inner {
		t.Errorf("Container = %T, want whatsmeow's own container left in place", dev.Container)
	}

	if dev.Sessions != foreign || dev.LIDs != nil {
		t.Errorf("stores changed: Sessions %T, LIDs %T", dev.Sessions, dev.LIDs)
	}
}

// TestApply_BareContainerRefused: a device on whatsmeow's own container would
// get no account LID store, so Apply refuses it and leaves it as it was.
func TestApply_BareContainerRefused(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	dev, c, _ := wrappedDevice(t, testKeyring(t, newKey(t)))

	bare, err := c.Container.GetDevice(ctx, *dev.ID)
	if err != nil || bare == nil {
		t.Fatalf("GetDevice = %v, %v", bare, err)
	}

	if err := securestore.Apply(bare, testKeyring(t, newKey(t))); err == nil {
		t.Fatal("Apply on a device of a bare whatsmeow container: err = nil, want refusal")
	}

	if bare.LIDs != wastore.LIDStore(c.LIDMap) || bare.Container != c.Container {
		t.Error("a refused device was changed")
	}
}

// Pre-key tests: whatsmeow generates a pre-key batch on the first pairing
// (812 keys) with one autocommitted INSERT per key. On a slow disk every commit
// is an fsync that holds the write lock, which starves the app pool past its
// busy timeout. The wrapper must commit a batch once, with one INSERT.

const (
	// firstPairingPreKeys is the batch size whatsmeow asks for after the first
	// pairing, the case that starved other writers in production.
	firstPairingPreKeys = 812
	// concurrentSingleKeys is how many GenOnePreKey calls race the batch.
	concurrentSingleKeys = 8
	// changeCounterOffset and changeCounterLen locate SQLite's file change
	// counter in the database header (big-endian uint32, bytes 24 to 27).
	changeCounterOffset = 24
	changeCounterLen    = 4
	// rollbackFromKeyID is the first key id the trigger of the rollback test
	// refuses, so some inserts succeed before the failing one.
	rollbackFromKeyID = 5
	// rollbackBatch is the batch size of the rollback test, above rollbackFromKeyID.
	rollbackBatch = 10
)

// fileChangeCounter reads the database header's change counter. In rollback
// journal mode it grows by 1 per committed write transaction.
func fileChangeCounter(t *testing.T, path string) uint32 {
	t.Helper()

	b, err := readDBFile(path)
	if err != nil {
		t.Fatalf("read database: %v", err)
	}

	if len(b) < changeCounterOffset+changeCounterLen {
		t.Fatalf("database file is %d bytes, too short for a header", len(b))
	}

	return binary.BigEndian.Uint32(b[changeCounterOffset : changeCounterOffset+changeCounterLen])
}

// preKeyRows counts the rows of whatsmeow_pre_keys with a plain SQLite reader.
func preKeyRows(t *testing.T, path string) int {
	t.Helper()

	return len(rawColumn(t, path, "whatsmeow_pre_keys", "key"))
}

// requireDistinctKeyIDs fails unless every key is non-nil and ids are all different.
func requireDistinctKeyIDs(t *testing.T, ks []*keys.PreKey) {
	t.Helper()

	seen := make(map[uint32]struct{}, len(ks))

	for i, k := range ks {
		if k == nil {
			t.Fatalf("key %d is nil", i)
		}

		if _, dup := seen[k.KeyID]; dup {
			t.Fatalf("key id %d returned twice", k.KeyID)
		}

		seen[k.KeyID] = struct{}{}
	}
}

// A first-pairing batch is one INSERT statement: the file change counter moves
// by 1, not by one per key.
func TestSecureStore_PreKeysGeneratedInOneCommit(t *testing.T) {
	t.Parallel()

	dev, _, path := wrappedDevice(t, testKeyring(t, newKey(t)))
	before := fileChangeCounter(t, path)

	got, err := dev.PreKeys.GetOrGenPreKeys(context.Background(), firstPairingPreKeys)
	if err != nil {
		t.Fatalf("GetOrGenPreKeys: %v", err)
	}

	if len(got) != firstPairingPreKeys {
		t.Fatalf("got %d keys, want %d", len(got), firstPairingPreKeys)
	}

	requireDistinctKeyIDs(t, got)

	if rows := preKeyRows(t, path); rows != firstPairingPreKeys {
		t.Errorf("%d rows in whatsmeow_pre_keys, want %d", rows, firstPairingPreKeys)
	}

	if delta := fileChangeCounter(t, path) - before; delta != 1 {
		t.Errorf("change counter moved by %d, want exactly 1 commit", delta)
	}
}

// A second call returns the stored unuploaded keys first and inserts only the
// missing ones, in one statement, continuing the key ids.
func TestSecureStore_PreKeysTopUpAfterStoredKeys(t *testing.T) {
	t.Parallel()

	const (
		firstBatch  = 5
		secondBatch = 8
	)

	ctx := context.Background()
	dev, _, path := wrappedDevice(t, testKeyring(t, newKey(t)))

	first, err := dev.PreKeys.GetOrGenPreKeys(ctx, firstBatch)
	if err != nil {
		t.Fatalf("first GetOrGenPreKeys: %v", err)
	}

	before := fileChangeCounter(t, path)

	second, err := dev.PreKeys.GetOrGenPreKeys(ctx, secondBatch)
	if err != nil {
		t.Fatalf("second GetOrGenPreKeys: %v", err)
	}

	if len(second) != secondBatch {
		t.Fatalf("got %d keys, want %d", len(second), secondBatch)
	}

	requireDistinctKeyIDs(t, second)

	for i, k := range second {
		if want := uint32(i + 1); k.KeyID != want {
			t.Errorf("key %d has id %d, want %d", i, k.KeyID, want)
		}
	}

	for i, k := range first {
		if k.KeyID != second[i].KeyID || *k.Priv != *second[i].Priv {
			t.Errorf("stored key %d was not returned as it was", i)
		}
	}

	if delta := fileChangeCounter(t, path) - before; delta != 1 {
		t.Errorf("top-up moved the change counter by %d, want 1", delta)
	}
}

// whatsmeow's own pre-key methods work on rows the wrapper inserted: a stored
// key reads back, marking uploaded counts it, and a single key takes the next id.
func TestSecureStore_PreKeysReadableByWhatsmeow(t *testing.T) {
	t.Parallel()

	const batch = 8

	ctx := context.Background()
	dev, _, _ := wrappedDevice(t, testKeyring(t, newKey(t)))

	made, err := dev.PreKeys.GetOrGenPreKeys(ctx, batch)
	if err != nil {
		t.Fatalf("GetOrGenPreKeys: %v", err)
	}

	got, err := dev.PreKeys.GetPreKey(ctx, batch)
	if err != nil || got == nil || *got.Priv != *made[batch-1].Priv {
		t.Errorf("GetPreKey(%d) = %v, %v, want the stored key", batch, got, err)
	}

	if err := dev.PreKeys.MarkPreKeysAsUploaded(ctx, batch); err != nil {
		t.Fatalf("MarkPreKeysAsUploaded: %v", err)
	}

	single, err := dev.PreKeys.GenOnePreKey(ctx)
	if err != nil || single.KeyID != batch+1 {
		t.Fatalf("GenOnePreKey = %v, %v, want id %d", single, err, batch+1)
	}

	if n, err := dev.PreKeys.UploadedPreKeyCount(ctx); err != nil || n != batch+1 {
		t.Errorf("UploadedPreKeyCount = %d, %v, want %d", n, err, batch+1)
	}
}

// A request above the statement's bound is refused before anything is stored.
func TestSecureStore_PreKeysRefuseOversizedBatch(t *testing.T) {
	t.Parallel()

	const oversizedBatch = 10001

	dev, _, path := wrappedDevice(t, testKeyring(t, newKey(t)))

	got, err := dev.PreKeys.GetOrGenPreKeys(context.Background(), oversizedBatch)
	if err == nil || got != nil {
		t.Fatalf("GetOrGenPreKeys(%d) = %d keys, %v, want nil and an error", oversizedBatch, len(got), err)
	}

	if rows := preKeyRows(t, path); rows != 0 {
		t.Errorf("%d rows stored by a refused batch, want 0", rows)
	}
}

// A failure on any key rolls back the whole batch: no key is returned and none
// stays stored.
func TestSecureStore_PreKeysRollBackTogether(t *testing.T) {
	t.Parallel()

	dev, _, path := wrappedDevice(t, testKeyring(t, newKey(t)))

	rawExec(t, path, fmt.Sprintf(`CREATE TRIGGER refuse_late_pre_keys BEFORE INSERT ON whatsmeow_pre_keys
		WHEN NEW.key_id >= %d BEGIN SELECT RAISE(ABORT, 'test'); END`, rollbackFromKeyID))

	got, err := dev.PreKeys.GetOrGenPreKeys(context.Background(), rollbackBatch)
	if err == nil {
		t.Fatal("GetOrGenPreKeys: err = nil, want the trigger's failure")
	}

	if got != nil {
		t.Errorf("got %d keys with an error, want nil", len(got))
	}

	if rows := preKeyRows(t, path); rows != 0 {
		t.Errorf("%d rows left after a failed batch, want 0", rows)
	}
}

// A batch and single-key calls running together all succeed with distinct ids.
// It guards the mutual exclusion of the generators: both read the highest key
// id before inserting, so without a shared lock they could pick the same id
// and one insert would fail on the primary key.
func TestSecureStore_PreKeyGenerationConcurrent(t *testing.T) {
	t.Parallel()

	dev, _, path := wrappedDevice(t, testKeyring(t, newKey(t)))
	ctx := context.Background()

	var (
		wg   sync.WaitGroup
		mu   sync.Mutex
		all  []*keys.PreKey
		errs = make(chan error, concurrentSingleKeys+1)
	)

	wg.Go(func() {
		batch, err := dev.PreKeys.GetOrGenPreKeys(ctx, firstPairingPreKeys)
		if err != nil {
			errs <- fmt.Errorf("GetOrGenPreKeys: %w", err)

			return
		}

		mu.Lock()

		all = append(all, batch...)

		mu.Unlock()
	})

	for range concurrentSingleKeys {
		wg.Go(func() {
			k, err := dev.PreKeys.GenOnePreKey(ctx)
			if err != nil {
				errs <- fmt.Errorf("GenOnePreKey: %w", err)

				return
			}

			mu.Lock()

			all = append(all, k)

			mu.Unlock()
		})
	}

	wg.Wait()
	close(errs)

	for err := range errs {
		t.Error(err)
	}

	want := firstPairingPreKeys + concurrentSingleKeys
	if rows := preKeyRows(t, path); rows != want {
		t.Errorf("%d rows, want %d", rows, want)
	}

	if len(all) != want {
		t.Fatalf("%d keys returned, want %d", len(all), want)
	}

	requireDistinctKeyIDs(t, all)
}

// requireSharedLIDs fails unless dev still holds whatsmeow's shared LID map,
// the state Apply must fix.
func requireSharedLIDs(t *testing.T, c *securestore.Container, dev *wastore.Device) {
	t.Helper()

	if dev.LIDs != wastore.LIDStore(c.LIDMap) {
		t.Fatalf("the unwrapped device has LIDs %T, want whatsmeow's shared map (the case Apply must fix)", dev.LIDs)
	}
}
