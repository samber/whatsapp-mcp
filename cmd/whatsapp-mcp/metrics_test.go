package main

import (
	"context"
	"errors"
	"log/slog"
	"path/filepath"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.mau.fi/whatsmeow/types"

	"github.com/samber/whatsapp-mcp/internal/crypto"
	"github.com/samber/whatsapp-mcp/internal/obs"
	"github.com/samber/whatsapp-mcp/internal/store"
	"github.com/samber/whatsapp-mcp/internal/wa"
	"github.com/samber/whatsapp-mcp/internal/waauth"
)

// labelResult is the result label of the upstream request metric.
const labelResult = "result"

// otherLabel is the catch-all label value of the fixed sets.
const otherLabel = "other"

const metricsTestKeys = "A:AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA="

// sampleOf returns the value of the sample of family name whose labels are
// exactly labels, and whether it exists.
func sampleOf(t *testing.T, reg *prometheus.Registry, name string, labels map[string]string) (float64, bool) {
	t.Helper()

	families, err := reg.Gather()
	require.NoError(t, err)

	for _, f := range families {
		if f.GetName() != "whatsapp_mcp_"+name {
			continue
		}

		for _, m := range f.GetMetric() {
			got := map[string]string{}
			for _, l := range m.GetLabel() {
				got[l.GetName()] = l.GetValue()
			}

			if len(got) != len(labels) {
				continue
			}

			match := true

			for k, v := range labels {
				match = match && got[k] == v
			}

			if !match {
				continue
			}

			if m.GetGauge() != nil {
				return m.GetGauge().GetValue(), true
			}

			return m.GetCounter().GetValue(), true
		}
	}

	return 0, false
}

func newMetricsStore(t *testing.T) *store.Store {
	t.Helper()

	kr, err := crypto.ParseKeyring(metricsTestKeys)
	require.NoError(t, err)

	st, err := store.Open(context.Background(), filepath.Join(t.TempDir(), "data", "db.sqlite"), kr)
	require.NoError(t, err)

	t.Cleanup(func() { assert.NoError(t, st.Close()) })

	return st
}

// TestSessionHooks_SessionDeathCounted: every death reason the manager emits
// reaches session_deaths_total under the same fixed value.
func TestSessionHooks_SessionDeathCounted(t *testing.T) {
	t.Parallel()

	reg := prometheus.NewRegistry()
	hooks := sessionHooks(obs.NewMetrics(reg), newMetricsStore(t), slog.New(slog.DiscardHandler))

	for _, reason := range []string{wa.ReasonLoggedOut, wa.ReasonBanned, wa.ReasonOther, wa.ReasonLoggedOut} {
		hooks.SessionDeath(reason)
	}

	for reason, want := range map[string]float64{wa.ReasonLoggedOut: 2, wa.ReasonBanned: 1, wa.ReasonOther: 1} {
		got, ok := sampleOf(t, reg, "session_deaths_total", map[string]string{"reason": reason})
		assert.True(t, ok, reason)
		assert.InDelta(t, want, got, 0, reason)
	}
}

// TestSessionHooks_UpstreamOpsKnown: every op the wa package reports is a value
// of the metric's fixed set, never collapsed to "other".
func TestSessionHooks_UpstreamOpsKnown(t *testing.T) {
	t.Parallel()

	reg := prometheus.NewRegistry()
	hooks := sessionHooks(obs.NewMetrics(reg), newMetricsStore(t), slog.New(slog.DiscardHandler))

	for _, op := range []string{wa.OpConnect, wa.OpSend, wa.OpHistory, wa.OpRecentChats, wa.OpGroups, wa.OpLogout} {
		hooks.UpstreamRequest(op, wa.ResultOK)
		hooks.UpstreamRequest(op, wa.ResultError)

		for _, res := range []string{wa.ResultOK, wa.ResultError} {
			got, ok := sampleOf(t, reg, "upstream_requests_total", map[string]string{"op": op, labelResult: res})
			assert.True(t, ok, op+" "+res)
			assert.InDelta(t, 1, got, 0, op+" "+res)
		}
	}

	_, other := sampleOf(t, reg, "upstream_requests_total", map[string]string{"op": "other", labelResult: wa.ResultOK})
	assert.False(t, other, "no op collapsed to other")
}

// TestSessionHooks_AnchorsStoredAfterFlush: the gauge follows the stored rows
// after each flush, and falls with them.
func TestSessionHooks_AnchorsStoredAfterFlush(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	reg := prometheus.NewRegistry()
	st := newMetricsStore(t)
	hooks := sessionHooks(obs.NewMetrics(reg), st, slog.New(slog.DiscardHandler))

	u, err := st.UpsertUser(ctx, "15555550101@s.whatsapp.net")
	require.NoError(t, err)

	now := time.Now().Unix()
	_, err = st.UpsertAnchors(ctx, u.ID, []store.Anchor{
		{ChatJID: "15555550200@s.whatsapp.net", MsgID: "m1", TS: now},
		{ChatJID: "15555550201@s.whatsapp.net", MsgID: "m2", TS: now},
	})
	require.NoError(t, err)

	hooks.AnchorsFlushed(ctx)

	got, ok := sampleOf(t, reg, "anchors_stored", nil)
	require.True(t, ok)
	assert.InDelta(t, 2, got, 0)

	require.NoError(t, st.DeleteAnchors(ctx, u.ID))
	hooks.AnchorsFlushed(ctx)

	got, _ = sampleOf(t, reg, "anchors_stored", nil)
	assert.InDelta(t, 0, got, 0)
}

// TestSessionHooks_AnchorsStoredCountFailureKeepsGauge: a failed count leaves
// the last value in place.
func TestSessionHooks_AnchorsStoredCountFailureKeepsGauge(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	reg := prometheus.NewRegistry()
	st := newMetricsStore(t)
	metrics := obs.NewMetrics(reg)
	hooks := sessionHooks(metrics, st, slog.New(slog.DiscardHandler))

	metrics.SetAnchorsStored(7)
	require.NoError(t, st.Close())

	hooks.AnchorsFlushed(ctx)

	got, _ := sampleOf(t, reg, "anchors_stored", nil)
	assert.InDelta(t, 7, got, 0)
}

// TestPairingDeps_WaitlistAndPhoneCodeCounted: the two waauth callbacks feed
// their metrics with the reasons waauth defines.
func TestPairingDeps_WaitlistAndPhoneCodeCounted(t *testing.T) {
	t.Parallel()

	reg := prometheus.NewRegistry()

	var d waauth.Deps

	instrumentPairing(&d, obs.NewMetrics(reg))

	require.NotNil(t, d.WaitlistSignup)
	require.NotNil(t, d.PhoneCodeRefused)

	d.WaitlistSignup()
	d.WaitlistSignup()

	for _, reason := range []string{waauth.PhoneRefusedRate, waauth.PhoneRefusedCooldown, waauth.PhoneRefusedFull} {
		d.PhoneCodeRefused(reason)
	}

	got, ok := sampleOf(t, reg, "waitlist_signups_total", nil)
	require.True(t, ok)
	assert.InDelta(t, 2, got, 0)

	for _, reason := range []string{"rate", "cooldown", "full"} {
		got, ok := sampleOf(t, reg, "pairing_phone_code_refused_total", map[string]string{"reason": reason})
		assert.True(t, ok, reason)
		assert.InDelta(t, 1, got, 0, reason)
	}

	_, other := sampleOf(t, reg, "pairing_phone_code_refused_total", map[string]string{"reason": "other"})
	assert.False(t, other, "waauth's reasons are all in the fixed set")
}

// fakePairingClient is a pairing client whose calls end with err.
type fakePairingClient struct {
	waauth.PairingClient

	err error
}

func (f fakePairingClient) Start(context.Context) (<-chan waauth.PairEvent, error) {
	return nil, f.err
}

func (f fakePairingClient) PairPhone(context.Context, string) (string, error) { return "", f.err }

func (f fakePairingClient) DeviceJID() (types.JID, bool) { return types.JID{}, false }

// TestMeteredPairing_CountsPairRequests: starting a pairing and asking a
// linking code are requests to WhatsApp, op "pair", ok or error.
func TestMeteredPairing_CountsPairRequests(t *testing.T) {
	t.Parallel()

	reg := prometheus.NewRegistry()
	metrics := obs.NewMetrics(reg)
	ctx := context.Background()

	okClient := meteredPairing{PairingClient: fakePairingClient{}, metrics: metrics}
	_, err := okClient.Start(ctx)
	require.NoError(t, err)
	_, err = okClient.PairPhone(ctx, "+33612345678")
	require.NoError(t, err)

	failing := meteredPairing{PairingClient: fakePairingClient{err: errors.New("down")}, metrics: metrics}
	_, err = failing.Start(ctx)
	require.Error(t, err)

	got, _ := sampleOf(t, reg, "upstream_requests_total", map[string]string{"op": opPair, labelResult: wa.ResultOK})
	assert.InDelta(t, 2, got, 0)

	got, _ = sampleOf(t, reg, "upstream_requests_total", map[string]string{"op": opPair, labelResult: wa.ResultError})
	assert.InDelta(t, 1, got, 0)
}

// TestPairingDeps_RepairCountedInTheClientEndFamily: a repair counts each
// client it ended as revoked_on_repair and a failed one as repair_failed, in
// client_disconnects_total, with no label value outside the fixed set.
func TestPairingDeps_RepairCountedInTheClientEndFamily(t *testing.T) {
	t.Parallel()

	reg := prometheus.NewRegistry()

	var d waauth.Deps

	instrumentPairing(&d, obs.NewMetrics(reg))

	require.NotNil(t, d.OtherClientsEnded)

	d.OtherClientsEnded(2, nil)
	d.OtherClientsEnded(1, errors.New("tokens"))

	got, ok := sampleOf(t, reg, "client_disconnects_total", map[string]string{labelResult: "revoked_on_repair"})
	require.True(t, ok)
	assert.InDelta(t, 3, got, 0)

	got, ok = sampleOf(t, reg, "client_disconnects_total", map[string]string{labelResult: "repair_failed"})
	require.True(t, ok)
	assert.InDelta(t, 1, got, 0)

	_, other := sampleOf(t, reg, "client_disconnects_total", map[string]string{labelResult: otherLabel})
	assert.False(t, other, "the repair results are in the fixed set")
}
