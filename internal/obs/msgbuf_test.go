package obs

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	dto "github.com/prometheus/client_model/go"
	"github.com/prometheus/common/expfmt"
	"github.com/prometheus/common/model"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/samber/whatsapp-mcp/internal/msgbuf"
)

const (
	// entryOverhead mirrors msgbuf's per-message accounting overhead: a test of
	// the exported figures must not depend on msgbuf's unexported helper.
	entryOverhead = 128
	retention     = 6 * time.Hour
	// Fixture identifiers a metric must never carry.
	fixtureUser = "user-secret-id"
	fixtureChat = "33612345678@s.whatsapp.net"
	fixtureText = "private message text"
)

type testClock struct{ t time.Time }

func (c *testClock) now() time.Time { return c.t }

// bufFixture is a pool and the registry that scrapes it.
type bufFixture struct {
	pool  *msgbuf.Pool
	clock *testClock
	srv   *httptest.Server
}

func newBufFixture(t *testing.T) *bufFixture {
	t.Helper()

	clock := &testClock{t: time.Date(2026, 12, 5, 10, 0, 0, 0, time.UTC)}
	pool := msgbuf.New(msgbuf.Config{Retention: retention}, clock.now)
	reg := prometheus.NewRegistry()
	NewMetrics(reg)
	RegisterMsgbuf(reg, pool)

	srv := httptest.NewServer(promhttp.HandlerFor(reg, promhttp.HandlerOpts{}))
	t.Cleanup(srv.Close)

	return &bufFixture{pool: pool, clock: clock, srv: srv}
}

// scrape fetches the metrics endpoint over HTTP and parses it.
func (f *bufFixture) scrape(t *testing.T) map[string]*dto.MetricFamily {
	t.Helper()

	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, f.srv.URL, nil)
	require.NoError(t, err)

	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)

	defer func() { _ = resp.Body.Close() }()

	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)

	parser := expfmt.NewTextParser(model.LegacyValidation)

	families, err := parser.TextToMetricFamilies(strings.NewReader(string(body)))
	require.NoError(t, err, string(body))

	return families
}

// value returns the one sample of family name, or the sample with label
// reason when reason is set.
func value(t *testing.T, families map[string]*dto.MetricFamily, name, reason string) int64 {
	t.Helper()

	f := families[metricPrefix+name]
	require.NotNil(t, f, "family %s missing", name)

	for _, m := range f.GetMetric() {
		if reason == "" && len(m.GetLabel()) == 0 {
			return sample(m)
		}

		for _, l := range m.GetLabel() {
			if l.GetName() == labelReason && l.GetValue() == reason {
				return sample(m)
			}
		}
	}

	require.FailNow(t, "no sample", "%s reason=%q", name, reason)

	return 0
}

// sample is the value of m; every figure here is a whole number.
func sample(m *dto.Metric) int64 {
	if m.GetGauge() != nil {
		return int64(m.GetGauge().GetValue())
	}

	return int64(m.GetCounter().GetValue())
}

func bufMsg(id, chat, text string, at time.Time) msgbuf.Message {
	return msgbuf.Message{ID: id, ChatJID: chat, SenderJID: "s@s.whatsapp.net", Time: at, Kind: "text", Text: text}
}

// size is the accounted size of a message built by bufMsg.
func size(m msgbuf.Message) int64 {
	return int64(entryOverhead + len(m.ID) + len(m.ChatJID) + len(m.SenderJID) + len(m.SenderName) + len(m.Kind) + len(m.Text))
}

func TestMetrics_MsgbufExactAfterAdds(t *testing.T) {
	t.Parallel()

	f := newBufFixture(t)
	now := f.clock.t

	m1, m2, m3 := bufMsg("id-1", fixtureChat, fixtureText, now), bufMsg("id-2", fixtureChat, "b", now.Add(time.Second)), bufMsg("id-3", "other@g.us", "ccc", now)
	f.pool.Add(fixtureUser, m1, m2)
	f.pool.Add("user-two", m3)
	f.pool.Add(fixtureUser, m1) // duplicate: not counted

	got := f.scrape(t)
	assert.Equal(t, size(m1)+size(m2)+size(m3), value(t, got, "msgbuf_bytes", ""))
	assert.Equal(t, int64(3), value(t, got, "msgbuf_messages", ""))
	assert.Equal(t, int64(2), value(t, got, "msgbuf_chats", "")) // one chat per user
	assert.Equal(t, int64(2), value(t, got, "msgbuf_users", ""))
	assert.Equal(t, int64(3), value(t, got, "msgbuf_messages_added_total", ""))
	assert.Equal(t, int64(0), value(t, got, "msgbuf_messages_dropped_total", ""))
	assert.Equal(t, size(m1)+size(m2)+size(m3), value(t, got, "msgbuf_bytes_max", ""))
}

func TestMetrics_MsgbufFallsAfterExpiry(t *testing.T) {
	t.Parallel()

	f := newBufFixture(t)
	now := f.clock.t
	m1 := bufMsg("id-1", fixtureChat, fixtureText, now)
	f.pool.Add(fixtureUser, m1)

	f.clock.t = now.Add(retention)
	f.pool.Sweep()

	got := f.scrape(t)
	assert.Zero(t, value(t, got, "msgbuf_bytes", ""))
	assert.Zero(t, value(t, got, "msgbuf_messages", ""))
	assert.Zero(t, value(t, got, "msgbuf_chats", ""))
	assert.Zero(t, value(t, got, "msgbuf_users", ""))
	assert.Equal(t, int64(1), value(t, got, "msgbuf_evictions_total", "window"))
	assert.Equal(t, int64(1), value(t, got, "msgbuf_messages_dropped_total", ""))
	assert.Equal(t, size(m1), value(t, got, "msgbuf_bytes_max", ""), "the peak stays after the fall")
}

func TestMetrics_MsgbufFallsAfterUnlink(t *testing.T) {
	t.Parallel()

	f := newBufFixture(t)
	now := f.clock.t
	keep := bufMsg("id-9", fixtureChat, "kept", now)
	f.pool.Add(fixtureUser, bufMsg("id-1", fixtureChat, fixtureText, now), bufMsg("id-2", fixtureChat, "b", now.Add(time.Second)))
	f.pool.Add("user-two", keep)

	f.pool.Drop(fixtureUser)

	got := f.scrape(t)
	assert.Equal(t, size(keep), value(t, got, "msgbuf_bytes", ""))
	assert.Equal(t, int64(1), value(t, got, "msgbuf_messages", ""))
	assert.Equal(t, int64(1), value(t, got, "msgbuf_users", ""))
	assert.Equal(t, int64(2), value(t, got, "msgbuf_messages_dropped_total", ""))
	assert.Zero(t, value(t, got, "msgbuf_evictions_total", "window"), "an unlink is not an eviction")
}

// TestMetrics_MsgbufNoLabels: every msgbuf_ family has an empty label set
// (the eviction counter only reason), and no sample or text carries data of
// the fixture.
func TestMetrics_MsgbufNoLabels(t *testing.T) {
	t.Parallel()

	f := newBufFixture(t)
	f.pool.Add(fixtureUser, bufMsg("id-1", fixtureChat, fixtureText, f.clock.t))

	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, f.srv.URL, nil)
	require.NoError(t, err)

	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)

	defer func() { _ = resp.Body.Close() }()

	raw, err := io.ReadAll(resp.Body)
	require.NoError(t, err)

	for _, secret := range []string{fixtureUser, fixtureChat, fixtureText, "33612345678", "id-1"} {
		assert.NotContains(t, string(raw), secret)
	}

	seen := 0

	for name, fam := range f.scrape(t) {
		if !strings.HasPrefix(name, metricPrefix+"msgbuf_") {
			continue
		}

		seen++

		for _, m := range fam.GetMetric() {
			if name == metricPrefix+"msgbuf_evictions_total" {
				require.Len(t, m.GetLabel(), 1, name)
				assert.Equal(t, "reason", m.GetLabel()[0].GetName())
				assert.Contains(t, []string{"window", "count", "bytes"}, m.GetLabel()[0].GetValue())

				continue
			}

			assert.Empty(t, m.GetLabel(), name)
		}
	}

	assert.Equal(t, 8, seen, "the eight msgbuf_ families")
}
