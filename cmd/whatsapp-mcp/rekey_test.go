package main

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"go.mau.fi/whatsmeow/proto/waAdv"
	wastore "go.mau.fi/whatsmeow/store"
	"go.mau.fi/whatsmeow/types"

	"github.com/samber/whatsapp-mcp/internal/config"
	"github.com/samber/whatsapp-mcp/internal/crypto"
	"github.com/samber/whatsapp-mcp/internal/store"
	"github.com/samber/whatsapp-mcp/internal/wa/securestore"
)

const (
	// rekeyDeviceUser is the test device's account number (reserved 555 range).
	rekeyDeviceUser = "15555550100"
	// rekeyPeer is a contact's Signal address user (reserved 555 range).
	rekeyPeer = "15555550111"
	// rekeyGroup is a group chat id for the sender key.
	rekeyGroup = "120363000000000001@g.us"
	// rekeySigLen and rekeyKeyLen match the CHECK constraints of whatsmeow_device.
	rekeySigLen = 64
	rekeyKeyLen = 32
)

// sealedColumn is one encrypted column with the value writeSealed put in it.
type sealedColumn struct {
	table, column string
	value         []byte
}

// keyEntry returns a fresh keyring entry.
func keyEntry(t *testing.T) string {
	t.Helper()

	entry, err := crypto.GenerateKey()
	if err != nil {
		t.Fatalf("GenerateKey: %v", err)
	}

	return entry
}

func parseKeys(t *testing.T, entries ...string) *crypto.Keyring {
	t.Helper()

	kr, err := crypto.ParseKeyring(strings.Join(entries, ","))
	if err != nil {
		t.Fatalf("ParseKeyring: %v", err)
	}

	return kr
}

// withWrappedDevice opens the database at path under kr and calls fn with its
// one device (created on first use), whose stores go through the wrapper.
func withWrappedDevice(t *testing.T, path string, kr *crypto.Keyring, fn func(*wastore.Device)) {
	t.Helper()

	ctx := context.Background()

	st, err := store.OpenWithLogger(ctx, path, kr, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}

	defer func() {
		if err := st.Close(); err != nil {
			t.Errorf("store.Close: %v", err)
		}
	}()

	inner, err := st.WhatsmeowContainer(nil)
	if err != nil {
		t.Fatalf("WhatsmeowContainer: %v", err)
	}

	pool, err := st.WhatsmeowPool()
	if err != nil {
		t.Fatalf("WhatsmeowPool: %v", err)
	}

	c := securestore.WrapContainer(inner, kr, st.AccountLIDs, pool)
	jid := types.JID{User: rekeyDeviceUser, Device: 1, Server: types.DefaultUserServer}

	dev, err := c.GetDevice(ctx, jid)
	if err != nil {
		t.Fatalf("GetDevice: %v", err)
	}

	if dev == nil {
		dev = c.NewDevice()
		dev.ID = &jid
		dev.Account = &waAdv.ADVSignedDeviceIdentity{
			Details:             []byte("details"),
			AccountSignature:    make([]byte, rekeySigLen),
			AccountSignatureKey: make([]byte, rekeyKeyLen),
			DeviceSignature:     make([]byte, rekeySigLen),
		}

		if err := dev.Save(ctx); err != nil {
			t.Fatalf("Save: %v", err)
		}
	}

	fn(dev)
}

// writeSealed stores one value in each of the six encrypted columns.
func writeSealed(t *testing.T, dev *wastore.Device) []sealedColumn {
	t.Helper()

	ctx := context.Background()
	peer := types.NewJID(rekeyPeer, types.DefaultUserServer)
	cols := []sealedColumn{
		{"whatsmeow_sessions", "session", []byte("session value")},
		{"whatsmeow_sender_keys", "sender_key", []byte("sender key value")},
		{"whatsmeow_app_state_sync_keys", "key_data", []byte("sync key value")},
		{"whatsmeow_message_secrets", "key", []byte("message secret value")},
		{"whatsmeow_privacy_tokens", "token", []byte("privacy token value")},
		{"whatsmeow_nct_salt", "salt", []byte("salt value")},
	}

	for i, err := range []error{
		dev.Sessions.PutSession(ctx, rekeyPeer+":0", cols[0].value),
		dev.SenderKeys.PutSenderKey(ctx, rekeyGroup, rekeyPeer+":0", cols[1].value),
		dev.AppStateKeys.PutAppStateSyncKey(ctx, []byte("id"), wastore.AppStateSyncKey{Data: cols[2].value, Fingerprint: []byte("fp"), Timestamp: 1}),
		dev.MsgSecrets.PutMessageSecret(ctx, peer, peer, "MSG", cols[3].value),
		dev.PrivacyTokens.PutPrivacyTokens(ctx, wastore.PrivacyToken{User: peer, Token: cols[4].value, Timestamp: time.Unix(1, 0)}),
		dev.NCTSalt.PutNCTSalt(ctx, cols[5].value),
	} {
		if err != nil {
			t.Fatalf("write %s.%s: %v", cols[i].table, cols[i].column, err)
		}
	}

	return cols
}

// readSealed reads the six values back through the device's stores.
func readSealed(t *testing.T, dev *wastore.Device) ([][]byte, error) {
	t.Helper()

	ctx := context.Background()
	peer := types.NewJID(rekeyPeer, types.DefaultUserServer)

	session, err1 := dev.Sessions.GetSession(ctx, rekeyPeer+":0")
	senderKey, err2 := dev.SenderKeys.GetSenderKey(ctx, rekeyGroup, rekeyPeer+":0")
	syncKey, err3 := dev.AppStateKeys.GetAppStateSyncKey(ctx, []byte("id"))
	secret, _, err4 := dev.MsgSecrets.GetMessageSecret(ctx, peer, peer, "MSG")
	token, err5 := dev.PrivacyTokens.GetPrivacyToken(ctx, peer)
	salt, err6 := dev.NCTSalt.GetNCTSalt(ctx)

	if err := errors.Join(err1, err2, err3, err4, err5, err6); err != nil {
		return nil, err
	}

	return [][]byte{session, senderKey, syncKey.Data, secret, token.Token, salt}, nil
}

// storedKeyIDs returns the key id sealing each stored value of the six columns.
func storedKeyIDs(t *testing.T, path string, kr *crypto.Keyring, cols []sealedColumn) []string {
	t.Helper()

	db, err := sql.Open("sqlite", "file:"+path+"?mode=ro")
	if err != nil {
		t.Fatalf("open raw: %v", err)
	}
	defer func() { _ = db.Close() }()

	var ids []string

	for _, c := range cols {
		var v []byte
		if err := db.QueryRowContext(context.Background(), "SELECT "+c.column+" FROM "+c.table).Scan(&v); err != nil {
			t.Fatalf("raw read %s.%s: %v", c.table, c.column, err)
		}

		id, err := kr.KeyID(v)
		if err != nil {
			t.Fatalf("%s.%s: %v", c.table, c.column, err)
		}

		ids = append(ids, id)
	}

	return ids
}

// readDBFile reads the database file's bytes.
func readDBFile(t *testing.T, path string) ([]byte, error) {
	t.Helper()

	return os.ReadFile(filepath.Clean(path))
}

// rekeyEnv returns a getenv for the rekey command on path with keys.
func rekeyEnv(path string, keys ...string) func(string) string {
	vars := map[string]string{"ENCRYPTION_KEYS": strings.Join(keys, ","), "DB_PATH": path}

	return func(k string) string { return vars[k] }
}

func rekeyDBPath(t *testing.T) string {
	t.Helper()

	return filepath.Join(t.TempDir(), "data", "db.sqlite")
}

func TestRekey_RoundTrip(t *testing.T) {
	t.Parallel()

	path := rekeyDBPath(t)
	oldKey, newKey := keyEntry(t), keyEntry(t)
	oldKR := parseKeys(t, oldKey)
	newID := parseKeys(t, newKey).ActiveID()

	var cols []sealedColumn

	withWrappedDevice(t, path, oldKR, func(dev *wastore.Device) { cols = writeSealed(t, dev) })

	var out, errOut bytes.Buffer
	if code := run([]string{config.CmdRekey}, rekeyEnv(path, newKey, oldKey), &out, &errOut); code != 0 {
		t.Fatalf("rekey exit = %d, stderr = %q", code, errOut.String())
	}

	if !strings.Contains(out.String(), "re-encrypted 6 values") || !strings.Contains(out.String(), newID) {
		t.Errorf("stdout = %q, want the count and the active key id", out.String())
	}

	for i, id := range storedKeyIDs(t, path, parseKeys(t, newKey), cols) {
		if id != newID {
			t.Errorf("%s.%s sealed by %q, want %q", cols[i].table, cols[i].column, id, newID)
		}
	}

	withWrappedDevice(t, path, parseKeys(t, newKey), func(dev *wastore.Device) {
		got, err := readSealed(t, dev)
		if err != nil {
			t.Fatalf("read with the new key only: %v", err)
		}

		for i, v := range got {
			if !bytes.Equal(v, cols[i].value) {
				t.Errorf("%s.%s = %q, want %q", cols[i].table, cols[i].column, v, cols[i].value)
			}
		}
	})

	withWrappedDevice(t, path, oldKR, func(dev *wastore.Device) {
		if _, err := readSealed(t, dev); !errors.Is(err, securestore.ErrUnreadable) {
			t.Errorf("read with the old key only: err = %v, want ErrUnreadable", err)
		}
	})

	out.Reset()

	if code := run([]string{config.CmdRekey}, rekeyEnv(path, newKey, oldKey), &out, &errOut); code != 0 {
		t.Fatalf("second rekey exit = %d, stderr = %q", code, errOut.String())
	}

	if !strings.Contains(out.String(), "re-encrypted 0 values") {
		t.Errorf("second run stdout = %q, want nothing left to re-encrypt", out.String())
	}
}

func TestRekey_InterruptedLeavesOriginal(t *testing.T) {
	t.Parallel()

	path := rekeyDBPath(t)
	oldKey, newKey := keyEntry(t), keyEntry(t)
	oldKR := parseKeys(t, oldKey)

	var cols []sealedColumn

	withWrappedDevice(t, path, oldKR, func(dev *wastore.Device) { cols = writeSealed(t, dev) })

	before, err := readDBFile(t, path)
	if err != nil {
		t.Fatalf("read file: %v", err)
	}

	// failAfter lets this many rewrites happen, then fails the next one, so
	// the run stops with earlier rows already updated inside the transaction.
	const failAfter = 3

	writes := 0
	errInjected := errors.New("injected failure")

	_, err = rekeyDatabase(context.Background(), path, parseKeys(t, newKey, oldKey), func() error {
		if writes == failAfter {
			return errInjected
		}

		writes++

		return nil
	})
	if !errors.Is(err, errInjected) || writes != failAfter {
		t.Fatalf("rekeyDatabase: err = %v after %d writes, want the injected failure after %d", err, writes, failAfter)
	}

	after, err := readDBFile(t, path)
	if err != nil {
		t.Fatalf("read file: %v", err)
	}

	if !bytes.Equal(before, after) {
		t.Error("an interrupted rekey changed the database file")
	}

	for i, id := range storedKeyIDs(t, path, oldKR, cols) {
		if id != oldKR.ActiveID() {
			t.Errorf("%s.%s sealed by %q after rollback, want the old key", cols[i].table, cols[i].column, id)
		}
	}

	withWrappedDevice(t, path, oldKR, func(dev *wastore.Device) {
		if _, err := readSealed(t, dev); err != nil {
			t.Errorf("read with the old key after rollback: %v", err)
		}
	})
}

func TestRekey_PlaintextValueRefused(t *testing.T) {
	t.Parallel()

	path := rekeyDBPath(t)
	oldKey, newKey := keyEntry(t), keyEntry(t)

	withWrappedDevice(t, path, parseKeys(t, oldKey), func(dev *wastore.Device) {
		writeSealed(t, dev)
	})

	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatalf("open raw: %v", err)
	}

	if _, err := db.ExecContext(context.Background(), `UPDATE whatsmeow_nct_salt SET salt = ?`, []byte("plaintext salt")); err != nil {
		t.Fatalf("raw update: %v", err)
	}

	if err := db.Close(); err != nil {
		t.Fatalf("close raw: %v", err)
	}

	before, err := readDBFile(t, path)
	if err != nil {
		t.Fatalf("read file: %v", err)
	}

	var out, errOut bytes.Buffer
	if code := run([]string{config.CmdRekey}, rekeyEnv(path, newKey, oldKey), &out, &errOut); code != exitFailure {
		t.Fatalf("exit = %d, want %d", code, exitFailure)
	}

	if !strings.Contains(errOut.String(), "whatsmeow_nct_salt.salt") || strings.Contains(errOut.String(), "plaintext salt") {
		t.Errorf("stderr = %q, want the column named and the value never quoted", errOut.String())
	}

	after, err := readDBFile(t, path)
	if err != nil {
		t.Fatalf("read file: %v", err)
	}

	if !bytes.Equal(before, after) {
		t.Error("a refused rekey changed the database file")
	}
}

func TestRekey_RefusesWhileServing(t *testing.T) {
	t.Parallel()

	path := rekeyDBPath(t)
	key := keyEntry(t)

	withWrappedDevice(t, path, parseKeys(t, key), func(dev *wastore.Device) { writeSealed(t, dev) })

	release, err := lockDatabase(path)
	if err != nil {
		t.Fatalf("lockDatabase: %v", err)
	}

	var out, errOut bytes.Buffer
	if code := run([]string{config.CmdRekey}, rekeyEnv(path, keyEntry(t), key), &out, &errOut); code != exitFailure ||
		!strings.Contains(errOut.String(), "stop the service") {
		t.Errorf("exit = %d, stderr = %q; want a refusal telling to stop the service", code, errOut.String())
	}

	if err := release(); err != nil {
		t.Fatalf("release: %v", err)
	}

	if code := run([]string{config.CmdRekey}, rekeyEnv(path, keyEntry(t), key), &out, &errOut); code != 0 {
		t.Errorf("after release: exit = %d, stderr = %q", code, errOut.String())
	}
}

func TestRekey_MissingDatabaseNotCreated(t *testing.T) {
	t.Parallel()

	path := rekeyDBPath(t)

	var out, errOut bytes.Buffer
	if code := run([]string{config.CmdRekey}, rekeyEnv(path, keyEntry(t)), &out, &errOut); code != exitFailure {
		t.Fatalf("exit = %d, want %d", code, exitFailure)
	}

	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("rekey on a missing database created it: stat err = %v", err)
	}
}

func TestLockDatabase_Exclusive(t *testing.T) {
	t.Parallel()

	path := rekeyDBPath(t)

	release, err := lockDatabase(path)
	if err != nil {
		t.Fatalf("first lock: %v", err)
	}

	if _, err := lockDatabase(path); !errors.Is(err, errDatabaseInUse) {
		t.Fatalf("second lock: err = %v, want errDatabaseInUse", err)
	}

	if err := release(); err != nil {
		t.Fatalf("release: %v", err)
	}

	again, err := lockDatabase(path)
	if err != nil {
		t.Fatalf("lock after release: %v", err)
	}

	if err := again(); err != nil {
		t.Fatalf("release: %v", err)
	}
}

func TestServe_RefusesWhileDatabaseLocked(t *testing.T) {
	t.Parallel()
	// runServe installs a process-wide slog default.
	lockSlogDefault(t)

	cfg := serveConfig(t)

	release, err := lockDatabase(cfg.DBPath)
	if err != nil {
		t.Fatalf("lockDatabase: %v", err)
	}

	t.Cleanup(func() {
		if err := release(); err != nil {
			t.Errorf("release: %v", err)
		}
	})

	// Bounded, so a serve that ignores the lock stops and fails this test
	// instead of running until the test binary times out.
	ctx, cancel := context.WithTimeout(context.Background(), serveWait)
	defer cancel()

	if err := runServe(ctx, cfg, io.Discard); !errors.Is(err, errDatabaseInUse) {
		t.Errorf("runServe on a locked database: err = %v, want errDatabaseInUse", err)
	}
}

func TestLockDatabase_SymlinkedSpellingsShareTheLock(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	realDir := filepath.Join(root, "real")

	if err := os.MkdirAll(realDir, lockDirMode); err != nil {
		t.Fatalf("mkdir: %v", err)
	}

	realPath := filepath.Join(realDir, "db.sqlite")
	if err := os.WriteFile(realPath, nil, lockFileMode); err != nil {
		t.Fatalf("create db: %v", err)
	}

	linkDir := filepath.Join(root, "link")
	if err := os.Symlink(realDir, linkDir); err != nil {
		t.Fatalf("symlink dir: %v", err)
	}

	fileAlias := filepath.Join(realDir, "alias.sqlite")
	if err := os.Symlink(realPath, fileAlias); err != nil {
		t.Fatalf("symlink file: %v", err)
	}

	release, err := lockDatabase(realPath)
	if err != nil {
		t.Fatalf("lock real path: %v", err)
	}

	t.Cleanup(func() {
		if err := release(); err != nil {
			t.Errorf("release: %v", err)
		}
	})

	for name, spelling := range map[string]string{
		"symlinked directory": filepath.Join(linkDir, "db.sqlite"),
		"symlinked file":      fileAlias,
		"dot segments":        filepath.Join(realDir, ".", "..", "real", "db.sqlite"),
	} {
		if _, err := lockDatabase(spelling); !errors.Is(err, errDatabaseInUse) {
			t.Errorf("%s: err = %v, want errDatabaseInUse", name, err)
		}
	}
}

func TestLockDatabase_MissingFileResolvesDirectory(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	realDir := filepath.Join(root, "real")

	if err := os.MkdirAll(realDir, lockDirMode); err != nil {
		t.Fatalf("mkdir: %v", err)
	}

	linkDir := filepath.Join(root, "link")
	if err := os.Symlink(realDir, linkDir); err != nil {
		t.Fatalf("symlink dir: %v", err)
	}

	// The database does not exist yet (first serve): both spellings still
	// name one lock.
	release, err := lockDatabase(filepath.Join(realDir, "new.sqlite"))
	if err != nil {
		t.Fatalf("lock: %v", err)
	}

	t.Cleanup(func() {
		if err := release(); err != nil {
			t.Errorf("release: %v", err)
		}
	})

	if _, err := lockDatabase(filepath.Join(linkDir, "new.sqlite")); !errors.Is(err, errDatabaseInUse) {
		t.Errorf("symlinked directory, missing file: err = %v, want errDatabaseInUse", err)
	}
}
