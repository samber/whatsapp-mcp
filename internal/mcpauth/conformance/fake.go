package conformance

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"log/slog"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/samber/whatsapp-mcp/internal/mcpauth"
)

// CallbackPath is where the fake upstream sends the browser back: the
// upstream callback every server under test serves (Config.CallbackPath).
const CallbackPath = "/oauth/upstream/callback"

const (
	// fakeUpstreamCode is the code the fake upstream hands back; its Finish
	// never reads it.
	fakeUpstreamCode = "fake-upstream-code"
	// hostLocalhost is the second name of a ClientHost, so a case can name
	// another host than the IP literal on the same server.
	hostLocalhost = "localhost"
	// certLifetime covers any test run.
	certLifetime = 24 * time.Hour
	// serialBits sizes the certificate serial number.
	serialBits = 64
)

// FakeUpstream is an Upstream that signs every user in as one fixed user.
type FakeUpstream struct {
	userID string
}

// NewFakeUpstream returns an upstream whose sign-in always yields userID.
func NewFakeUpstream(userID string) *FakeUpstream {
	return &FakeUpstream{userID: userID}
}

// Start implements mcpauth.Upstream: it sends the browser straight back to
// the callback, as a provider that signs the user in at once.
func (f *FakeUpstream) Start(w http.ResponseWriter, r *http.Request, p *mcpauth.Pending) error {
	q := url.Values{"state": {p.ID}, "code": {fakeUpstreamCode}}
	http.Redirect(w, r, CallbackPath+"?"+q.Encode(), http.StatusSeeOther)

	return nil
}

// Finish implements mcpauth.Upstream.
func (f *FakeUpstream) Finish(http.ResponseWriter, *http.Request, *mcpauth.Pending) (mcpauth.FinishResult, error) {
	return mcpauth.FinishResult{UserID: f.userID}, nil
}

// offsetClock runs with the real clock plus an offset a case advances. Set as
// Config.Now, it moves the server's own caches and budgets forward, while
// fosite keeps checking token and assertion times against the real clock, so
// tokens issued before an advance stay valid.
type offsetClock struct {
	mu     sync.Mutex
	offset time.Duration
}

func (c *offsetClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()

	return time.Now().Add(c.offset)
}

func (c *offsetClock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.offset += d
}

// hostAnswer is what a ClientHost path answers.
type hostAnswer struct {
	status int
	body   []byte
	// location is the redirect target of a 302 answer.
	location string
}

// ClientHost is a TLS server that serves the documents a case edits: CIMD
// documents and key sets, by path. Its certificate is valid for 127.0.0.1,
// ::1 and localhost; Trust makes a server under test reach and trust it.
type ClientHost struct {
	// Server is the TLS server; its URL is the base of every document URL.
	Server *httptest.Server

	mu      sync.Mutex
	answers map[string]hostAnswer
	hits    map[string]int
}

// NewFakeClientHost starts the TLS host and stops it when the test ends.
func NewFakeClientHost(t *testing.T) *ClientHost {
	t.Helper()

	h := &ClientHost{answers: map[string]hostAnswer{}, hits: map[string]int{}}
	h.Server = httptest.NewUnstartedServer(http.HandlerFunc(h.serve))
	h.Server.TLS = &tls.Config{MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{selfSignedCert(t)}}
	h.Server.StartTLS()
	t.Cleanup(h.Server.Close)

	return h
}

// selfSignedCert returns a certificate for the loopback addresses and
// localhost: httptest's own certificate does not name localhost.
func selfSignedCert(t *testing.T) tls.Certificate {
	t.Helper()

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate host key: %v", err)
	}

	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), serialBits))
	if err != nil {
		t.Fatalf("generate serial: %v", err)
	}

	now := time.Now()
	tmpl := &x509.Certificate{
		SerialNumber:          serial,
		Subject:               pkix.Name{CommonName: "conformance client host"},
		NotBefore:             now.Add(-time.Hour),
		NotAfter:              now.Add(certLifetime),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		IsCA:                  true,
		DNSNames:              []string{hostLocalhost},
		IPAddresses:           []net.IP{net.IPv4(127, 0, 0, 1), net.IPv6loopback},
	}

	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatalf("create host certificate: %v", err)
	}

	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
}

// URL returns the https URL of path on the host's IP literal.
func (h *ClientHost) URL(path string) string { return h.Server.URL + path }

// LocalhostURL returns the https URL of path under the name localhost: the
// same server, another host name than URL's.
func (h *ClientHost) LocalhostURL(path string) string {
	u, err := url.Parse(h.Server.URL)
	if err != nil {
		// httptest builds the URL itself; a parse failure is a harness defect.
		panic("conformance: client host URL: " + err.Error())
	}

	return "https://" + net.JoinHostPort(hostLocalhost, u.Port()) + path
}

// Trust lets a server built from cfg reach this host (loopback) and trust its
// certificate. Trusting several hosts adds each certificate.
func (h *ClientHost) Trust(cfg *mcpauth.Config) {
	cfg.InsecureAllowLoopbackFetch = true

	if cfg.InsecureFetchRootCAs == nil {
		cfg.InsecureFetchRootCAs = x509.NewCertPool()
	}

	cfg.InsecureFetchRootCAs.AddCert(h.Server.Certificate())
}

// Set publishes body at path as JSON, replacing any earlier answer.
func (h *ClientHost) Set(path string, body []byte) {
	h.mu.Lock()
	defer h.mu.Unlock()

	h.answers[path] = hostAnswer{status: http.StatusOK, body: body}
}

// SetStatus makes path answer status with no body, until the next Set.
func (h *ClientHost) SetStatus(path string, status int) {
	h.mu.Lock()
	defer h.mu.Unlock()

	h.answers[path] = hostAnswer{status: status}
}

// SetRedirect makes path answer 302 Found to target, until the next Set.
func (h *ClientHost) SetRedirect(path, target string) {
	h.mu.Lock()
	defer h.mu.Unlock()

	h.answers[path] = hostAnswer{status: http.StatusFound, location: target}
}

// Remove makes path answer 404.
func (h *ClientHost) Remove(path string) {
	h.mu.Lock()
	defer h.mu.Unlock()

	delete(h.answers, path)
}

// Hits returns how many requests reached path.
func (h *ClientHost) Hits(path string) int {
	h.mu.Lock()
	defer h.mu.Unlock()

	return h.hits[path]
}

func (h *ClientHost) serve(w http.ResponseWriter, r *http.Request) {
	h.mu.Lock()
	h.hits[r.URL.Path]++
	a, ok := h.answers[r.URL.Path]
	h.mu.Unlock()

	switch {
	case !ok:
		http.NotFound(w, r)
	case a.location != "":
		http.Redirect(w, r, a.location, a.status)
	case a.status != http.StatusOK:
		w.WriteHeader(a.status)
	default:
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(a.body)
	}
}

// LogRecord is one record a LogRecorder kept, with its attributes flattened
// to "group.key" and their values formatted.
type LogRecord struct {
	Level   slog.Level
	Message string
	Attrs   map[string]string
}

// Contains reports whether s appears in the message or in an attribute value.
func (r LogRecord) Contains(s string) bool {
	if strings.Contains(r.Message, s) {
		return true
	}

	for _, v := range r.Attrs {
		if strings.Contains(v, s) {
			return true
		}
	}

	return false
}

// LogRecorder keeps every record at every level, for cases that check what
// reaches the logs.
type LogRecorder struct {
	mu      sync.Mutex
	records []LogRecord
}

// NewLogRecorder returns an empty recorder.
func NewLogRecorder() *LogRecorder { return &LogRecorder{} }

// Logger returns a logger that writes to the recorder.
func (l *LogRecorder) Logger() *slog.Logger { return slog.New(&recordHandler{rec: l}) }

// Records returns a copy of the records kept so far.
func (l *LogRecorder) Records() []LogRecord {
	l.mu.Lock()
	defer l.mu.Unlock()

	return append([]LogRecord(nil), l.records...)
}

// recordHandler is the slog.Handler behind LogRecorder.Logger.
type recordHandler struct {
	rec    *LogRecorder
	attrs  []slog.Attr
	prefix string
}

func (h *recordHandler) Enabled(context.Context, slog.Level) bool { return true }

func (h *recordHandler) Handle(_ context.Context, r slog.Record) error {
	out := LogRecord{Level: r.Level, Message: r.Message, Attrs: map[string]string{}}

	for _, a := range h.attrs {
		flatten(out.Attrs, "", a)
	}

	r.Attrs(func(a slog.Attr) bool {
		flatten(out.Attrs, h.prefix, a)

		return true
	})

	h.rec.mu.Lock()
	defer h.rec.mu.Unlock()

	h.rec.records = append(h.rec.records, out)

	return nil
}

func (h *recordHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	next := *h
	next.attrs = append([]slog.Attr(nil), h.attrs...)

	for _, a := range attrs {
		next.attrs = append(next.attrs, slog.Attr{Key: h.prefix + a.Key, Value: a.Value})
	}

	return &next
}

func (h *recordHandler) WithGroup(name string) slog.Handler {
	next := *h
	next.prefix = h.prefix + name + "."

	return &next
}

// flatten writes a into m, descending into groups.
func flatten(m map[string]string, prefix string, a slog.Attr) {
	v := a.Value.Resolve()
	if v.Kind() == slog.KindGroup {
		for _, g := range v.Group() {
			flatten(m, prefix+a.Key+".", g)
		}

		return
	}

	m[prefix+a.Key] = v.String()
}

// Metric names a MetricsRecorder counts under.
const (
	MetricClientAuth      = "client_auth"
	MetricKeySetFetch     = "key_set_fetch"
	MetricDocumentRefused = "document_refused"
	MetricGrant           = "grant"
)

// MetricsRecorder is an mcpauth.Metrics that counts every call by metric and label.
type MetricsRecorder struct {
	mu     sync.Mutex
	counts map[[2]string]int
}

var _ mcpauth.Metrics = (*MetricsRecorder)(nil)

// NewMetricsRecorder returns an empty recorder.
func NewMetricsRecorder() *MetricsRecorder {
	return &MetricsRecorder{counts: map[[2]string]int{}}
}

// Count returns how often metric fired with label.
func (m *MetricsRecorder) Count(metric, label string) int {
	m.mu.Lock()
	defer m.mu.Unlock()

	return m.counts[[2]string{metric, label}]
}

func (m *MetricsRecorder) add(metric, label string) {
	m.mu.Lock()
	defer m.mu.Unlock()

	m.counts[[2]string{metric, label}]++
}

// ClientAuth implements mcpauth.Metrics.
func (m *MetricsRecorder) ClientAuth(result string) { m.add(MetricClientAuth, result) }

// KeySetFetch implements mcpauth.Metrics.
func (m *MetricsRecorder) KeySetFetch(result string) { m.add(MetricKeySetFetch, result) }

// DocumentRefused implements mcpauth.Metrics.
func (m *MetricsRecorder) DocumentRefused(reason string) { m.add(MetricDocumentRefused, reason) }

// Grant implements mcpauth.Metrics, counting under the grant type.
func (m *MetricsRecorder) Grant(kind string) { m.add(MetricGrant, kind) }
