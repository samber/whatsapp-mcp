package waauth

import (
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
)

const (
	testProxyHeader = "X-Forwarded-For"
	// connAddr is the connection's own address in the clientIP cases.
	connAddr = "192.0.2.1"
	// clientAddr is the client address the trusted proxy writes.
	clientAddr = "203.0.113.9"
)

func TestClientIP(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name, header string
		values       []string
		want         string
	}{
		{"off: header ignored", "", []string{clientAddr}, connAddr},
		{"on: single entry", testProxyHeader, []string{clientAddr}, clientAddr},
		{"on: spoofed leftmost entry ignored", testProxyHeader, []string{"6.6.6.6, 203.0.113.9"}, clientAddr},
		{"on: several lines, last line wins", testProxyHeader, []string{"6.6.6.6", "7.7.7.7, 203.0.113.10"}, "203.0.113.10"},
		{"on: invalid last entry falls back", testProxyHeader, []string{"203.0.113.9, garbage"}, connAddr},
		{"on: empty last entry falls back", testProxyHeader, []string{"203.0.113.9, "}, connAddr},
		{"on: header missing falls back", testProxyHeader, nil, connAddr},
		{"on: IPv6", testProxyHeader, []string{"2001:db8::1"}, "2001:db8::1"},
		{"on: IPv4-mapped IPv6 unmapped", testProxyHeader, []string{"::ffff:203.0.113.9"}, clientAddr},
		{"on: port not accepted", testProxyHeader, []string{"203.0.113.9:443"}, connAddr},
	}

	for _, c := range cases {
		r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, pathLink, nil)
		r.RemoteAddr = connAddr + ":5555"

		for _, v := range c.values {
			r.Header.Add(testProxyHeader, v)
		}

		if got := clientIP(r, c.header); got != c.want {
			t.Errorf("%s: clientIP = %q, want %q", c.name, got, c.want)
		}
	}
}

// TestLink_PerIPCapUsesTrustedHeader: behind a trusted proxy (every request
// from one connection address), the per-address cap counts the client
// addresses the proxy wrote, not the proxy's own.
func TestLink_PerIPCapUsesTrustedHeader(t *testing.T) {
	t.Parallel()

	var n atomic.Int64

	h := newHarness(t, harnessOpts{
		trustedHeader: testProxyHeader,
		remoteAddr:    func() string { return "10.0.0.1:4444" },
		proxy: func(r *http.Request) {
			// A client forges a leftmost entry; the proxy appends the real one.
			r.Header.Set(testProxyHeader, "6.6.6.6, 198.51.100."+itoa(int(n.Load())))
		},
	})

	for i := range maxPairingsPerIP + 1 {
		n.Store(int64(i + 1))

		b, page := h.signIn()
		if a := b.Post(pathLink, with(stepForm(t, page), fieldAccept, valueYes)); a.Status != http.StatusSeeOther {
			t.Fatalf("pairing %d from its own client address = %d, want 303", i+1, a.Status)
		}
	}

	// Same client address as the first pairing, forged leftmost entry differs.
	n.Store(1)

	for range maxPairingsPerIP - 1 {
		b, page := h.signIn()
		b.Post(pathLink, with(stepForm(t, page), fieldAccept, valueYes))
	}

	b, page := h.signIn()
	if a := b.Post(pathLink, with(stepForm(t, page), fieldAccept, valueYes)); a.Status != http.StatusTooManyRequests {
		t.Errorf("4th pairing from one client address behind the proxy = %d, want 429", a.Status)
	}
}

// TestLink_PerIPCapIgnoresHeaderWhenOff: with no trusted header, a client
// cannot dodge the cap by forging one.
func TestLink_PerIPCapIgnoresHeaderWhenOff(t *testing.T) {
	t.Parallel()

	var n atomic.Int64

	h := newHarness(t, harnessOpts{
		remoteAddr: func() string { return "203.0.113.7:4444" },
		proxy:      func(r *http.Request) { r.Header.Set(testProxyHeader, "198.51.100."+itoa(int(n.Add(1)%250))) },
	})

	for range maxPairingsPerIP {
		b, page := h.signIn()
		h.link(b, stepForm(t, page))
	}

	b, page := h.signIn()
	if a := b.Post(pathLink, with(stepForm(t, page), fieldAccept, valueYes)); a.Status != http.StatusTooManyRequests {
		t.Errorf("forged header with the setting off = %d, want 429", a.Status)
	}
}
