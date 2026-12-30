package obs

import (
	"github.com/prometheus/client_golang/prometheus"

	"github.com/samber/whatsapp-mcp/internal/mcpauth"
	"github.com/samber/whatsapp-mcp/internal/store"
)

// Values of the scope label of connections_with_scope: what a user allowed an
// MCP client to do (store.ScopeRead, store.ScopeWrite).
const (
	ScopeRead  = store.ScopeRead
	ScopeWrite = store.ScopeWrite
)

// ConnectionScopes lists the values of the scope label of connections_with_scope.
var ConnectionScopes = []string{ScopeRead, ScopeWrite}

// Values of the window label of active_users: how recently a user's last call
// came in.
const (
	ActiveHour = "1h"
	ActiveDay  = "24h"
)

// ActiveWindows lists the values of the window label of active_users.
var ActiveWindows = []string{ActiveHour, ActiveDay}

// Values of the source label of mcp_clients: how the client registered.
const (
	ClientCIMD = mcpauth.ClientSourceCIMD
	ClientDCR  = mcpauth.ClientSourceDCR
)

// ClientSources lists the values of the source label of mcp_clients.
var ClientSources = []string{ClientCIMD, ClientDCR}

const (
	labelWindow = "window"
	labelSource = "source"
	labelScope  = "scope"

	// configPrefix starts the name of every setting gauge, so they sort
	// together and never collide with a runtime metric.
	configPrefix = "config_"
)

// stats holds the gauges the census job refreshes from the database.
type stats struct {
	users       prometheus.Gauge
	connections prometheus.Gauge
	clients     *prometheus.GaugeVec
	activeUsers *prometheus.GaugeVec

	scoped    *prometheus.GaugeVec
	groups    prometheus.Gauge
	waitlist  prometheus.Gauge
	scheduled prometheus.Gauge
}

func newStats() *stats {
	return &stats{
		users: prometheus.NewGauge(prometheus.GaugeOpts{
			Namespace: namespace, Name: "connected_users",
			Help: "Users who connected their account, read at each census.",
		}),
		connections: prometheus.NewGauge(prometheus.GaugeOpts{
			Namespace: namespace, Name: "connections",
			Help: "Connections (one per user and MCP client holding a live refresh token), read at each census.",
		}),
		clients: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Namespace: namespace, Name: "mcp_clients",
			Help: "MCP clients known to the authorization server, by registration source (cimd, dcr), read at each census.",
		}, []string{labelSource}),
		activeUsers: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Namespace: namespace, Name: "active_users",
			Help: "Users last seen within the window (1h, 24h), read at each census.",
		}, []string{labelWindow}),
		scoped: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Namespace: namespace, Name: "connections_with_scope",
			Help: "Connections (one per user and MCP client) the user allowed the scope (read, write), read at each census.",
		}, []string{labelScope}),
		groups: prometheus.NewGauge(prometheus.GaugeOpts{
			Namespace: namespace, Name: "groups_stored",
			Help: "Joined groups whose name and member count are stored on disk, all users, read at each census.",
		}),
		waitlist: prometheus.NewGauge(prometheus.GaugeOpts{
			Namespace: namespace, Name: "waitlist_entries",
			Help: "Emails on the waitlist, read at each census.",
		}),
		scheduled: prometheus.NewGauge(prometheus.GaugeOpts{
			Namespace: namespace, Name: "scheduled_messages_pending",
			Help: "Scheduled messages waiting for their time, sealed on disk, all users, read at each census.",
		}),
	}
}

func (s *stats) collectors() []prometheus.Collector {
	return []prometheus.Collector{s.users, s.connections, s.clients, s.activeUsers, s.scoped, s.groups, s.waitlist, s.scheduled}
}

// Census records the counts read from the database. Aggregates only: no label
// carries a user or client identifier.
func (m *Metrics) Census(c store.Census) {
	if m == nil {
		return
	}

	m.stats.users.Set(float64(c.Users))
	m.stats.connections.Set(float64(c.Connections))
	m.stats.clients.WithLabelValues(ClientCIMD).Set(float64(c.ClientsCIMD))
	m.stats.clients.WithLabelValues(ClientDCR).Set(float64(c.ClientsDCR))
	m.stats.activeUsers.WithLabelValues(ActiveHour).Set(float64(c.ActiveHour))
	m.stats.activeUsers.WithLabelValues(ActiveDay).Set(float64(c.ActiveDay))
	m.stats.scoped.WithLabelValues(ScopeRead).Set(float64(c.ConnectionsRead))
	m.stats.scoped.WithLabelValues(ScopeWrite).Set(float64(c.ConnectionsWrite))
	m.stats.groups.Set(float64(c.Groups))
	m.stats.waitlist.Set(float64(c.Waitlist))
	m.stats.scheduled.Set(float64(c.Scheduled))
}

// Setting is one configured value of the instance, exposed as its own gauge
// named config_<Name>. Value is a number: a duration in seconds, a size in
// bytes, a boolean as 0 or 1 (see Flag). Never a secret or an identifier.
type Setting struct {
	Name, Help string
	Value      float64
}

// Flag converts a boolean setting to its gauge value.
func Flag(on bool) float64 {
	if on {
		return 1
	}

	return 0
}

// RegisterConfig registers one gauge per setting on reg and sets it. The
// values never change while the process runs, so nothing refreshes them. It
// panics when a name is already registered, which only a wiring bug can cause.
func RegisterConfig(reg prometheus.Registerer, settings []Setting) {
	for _, s := range settings {
		g := prometheus.NewGauge(prometheus.GaugeOpts{
			Namespace: namespace, Name: configPrefix + s.Name, Help: s.Help,
		})
		g.Set(s.Value)
		reg.MustRegister(g)
	}
}
