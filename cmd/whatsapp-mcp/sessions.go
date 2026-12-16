package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/samber/whatsapp-mcp/internal/config"
	"github.com/samber/whatsapp-mcp/internal/crypto"
	"github.com/samber/whatsapp-mcp/internal/msgbuf"
	"github.com/samber/whatsapp-mcp/internal/obs"
	"github.com/samber/whatsapp-mcp/internal/store"
	"github.com/samber/whatsapp-mcp/internal/tools"
	"github.com/samber/whatsapp-mcp/internal/wa"
	"github.com/samber/whatsapp-mcp/internal/waauth"
)

// whatsappSide is the WhatsApp half of the server: the session manager, its
// message buffer and the pairing upstream that hands it new devices.
type whatsappSide struct {
	sessions *wa.Manager
	buf      *msgbuf.Pool
	pairing  *waauth.Upstream
}

// newSessions builds the message buffer, the WhatsApp session manager and the
// pairing upstream on st: devices load and pair through one encrypting
// container, and no new session starts once draining closes.
func newSessions(cfg config.Config, st *store.Store, kr *crypto.Keyring, draining <-chan struct{}, log *slog.Logger, metrics *obs.Metrics) (whatsappSide, error) {
	devices, err := wa.OpenContainer(st, kr, log)
	if err != nil {
		return whatsappSide{}, err
	}

	buf := msgbuf.New(msgbuf.Config{Retention: cfg.MessageRetention}, time.Now)

	m := wa.NewManager(wa.ManagerConfig{Draining: draining}, wa.ManagerDeps{
		Store:   st,
		Devices: devices,
		Keyring: kr,
		Buffer:  buf,
		Hooks:   sessionHooks(metrics, st, log),
		Log:     log,
	})

	allowlist, err := tools.NewAllowlist(cfg.ReadOnlyAllowlist)
	if err != nil {
		return whatsappSide{}, err
	}

	deps := waauth.Deps{
		Store:    st,
		Issuer:   issuerOf(cfg),
		Callback: pairingCallbackPath,
		// An account may choose "Read and write" unless the server is
		// read-only and the account's number is not on the allowlist.
		CanWrite:  canWrite(cfg.ReadOnly, allowlist),
		Retention: cfg.MessageRetention,
		// Behind a reverse proxy, the per-address pairing cap counts the
		// client addresses the proxy writes (TRUSTED_PROXY_HEADER).
		TrustedProxyHeader: cfg.TrustedProxyHeader,
		NewPairingClient:   meterPairingClients(waauth.NewPairingClients(devices, kr, m, log), metrics),
		Log:                log,
	}
	instrumentPairing(&deps, metrics)

	pairing := waauth.New(deps)

	return whatsappSide{sessions: m, buf: buf, pairing: pairing}, nil
}

// sessionStopper is the part of the session manager the stop uses.
type sessionStopper interface {
	FlushAnchors(ctx context.Context) error
	Close(deadline time.Time) error
}

// stopSessions writes every pending chat anchor at once, disconnects the
// sessions (no logout), then writes again the anchors noted while they were
// closing. It runs before the store closes. A failed flush is returned after
// the rest ran: the anchors noted since the last tick are lost, which the
// caller reports.
func stopSessions(ctx context.Context, s sessionStopper, deadline time.Time) error {
	flushCtx, cancel := context.WithDeadline(context.WithoutCancel(ctx), deadline)
	defer cancel()

	var errs []error

	if err := s.FlushAnchors(flushCtx); err != nil {
		errs = append(errs, fmt.Errorf("shutdown: flush chat anchors: %w", err))
	}

	if err := s.Close(deadline); err != nil {
		errs = append(errs, fmt.Errorf("shutdown: close sessions: %w", err))
	}

	if err := s.FlushAnchors(flushCtx); err != nil {
		errs = append(errs, fmt.Errorf("shutdown: flush chat anchors after close: %w", err))
	}

	return errors.Join(errs...)
}

// canWrite is the pairing page's rule for "Read and write": everyone outside
// read-only mode, only allowlisted accounts inside it.
func canWrite(readOnly bool, allowlist tools.Allowlist) func(accountJID string) bool {
	return func(accountJID string) bool { return !readOnly || allowlist.Allows(accountJID) }
}
