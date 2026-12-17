package store

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"go.mau.fi/whatsmeow/types"
)

const (
	// testDeviceA and testDeviceB are fictional device JIDs.
	testDeviceA = "15555550001:7@s.whatsapp.net"
	testDeviceB = "15555550002:9@s.whatsapp.net"
	// testNoDeadlockBound is the time a whatsmeow write may take while the app holds a transaction.
	testNoDeadlockBound = 10 * time.Second
	// testWriterHeadStart lets the whatsmeow write start waiting on the app's lock before the app commits.
	testWriterHeadStart = 200 * time.Millisecond
	// testWideDirMode is a directory mode wider than the service accepts.
	testWideDirMode = 0o755
	// testConcurrencyDuration is how long the two pools write in parallel.
	testConcurrencyDuration = time.Second
	// testKeyLen and testSigLen are the byte lengths whatsmeow's schema requires of keys and signatures.
	testKeyLen = 32
	testSigLen = 64
)

func TestSetDevice_ReturnsPrevious(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	s := openTemp(t)

	u, err := s.UpsertUser(ctx, jid("1001"))
	if err != nil {
		t.Fatalf("UpsertUser: %v", err)
	}

	got, err := s.Device(ctx, u.ID)
	if err != nil || got != "" {
		t.Fatalf("Device before link = %q, %v; want empty", got, err)
	}

	prev, err := s.SetDevice(ctx, u.ID, testDeviceA)
	if err != nil || prev != "" {
		t.Fatalf("first SetDevice = %q, %v; want empty previous", prev, err)
	}

	prev, err = s.SetDevice(ctx, u.ID, testDeviceB)
	if err != nil || prev != testDeviceA {
		t.Fatalf("second SetDevice = %q, %v; want %q", prev, err, testDeviceA)
	}

	if got, err = s.Device(ctx, u.ID); err != nil || got != testDeviceB {
		t.Errorf("Device = %q, %v; want %q", got, err, testDeviceB)
	}

	if _, err := s.SetDevice(ctx, "no-such-user", testDeviceA); !errors.Is(err, ErrNotFound) {
		t.Errorf("SetDevice unknown user: %v, want ErrNotFound", err)
	}

	if _, err := s.Device(ctx, "no-such-user"); !errors.Is(err, ErrNotFound) {
		t.Errorf("Device unknown user: %v, want ErrNotFound", err)
	}
}

func TestWhatsmeowContainer_UpgradeOnModernc(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	s := openTemp(t)

	c, err := s.WhatsmeowContainer(nil)
	if err != nil {
		t.Fatalf("WhatsmeowContainer: %v", err)
	}

	again, err := s.WhatsmeowContainer(nil)
	if err != nil || again != c {
		t.Errorf("second call = %p, %v; want the same container %p", again, err, c)
	}

	var fk int
	if err := s.wmDB.QueryRowContext(ctx, `PRAGMA foreign_keys`).Scan(&fk); err != nil || fk != 1 {
		t.Errorf("whatsmeow pool foreign_keys = %d, %v; want 1", fk, err)
	}

	var n int
	if err := s.db.QueryRowContext(ctx,
		`SELECT count(*) FROM sqlite_master WHERE type = 'table' AND name = 'whatsmeow_device'`).Scan(&n); err != nil || n != 1 {
		t.Errorf("whatsmeow_device tables = %d, %v; want 1", n, err)
	}

	devices, err := c.GetAllDevices(ctx)
	if err != nil || len(devices) != 0 {
		t.Errorf("GetAllDevices = %d devices, %v; want none", len(devices), err)
	}
}

func TestWhatsmeowContainer_NoDeadlockWithAppTx(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	s := openTemp(t)

	c, err := s.WhatsmeowContainer(nil)
	if err != nil {
		t.Fatalf("WhatsmeowContainer: %v", err)
	}

	// The app pool's only connection sits inside an open write transaction, as
	// during a user deletion.
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("BeginTx: %v", err)
	}

	reads := make(chan error, 1)

	go func() {
		// A read on the whatsmeow side must not wait for the app connection.
		_, err := c.GetAllDevices(ctx)
		reads <- err
	}()

	select {
	case err := <-reads:
		if err != nil {
			t.Errorf("whatsmeow read during app tx: %v", err)
		}
	case <-time.After(testNoDeadlockBound):
		t.Fatal("whatsmeow read blocked behind the app transaction")
	}

	// A whatsmeow write queues behind the app's write lock (busy_timeout), then
	// succeeds once the app commits.
	writes := make(chan error, 1)

	go func() { writes <- insertDevice(ctx, s, testDeviceA) }()

	time.Sleep(testWriterHeadStart)

	if err := tx.Commit(); err != nil {
		t.Fatalf("Commit: %v", err)
	}

	select {
	case err := <-writes:
		if err != nil {
			t.Errorf("whatsmeow write after app commit: %v", err)
		}
	case <-time.After(testNoDeadlockBound):
		t.Fatal("whatsmeow write never finished")
	}

	// And the app can still write afterwards.
	if _, err := s.UpsertUser(ctx, jid("1001")); err != nil {
		t.Errorf("UpsertUser after whatsmeow write: %v", err)
	}
}

// insertDevice stores a placeholder device row through the whatsmeow pool;
// the byte lengths satisfy whatsmeow's CHECK constraints.
func insertDevice(ctx context.Context, s *Store, deviceJID string) error {
	key32, sig64 := make([]byte, testKeyLen), make([]byte, testSigLen)

	_, err := s.wmDB.ExecContext(ctx,
		`INSERT INTO whatsmeow_device (jid, registration_id, noise_key, identity_key, signed_pre_key,
			signed_pre_key_id, signed_pre_key_sig, adv_key, adv_details, adv_account_sig,
			adv_account_sig_key, adv_device_sig)
		 VALUES (?, 1, ?, ?, ?, 1, ?, ?, ?, ?, ?, ?)`,
		deviceJID, key32, key32, key32, sig64, key32, key32, sig64, key32, sig64)

	return err
}

func TestOrphanDevices(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	s := openTemp(t)

	// Before the container exists, no whatsmeow table: no orphan, no error.
	if got, err := s.OrphanDevices(ctx); err != nil || len(got) != 0 {
		t.Fatalf("OrphanDevices without whatsmeow tables = %v, %v", got, err)
	}

	if _, err := s.WhatsmeowContainer(nil); err != nil {
		t.Fatalf("WhatsmeowContainer: %v", err)
	}

	for _, deviceJID := range []string{testDeviceA, testDeviceB} {
		if err := insertDevice(ctx, s, deviceJID); err != nil {
			t.Fatalf("insert device: %v", err)
		}
	}

	got, err := s.OrphanDevices(ctx)
	if err != nil || len(got) != 2 {
		t.Fatalf("OrphanDevices = %v, %v; want both devices", got, err)
	}

	u, err := s.UpsertUser(ctx, jid("1001"))
	if err != nil {
		t.Fatalf("UpsertUser: %v", err)
	}

	if _, err := s.SetDevice(ctx, u.ID, testDeviceA); err != nil {
		t.Fatalf("SetDevice: %v", err)
	}

	got, err = s.OrphanDevices(ctx)
	if err != nil || len(got) != 1 || got[0] != testDeviceB {
		t.Errorf("OrphanDevices = %v, %v; want [%s]", got, err, testDeviceB)
	}
}

func TestOpen_FilePermissions(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	path := filepath.Join(root, "new", "data", "db.sqlite")
	s := openAt(t, path, testKeyA)

	for _, dir := range []string{filepath.Dir(path)} {
		info, err := os.Stat(dir)
		if err != nil {
			t.Fatalf("stat dir: %v", err)
		}

		if got := info.Mode().Perm(); got != dirMode {
			t.Errorf("dir mode = %o, want %o", got, dirMode)
		}
	}

	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat db: %v", err)
	}

	if got := info.Mode().Perm(); got != fileMode {
		t.Errorf("db file mode = %o, want %o", got, fileMode)
	}

	_ = s
}

func TestEnsureDataDir_WarnsOnWideDirWithoutPath(t *testing.T) {
	t.Parallel()

	dir := filepath.Join(t.TempDir(), "wide-secret-dirname")
	if err := os.Mkdir(dir, testWideDirMode); err != nil { //nolint:gosec // G301: the test needs a directory wider than the service accepts
		t.Fatalf("Mkdir: %v", err)
	}

	// Mkdir applies the umask: set the mode the test needs explicitly.
	if err := os.Chmod(dir, testWideDirMode); err != nil { //nolint:gosec // G302: same wide mode, set explicitly because Mkdir applies the umask
		t.Fatalf("Chmod: %v", err)
	}

	var logs bytes.Buffer

	log := slog.New(slog.NewTextHandler(&logs, nil))

	if err := ensureDataDir(dir, log); err != nil {
		t.Fatalf("ensureDataDir: %v", err)
	}

	if n := strings.Count(logs.String(), "level=WARN"); n != 1 {
		t.Errorf("warnings = %d, want 1: %s", n, logs.String())
	}

	if strings.Contains(logs.String(), "wide-secret-dirname") {
		t.Errorf("warning names the path: %s", logs.String())
	}

	// Nothing is tightened silently.
	info, err := os.Stat(dir)
	if err != nil || info.Mode().Perm() != testWideDirMode {
		t.Errorf("dir mode = %v, %v; want it left unchanged", info.Mode().Perm(), err)
	}

	logs.Reset()

	private := filepath.Join(t.TempDir(), "private")
	if err := ensureDataDir(private, log); err != nil || logs.Len() != 0 {
		t.Errorf("new dir: err = %v, logs = %q; want none", err, logs.String())
	}
}

func TestOpenWithLogger_WarnsOnceOnWideDir(t *testing.T) {
	t.Parallel()

	dir := filepath.Join(t.TempDir(), "data")
	if err := os.Mkdir(dir, testWideDirMode); err != nil { //nolint:gosec // G301: the test needs a directory wider than the service accepts
		t.Fatalf("Mkdir: %v", err)
	}

	if err := os.Chmod(dir, testWideDirMode); err != nil { //nolint:gosec // G302: same wide mode, set explicitly because Mkdir applies the umask
		t.Fatalf("Chmod: %v", err)
	}

	var logs bytes.Buffer

	s, err := OpenWithLogger(context.Background(), filepath.Join(dir, "db.sqlite"), mustKeyring(t, testKeyA),
		slog.New(slog.NewTextHandler(&logs, nil)))
	if err != nil {
		t.Fatalf("OpenWithLogger: %v", err)
	}

	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Errorf("Close: %v", err)
		}
	})

	if n := strings.Count(logs.String(), "level=WARN"); n != 1 {
		t.Errorf("warnings = %d, want 1: %s", n, logs.String())
	}

	if strings.Contains(logs.String(), dir) {
		t.Errorf("warning names the path: %s", logs.String())
	}
}

func TestOpen_TightensExistingWideFile(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "data", "db.sqlite")
	if err := os.MkdirAll(filepath.Dir(path), dirMode); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}

	const wideFileMode = 0o644

	if err := os.WriteFile(path, nil, wideFileMode); err != nil { //nolint:gosec // G306: the test needs a file wider than the service accepts
		t.Fatalf("WriteFile: %v", err)
	}

	if err := os.Chmod(path, wideFileMode); err != nil { //nolint:gosec // G302: same wide mode, set explicitly because WriteFile applies the umask
		t.Fatalf("Chmod: %v", err)
	}

	// The tightening happens before SQLite opens the file: check right after the helper, with no database open.
	if err := createPrivateFile(path); err != nil {
		t.Fatalf("createPrivateFile: %v", err)
	}

	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm() != fileMode {
		t.Fatalf("mode after createPrivateFile = %v, %v; want %o", info.Mode().Perm(), err, fileMode)
	}

	openAt(t, path, testKeyA)
}

func TestWhatsmeowContainer_AfterCloseFails(t *testing.T) {
	t.Parallel()

	s, err := Open(context.Background(), filepath.Join(t.TempDir(), "data", "db.sqlite"), mustKeyring(t, testKeyA))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	if err := s.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	if _, err := s.WhatsmeowContainer(nil); !errors.Is(err, ErrClosed) {
		t.Errorf("WhatsmeowContainer after Close: %v, want ErrClosed", err)
	}

	if s.wmDB != nil {
		t.Error("a pool was reopened on a closed Store")
	}
}

func TestStores_ConcurrentWrites(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	s := openTemp(t)

	if _, err := s.WhatsmeowContainer(nil); err != nil {
		t.Fatalf("WhatsmeowContainer: %v", err)
	}

	stop := time.Now().Add(testConcurrencyDuration)

	var (
		wg   sync.WaitGroup
		mu   sync.Mutex
		errs []error
	)

	record := func(err error) {
		mu.Lock()

		errs = append(errs, err)
		mu.Unlock()
	}

	// Each writer loops on its own handle: user rows through the app pool,
	// device rows through the whatsmeow pool.
	for w := range 2 {
		wg.Add(2)

		go func() {
			defer wg.Done()

			for i := 0; time.Now().Before(stop); i++ {
				if _, err := s.UpsertUser(ctx, fmt.Sprintf("%d%04d%s", w, i, testJIDSuffix)); err != nil {
					record(err)
					return
				}
			}
		}()

		go func() {
			defer wg.Done()

			for i := 0; time.Now().Before(stop); i++ {
				if err := insertDevice(ctx, s, fmt.Sprintf("%d%04d:1%s", w, i, testJIDSuffix)); err != nil {
					record(err)
					return
				}
			}
		}()
	}

	done := make(chan struct{})

	go func() {
		wg.Wait()
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(testNoDeadlockBound + testConcurrencyDuration):
		t.Fatal("writers did not finish: deadlock between the two pools")
	}

	for _, err := range errs {
		t.Errorf("concurrent write failed (SQLITE_BUSY?): %v", err)
	}
}

func TestDeleteUser_ReturnsDeviceJID(t *testing.T) {
	t.Parallel()

	ctx := context.Background()

	deletions := map[string]func(s *Store, userID string) (string, error){
		"DeleteUser": func(s *Store, userID string) (string, error) { return s.DeleteUser(ctx, userID) },
		"DeleteUserIfInactive": func(s *Store, userID string) (string, error) {
			ok, device, err := s.DeleteUserIfInactive(ctx, userID, s.now().Add(time.Hour))
			if err == nil && !ok {
				return "", errors.New("not deleted")
			}

			return device, err
		},
	}

	for name, del := range deletions {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			s := openTemp(t)

			linked, err := s.UpsertUser(ctx, jid("1001"))
			if err != nil {
				t.Fatalf("UpsertUser: %v", err)
			}

			if _, err := s.SetDevice(ctx, linked.ID, testDeviceA); err != nil {
				t.Fatalf("SetDevice: %v", err)
			}

			unlinked, err := s.UpsertUser(ctx, jid("1002"))
			if err != nil {
				t.Fatalf("UpsertUser: %v", err)
			}

			if got, err := del(s, linked.ID); err != nil || got != testDeviceA {
				t.Errorf("linked user: device = %q, err = %v; want %q", got, err, testDeviceA)
			}

			if got, err := del(s, unlinked.ID); err != nil || got != "" {
				t.Errorf("unlinked user: device = %q, err = %v; want empty", got, err)
			}
		})
	}
}

func TestDeleteUser_NotDeletedReturnsNothing(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	s := openTemp(t)

	u, err := s.UpsertUser(ctx, jid("1001"))
	if err != nil {
		t.Fatalf("UpsertUser: %v", err)
	}

	if _, err := s.SetDevice(ctx, u.ID, testDeviceA); err != nil {
		t.Fatalf("SetDevice: %v", err)
	}

	// Last seen after the cutoff: the guarded delete keeps the user.
	deleted, device, err := s.DeleteUserIfInactive(ctx, u.ID, u.LastSeenAt.Add(-time.Hour))
	if err != nil || deleted || device != "" {
		t.Errorf("DeleteUserIfInactive = %v, %q, %v; want false, empty, nil", deleted, device, err)
	}

	if got, err := s.Device(ctx, u.ID); err != nil || got != testDeviceA {
		t.Errorf("device after the refused delete = %q, %v; want it kept", got, err)
	}

	if _, err := s.DeleteUser(ctx, "no-such-user"); !errors.Is(err, ErrNotFound) {
		t.Errorf("DeleteUser unknown: %v, want ErrNotFound", err)
	}
}

func TestDeleteDevice(t *testing.T) {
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

	if err := s.DeleteDevice(ctx, ""); err != nil {
		t.Errorf("DeleteDevice(empty) = %v, want no-op", err)
	}

	if err := s.DeleteDevice(ctx, "1555:notanumber@s.whatsapp.net"); err == nil {
		t.Error("DeleteDevice accepted a malformed JID")
	}

	if err := s.DeleteDevice(ctx, testDeviceA); err != nil {
		t.Fatalf("DeleteDevice: %v", err)
	}

	got, err := s.OrphanDevices(ctx)
	if err != nil || len(got) != 1 || got[0] != testDeviceB {
		t.Errorf("devices left = %v, %v; want only %s", got, err, testDeviceB)
	}
}

func TestOrphanDevices_ComparesWhatsmeowJIDString(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	s := openTemp(t)

	if _, err := s.WhatsmeowContainer(nil); err != nil {
		t.Fatalf("WhatsmeowContainer: %v", err)
	}

	// whatsmeow writes types.JID.String() into whatsmeow_device.jid.
	dev, err := types.ParseJID(testDeviceA)
	if err != nil {
		t.Fatalf("ParseJID: %v", err)
	}

	if err := insertDevice(ctx, s, dev.String()); err != nil {
		t.Fatalf("insertDevice: %v", err)
	}

	u, err := s.UpsertUser(ctx, jid("1001"))
	if err != nil {
		t.Fatalf("UpsertUser: %v", err)
	}

	// The same device spelled without its device number is a different string.
	if _, err := s.SetDevice(ctx, u.ID, dev.ToNonAD().String()); err != nil {
		t.Fatalf("SetDevice: %v", err)
	}

	if got, err := s.OrphanDevices(ctx); err != nil || len(got) != 1 {
		t.Fatalf("OrphanDevices with a non-matching spelling = %v, %v; want the device listed", got, err)
	}

	// The string form whatsmeow stores matches.
	if _, err := s.SetDevice(ctx, u.ID, dev.String()); err != nil {
		t.Fatalf("SetDevice: %v", err)
	}

	if got, err := s.OrphanDevices(ctx); err != nil || len(got) != 0 {
		t.Errorf("OrphanDevices with the stored form = %v, %v; want none", got, err)
	}
}
