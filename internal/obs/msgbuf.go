package obs

import (
	"github.com/prometheus/client_golang/prometheus"

	"github.com/samber/whatsapp-mcp/internal/msgbuf"
)

// Eviction reasons, the only label of the msgbuf eviction counter.
const (
	reasonWindow = "window"
	reasonCount  = "count"
	reasonBytes  = "bytes"
)

// bufferStats is what the message buffer exposes: msgbuf.Pool implements it.
type bufferStats interface {
	TotalStats() msgbuf.TotalStats
}

// msgbufCollector reports the retention buffer's size at scrape time, from the
// pool's atomic counters: a scrape locks nothing, walks no user and never
// sees a stale value, and no goroutine needs a stop path. No sample carries a
// user, chat or message: the figures are totals over every user.
type msgbufCollector struct {
	src bufferStats

	bytes, messages, chats, users, bytesMax *prometheus.Desc
	added, dropped, evictions               *prometheus.Desc
}

// RegisterMsgbuf registers the msgbuf_ metrics of src on reg. It panics when
// they are already registered, which only a wiring bug can cause.
func RegisterMsgbuf(reg prometheus.Registerer, src bufferStats) {
	desc := func(name, help string, labels ...string) *prometheus.Desc {
		return prometheus.NewDesc(prometheus.BuildFQName(namespace, "", name), help, labels, nil)
	}

	reg.MustRegister(&msgbufCollector{
		src:      src,
		bytes:    desc("msgbuf_bytes", "Accounted bytes of message content held in memory, all users."),
		messages: desc("msgbuf_messages", "Messages held in memory, all users."),
		chats:    desc("msgbuf_chats", "Chats holding at least one message, all users."),
		users:    desc("msgbuf_users", "Users holding at least one message."),
		bytesMax: desc("msgbuf_bytes_max", "Highest msgbuf_bytes since process start."),
		added:    desc("msgbuf_messages_added_total", "Messages stored in memory."),
		dropped: desc("msgbuf_messages_dropped_total",
			"Messages removed from memory for any reason: window, caps, revoke, unlink."),
		evictions: desc("msgbuf_evictions_total",
			"Messages evicted by reason: window (chat idle past the retention), count and bytes (per-user caps).", labelReason),
	})
}

// Describe implements prometheus.Collector.
func (c *msgbufCollector) Describe(ch chan<- *prometheus.Desc) {
	for _, d := range []*prometheus.Desc{c.bytes, c.messages, c.chats, c.users, c.bytesMax, c.added, c.dropped, c.evictions} {
		ch <- d
	}
}

// Collect implements prometheus.Collector. The figures are loaded one by one,
// so a scrape racing an Add can read added - dropped one off messages and bytes
// from a slightly different instant than messages: fine for trend monitoring,
// exact at rest. msgbuf_bytes_max can exceed the per-user byte cap by one
// message per user (a message is stored, then evicted).
func (c *msgbufCollector) Collect(ch chan<- prometheus.Metric) {
	s := c.src.TotalStats()

	gauge := func(d *prometheus.Desc, v int64) {
		ch <- prometheus.MustNewConstMetric(d, prometheus.GaugeValue, float64(v))
	}
	counter := func(d *prometheus.Desc, v int64, labels ...string) {
		ch <- prometheus.MustNewConstMetric(d, prometheus.CounterValue, float64(v), labels...)
	}

	gauge(c.bytes, s.Bytes)
	gauge(c.messages, s.Messages)
	gauge(c.chats, s.Chats)
	gauge(c.users, s.Users)
	gauge(c.bytesMax, s.BytesMax)
	counter(c.added, s.Added)
	counter(c.dropped, s.Dropped)
	counter(c.evictions, s.EvictedWindow, reasonWindow)
	counter(c.evictions, s.EvictedCount, reasonCount)
	counter(c.evictions, s.EvictedBytes, reasonBytes)
}
