package wa

import (
	"context"
	"log/slog"
	"path/filepath"
	"reflect"
	"sync"
	"testing"

	"go.mau.fi/whatsmeow/proto/waAdv"
	wastore "go.mau.fi/whatsmeow/store"
	"go.mau.fi/whatsmeow/types"

	"github.com/samber/whatsapp-mcp/internal/crypto"
	"github.com/samber/whatsapp-mcp/internal/store"
	"github.com/samber/whatsapp-mcp/internal/wa/securestore"
	"github.com/samber/whatsapp-mcp/internal/wa/watest"
)

const (
	// testKey is a fixed keyring entry for the tests' stores.
	testKey = "A:AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA="
	// signatureLen and keyLen match the CHECK constraints of whatsmeow_device.
	signatureLen = 64
	keyLen       = 32
)

var _ client = (*watest.Client)(nil)

func testKeyring(t *testing.T) *crypto.Keyring {
	t.Helper()

	kr, err := crypto.ParseKeyring(testKey)
	if err != nil {
		t.Fatalf("ParseKeyring: %v", err)
	}

	return kr
}

// openTestStore opens a store on a fresh temp file, closed at cleanup.
func openTestStore(t *testing.T, kr *crypto.Keyring) *store.Store {
	t.Helper()

	st, err := store.OpenWithLogger(context.Background(), filepath.Join(t.TempDir(), "db.sqlite"), kr, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}

	t.Cleanup(func() {
		if err := st.Close(); err != nil {
			t.Errorf("store.Close: %v", err)
		}
	})

	return st
}

// saveDevice saves a paired device with id jid through c, as pairing does.
func saveDevice(t *testing.T, c *securestore.Container, jid types.JID) *wastore.Device {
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

func TestNewClient_PlaintextStoresOff(t *testing.T) {
	t.Parallel()

	kr := testKeyring(t)

	c, err := OpenContainer(openTestStore(t, kr), kr, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatalf("OpenContainer: %v", err)
	}

	cli, err := NewClient(c.NewDevice(), kr, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}

	if cli.EnableDecryptedEventBuffer || cli.UseRetryMessageStore {
		t.Errorf("EnableDecryptedEventBuffer = %v, UseRetryMessageStore = %v; both must be false (they write message text to disk)",
			cli.EnableDecryptedEventBuffer, cli.UseRetryMessageStore)
	}
}

func TestNewClient_DeviceGoesThroughSecureStore(t *testing.T) {
	t.Parallel()

	kr := testKeyring(t)
	st := openTestStore(t, kr)

	c, err := OpenContainer(st, kr, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatalf("OpenContainer: %v", err)
	}

	created := c.NewDevice()
	if _, err := NewClient(created, kr, slog.New(slog.DiscardHandler)); err != nil {
		t.Fatalf("NewClient: %v", err)
	}

	if _, ok := created.Container.(*securestore.Container); !ok {
		t.Errorf("created device container = %T, want *securestore.Container", created.Container)
	}

	saved := saveDevice(t, c, types.NewADJID("15555550100", 0, 3))
	if _, ok := saved.Sessions.(*securestore.Store); !ok {
		t.Errorf("saved device sessions = %T, want *securestore.Store", saved.Sessions)
	}
}

// TestOpenContainer_ConcurrentPairingsNoRace pairs twice at once: libsignal sets
// its global logger lazily on the first key signature, without a lock, so two
// first NewDevice calls race unless the logger was set before. Run with -race.
func TestOpenContainer_ConcurrentPairingsNoRace(t *testing.T) {
	t.Parallel()

	kr := testKeyring(t)

	c, err := OpenContainer(openTestStore(t, kr), kr, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatalf("OpenContainer: %v", err)
	}

	var wg sync.WaitGroup

	for range 2 {
		wg.Go(func() {
			if _, err := NewClient(c.NewDevice(), kr, slog.New(slog.DiscardHandler)); err != nil {
				t.Errorf("NewClient: %v", err)
			}
		})
	}

	wg.Wait()
}

func TestClientSeam_HasNoReadStateMethods(t *testing.T) {
	t.Parallel()

	seam := reflect.TypeFor[client]()

	for _, name := range forbiddenSelectors {
		if _, ok := seam.MethodByName(name); ok {
			t.Errorf("client seam carries %s", name)
		}
	}

	if _, ok := seam.MethodByName("Connect"); !ok {
		t.Error("positive control: client seam has no Connect method")
	}
}
