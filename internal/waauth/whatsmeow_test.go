package waauth

import (
	"context"
	"errors"
	"log/slog"
	"path/filepath"
	"testing"
	"time"

	"go.mau.fi/whatsmeow"
	wastore "go.mau.fi/whatsmeow/store"

	"github.com/samber/whatsapp-mcp/internal/crypto"
	"github.com/samber/whatsapp-mcp/internal/msgbuf"
	"github.com/samber/whatsapp-mcp/internal/store"
	"github.com/samber/whatsapp-mcp/internal/wa"
)

func TestTranslateQR(t *testing.T) {
	t.Parallel()

	cases := []struct {
		in   whatsmeow.QRChannelItem
		want PairEvent
		ok   bool
	}{
		{whatsmeow.QRChannelItem{Event: whatsmeow.QRChannelEventCode, Code: "2@x"}, PairEvent{Kind: EventCode, Code: "2@x"}, true},
		{whatsmeow.QRChannelSuccess, PairEvent{Kind: EventSuccess}, true},
		{whatsmeow.QRChannelTimeout, PairEvent{Kind: EventFailed, Reason: "timeout"}, true},
		{whatsmeow.QRChannelClientOutdated, PairEvent{Kind: EventFailed, Reason: "client_outdated"}, true},
		{whatsmeow.QRChannelErrUnexpectedEvent, PairEvent{Kind: EventFailed, Reason: "unexpected_state"}, true},
		{whatsmeow.QRChannelScannedWithoutMultidevice, PairEvent{Kind: EventFailed, Reason: "scanned_without_multidevice"}, true},
		{whatsmeow.QRChannelItem{Event: whatsmeow.QRChannelEventError, Error: errors.New("33612345678 refused")}, PairEvent{Kind: EventFailed, Reason: "error"}, true},
		{whatsmeow.QRChannelItem{Event: whatsmeow.QRChannelEventPasskeyRequest}, PairEvent{}, false},
		{whatsmeow.QRChannelItem{Event: "something-new"}, PairEvent{Kind: EventFailed, Reason: "other"}, true},
	}

	for _, c := range cases {
		got, ok := translateQR(c.in)
		if got != c.want || ok != c.ok {
			t.Errorf("translateQR(%q) = %+v, %v; want %+v, %v", c.in.Event, got, ok, c.want, c.ok)
		}
	}
}

// TestNewPairingClients_NewDeviceNoFullSync: each client pairs a new device,
// sealed by the keyring, and pairing never asks for the full history.
func TestNewPairingClients_NewDeviceNoFullSync(t *testing.T) {
	// Parallel: no other test of the package reads whatsmeow's DeviceProps.
	t.Parallel()

	kr, err := crypto.ParseKeyring(testKeys)
	if err != nil {
		t.Fatal(err)
	}

	st, err := store.Open(context.Background(), filepath.Join(t.TempDir(), "db.sqlite"), kr)
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = st.Close() })

	log := slog.New(slog.DiscardHandler)

	devices, err := wa.OpenContainer(st, kr, log)
	if err != nil {
		t.Fatal(err)
	}

	m := wa.NewManager(wa.ManagerConfig{}, wa.ManagerDeps{
		Store: st, Devices: devices, Keyring: kr, Buffer: msgbuf.New(msgbuf.Config{Retention: testRetention}, time.Now), Log: log,
	})

	wastore.DeviceProps.RequireFullSync = new(true)
	wastore.DeviceProps.Os = new("whatsmeow")

	factory := NewPairingClients(devices, kr, m, log)

	if os := wastore.DeviceProps.GetOs(); os != "WhatsApp MCP" {
		t.Errorf("device name = %q, want %q: it is what the phone lists under Linked devices", os, "WhatsApp MCP")
	}

	if v := wastore.DeviceProps.RequireFullSync; v == nil || *v {
		t.Errorf("RequireFullSync = %v, want false", v)
	}

	c, err := factory()
	if err != nil {
		t.Fatalf("factory: %v", err)
	}

	p, ok := c.(*whatsmeowPairing)
	if !ok {
		t.Fatalf("client = %T", c)
	}

	if p.cli.Store.ID != nil {
		t.Error("pairing client reuses a paired device")
	}

	if p.cli.EnableDecryptedEventBuffer || p.cli.UseRetryMessageStore {
		t.Error("pairing client writes message text to disk")
	}

	if _, ok := c.DeviceJID(); ok {
		t.Error("DeviceJID answers before pairing")
	}
}
