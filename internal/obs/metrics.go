// Package obs holds the Prometheus metrics of the server. Metric labels never
// carry user, chat or client identifiers (spec §12).
package obs

import (
	"slices"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/samber/whatsapp-mcp/internal/mcpauth"
)

const (
	// namespace prefixes every metric name, so they group under one prefix
	// in a shared Prometheus.
	namespace = "whatsapp_mcp"

	// Label names; spec §12 forbids any user or client label.
	labelTool   = "tool"
	labelStatus = "status"
	labelKind   = "kind"
	labelResult = "result"
	labelReason = "reason"
	labelOp     = "op"

	// StreamServerCap is the reason of a listen stream refused because the
	// server-wide cap was reached. It is the only value of the reason label of
	// streams_refused_total here: a user's own cap is on subscriptions, not on
	// streams, and counts in subscriptions_opened_total.
	StreamServerCap = "server_cap"

	// labelOther collapses a value outside a label's fixed set: a bug upstream
	// can then never create a series per value.
	labelOther = "other"
)

// Fixed label value sets. They are the contract of docs/self-hosting.md.
var (
	// upstreamOps are the requests to WhatsApp the metric tells apart.
	upstreamOps = []string{"connect", "send", "revoke", "edit", "history", "recent_chats", "groups", "logout", "pair"}
	// upstreamResults are how such a request ends.
	upstreamResults = []string{"ok", "error"}
	// deathReasons are why a session died (wa.ReasonLoggedOut, ReasonBanned,
	// ReasonOther).
	deathReasons = []string{"logged_out", "banned", labelOther}
	// undecryptableKinds are the kinds of unreadable message (wa.UndecryptableFailed,
	// wa.UndecryptableUnavailable).
	undecryptableKinds = []string{"undecryptable", "unavailable", labelOther}
	// clientEnds are what the end of an MCP client did: its last token went
	// and it kept the user (another client holds it), unlinked it, or failed;
	// or a new pairing found the previous device removed on the phone and
	// revoked the client's grant (revoked_on_repair, one per client), or could
	// not (repair_failed, one per pairing).
	clientEnds = []string{"kept", "unlinked", "error", "revoked_on_repair", "repair_failed", labelOther}
	// scheduledResults are how a scheduled message ends: scheduled (stored),
	// cancelled, sent, failed (WhatsApp refused it or the recipient is gone),
	// unconfirmed (sent, outcome unknown), expired (overdue by more than the
	// grace), refused (the account may not send any more) or interrupted (the
	// server stopped while it was being sent).
	scheduledResults = []string{"scheduled", "cancelled", "sent", "failed", "unconfirmed", "expired", "refused", "interrupted", labelOther}
	// phoneRefusals are why a linking-code request was refused.
	phoneRefusals = []string{"rate", "cooldown", "full", labelOther}
)

// Subscription label values. They are the contract of docs/self-hosting.md.
const (
	// SubscriptionKindAll and SubscriptionKindChat tell what a subscription
	// follows: every chat or one. SubscriptionKindOther is a URI that names neither.
	SubscriptionKindAll   = "all"
	SubscriptionKindChat  = "chat"
	SubscriptionKindOther = labelOther
	// SubscriptionOK and SubscriptionRefused are how opening a subscription ends.
	SubscriptionOK      = "ok"
	SubscriptionRefused = "refused"
	// NotificationSent, NotificationFailed and NotificationCoalesced are how a
	// message that reached a subscribed chat ends: one notification written to a
	// listener, a write that failed, or a message that rode on a notification
	// already scheduled for its chat.
	NotificationSent      = "sent"
	NotificationFailed    = "failed"
	NotificationCoalesced = "coalesced"
)

var (
	// subscriptionKinds are the kinds a subscription metric tells apart.
	subscriptionKinds = []string{SubscriptionKindAll, SubscriptionKindChat, SubscriptionKindOther}
	// subscriptionResults are how opening a subscription ends.
	subscriptionResults = []string{SubscriptionOK, SubscriptionRefused}
	// notificationResults are how an update ends.
	notificationResults = []string{NotificationSent, NotificationFailed, NotificationCoalesced}
)

// fixed returns v when set holds it, else fallback.
func fixed(v string, set []string, fallback string) string {
	if slices.Contains(set, v) {
		return v
	}

	return fallback
}

// Values of the result label of health_checks_total: the database probe's
// state (ok, locked, timeout, error) or unauthorized for a request without the
// health credentials. The web package owns the strings; the command's tests
// keep them equal to this list.
const (
	HealthOK           = "ok"
	HealthLocked       = "locked"
	HealthTimeout      = "timeout"
	HealthError        = "error"
	HealthUnauthorized = "unauthorized"
)

// HealthResults lists the values of the result label of health_checks_total.
var HealthResults = []string{HealthOK, HealthLocked, HealthTimeout, HealthError, HealthUnauthorized}

// Metrics records tool calls, rate-limit rejections and OAuth grants. Every method is a no-op on a nil
// *Metrics, so metrics stay optional for callers.
type Metrics struct {
	toolCalls       *prometheus.CounterVec
	toolDuration    *prometheus.HistogramVec
	rateLimited     *prometheus.CounterVec
	inFlight        prometheus.Gauge
	inFlightMax     prometheus.Gauge
	inFlightRefused prometheus.Counter
	healthChecks    *prometheus.CounterVec
	grants          *prometheus.CounterVec

	batchRefused   prometheus.Counter
	streams        prometheus.Gauge
	streamsRefused *prometheus.CounterVec
	streamsExpired prometheus.Counter

	clientAuth       *prometheus.CounterVec
	keySetFetches    *prometheus.CounterVec
	documentsRefused *prometheus.CounterVec

	upstreamRequests *prometheus.CounterVec
	sessionDeaths    *prometheus.CounterVec
	phoneRefused     *prometheus.CounterVec
	undecryptable    *prometheus.CounterVec
	clientEnded      *prometheus.CounterVec
	scheduledEnded   *prometheus.CounterVec
	waitlistSignups  prometheus.Counter
	anchorsStored    prometheus.Gauge

	subscribed    *prometheus.CounterVec
	subscriptions *prometheus.CounterVec

	// stats are the gauges the census job refreshes from the database.
	stats *stats

	reg prometheus.Registerer
}

// NewMetrics creates the metrics and registers them on reg. It panics when a
// metric is already registered on reg, which only a wiring bug can cause.
func NewMetrics(reg prometheus.Registerer) *Metrics {
	m := &Metrics{
		reg:   reg,
		stats: newStats(),
		upstreamRequests: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: namespace,
			Name:      "upstream_requests_total",
			Help:      "Requests to WhatsApp by op (connect, send, revoke, edit, history, recent_chats, groups, logout, pair) and result (ok, error).",
		}, []string{labelOp, labelResult}),
		sessionDeaths: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: namespace,
			Name:      "session_deaths_total",
			Help:      "Sessions ended by WhatsApp, by reason (logged_out, banned, other).",
		}, []string{labelReason}),
		phoneRefused: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: namespace,
			Name:      "pairing_phone_code_refused_total",
			Help:      "Linking-code requests refused, by reason (rate, cooldown, full).",
		}, []string{labelReason}),
		undecryptable: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: namespace,
			Name:      "undecryptable_messages_total",
			Help:      "Messages that reached a session unreadable and are lost to it, by kind (undecryptable, unavailable).",
		}, []string{labelKind}),
		clientEnded: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: namespace,
			Name:      "client_disconnects_total",
			Help:      "MCP clients that lost their last token (revoked, reused or expired), by result (kept, unlinked, error).",
		}, []string{labelResult}),
		scheduledEnded: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: namespace,
			Name:      "scheduled_messages_total",
			Help:      "Scheduled messages by result (scheduled, cancelled, sent, failed, unconfirmed, expired, refused, interrupted).",
		}, []string{labelResult}),
		waitlistSignups: prometheus.NewCounter(prometheus.CounterOpts{
			Namespace: namespace,
			Name:      "waitlist_signups_total",
			Help:      "Waitlist emails accepted.",
		}),
		anchorsStored: prometheus.NewGauge(prometheus.GaugeOpts{
			Namespace: namespace,
			Name:      "anchors_stored",
			Help:      "Chat anchors stored on disk, all users; refreshed after each anchor write.",
		}),
		subscribed: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: namespace,
			Name:      "subscriptions_opened_total",
			Help:      "Subscriptions opened on subscriptions/listen streams, by kind (all, chat, other) and result (ok, refused).",
		}, []string{labelKind, labelResult}),
		subscriptions: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: namespace,
			Name:      "subscription_notifications_total",
			Help:      "Messages that reached a user with an open subscription, by result (sent, failed, coalesced).",
		}, []string{labelResult}),
		toolCalls: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: namespace,
			Name:      "tool_calls_total",
			Help:      "MCP tool calls by tool and status (ok, error, rate_limited, canceled, invalid_input).",
		}, []string{labelTool, labelStatus}),
		toolDuration: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Namespace: namespace,
			Name:      "tool_call_duration_seconds",
			Help:      "MCP tool call latency by tool.",
			// Default buckets (5 ms to 10 s) cover one to a few WhatsApp round
			// trips.
			Buckets: prometheus.DefBuckets,
		}, []string{labelTool}),
		rateLimited: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: namespace,
			Name:      "rate_limited_total",
			Help:      "Tool calls refused by a rate limit, by kind (read, write, global).",
		}, []string{labelKind}),
		grants: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: namespace,
			Name:      "oauth_grants_total",
			Help:      "Access tokens issued to MCP clients, by grant type.",
		}, []string{labelKind}),
		clientAuth: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: namespace,
			Name:      "oauth_client_auth_total",
			Help:      "Client authentications at the token and revocation endpoints, by result.",
		}, []string{labelResult}),
		keySetFetches: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: namespace,
			Name:      "oauth_key_set_fetches_total",
			Help:      "Fetches of private_key_jwt clients' key sets (jwks_uri), by result.",
		}, []string{labelResult}),
		documentsRefused: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: namespace,
			Name:      "oauth_documents_refused_total",
			Help:      "Client ID Metadata Documents refused, by reason.",
		}, []string{labelReason}),
		inFlight: prometheus.NewGauge(prometheus.GaugeOpts{
			Namespace: namespace,
			Name:      "requests_in_flight",
			Help:      "MCP requests running now, capped by --max-in-flight-requests.",
		}),
		inFlightMax: prometheus.NewGauge(prometheus.GaugeOpts{
			Namespace: namespace,
			Name:      "requests_in_flight_max",
			Help:      "Most MCP requests served at once (--max-in-flight-requests).",
		}),
		healthChecks: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: namespace,
			Name:      "health_checks_total",
			Help:      "Requests to the health endpoint, by result (ok, locked, timeout, error, unauthorized).",
		}, []string{labelResult}),
		inFlightRefused: prometheus.NewCounter(prometheus.CounterOpts{
			Namespace: namespace,
			Name:      "requests_refused_total",
			Help:      "MCP requests answered 503 because --max-in-flight-requests were already running.",
		}),
	}
	reg.MustRegister(m.toolCalls, m.toolDuration, m.rateLimited, m.inFlight, m.inFlightMax, m.inFlightRefused, m.healthChecks,
		m.grants, m.clientAuth, m.keySetFetches, m.documentsRefused,
		m.upstreamRequests, m.sessionDeaths, m.phoneRefused, m.undecryptable, m.clientEnded, m.scheduledEnded, m.waitlistSignups, m.anchorsStored,
		m.subscribed, m.subscriptions)
	m.registerLimitMetrics(reg)
	reg.MustRegister(m.stats.collectors()...)

	return m
}

// registerLimitMetrics creates and registers the metrics of the request and
// stream bounds: refused batches and the listen streams.
func (m *Metrics) registerLimitMetrics(reg prometheus.Registerer) {
	m.batchRefused = prometheus.NewCounter(prometheus.CounterOpts{
		Namespace: namespace,
		Name:      "batch_requests_refused_total",
		Help:      "MCP requests answered 400 because their body was a JSON-RPC batch.",
	})
	m.streams = prometheus.NewGauge(prometheus.GaugeOpts{
		Namespace: namespace,
		Name:      "streams_in_flight",
		Help:      "subscriptions/listen streams open now, capped by --max-in-flight-streams.",
	})
	m.streamsRefused = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace: namespace,
		Name:      "streams_refused_total",
		Help:      "subscriptions/listen streams refused, by reason (server_cap).",
	}, []string{labelReason})
	m.streamsExpired = prometheus.NewCounter(prometheus.CounterOpts{
		Namespace: namespace,
		Name:      "streams_expired_total",
		Help:      "subscriptions/listen streams ended by --max-stream-lifetime.",
	})

	reg.MustRegister(m.batchRefused, m.streams, m.streamsRefused, m.streamsExpired)
}

// ToolCall records one finished tool call.
func (m *Metrics) ToolCall(tool, status string, d time.Duration) {
	if m == nil {
		return
	}

	m.toolCalls.WithLabelValues(tool, status).Inc()
	m.toolDuration.WithLabelValues(tool).Observe(d.Seconds())
}

// RateLimited records one rate-limit refusal.
func (m *Metrics) RateLimited(kind string) {
	if m == nil {
		return
	}

	m.rateLimited.WithLabelValues(kind).Inc()
}

// RequestStarted records one MCP request starting.
func (m *Metrics) RequestStarted() {
	if m == nil {
		return
	}

	m.inFlight.Inc()
}

// RequestFinished records one admitted MCP request ending.
func (m *Metrics) RequestFinished() {
	if m == nil {
		return
	}

	m.inFlight.Dec()
}

// SetMaxInFlight records the configured in-flight cap, so a dashboard can
// show saturation as requests_in_flight / requests_in_flight_max.
func (m *Metrics) SetMaxInFlight(limit int) {
	if m == nil {
		return
	}

	m.inFlightMax.Set(float64(limit))
}

// RequestRefused records one MCP request refused by the in-flight cap.
func (m *Metrics) RequestRefused() {
	if m == nil {
		return
	}

	m.inFlightRefused.Inc()
}

// HealthCheck records one request to the health endpoint, by result.
func (m *Metrics) HealthCheck(result string) {
	if m == nil {
		return
	}

	m.healthChecks.WithLabelValues(result).Inc()
}

// Grant records one access token issued with the given grant type.
func (m *Metrics) Grant(kind string) {
	if m == nil {
		return
	}

	m.grants.WithLabelValues(kind).Inc()
}

// UpstreamRequest records one request to WhatsApp; op is one of the fixed ops
// and result ok or error, anything else is collapsed.
func (m *Metrics) UpstreamRequest(op, result string) {
	if m == nil {
		return
	}

	m.upstreamRequests.WithLabelValues(
		fixed(op, upstreamOps, labelOther), fixed(result, upstreamResults, "error")).Inc()
}

// SessionDeath records one session ended by WhatsApp.
func (m *Metrics) SessionDeath(reason string) {
	if m == nil {
		return
	}

	m.sessionDeaths.WithLabelValues(fixed(reason, deathReasons, labelOther)).Inc()
}

// Undecryptable records one message that reached a session unreadable.
func (m *Metrics) Undecryptable(kind string) {
	if m == nil {
		return
	}

	m.undecryptable.WithLabelValues(fixed(kind, undecryptableKinds, labelOther)).Inc()
}

// ClientEnded records one MCP client that lost its grant, by what happened:
// result is kept, unlinked, error, revoked_on_repair or repair_failed.
func (m *Metrics) ClientEnded(result string) {
	if m == nil {
		return
	}

	m.clientEnded.WithLabelValues(fixed(result, clientEnds, labelOther)).Inc()
}

// ScheduledMessage records one step of a scheduled message's life: result is
// scheduled, cancelled, sent, failed, unconfirmed, expired, refused or
// interrupted.
func (m *Metrics) ScheduledMessage(result string) {
	if m == nil {
		return
	}

	m.scheduledEnded.WithLabelValues(fixed(result, scheduledResults, labelOther)).Inc()
}

// PhoneCodeRefused records one refused linking-code request.
func (m *Metrics) PhoneCodeRefused(reason string) {
	if m == nil {
		return
	}

	m.phoneRefused.WithLabelValues(fixed(reason, phoneRefusals, labelOther)).Inc()
}

// Subscribed records one subscription opened, or refused: kind is all, chat or
// other, result ok or refused; anything else is collapsed.
func (m *Metrics) Subscribed(kind, result string) {
	if m == nil {
		return
	}

	m.subscribed.WithLabelValues(
		fixed(kind, subscriptionKinds, labelOther), fixed(result, subscriptionResults, SubscriptionRefused)).Inc()
}

// SubscriptionNotified records the end of one update: sent, failed or
// coalesced; anything else is collapsed into failed.
func (m *Metrics) SubscriptionNotified(result string) {
	if m == nil {
		return
	}

	m.subscriptions.WithLabelValues(fixed(result, notificationResults, NotificationFailed)).Inc()
}

// WaitlistSignup records one accepted waitlist email.
func (m *Metrics) WaitlistSignup() {
	if m == nil {
		return
	}

	m.waitlistSignups.Inc()
}

// SetAnchorsStored sets the stored chat anchors gauge.
func (m *Metrics) SetAnchorsStored(n int) {
	if m == nil {
		return
	}

	m.anchorsStored.Set(float64(n))
}

// Sources are the live figures read at scrape time; a nil func skips its metric.
type Sources struct {
	// LiveSessions is the number of WhatsApp sessions held.
	LiveSessions func() int
	// Pairings is the number of pairings in progress.
	Pairings func() int
	// AnchorsDropped counts the invalid chat anchors refused since start.
	AnchorsDropped func() uint64
	// Subscriptions is the number of subscriptions open.
	Subscriptions func() int
}

// WatchRuntime registers the metrics read from src at scrape time. It panics
// when they are already registered, which only a wiring bug can cause.
func (m *Metrics) WatchRuntime(src Sources) {
	if m == nil {
		return
	}

	if src.LiveSessions != nil {
		m.reg.MustRegister(prometheus.NewGaugeFunc(prometheus.GaugeOpts{
			Namespace: namespace, Name: "live_sessions",
			Help: "WhatsApp sessions held by the server, connecting ones included.",
		}, func() float64 { return float64(src.LiveSessions()) }))
	}

	if src.Pairings != nil {
		m.reg.MustRegister(prometheus.NewGaugeFunc(prometheus.GaugeOpts{
			Namespace: namespace, Name: "pairings_in_progress",
			Help: "Pairings in progress: pages open, not yet claimed or expired.",
		}, func() float64 { return float64(src.Pairings()) }))
	}

	if src.Subscriptions != nil {
		m.reg.MustRegister(prometheus.NewGaugeFunc(prometheus.GaugeOpts{
			Namespace: namespace, Name: "subscriptions_active",
			Help: "Subscriptions open: each keeps its user's WhatsApp session connected.",
		}, func() float64 { return float64(src.Subscriptions()) }))
	}

	if src.AnchorsDropped != nil {
		m.reg.MustRegister(prometheus.NewCounterFunc(prometheus.CounterOpts{
			Namespace: namespace, Name: "anchors_dropped_total",
			Help: "Invalid chat anchors refused since start.",
		}, func() float64 { return float64(src.AnchorsDropped()) }))
	}
}

// Auth returns the recorder the authorization server reports to,
// mapped onto these metrics. On a nil *Metrics it records nothing.
func (m *Metrics) Auth() mcpauth.Metrics { return authMetrics{m: m} }

// authMetrics is the mcpauth.Metrics view of Metrics. The label values are
// the package's own fixed sets.
type authMetrics struct{ m *Metrics }

var _ mcpauth.Metrics = authMetrics{}

// ClientAuth implements mcpauth.Metrics.
func (a authMetrics) ClientAuth(result string) {
	if a.m == nil {
		return
	}

	a.m.clientAuth.WithLabelValues(result).Inc()
}

// KeySetFetch implements mcpauth.Metrics.
func (a authMetrics) KeySetFetch(result string) {
	if a.m == nil {
		return
	}

	a.m.keySetFetches.WithLabelValues(result).Inc()
}

// DocumentRefused implements mcpauth.Metrics.
func (a authMetrics) DocumentRefused(reason string) {
	if a.m == nil {
		return
	}

	a.m.documentsRefused.WithLabelValues(reason).Inc()
}

// Grant implements mcpauth.Metrics; kind is mcpauth.GrantAuthorizationCode
// or mcpauth.GrantRefreshToken. It counts on the same series as Metrics.Grant.
func (a authMetrics) Grant(kind string) { a.m.Grant(kind) }

// BatchRefused records one request refused because its body was a JSON-RPC batch.
func (m *Metrics) BatchRefused() {
	if m == nil {
		return
	}

	m.batchRefused.Inc()
}

// StreamStarted records one subscriptions/listen stream admitted.
func (m *Metrics) StreamStarted() {
	if m == nil {
		return
	}

	m.streams.Inc()
}

// StreamFinished records one admitted stream ending, whatever the cause.
func (m *Metrics) StreamFinished() {
	if m == nil {
		return
	}

	m.streams.Dec()
}

// StreamRefused records one stream refused; reason is StreamServerCap.
func (m *Metrics) StreamRefused(reason string) {
	if m == nil {
		return
	}

	m.streamsRefused.WithLabelValues(reason).Inc()
}

// StreamExpired records one stream ended by the maximum stream lifetime.
func (m *Metrics) StreamExpired() {
	if m == nil {
		return
	}

	m.streamsExpired.Inc()
}
