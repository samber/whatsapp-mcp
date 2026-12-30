package main

import (
	"context"
	"log/slog"

	"go.mau.fi/whatsmeow/types"

	"github.com/samber/whatsapp-mcp/internal/logerr"
	"github.com/samber/whatsapp-mcp/internal/obs"
	"github.com/samber/whatsapp-mcp/internal/store"
	"github.com/samber/whatsapp-mcp/internal/wa"
	"github.com/samber/whatsapp-mcp/internal/waauth"
)

// opPair is the upstream_requests_total op of a pairing connection's requests
// (the QR stream and the linking code), which the session manager never sees.
const opPair = "pair"

// sessionHooks connects the session manager's callbacks to the metrics. The
// anchors gauge is read from the store after each anchor write, so it always
// matches the rows; a failed count keeps the last value.
func sessionHooks(metrics *obs.Metrics, st *store.Store, log *slog.Logger) wa.Hooks {
	return wa.Hooks{
		SessionDeath:         metrics.SessionDeath,
		UpstreamRequest:      metrics.UpstreamRequest,
		Undecryptable:        metrics.Undecryptable,
		HistorySystemEntries: metrics.HistorySystemEntries,
		AnchorsFlushed:       func(ctx context.Context) { refreshAnchorsStored(ctx, metrics, st, log) },
	}
}

// refreshAnchorsStored reads the stored anchors into the gauge; serve runs it
// at start too, so the gauge is right before the first flush.
func refreshAnchorsStored(ctx context.Context, metrics *obs.Metrics, st *store.Store, log *slog.Logger) {
	n, err := st.CountAnchors(ctx)
	if err != nil {
		log.WarnContext(ctx, "count stored chat anchors failed", slog.String("error_type", logerr.Type(err)))

		return
	}

	metrics.SetAnchorsStored(n)
}

// instrumentPairing sets the pairing upstream's metric callbacks.
func instrumentPairing(d *waauth.Deps, metrics *obs.Metrics) {
	d.WaitlistSignup = metrics.WaitlistSignup
	d.PhoneCodeRefused = metrics.PhoneCodeRefused
	d.OtherClientsEnded = func(n int, err error) { countRepairEnds(metrics, n, err) }
}

// Results of a repair, label values of client_disconnects_total.
const (
	// endRevokedOnRepair counts a client whose grant a new pairing revoked
	// because the phone had removed the previous device.
	endRevokedOnRepair = "revoked_on_repair"
	// endRepairFailed counts a repair that could not fully revoke the other
	// clients.
	endRepairFailed = "repair_failed"
)

// clientEndCounter is the part of obs.Metrics a repair counts with.
type clientEndCounter interface {
	ClientEnded(result string)
}

// countRepairEnds counts the n clients a repair ended, and the failure of one
// that could not end them all.
func countRepairEnds(m clientEndCounter, n int, err error) {
	for range n {
		m.ClientEnded(endRevokedOnRepair)
	}

	if err != nil {
		m.ClientEnded(endRepairFailed)
	}
}

// meteredPairing counts the requests a pairing client makes to WhatsApp.
type meteredPairing struct {
	waauth.PairingClient

	metrics *obs.Metrics
}

// result is the metric result of err.
func result(err error) string {
	if err != nil {
		return wa.ResultError
	}

	return wa.ResultOK
}

// Start implements waauth.PairingClient.
func (p meteredPairing) Start(ctx context.Context) (<-chan waauth.PairEvent, error) {
	events, err := p.PairingClient.Start(ctx)
	p.metrics.UpstreamRequest(opPair, result(err))

	return events, err
}

// PairPhone implements waauth.PairingClient.
func (p meteredPairing) PairPhone(ctx context.Context, phone string) (string, error) {
	code, err := p.PairingClient.PairPhone(ctx, phone)
	p.metrics.UpstreamRequest(opPair, result(err))

	return code, err
}

// Logout implements waauth.PairingClient: a device paired but never claimed
// is logged out of the account.
func (p meteredPairing) Logout(ctx context.Context) error {
	err := p.PairingClient.Logout(ctx)
	p.metrics.UpstreamRequest(wa.OpLogout, result(err))

	return err
}

// DeviceJID implements waauth.PairingClient; it is no request.
func (p meteredPairing) DeviceJID() (types.JID, bool) { return p.PairingClient.DeviceJID() }

// meterPairingClients wraps every client newClient builds in meteredPairing.
func meterPairingClients(newClient func() (waauth.PairingClient, error), metrics *obs.Metrics) func() (waauth.PairingClient, error) {
	return func() (waauth.PairingClient, error) {
		c, err := newClient()
		if err != nil {
			return nil, err
		}

		return meteredPairing{PairingClient: c, metrics: metrics}, nil
	}
}
