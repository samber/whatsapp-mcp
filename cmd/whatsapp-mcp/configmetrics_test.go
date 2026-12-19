package main

import (
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/samber/whatsapp-mcp/internal/obs"
)

func TestConfigSettings(t *testing.T) {
	t.Parallel()

	cfg := serveConfig(t,
		"--rate-limit-reads=11", "--rate-limit-writes=12", "--rate-limit-global=13",
		"--global-send-per-hour=14", "--global-send-per-day=15", "--message-retention=90m",
		"--read-only=true", "--read-only-allowlist=+33612345678,+14155550123", "--enable-dcr=false",
		"--max-in-flight-streams=16", "--max-stream-lifetime=15m")

	reg := prometheus.NewRegistry()
	obs.RegisterConfig(reg, configSettings(cfg))

	families, err := reg.Gather()
	if err != nil {
		t.Fatalf("Gather: %v", err)
	}

	got := map[string]float64{}

	for _, f := range families {
		got[strings.TrimPrefix(f.GetName(), "whatsapp_mcp_config_")] = f.GetMetric()[0].GetGauge().GetValue()
	}

	want := map[string]float64{
		"rate_limit_reads_per_minute":  11,
		"rate_limit_writes_per_minute": 12,
		"rate_limit_global_per_minute": 13,
		"global_send_per_hour":         14,
		"global_send_per_day":          15,
		"message_retention_seconds":    5400,
		"read_only":                    1,
		"read_only_allowlist":          2,
		"dcr_enabled":                  0,
		"max_in_flight_streams":        16,
		"max_stream_lifetime_seconds":  900,
	}

	if len(got) != len(want) {
		t.Fatalf("settings = %v, want %v", got, want)
	}

	for name, v := range want {
		if got[name] != v {
			t.Errorf("config_%s = %v, want %v", name, got[name], v)
		}
	}
}

// docConfigRow reads the first cell of a metrics table row naming a config_* gauge.
var docConfigRow = regexp.MustCompile("(?m)^\\|\\s*`config_([a-z_]+)`\\s*\\|")

// TestConfigSettingsDocumented keeps the config_* rows of the metrics table in
// docs/self-hosting.md equal to the gauges the binary registers.
func TestConfigSettingsDocumented(t *testing.T) {
	t.Parallel()

	raw, err := os.ReadFile("../../docs/self-hosting.md")
	if err != nil {
		t.Fatalf("read docs: %v", err)
	}

	var documented []string

	for _, m := range docConfigRow.FindAllStringSubmatch(string(raw), -1) {
		documented = append(documented, m[1])
	}

	var registered []string
	for _, s := range configSettings(serveConfig(t)) {
		registered = append(registered, s.Name)
	}

	slices.Sort(documented)
	slices.Sort(registered)

	if !slices.Equal(documented, registered) {
		t.Errorf("documented config gauges = %v, registered %v", documented, registered)
	}
}
