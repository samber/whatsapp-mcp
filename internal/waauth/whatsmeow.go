package waauth

import (
	"context"
	"fmt"
	"log/slog"

	"go.mau.fi/whatsmeow"
	wastore "go.mau.fi/whatsmeow/store"
	"go.mau.fi/whatsmeow/types"

	"github.com/samber/whatsapp-mcp/internal/crypto"
	"github.com/samber/whatsapp-mcp/internal/wa"
	"github.com/samber/whatsapp-mcp/internal/wa/securestore"
)

const (
	// pairClientName is the companion name WhatsApp shows in Linked devices;
	// WhatsApp only accepts "Browser (OS)" with common browsers and systems.
	pairClientName = "Chrome (Linux)"
	// deviceOSName is the name WhatsApp lists for a device paired by QR code;
	// it is free text there, unlike the phone-number flow's pairClientName.
	deviceOSName = "WhatsApp MCP"
	// pairEventBuffer lets the QR stream run ahead of the step's watcher by a
	// few events; whatsmeow sends at most a handful per pairing.
	pairEventBuffer = 8
)

// deviceOSVersion is the version WhatsApp lists beside deviceOSName; it only
// has to be a valid triple.
var deviceOSVersion = [3]uint32{0, 1, 0}

// Fixed reasons of a failed pairing, safe to log.
const (
	reasonTimeout     = "timeout"
	reasonOutdated    = "client_outdated"
	reasonUnexpected  = "unexpected_state"
	reasonNoMultiDev  = "scanned_without_multidevice"
	reasonError       = "error"
	reasonOtherFailed = "other"
)

// NewPairingClients returns the factory of real pairing clients: each pairs
// a new device of devices, sealed with kr, and is adopted into m once
// paired. It turns off full history sync for every device paired afterwards:
// pairing never asks the phone for the whole history.
func NewPairingClients(devices *securestore.Container, kr *crypto.Keyring, m *wa.Manager, log *slog.Logger) func() (PairingClient, error) {
	wastore.DeviceProps.RequireFullSync = new(false)

	wastore.SetOSInfo(deviceOSName, deviceOSVersion)

	return func() (PairingClient, error) {
		cli, err := wa.NewClient(devices.NewDevice(), kr, log)
		if err != nil {
			return nil, fmt.Errorf("waauth: pairing client: %w", err)
		}

		return &whatsmeowPairing{cli: cli, m: m}, nil
	}
}

// whatsmeowPairing is a PairingClient over a whatsmeow client of a new device.
type whatsmeowPairing struct {
	cli *whatsmeow.Client
	m   *wa.Manager
}

var _ PairingClient = (*whatsmeowPairing)(nil)

// Start implements PairingClient. The connection's own context is never
// canceled: once paired it becomes the user's session.
func (p *whatsmeowPairing) Start(ctx context.Context) (<-chan PairEvent, error) {
	items, err := p.cli.GetQRChannel(ctx)
	if err != nil {
		return nil, fmt.Errorf("waauth: qr channel: %w", err)
	}

	if err := p.cli.ConnectContext(context.WithoutCancel(ctx)); err != nil {
		return nil, fmt.Errorf("waauth: connect: %w", err)
	}

	out := make(chan PairEvent, pairEventBuffer)

	go func() {
		defer close(out)

		for item := range items {
			if ev, ok := translateQR(item); ok {
				out <- ev
			}
		}
	}()

	return out, nil
}

// translateQR maps a whatsmeow QR item to a pairing event; false for items
// the pairing ignores (passkey prompts, which phones answer themselves).
func translateQR(item whatsmeow.QRChannelItem) (PairEvent, bool) {
	switch item.Event {
	case whatsmeow.QRChannelEventCode:
		return PairEvent{Kind: EventCode, Code: item.Code}, true
	case whatsmeow.QRChannelSuccess.Event:
		return PairEvent{Kind: EventSuccess}, true
	case whatsmeow.QRChannelEventPasskeyRequest, whatsmeow.QRChannelEventPasskeyResponse:
		return PairEvent{}, false
	case whatsmeow.QRChannelTimeout.Event:
		return PairEvent{Kind: EventFailed, Reason: reasonTimeout}, true
	case whatsmeow.QRChannelClientOutdated.Event:
		return PairEvent{Kind: EventFailed, Reason: reasonOutdated}, true
	case whatsmeow.QRChannelErrUnexpectedEvent.Event:
		return PairEvent{Kind: EventFailed, Reason: reasonUnexpected}, true
	case whatsmeow.QRChannelScannedWithoutMultidevice.Event:
		return PairEvent{Kind: EventFailed, Reason: reasonNoMultiDev}, true
	case whatsmeow.QRChannelEventError:
		// The error text can name the account: only its class goes on.
		return PairEvent{Kind: EventFailed, Reason: reasonError}, true
	default:
		return PairEvent{Kind: EventFailed, Reason: reasonOtherFailed}, true
	}
}

// PairPhone implements PairingClient.
func (p *whatsmeowPairing) PairPhone(ctx context.Context, phone string) (string, error) {
	return p.cli.PairPhone(ctx, phone, true, whatsmeow.PairClientChrome, pairClientName)
}

// DeviceJID implements PairingClient. whatsmeow sets the store's id before it
// emits the success event, which reaches the caller through channels.
func (p *whatsmeowPairing) DeviceJID() (types.JID, bool) {
	if id := p.cli.Store.ID; id != nil {
		return *id, true
	}

	return types.JID{}, false
}

// Adopt implements PairingClient.
func (p *whatsmeowPairing) Adopt(ctx context.Context, userID, prevDevice string) (wa.AdoptResult, error) {
	return p.m.AdoptWhatsmeow(ctx, userID, prevDevice, p.cli)
}

// Logout implements PairingClient.
func (p *whatsmeowPairing) Logout(ctx context.Context) error { return p.cli.Logout(ctx) }

// Disconnect implements PairingClient.
func (p *whatsmeowPairing) Disconnect() { p.cli.Disconnect() }
