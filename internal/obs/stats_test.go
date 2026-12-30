package obs

import (
	"strings"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/samber/whatsapp-mcp/internal/store"
)

func TestMetrics_Census(t *testing.T) {
	t.Parallel()

	m := NewMetrics(prometheus.NewRegistry())
	m.Census(store.Census{Users: 5, ClientsCIMD: 3, ClientsDCR: 2, Connections: 7, ConnectionsRead: 6, ConnectionsWrite: 2, Groups: 9, Waitlist: 8, Scheduled: 3, ActiveHour: 1, ActiveDay: 4})

	for _, c := range []struct {
		name string
		got  float64
		want float64
	}{
		{"connected_users", testutil.ToFloat64(m.stats.users), 5},
		{"connections", testutil.ToFloat64(m.stats.connections), 7},
		{"mcp_clients cimd", testutil.ToFloat64(m.stats.clients.WithLabelValues(ClientCIMD)), 3},
		{"mcp_clients dcr", testutil.ToFloat64(m.stats.clients.WithLabelValues(ClientDCR)), 2},
		{"active_users 1h", testutil.ToFloat64(m.stats.activeUsers.WithLabelValues(ActiveHour)), 1},
		{"active_users 24h", testutil.ToFloat64(m.stats.activeUsers.WithLabelValues(ActiveDay)), 4},
		{"connections_with_scope read", testutil.ToFloat64(m.stats.scoped.WithLabelValues(ScopeRead)), 6},
		{"connections_with_scope write", testutil.ToFloat64(m.stats.scoped.WithLabelValues(ScopeWrite)), 2},
		{"groups_stored", testutil.ToFloat64(m.stats.groups), 9},
		{"waitlist_entries", testutil.ToFloat64(m.stats.waitlist), 8},
		{"scheduled_messages_pending", testutil.ToFloat64(m.stats.scheduled), 3},
	} {
		if c.got != c.want {
			t.Errorf("%s = %v, want %v", c.name, c.got, c.want)
		}
	}

	// A later census replaces the values: a gauge never keeps a stale count.
	m.Census(store.Census{Users: 4})

	if got := testutil.ToFloat64(m.stats.users); got != 4 {
		t.Errorf("connected_users after a second census = %v, want 4", got)
	}

	if got := testutil.ToFloat64(m.stats.clients.WithLabelValues(ClientCIMD)); got != 0 {
		t.Errorf("mcp_clients cimd after a second census = %v, want 0", got)
	}
}

func TestMetrics_CensusLabelValues(t *testing.T) {
	t.Parallel()

	reg := prometheus.NewRegistry()
	NewMetrics(reg).Census(store.Census{})

	families, err := reg.Gather()
	if err != nil {
		t.Fatalf("Gather: %v", err)
	}

	seen := map[string][]string{}

	for _, f := range families {
		for _, metric := range f.GetMetric() {
			for _, l := range metric.GetLabel() {
				seen[f.GetName()+"/"+l.GetName()] = append(seen[f.GetName()+"/"+l.GetName()], l.GetValue())
			}
		}
	}

	for key, want := range map[string][]string{
		metricPrefix + "mcp_clients/source":           ClientSources,
		metricPrefix + "active_users/window":          ActiveWindows,
		metricPrefix + "connections_with_scope/scope": ConnectionScopes,
	} {
		if got := seen[key]; strings.Join(got, ",") != strings.Join(want, ",") {
			t.Errorf("%s values = %v, want %v", key, got, want)
		}
	}
}

func TestRegisterConfig(t *testing.T) {
	t.Parallel()

	reg := prometheus.NewRegistry()
	RegisterConfig(reg, []Setting{
		{Name: "rate_limit_reads_per_minute", Help: "Reads per minute.", Value: 120},
		{Name: "dcr_enabled", Help: "DCR switch.", Value: Flag(true)},
		{Name: "read_only", Help: "Read-only switch.", Value: Flag(false)},
	})

	families, err := reg.Gather()
	if err != nil {
		t.Fatalf("Gather: %v", err)
	}

	got := map[string]float64{}

	for _, f := range families {
		if len(f.GetMetric()) != 1 || len(f.GetMetric()[0].GetLabel()) != 0 {
			t.Errorf("%s: want one unlabeled sample", f.GetName())
			continue
		}

		got[f.GetName()] = f.GetMetric()[0].GetGauge().GetValue()
	}

	want := map[string]float64{
		metricPrefix + "config_rate_limit_reads_per_minute": 120,
		metricPrefix + "config_dcr_enabled":                 1,
		metricPrefix + "config_read_only":                   0,
	}

	if len(got) != len(want) {
		t.Fatalf("gauges = %v, want %v", got, want)
	}

	for name, v := range want {
		if got[name] != v {
			t.Errorf("%s = %v, want %v", name, got[name], v)
		}
	}
}

func TestRegisterConfig_DuplicateNamePanics(t *testing.T) {
	t.Parallel()

	defer func() {
		if recover() == nil {
			t.Error("a duplicate setting name did not panic")
		}
	}()

	RegisterConfig(prometheus.NewRegistry(), []Setting{{Name: "a", Help: "h"}, {Name: "a", Help: "h"}})
}

func TestMetrics_CensusNilIsNoop(t *testing.T) {
	t.Parallel()

	var m *Metrics

	m.Census(store.Census{Users: 1})
}
