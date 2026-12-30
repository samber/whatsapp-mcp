package obs

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/samber/whatsapp-mcp/internal/mcpauth"
)

// metricPrefix is the required prefix of every metric name.
const metricPrefix = "whatsapp_mcp_"

func exercise(m *Metrics) {
	m.ToolCall("example", "ok", 30*time.Millisecond)
	m.RateLimited("write")
	m.Grant("authorization_code")
	m.UpstreamRequest("send", "ok")
	m.SessionDeath("banned")
	m.Undecryptable("unavailable")
	m.HistorySystemEntries("security", 2)
	m.ClientEnded("kept")
	m.WaitlistSignup()
	m.PhoneCodeRefused("rate")
	m.SetAnchorsStored(3)
	m.BatchRefused()
	m.StreamStarted()
	m.StreamFinished()
	m.StreamRefused(StreamServerCap)
	m.StreamExpired()
	m.Subscribed(SubscriptionKindChat, SubscriptionOK)
	m.SubscriptionNotified(NotificationSent)
	m.WatchRuntime(Sources{
		LiveSessions:   func() int { return 2 },
		Pairings:       func() int { return 1 },
		AnchorsDropped: func() uint64 { return 4 },
		Subscriptions:  func() int { return 5 },
	})
}

func TestMetrics_NoUserLabels(t *testing.T) {
	t.Parallel()

	reg := prometheus.NewRegistry()
	exercise(NewMetrics(reg))

	families, err := reg.Gather()
	if err != nil {
		t.Fatalf("Gather: %v", err)
	}

	if len(families) == 0 {
		t.Fatal("no metric gathered")
	}

	allowed := map[string]bool{"tool": true, "status": true, "kind": true, labelOp: true, labelResult: true, labelReason: true, labelType: true}

	for _, f := range families {
		if !strings.HasPrefix(f.GetName(), metricPrefix) {
			t.Errorf("metric %q lacks prefix %q", f.GetName(), metricPrefix)
		}

		for _, metric := range f.GetMetric() {
			for _, l := range metric.GetLabel() {
				name := strings.ToLower(l.GetName())
				if strings.HasPrefix(name, "user") || strings.HasPrefix(name, "client") {
					t.Errorf("metric %q has identifying label %q", f.GetName(), l.GetName())
				}

				if !allowed[l.GetName()] {
					t.Errorf("metric %q has unexpected label %q", f.GetName(), l.GetName())
				}
			}
		}
	}
}

func TestMetrics_Values(t *testing.T) {
	t.Parallel()

	reg := prometheus.NewRegistry()
	m := NewMetrics(reg)
	exercise(m)

	if got := testutil.ToFloat64(m.toolCalls.WithLabelValues("example", "ok")); got != 1 {
		t.Errorf("tool calls = %v, want 1", got)
	}

	if got := testutil.ToFloat64(m.rateLimited.WithLabelValues("write")); got != 1 {
		t.Errorf("rate limited = %v, want 1", got)
	}

	if got := testutil.ToFloat64(m.grants.WithLabelValues("authorization_code")); got != 1 {
		t.Errorf("grants = %v, want 1", got)
	}
}

func TestMetrics_NilIsNoop(t *testing.T) {
	t.Parallel()

	var m *Metrics
	exercise(m)
}

func TestMetrics_AuthCounts(t *testing.T) {
	t.Parallel()

	reg := prometheus.NewRegistry()
	m := NewMetrics(reg)
	auth := m.Auth()
	auth.ClientAuth("ok")
	auth.KeySetFetch("stale")
	auth.DocumentRefused("status_404")
	auth.Grant(mcpauth.GrantRefreshToken)

	checks := map[string]*prometheus.CounterVec{
		"client auth":       m.clientAuth,
		"key set fetches":   m.keySetFetches,
		"documents refused": m.documentsRefused,
		"grants":            m.grants,
	}
	labels := map[string]string{
		"client auth":       "ok",
		"key set fetches":   "stale",
		"documents refused": "status_404",
		"grants":            mcpauth.GrantRefreshToken,
	}

	for name, vec := range checks {
		if got := testutil.ToFloat64(vec.WithLabelValues(labels[name])); got != 1 {
			t.Errorf("%s = %v, want 1", name, got)
		}
	}

	families, err := reg.Gather()
	if err != nil {
		t.Fatalf("gather: %v", err)
	}

	names := map[string]bool{}
	for _, f := range families {
		names[f.GetName()] = true
	}

	for _, want := range []string{
		"whatsapp_mcp_oauth_client_auth_total",
		"whatsapp_mcp_oauth_key_set_fetches_total",
		"whatsapp_mcp_oauth_documents_refused_total",
		"whatsapp_mcp_oauth_grants_total",
	} {
		if !names[want] {
			t.Errorf("metric %s not exposed", want)
		}
	}
}

func TestMetrics_AuthNilSafe(t *testing.T) {
	t.Parallel()

	auth := (*Metrics)(nil).Auth()
	auth.ClientAuth("ok")
	auth.KeySetFetch("stale")
	auth.DocumentRefused("status_404")
	auth.Grant(mcpauth.GrantAuthorizationCode)
}

// TestMetrics_HelpAndLabels pins the help text and label names that
// Prometheus shows for the tool call counter and the three oauth_ counters
// fed by the shared authorization server. docs/self-hosting.md lists the
// same label values.
func TestMetrics_HelpAndLabels(t *testing.T) {
	t.Parallel()

	reg := prometheus.NewRegistry()
	m := NewMetrics(reg)
	m.ToolCall("example", "ok", time.Millisecond)

	auth := m.Auth()
	auth.ClientAuth("ok")
	auth.KeySetFetch("ok")
	auth.DocumentRefused("status_404")

	want := map[string]struct {
		help   string
		labels []string
	}{
		"whatsapp_mcp_tool_calls_total": {
			help:   "MCP tool calls by tool and status (ok, error, rate_limited, canceled, invalid_input).",
			labels: []string{"status", "tool"},
		},
		"whatsapp_mcp_oauth_client_auth_total": {
			help:   "Client authentications at the token and revocation endpoints, by result.",
			labels: []string{"result"},
		},
		"whatsapp_mcp_oauth_key_set_fetches_total": {
			help:   "Fetches of private_key_jwt clients' key sets (jwks_uri), by result.",
			labels: []string{"result"},
		},
		"whatsapp_mcp_oauth_documents_refused_total": {
			help:   "Client ID Metadata Documents refused, by reason.",
			labels: []string{"reason"},
		},
	}

	families, err := reg.Gather()
	if err != nil {
		t.Fatalf("Gather: %v", err)
	}

	seen := map[string]bool{}

	for _, f := range families {
		w, ok := want[f.GetName()]
		if !ok {
			continue
		}

		seen[f.GetName()] = true

		if f.GetHelp() != w.help {
			t.Errorf("%s help = %q, want %q", f.GetName(), f.GetHelp(), w.help)
		}

		for _, metric := range f.GetMetric() {
			var names []string
			for _, l := range metric.GetLabel() {
				names = append(names, l.GetName())
			}

			// Gather sorts label pairs by name.
			if !slices.Equal(names, w.labels) {
				t.Errorf("%s labels = %v, want %v", f.GetName(), names, w.labels)
			}
		}
	}

	for name := range want {
		if !seen[name] {
			t.Errorf("metric %s not gathered", name)
		}
	}
}

// TestMetrics_RuntimeFamilies: the runtime metrics exist under the names of
// docs/self-hosting.md, with the label sets listed there and no other.
func TestMetrics_RuntimeFamilies(t *testing.T) {
	t.Parallel()

	reg := prometheus.NewRegistry()
	exercise(NewMetrics(reg))

	want := map[string][]string{
		"upstream_requests_total":          {"op", "result"},
		"live_sessions":                    nil,
		"requests_in_flight":               nil,
		"requests_in_flight_max":           nil,
		"requests_refused_total":           nil,
		"pairings_in_progress":             nil,
		"anchors_stored":                   nil,
		"anchors_dropped_total":            nil,
		"session_deaths_total":             {"reason"},
		"undecryptable_messages_total":     {"kind"},
		"history_system_entries_total":     {"type"},
		"client_disconnects_total":         {labelResult},
		"waitlist_signups_total":           nil,
		"pairing_phone_code_refused_total": {"reason"},
		"subscriptions_active":             nil,
		"subscriptions_opened_total":       {"kind", labelResult},
		"subscription_notifications_total": {labelResult},
	}

	families, err := reg.Gather()
	if err != nil {
		t.Fatalf("Gather: %v", err)
	}

	got := map[string][]string{}

	for _, f := range families {
		for _, m := range f.GetMetric() {
			var names []string
			for _, l := range m.GetLabel() {
				names = append(names, l.GetName())
			}

			got[strings.TrimPrefix(f.GetName(), metricPrefix)] = names
		}
	}

	for name, labels := range want {
		g, ok := got[name]
		if !ok {
			t.Errorf("metric %s not exposed", name)
			continue
		}

		if !slices.Equal(g, labels) {
			t.Errorf("%s labels = %v, want %v", name, g, labels)
		}
	}
}

func TestMetrics_RuntimeValues(t *testing.T) {
	t.Parallel()

	reg := prometheus.NewRegistry()
	m := NewMetrics(reg)
	exercise(m)
	m.UpstreamRequest("send", "ok")
	m.SessionDeath("banned")

	checks := []struct {
		name string
		got  float64
		want float64
	}{
		{"send ok", testutil.ToFloat64(m.upstreamRequests.WithLabelValues("send", "ok")), 2},
		{"banned deaths", testutil.ToFloat64(m.sessionDeaths.WithLabelValues("banned")), 2},
		{"signups", testutil.ToFloat64(m.waitlistSignups), 1},
		{"phone refused rate", testutil.ToFloat64(m.phoneRefused.WithLabelValues("rate")), 1},
		{"anchors stored", testutil.ToFloat64(m.anchorsStored), 3},
	}

	for _, c := range checks {
		if c.got != c.want {
			t.Errorf("%s = %v, want %v", c.name, c.got, c.want)
		}
	}

	families, err := reg.Gather()
	if err != nil {
		t.Fatalf("Gather: %v", err)
	}

	gauges := map[string]float64{}

	for _, f := range families {
		if f.GetName() == metricPrefix+"live_sessions" || f.GetName() == metricPrefix+"pairings_in_progress" ||
			f.GetName() == metricPrefix+"anchors_dropped_total" {
			m := f.GetMetric()[0]
			if m.GetGauge() != nil {
				gauges[f.GetName()] = m.GetGauge().GetValue()
			} else {
				gauges[f.GetName()] = m.GetCounter().GetValue()
			}
		}
	}

	if gauges[metricPrefix+"live_sessions"] != 2 || gauges[metricPrefix+"pairings_in_progress"] != 1 ||
		gauges[metricPrefix+"anchors_dropped_total"] != 4 {
		t.Errorf("runtime gauges = %v, want live 2, pairings 1, dropped 4", gauges)
	}
}

// TestMetrics_UnknownLabelValuesCollapse: a value outside the fixed set
// becomes "other", so a bug upstream can never create a series per value.
func TestMetrics_UnknownLabelValuesCollapse(t *testing.T) {
	t.Parallel()

	reg := prometheus.NewRegistry()
	m := NewMetrics(reg)
	m.UpstreamRequest("15555550123@s.whatsapp.net", "weird")
	m.SessionDeath("user-42")
	m.PhoneCodeRefused("+33612345678")

	for name, c := range map[string]float64{
		"upstream": testutil.ToFloat64(m.upstreamRequests.WithLabelValues("other", "error")),
		"death":    testutil.ToFloat64(m.sessionDeaths.WithLabelValues("other")),
		"phone":    testutil.ToFloat64(m.phoneRefused.WithLabelValues("other")),
	} {
		if c != 1 {
			t.Errorf("%s collapsed count = %v, want 1", name, c)
		}
	}
}

func TestMetrics_RuntimeNilSafe(t *testing.T) {
	t.Parallel()

	var m *Metrics
	m.UpstreamRequest("send", "ok")
	m.SessionDeath("banned")
	m.WaitlistSignup()
	m.PhoneCodeRefused("rate")
	m.SetAnchorsStored(1)
	m.Subscribed(SubscriptionKindAll, SubscriptionOK)
	m.SubscriptionNotified(NotificationSent)
	m.WatchRuntime(Sources{})
}

// TestMetrics_RevokeAndEditAreFixedOps: the two ops keep their own series, and
// an op outside the set still collapses to other.
func TestMetrics_RevokeAndEditAreFixedOps(t *testing.T) {
	t.Parallel()

	m := NewMetrics(prometheus.NewRegistry())
	m.UpstreamRequest("revoke", "ok")
	m.UpstreamRequest("edit", "error")
	m.UpstreamRequest("react", "ok")

	for op, result := range map[string]string{"revoke": "ok", "edit": "error", labelOther: "ok"} {
		if got := testutil.ToFloat64(m.upstreamRequests.WithLabelValues(op, result)); got != 1 {
			t.Errorf("%s %s = %v, want 1", op, result, got)
		}
	}
}

// TestMetrics_Subscriptions: the fixed values keep their own series, anything
// else collapses (an unknown kind to other, an unknown result to the failure
// value), and the gauge reads the live count.
func TestMetrics_Subscriptions(t *testing.T) {
	t.Parallel()

	reg := prometheus.NewRegistry()
	m := NewMetrics(reg)
	m.Subscribed(SubscriptionKindAll, SubscriptionOK)
	m.Subscribed(SubscriptionKindChat, SubscriptionRefused)
	m.Subscribed("15555550123@s.whatsapp.net", "weird")
	m.SubscriptionNotified(NotificationSent)
	m.SubscriptionNotified(NotificationCoalesced)
	m.SubscriptionNotified("user-42")
	m.WatchRuntime(Sources{Subscriptions: func() int { return 7 }})

	for name, c := range map[string]struct{ got, want float64 }{
		"all ok":          {testutil.ToFloat64(m.subscribed.WithLabelValues("all", "ok")), 1},
		"chat refused":    {testutil.ToFloat64(m.subscribed.WithLabelValues("chat", "refused")), 1},
		"collapsed kind":  {testutil.ToFloat64(m.subscribed.WithLabelValues("other", "refused")), 1},
		"sent":            {testutil.ToFloat64(m.subscriptions.WithLabelValues("sent")), 1},
		"coalesced":       {testutil.ToFloat64(m.subscriptions.WithLabelValues("coalesced")), 1},
		"collapsed fails": {testutil.ToFloat64(m.subscriptions.WithLabelValues("failed")), 1},
	} {
		if c.got != c.want {
			t.Errorf("%s = %v, want %v", name, c.got, c.want)
		}
	}

	families, err := reg.Gather()
	if err != nil {
		t.Fatalf("Gather: %v", err)
	}

	for _, f := range families {
		if f.GetName() == metricPrefix+"subscriptions_active" && f.GetMetric()[0].GetGauge().GetValue() != 7 {
			t.Errorf("subscriptions_active = %v, want 7", f.GetMetric()[0].GetGauge().GetValue())
		}
	}
}

func TestMetrics_HealthCheck(t *testing.T) {
	t.Parallel()

	reg := prometheus.NewRegistry()
	m := NewMetrics(reg)

	for _, result := range HealthResults {
		m.HealthCheck(result)
	}

	m.HealthCheck(HealthLocked)

	for _, result := range HealthResults {
		want := 1.0
		if result == HealthLocked {
			want = 2
		}

		if got := testutil.ToFloat64(m.healthChecks.WithLabelValues(result)); got != want {
			t.Errorf("health_checks_total{result=%q} = %v, want %v", result, got, want)
		}
	}

	(*Metrics)(nil).HealthCheck(HealthOK)
}

func TestMetrics_StreamsAndBatches(t *testing.T) {
	t.Parallel()

	reg := prometheus.NewRegistry()
	m := NewMetrics(reg)

	m.StreamStarted()
	m.StreamStarted()
	m.StreamFinished()
	m.StreamRefused(StreamServerCap)
	m.StreamRefused(StreamServerCap)
	m.StreamExpired()
	m.BatchRefused()

	if got := testutil.ToFloat64(m.streams); got != 1 {
		t.Errorf("streams_in_flight = %v, want 1", got)
	}

	if got := testutil.ToFloat64(m.streamsRefused.WithLabelValues(StreamServerCap)); got != 2 {
		t.Errorf("streams_refused_total{reason=server_cap} = %v, want 2", got)
	}

	if got := testutil.ToFloat64(m.streamsExpired); got != 1 {
		t.Errorf("streams_expired_total = %v, want 1", got)
	}

	if got := testutil.ToFloat64(m.batchRefused); got != 1 {
		t.Errorf("batch_requests_refused_total = %v, want 1", got)
	}

	// A nil Metrics (tests that skip metrics) must not panic.
	var none *Metrics
	none.BatchRefused()
	none.StreamStarted()
	none.StreamFinished()
	none.StreamRefused(StreamServerCap)
	none.StreamExpired()
}
