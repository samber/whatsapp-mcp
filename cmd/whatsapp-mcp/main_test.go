package main

import (
	"bytes"
	"context"
	"errors"
	"log"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"go.mau.fi/whatsmeow/proto/waAdv"
	"go.mau.fi/whatsmeow/store/sqlstore"
	"go.mau.fi/whatsmeow/types"

	"github.com/samber/whatsapp-mcp/internal/config"
	"github.com/samber/whatsapp-mcp/internal/crypto"
	"github.com/samber/whatsapp-mcp/internal/store"
	"github.com/samber/whatsapp-mcp/internal/wa"
)

const (
	// testJID is the WhatsApp account JID of the user the tests store: a
	// fictional number in the reserved 555 range.
	testJID = "15555550100@s.whatsapp.net"
	// testNumber is testJID's number as an operator types it.
	testNumber = "+15555550100"
)

func noEnv(string) string { return "" }

// slogDefaultMu serializes tests that replace or write through the process-wide
// slog default logger (runServe installs one; disconnect tests capture it), so
// parallel tests never read each other's log output.
var slogDefaultMu sync.Mutex

// lockSlogDefault holds slogDefaultMu until the test and its cleanups finish.
func lockSlogDefault(t *testing.T) {
	t.Helper()

	slogDefaultMu.Lock()
	t.Cleanup(slogDefaultMu.Unlock)
}

func TestRun_Version(t *testing.T) {
	t.Parallel()

	var out, errOut bytes.Buffer
	if code := run([]string{"version"}, noEnv, &out, &errOut); code != 0 {
		t.Fatalf("exit = %d, stderr = %q", code, errOut.String())
	}

	if got, want := out.String(), appVersion()+"\n"; got != want {
		t.Errorf("stdout = %q, want %q", got, want)
	}
}

func TestRun_StubsAndUnknown(t *testing.T) {
	t.Parallel()

	cases := map[string][]string{
		"default serve":      nil,
		"flags only":         {"--listen=:1"},
		config.CmdServe:      {config.CmdServe},
		config.CmdDisconnect: {config.CmdDisconnect, "alice"},
		"unknown":            {"bogus"},
	}
	for name, args := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			var out, errOut bytes.Buffer
			if code := run(args, noEnv, &out, &errOut); code != exitFailure {
				t.Errorf("exit = %d, want %d", code, exitFailure)
			}

			if out.Len() != 0 {
				t.Errorf("stdout = %q, want empty", out.String())
			}

			if errOut.Len() == 0 || !strings.HasSuffix(errOut.String(), "\n") {
				t.Errorf("stderr = %q, want a message", errOut.String())
			}
		})
	}
}

// storeEnv returns a getenv with a real generated key and a database in a temp dir.
func storeEnv(t *testing.T) (getenv func(string) string, dbPath, keys string) {
	t.Helper()

	keys, err := crypto.GenerateKey()
	if err != nil {
		t.Fatalf("GenerateKey: %v", err)
	}

	dbPath = filepath.Join(t.TempDir(), "data", "db.sqlite")
	vars := map[string]string{
		"ENCRYPTION_KEYS": keys,
		"DB_PATH":         dbPath,
	}

	return func(key string) string { return vars[key] }, dbPath, keys
}

func TestRun_ServeRejectsStrayArgument(t *testing.T) {
	t.Parallel()

	env, _, _ := storeEnv(t)

	var out, errOut bytes.Buffer
	run([]string{"serve", "stray"}, env, &out, &errOut)

	if !strings.Contains(errOut.String(), "stray") {
		t.Errorf("stderr = %q, want config error naming stray", errOut.String())
	}
}

func TestRun_RekeyNeedsKeys(t *testing.T) {
	t.Parallel()

	var out, errOut bytes.Buffer
	if code := run([]string{config.CmdRekey}, noEnv, &out, &errOut); code != exitFailure || !strings.Contains(errOut.String(), "ENCRYPTION_KEYS is required") {
		t.Errorf("exit = %d, stderr = %q; want ENCRYPTION_KEYS required", code, errOut.String())
	}
}

func TestRun_Disconnect(t *testing.T) {
	t.Parallel()
	lockSlogDefault(t)

	ctx := context.Background()
	env, dbPath, keys := storeEnv(t)

	kr, err := crypto.ParseKeyring(keys)
	if err != nil {
		t.Fatalf("ParseKeyring: %v", err)
	}

	st, err := store.Open(ctx, dbPath, kr)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}

	u, err := st.UpsertUser(ctx, testJID)
	if err != nil {
		t.Fatalf("UpsertUser: %v", err)
	}

	if err := st.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	var out, errOut bytes.Buffer
	if code := run([]string{"disconnect", testNumber}, env, &out, &errOut); code != 0 {
		t.Fatalf("exit = %d, stderr = %q", code, errOut.String())
	}

	if got, want := out.String(), "disconnected user "+u.ID+"\n"; got != want {
		t.Errorf("stdout = %q, want %q", got, want)
	}

	out.Reset()

	if code := run([]string{"disconnect", testNumber}, env, &out, &errOut); code != exitFailure {
		t.Errorf("second disconnect exit = %d, want %d", code, exitFailure)
	}

	if !strings.Contains(errOut.String(), "not found") || out.Len() != 0 {
		t.Errorf("stdout = %q, stderr = %q; want not found", out.String(), errOut.String())
	}
}

func TestRun_Help(t *testing.T) {
	t.Parallel()

	var out, errOut bytes.Buffer
	if code := run([]string{"serve", "-h"}, noEnv, &out, &errOut); code != 0 {
		t.Fatalf("exit = %d, stderr = %q", code, errOut.String())
	}

	if !strings.Contains(out.String(), "-base-url") {
		t.Errorf("stdout = %q, want usage", out.String())
	}
}

func TestRun_Genkey(t *testing.T) {
	t.Parallel()

	// genkey must not need any configuration: it runs before keys exist.
	var out, errOut bytes.Buffer
	if code := run([]string{"genkey"}, noEnv, &out, &errOut); code != 0 {
		t.Fatalf("exit = %d, stderr = %q", code, errOut.String())
	}

	if errOut.Len() != 0 {
		t.Errorf("stderr = %q, want empty", errOut.String())
	}

	line := out.String()
	if strings.Count(line, "\n") != 1 || !strings.HasSuffix(line, "\n") {
		t.Fatalf("stdout = %q, want one line", line)
	}

	if _, err := crypto.ParseKeyring(strings.TrimSuffix(line, "\n")); err != nil {
		t.Errorf("genkey output does not parse: %v", err)
	}

	errOut.Reset()

	if code := run([]string{"genkey", "extra"}, noEnv, &out, &errOut); code != exitFailure {
		t.Errorf("genkey with args: exit = %d, want %d", code, exitFailure)
	}
}

func TestDisconnectUser(t *testing.T) {
	t.Parallel()

	// Each form an operator may type finds the same user: the number with and
	// without its plus, the JID and the user id.
	forms := map[string]func(store.User) string{
		"e164 number": func(store.User) string { return testNumber },
		"digits":      func(store.User) string { return testNumber[1:] },
		"jid":         func(store.User) string { return testJID },
		"internal id": func(u store.User) string { return u.ID },
		"padded e164": func(store.User) string { return "  " + testNumber + " " },
	}

	for name, who := range forms {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			lockSlogDefault(t)

			ctx := context.Background()
			st, u := newDisconnectFixture(ctx, t)

			var out, logs bytes.Buffer

			prev, prevOutput, prevFlags := slog.Default(), log.Writer(), log.Flags()

			slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, nil)))
			// SetDefault also redirects the log package (output and flags), which
			// restoring the default slog logger leaves as it is.
			t.Cleanup(func() {
				slog.SetDefault(prev)
				log.SetOutput(prevOutput)
				log.SetFlags(prevFlags)
			})

			if err := disconnectUser(ctx, st, who(u), &out, nil); err != nil {
				t.Fatalf("disconnectUser: %v", err)
			}

			wantLog := `"level":"INFO","msg":"user disconnected","user_id":"` + u.ID + `","reason":"cli"`
			if !strings.Contains(logs.String(), wantLog) {
				t.Errorf("logs = %s, want %s", logs.String(), wantLog)
			}

			if strings.Contains(logs.String(), testNumber[1:]) {
				t.Errorf("logs name the phone number: %s", logs.String())
			}

			if _, err := st.UserByJIDOrID(ctx, u.ID); !errors.Is(err, store.ErrNotFound) {
				t.Errorf("user still present: %v", err)
			}

			if got, want := out.String(), "disconnected user "+u.ID+"\n"; got != want {
				t.Errorf("stdout = %q, want %q", got, want)
			}
		})
	}
}

// saveTestDevice saves a whatsmeow device for u and links it; it returns the
// unwrapped container and the device JID.
func saveTestDevice(ctx context.Context, t *testing.T, st *store.Store, u store.User) (*sqlstore.Container, types.JID) {
	t.Helper()

	inner, err := st.WhatsmeowContainer(nil)
	if err != nil {
		t.Fatalf("WhatsmeowContainer: %v", err)
	}

	jid := types.JID{User: testNumber[1:], Device: 1, Server: types.DefaultUserServer}
	dev := inner.NewDevice()
	dev.ID = &jid
	dev.Account = &waAdv.ADVSignedDeviceIdentity{
		Details:             []byte("details"),
		AccountSignature:    make([]byte, rekeySigLen),
		AccountSignatureKey: make([]byte, rekeyKeyLen),
		DeviceSignature:     make([]byte, rekeySigLen),
	}

	if err := inner.PutDevice(ctx, dev); err != nil {
		t.Fatalf("PutDevice: %v", err)
	}

	if _, err := st.SetDevice(ctx, u.ID, jid.String()); err != nil {
		t.Fatalf("SetDevice: %v", err)
	}

	return inner, jid
}

// TestDisconnectUser_DeletesDevice: disconnect deletes the user row, logs the
// device out while its rows still exist, then deletes the device rows.
func TestDisconnectUser_DeletesDevice(t *testing.T) {
	t.Parallel()
	lockSlogDefault(t)

	ctx := context.Background()
	st, u := newDisconnectFixture(ctx, t)
	inner, jid := saveTestDevice(ctx, t, st, u)

	var loggedOut string

	logout := func(ctx context.Context, deviceJID string) error {
		if _, err := st.Device(ctx, u.ID); !errors.Is(err, store.ErrNotFound) {
			t.Errorf("user row present at logout: %v", err)
		}

		if got, err := inner.GetDevice(ctx, jid); err != nil || got == nil {
			t.Errorf("device rows gone before logout: present %v, err %v", got != nil, err)
		}

		loggedOut = deviceJID

		return nil
	}

	var out bytes.Buffer
	if err := disconnectUser(ctx, st, u.ID, &out, logout); err != nil {
		t.Fatalf("disconnectUser: %v", err)
	}

	if loggedOut != jid.String() {
		t.Errorf("logged out %q, want the device", loggedOut)
	}

	if got, err := inner.GetDevice(ctx, jid); err != nil || got != nil {
		t.Errorf("whatsmeow device after disconnect: present %v, err %v; want deleted", got != nil, err)
	}

	if got, want := out.String(), "disconnected user "+u.ID+"\n"; got != want {
		t.Errorf("stdout = %q, want %q", got, want)
	}
}

// TestDisconnectUser_LogoutFailureReported: a failed logout still deletes
// everything and tells the operator the phone may list the device.
func TestDisconnectUser_LogoutFailureReported(t *testing.T) {
	t.Parallel()
	lockSlogDefault(t)

	ctx := context.Background()
	st, u := newDisconnectFixture(ctx, t)
	inner, jid := saveTestDevice(ctx, t, st, u)

	var out bytes.Buffer

	err := disconnectUser(ctx, st, u.ID, &out, func(context.Context, string) error { return errors.New("phone offline") })
	if err != nil {
		t.Fatalf("disconnectUser: %v", err)
	}

	if !strings.Contains(out.String(), "may still list") || strings.Contains(out.String(), testNumber[1:]) {
		t.Errorf("stdout = %q, want the warning without the number", out.String())
	}

	if got, err := inner.GetDevice(ctx, jid); err != nil || got != nil {
		t.Errorf("whatsmeow device: present %v, err %v; want deleted", got != nil, err)
	}
}

// TestDisconnectUser_AlreadyUnlinkedReported: a device the phone had already
// removed is reported as such, never as one the phone may still list.
func TestDisconnectUser_AlreadyUnlinkedReported(t *testing.T) {
	t.Parallel()
	lockSlogDefault(t)

	ctx := context.Background()
	st, u := newDisconnectFixture(ctx, t)
	_, _ = saveTestDevice(ctx, t, st, u)

	var out bytes.Buffer

	err := disconnectUser(ctx, st, u.ID, &out, func(context.Context, string) error { return wa.ErrDeviceAlreadyUnlinked })
	if err != nil {
		t.Fatalf("disconnectUser: %v", err)
	}

	if strings.Contains(out.String(), "may still list") || !strings.Contains(out.String(), "already unlinked") {
		t.Errorf("stdout = %q, want the already-unlinked note only", out.String())
	}
}

// TestDisconnectUnknownUser pins the not-found error and that nothing is
// printed or deleted.
func TestDisconnectUnknownUser(t *testing.T) {
	t.Parallel()
	lockSlogDefault(t)

	ctx := context.Background()
	st, u := newDisconnectFixture(ctx, t)

	var out bytes.Buffer

	for _, who := range []string{"+15555550199", "nobody", ""} {
		err := disconnectUser(ctx, st, who, &out, nil)
		if !errors.Is(err, store.ErrNotFound) {
			t.Errorf("disconnectUser(%q) err = %v, want ErrNotFound", who, err)
		}
	}

	if out.Len() != 0 {
		t.Errorf("stdout = %q, want empty", out.String())
	}

	if _, err := st.UserByJIDOrID(ctx, u.ID); err != nil {
		t.Errorf("user deleted or unreadable: %v", err)
	}
}

// newDisconnectFixture opens a temp store holding the user testJID.
func newDisconnectFixture(ctx context.Context, t *testing.T) (*store.Store, store.User) {
	t.Helper()

	keys, err := crypto.GenerateKey()
	if err != nil {
		t.Fatalf("GenerateKey: %v", err)
	}

	kr, err := crypto.ParseKeyring(keys)
	if err != nil {
		t.Fatalf("ParseKeyring: %v", err)
	}

	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "data", "db.sqlite"), kr)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}

	t.Cleanup(func() {
		if err := st.Close(); err != nil {
			t.Errorf("Close: %v", err)
		}
	})

	u, err := st.UpsertUser(ctx, testJID)
	if err != nil {
		t.Fatalf("UpsertUser: %v", err)
	}

	return st, u
}

func TestRun_UnknownCommandListsAll(t *testing.T) {
	t.Parallel()

	var out, errOut bytes.Buffer
	if code := run([]string{"bogus"}, noEnv, &out, &errOut); code != exitFailure {
		t.Fatalf("exit = %d", code)
	}

	for _, cmd := range allCommands {
		if !strings.Contains(errOut.String(), cmd) {
			t.Errorf("stderr %q does not list %q", errOut.String(), cmd)
		}
	}
}

// TestServe_RefusesRetentionOver6h: serve refuses a message retention above
// the 6 hours the privacy promise states, before it opens the database, and
// exits non-zero.
func TestServe_RefusesRetentionOver6h(t *testing.T) {
	t.Parallel()

	env, dbPath, _ := storeEnv(t)

	getenv := func(key string) string {
		if key == "MESSAGE_RETENTION" {
			return "6h1s"
		}

		return env(key)
	}

	var out, errOut bytes.Buffer

	code := run([]string{"serve"}, getenv, &out, &errOut)

	if code == 0 {
		t.Errorf("exit code = 0, want non-zero")
	}

	if !strings.Contains(errOut.String(), "MESSAGE_RETENTION") {
		t.Errorf("stderr = %q, want the retention error", errOut.String())
	}

	if _, err := os.Stat(dbPath); err == nil {
		t.Error("the database was created: the refusal came too late")
	}
}
