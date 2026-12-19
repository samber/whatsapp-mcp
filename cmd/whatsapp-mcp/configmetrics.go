package main

import (
	"github.com/samber/whatsapp-mcp/internal/config"
	"github.com/samber/whatsapp-mcp/internal/obs"
)

// configSettings lists the configured limits and switches the instance exposes
// as config_* gauges, so a dashboard can read them beside the live values.
// Only numbers and switches: never a secret, a URL, a phone number or an
// identifier. The allowlist shows as its size.
func configSettings(cfg config.Config) []obs.Setting {
	return []obs.Setting{
		{Name: "rate_limit_reads_per_minute", Help: "Reads per minute allowed to each user (--rate-limit-reads).", Value: float64(cfg.RateLimitReads)},
		{Name: "rate_limit_writes_per_minute", Help: "Writes per minute allowed to each user (--rate-limit-writes).", Value: float64(cfg.RateLimitWrites)},
		{Name: "rate_limit_global_per_minute", Help: "WhatsApp requests per minute allowed across all users (--rate-limit-global).", Value: float64(cfg.RateLimitGlobal)},
		{Name: "max_in_flight_streams", Help: "Listen streams allowed open at once across all users (--max-in-flight-streams).", Value: float64(cfg.MaxInFlightStreams)},
		{Name: "max_stream_lifetime_seconds", Help: "Seconds after which a listen stream is ended (--max-stream-lifetime).", Value: cfg.MaxStreamLifetime.Seconds()},
		{Name: "global_send_per_hour", Help: "Messages the instance sends per sliding hour, all users together (--global-send-per-hour).", Value: float64(cfg.GlobalSendPerHour)},
		{Name: "global_send_per_day", Help: "Messages the instance sends per sliding day, all users together (--global-send-per-day).", Value: float64(cfg.GlobalSendPerDay)},
		{Name: "message_retention_seconds", Help: "How long a chat's messages stay in memory after its last message (--message-retention).", Value: cfg.MessageRetention.Seconds()},
		{Name: "read_only", Help: "1 when sending is disabled (--read-only), else 0.", Value: obs.Flag(cfg.ReadOnly)},
		{Name: "read_only_allowlist", Help: "Accounts that keep sending while read-only (--read-only-allowlist); 0 when none.", Value: float64(len(cfg.ReadOnlyAllowlist))},
		{Name: "dcr_enabled", Help: "1 when OAuth Dynamic Client Registration is on (--enable-dcr), else 0.", Value: obs.Flag(cfg.EnableDCR)},
	}
}
