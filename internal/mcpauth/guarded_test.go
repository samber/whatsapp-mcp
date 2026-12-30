package mcpauth

import (
	"context"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// testFetchMaxBytes is a small body cap so size tests stay cheap.
const testFetchMaxBytes = 64

// mutableClock is a test clock safe to read from server goroutines.
type mutableClock struct {
	mu sync.Mutex
	t  time.Time
}

func newMutableClock() *mutableClock { return &mutableClock{t: testNow} }

func (c *mutableClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()

	return c.t
}

func (c *mutableClock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.t = c.t.Add(d)
}

// testHost is a local TLS server whose answer a test changes between calls.
type testHost struct {
	srv  *httptest.Server
	hits atomic.Int64

	mu      sync.Mutex
	handler http.HandlerFunc
}

func newTestHost(t *testing.T, h http.HandlerFunc) *testHost {
	t.Helper()

	th := &testHost{handler: h}
	th.srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		th.hits.Add(1)
		th.mu.Lock()
		h := th.handler
		th.mu.Unlock()
		h(w, r)
	}))
	t.Cleanup(th.srv.Close)

	return th
}

func (th *testHost) set(h http.HandlerFunc) {
	th.mu.Lock()
	defer th.mu.Unlock()

	th.handler = h
}

func (th *testHost) roots() *x509.CertPool {
	pool := x509.NewCertPool()
	pool.AddCert(th.srv.Certificate())

	return pool
}

// guard returns a guarded client that trusts th and reaches loopback.
func (th *testHost) guard(now func() time.Time) *guardedClient {
	return newGuardedClient(guardOptions{allowLoopback: true, rootCAs: th.roots()}, now)
}

func writeBody(contentType, body string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", contentType)
		_, _ = fmt.Fprint(w, body)
	}
}

func writeStatus(status int) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(status) }
}

func TestIsPublicAddr(t *testing.T) {
	t.Parallel()

	tests := map[string]bool{
		"93.184.216.34":         true,
		"2606:4700::1111":       true,
		"127.0.0.1":             false,
		"::1":                   false,
		"10.1.2.3":              false,
		"172.16.0.1":            false,
		"192.168.1.1":           false,
		"169.254.169.254":       false,
		"100.64.0.1":            false,
		"0.0.0.0":               false,
		"fe80::1":               false,
		"fc00::1":               false,
		"::ffff:127.0.0.1":      false,
		"64:ff9b::a00:1":        false,
		"2002:a00:1::1":         false,
		"224.0.0.1":             false,
		"255.255.255.255":       false,
		"2001:db8::1":           false,
		"::ffff:93.184.216.34":  true,
		"198.18.0.1":            false,
		"192.0.0.8":             false,
		"2001:0:4136:e378::1":   false,
		"fec0::1":               false,
		"64:ff9b:1::1":          false,
		"100::1":                false,
		"::ffff:0:a00:1":        false,
		"240.0.0.1":             false,
		"ff02::1":               false,
		"2a00:1450:4007:80e::1": true,
		// IPv4-compatible IPv6 (::/96) embeds an IPv4 address some stacks route.
		"::7f00:1":    false,
		"::a9fe:a9fe": false,
		"::a00:1":     false,
		"::808:808":   false,
	}

	for s, want := range tests {
		if got := isPublicAddr(netip.MustParseAddr(s)); got != want {
			t.Errorf("isPublicAddr(%s) = %v, want %v", s, got, want)
		}
	}
}

func TestFetch_LoopbackRefusedWithoutTestFlag(t *testing.T) {
	t.Parallel()

	th := newTestHost(t, writeBody(mediaTypeJSON, `{}`))
	_, port, _ := strings.Cut(strings.TrimPrefix(th.srv.URL, "https://"), ":")
	clock := newMutableClock()
	strict := newGuardedClient(guardOptions{rootCAs: th.roots()}, clock.now)

	for _, target := range []string{th.srv.URL + "/doc", "https://localhost:" + port + "/doc"} {
		_, _, err := strict.get(t.Context(), target, testFetchMaxBytes, mediaTypeJSON)
		if !errors.Is(err, errForbiddenAddress) {
			t.Errorf("get %s: err = %v, want errForbiddenAddress", target, err)
		}
	}

	if n := th.hits.Load(); n != 0 {
		t.Fatalf("host saw %d requests, want 0", n)
	}

	if _, _, err := th.guard(clock.now).get(t.Context(), th.srv.URL+"/doc", testFetchMaxBytes, mediaTypeJSON); err != nil {
		t.Fatalf("with the test flag: %v", err)
	}
}

func TestGet_RedirectRules(t *testing.T) {
	t.Parallel()

	th := newTestHost(t, nil)
	th.set(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/to-http":
			http.Redirect(w, r, strings.Replace(th.srv.URL, "https://", "http://", 1)+"/doc", http.StatusFound)
		case "/to-private":
			http.Redirect(w, r, "https://10.0.0.1/doc", http.StatusFound)
		case "/loop":
			http.Redirect(w, r, "/loop", http.StatusFound)
		default:
			writeBody(mediaTypeJSON, `{}`)(w, r)
		}
	})

	g := th.guard(newMutableClock().now)

	for _, path := range []string{"/to-http", "/to-private", "/loop"} {
		if _, _, err := g.get(t.Context(), th.srv.URL+path, testFetchMaxBytes, mediaTypeJSON); err == nil {
			t.Errorf("get %s succeeded, want a refused redirect", path)
		}
	}

	_, _, err := g.get(t.Context(), th.srv.URL+"/to-private", testFetchMaxBytes, mediaTypeJSON)
	if !errors.Is(err, errForbiddenAddress) {
		t.Errorf("redirect to a private literal: err = %v, want errForbiddenAddress", err)
	}
}

func TestGet_Answers(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		handler    http.HandlerFunc
		class      string
		definitive bool
	}{
		{"wrong content type", writeBody("text/html", `{}`), fetchClassContentType, true},
		{"missing content type", writeBody("", `{}`), fetchClassContentType, true},
		{"declared too large", writeBody(mediaTypeJSON, strings.Repeat(" ", testFetchMaxBytes+1)), fetchClassTooLarge, true},
		{"streamed too large", func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", mediaTypeJSON)
			// Two flushed writes force chunked encoding: no Content-Length.
			_, _ = fmt.Fprint(w, strings.Repeat(" ", testFetchMaxBytes))
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}

			_, _ = fmt.Fprint(w, " ")
		}, fetchClassTooLarge, true},
		{"not found", writeStatus(http.StatusNotFound), "status_404", true},
		{"gone", writeStatus(http.StatusGone), "status_410", true},
		{"bad request", writeStatus(http.StatusBadRequest), "status_400", true},
		{"outage", writeStatus(http.StatusServiceUnavailable), "status_503", false},
		{"redirect status without location", writeStatus(http.StatusNotModified), "status_304", false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			th := newTestHost(t, tt.handler)

			_, _, err := th.guard(newMutableClock().now).get(t.Context(), th.srv.URL+"/doc", testFetchMaxBytes, mediaTypeJSON)
			if err == nil {
				t.Fatal("get succeeded")
			}

			if got := fetchErrorClass(err); got != tt.class {
				t.Errorf("class = %q, want %q (err %v)", got, tt.class, err)
			}

			if got := refusedByOwner(err); got != tt.definitive {
				t.Errorf("refusedByOwner = %v, want %v", got, tt.definitive)
			}
		})
	}
}

func TestGet_AcceptsJSONWithParameters(t *testing.T) {
	t.Parallel()

	th := newTestHost(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", mediaTypeJSON+"; charset=utf-8")
		w.Header().Set("Cache-Control", "max-age=60")
		_, _ = fmt.Fprint(w, `{"a":1}`)
	})

	body, header, err := th.guard(newMutableClock().now).get(t.Context(), th.srv.URL+"/doc", testFetchMaxBytes, mediaTypeJSON)
	if err != nil || string(body) != `{"a":1}` || header.Get("Cache-Control") != "max-age=60" {
		t.Fatalf("get = %q, %v, %v", body, header, err)
	}
}

func TestGet_BudgetSpent(t *testing.T) {
	t.Parallel()

	th := newTestHost(t, writeBody(mediaTypeJSON, `{}`))
	// A frozen clock never refills the bucket, so exactly fetchBurst calls pass.
	g := th.guard(newMutableClock().now)

	for i := range fetchBurst {
		if _, _, err := g.get(t.Context(), th.srv.URL+"/doc", testFetchMaxBytes, mediaTypeJSON); err != nil {
			t.Fatalf("fetch %d: %v", i, err)
		}
	}

	_, _, err := g.get(t.Context(), th.srv.URL+"/doc", testFetchMaxBytes, mediaTypeJSON)
	if !errors.Is(err, errFetchBudgetSpent) || fetchErrorClass(err) != fetchClassBudget || refusedByOwner(err) {
		t.Fatalf("over budget: err = %v (class %q)", err, fetchErrorClass(err))
	}

	if n := th.hits.Load(); n != int64(fetchBurst) {
		t.Fatalf("host saw %d requests, want %d", n, fetchBurst)
	}
}

func TestFetchErrorClass(t *testing.T) {
	t.Parallel()

	tests := map[string]struct {
		err   error
		class string
	}{
		"forbidden": {fmt.Errorf("dial: %w", errForbiddenAddress), fetchClassForbiddenAddress},
		"network":   {context.DeadlineExceeded, fetchClassNetwork},
		"document":  {&documentError{class: docClassInvalidKeys, err: errNoClientKeys}, docClassInvalidKeys},
		"wrapped":   {fmt.Errorf("resolve: %w", &fetchStatusError{status: http.StatusGone}), "status_410"},
	}

	for name, tt := range tests {
		if got := fetchErrorClass(tt.err); got != tt.class {
			t.Errorf("%s: class = %q, want %q", name, got, tt.class)
		}
	}

	// A host that turns private is a rebinding or takeover signal, not an outage.
	if !refusedByOwner(fmt.Errorf("x: %w", errForbiddenAddress)) {
		t.Error("a forbidden address does not drop the cached copy")
	}

	if refusedByOwner(&fetchStatusError{status: http.StatusBadGateway}) {
		t.Error("an outage drops the cached copy")
	}
}

func TestCacheTTL(t *testing.T) {
	t.Parallel()

	const maxCache = 24 * time.Hour

	tests := map[string]time.Duration{
		"":                             defaultCacheTTL,
		"max-age=60":                   time.Minute,
		"public, max-age=120":          2 * time.Minute,
		`max-age="30"`:                 30 * time.Second,
		"MAX-AGE=90":                   90 * time.Second,
		"max-age=0":                    defaultCacheTTL,
		"max-age=-5":                   defaultCacheTTL,
		"max-age=abc":                  defaultCacheTTL,
		"no-store":                     defaultCacheTTL,
		"max-age=86400":                maxCache,
		"max-age=999999999":            maxCache,
		"max-age=99999999999999999999": maxCache,
	}

	for header, want := range tests {
		if got := cacheTTL(header, maxCache); got != want {
			t.Errorf("cacheTTL(%q) = %v, want %v", header, got, want)
		}
	}

	if got := cacheTTL("", 10*time.Minute); got != 10*time.Minute {
		t.Errorf("fallback above the cap: got %v, want the cap", got)
	}
}

// TestGet_DialsEveryFetch pins that no connection is reused: the address rule
// runs on every fetch, and no idle connection stays open per named host.
func TestGet_DialsEveryFetch(t *testing.T) {
	t.Parallel()

	for _, h2 := range []bool{false, true} {
		t.Run("http2="+strconv.FormatBool(h2), func(t *testing.T) {
			t.Parallel()

			var conns atomic.Int64

			srv := httptest.NewUnstartedServer(writeBody(mediaTypeJSON, `{}`))
			srv.EnableHTTP2 = h2
			srv.Config.ConnState = func(_ net.Conn, s http.ConnState) {
				if s == http.StateNew {
					conns.Add(1)
				}
			}
			srv.StartTLS()
			t.Cleanup(srv.Close)

			pool := x509.NewCertPool()
			pool.AddCert(srv.Certificate())
			g := newGuardedClient(guardOptions{allowLoopback: true, rootCAs: pool}, newMutableClock().now)

			for i := range 2 {
				if _, _, err := g.get(t.Context(), srv.URL+"/doc", testFetchMaxBytes, mediaTypeJSON); err != nil {
					t.Fatalf("fetch %d: %v", i, err)
				}
			}

			if n := conns.Load(); n != 2 {
				t.Fatalf("two fetches opened %d connections, want 2", n)
			}
		})
	}
}

func TestGet_RedirectRefusedWhenNotFollowing(t *testing.T) {
	t.Parallel()

	target := newTestHost(t, writeBody(mediaTypeJSON, `{}`))

	for _, status := range []int{
		http.StatusMovedPermanently, http.StatusFound, http.StatusSeeOther,
		http.StatusTemporaryRedirect, http.StatusPermanentRedirect,
	} {
		th := newTestHost(t, func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, target.srv.URL+"/doc", status)
		})
		g := th.guard(newMutableClock().now)
		g.followRedirects = false

		_, _, err := g.get(t.Context(), th.srv.URL+"/doc", testFetchMaxBytes, mediaTypeJSON)
		if fetchErrorClass(err) != fetchClassRedirect || !refusedByOwner(err) {
			t.Errorf("status %d: err = %v (class %q), want a refused redirect", status, err, fetchErrorClass(err))
		}

		if err != nil && strings.Contains(err.Error(), target.srv.URL) {
			t.Errorf("status %d: error %q quotes the target", status, err)
		}
	}

	if n := target.hits.Load(); n != 0 {
		t.Fatalf("the redirect target saw %d requests, want 0", n)
	}
}

func TestGet_RefusesNonHTTPS(t *testing.T) {
	t.Parallel()

	th := newTestHost(t, writeBody(mediaTypeJSON, `{}`))

	for _, target := range []string{"http://example.com/doc", "ftp://example.com/doc", "//example.com/doc", "example.com/doc"} {
		_, _, err := th.guard(newMutableClock().now).get(t.Context(), target, testFetchMaxBytes, mediaTypeJSON)
		if !errors.Is(err, errNotHTTPS) {
			t.Errorf("get(%q) error = %v, want errNotHTTPS", target, err)
		}
	}
}
