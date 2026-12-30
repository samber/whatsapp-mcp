package mcpauth

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"golang.org/x/time/rate"
)

const (
	// fetchTimeout keeps a cold fetch well under the 10 s budget MCP clients
	// give the whole discovery-and-authorize round trip.
	fetchTimeout = 5 * time.Second
	// maxRedirects bounds hops; each hop is re-checked by the SSRF guard.
	maxRedirects = 3
	// maxResponseHeaderBytes bounds headers, which the body caps do not cover.
	maxResponseHeaderBytes = 16 << 10
	// schemeHTTPS is the only scheme a client document or key set is fetched over.
	schemeHTTPS = "https"
	// fetchRate and fetchBurst bound the outbound fetches of one guard (client
	// documents, or key sets) across all clients: anyone can name any https
	// URL, so without a global budget the server could be pointed at a
	// third-party host in bulk. Real clients fetch a few times an hour.
	fetchRate  rate.Limit = 5
	fetchBurst int        = 20
	// defaultCacheTTL applies when a response sends no usable max-age: an hour
	// avoids a refetch on every token use without pinning stale data long.
	defaultCacheTTL = time.Hour
	// cacheControlMaxAge is the Cache-Control directive honored for expiry.
	cacheControlMaxAge = "max-age"
)

// Classes of a failed fetch, safe to log above debug and to count. A refused
// document carries its own class (documentError); a non-200 answer is
// "status_" and its code.
const (
	fetchClassForbiddenAddress = "forbidden_address"
	fetchClassBudget           = "budget"
	fetchClassNetwork          = "network"
	fetchClassContentType      = "content_type"
	fetchClassTooLarge         = "too_large"
	fetchClassRedirect         = "redirect"
	fetchClassStatusPrefix     = "status_"
)

var (
	// errForbiddenAddress reports a fetch target or redirect that resolves to
	// a non-public address (SSRF guard).
	errForbiddenAddress = errors.New("mcpauth: fetch target resolves to a non-public address")
	// errNotHTTPS reports a fetch target that is not an https URL.
	errNotHTTPS = errors.New("mcpauth: fetch: not an https URL")
	// errFetchBudgetSpent reports a fetch refused because the guard's global
	// budget is spent: a passing condition, like an outage.
	errFetchBudgetSpent = errors.New("mcpauth: outbound fetch budget spent, retry later")
	// errRedirectRefused is the only text a refused redirect produces: the
	// target is the sender's and is never quoted.
	errRedirectRefused = errors.New("mcpauth: fetch: answered with a redirect")
)

// fetchStatusError reports a document answered with a non-200 status.
type fetchStatusError struct{ status int }

func (e *fetchStatusError) Error() string {
	return "mcpauth: fetch: status " + strconv.Itoa(e.status)
}

// definitive reports a status meaning the document is gone or the request is
// wrong, not a passing outage: retrying later will not bring it back.
func (e *fetchStatusError) definitive() bool {
	return e.status == http.StatusNotFound || e.status == http.StatusGone || e.status == http.StatusBadRequest
}

// nonPublicPrefixes lists ranges netip's Is* predicates do not cover.
var nonPublicPrefixes = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),       // "this network"
	netip.MustParsePrefix("100.64.0.0/10"),   // CGNAT shared address space
	netip.MustParsePrefix("192.0.0.0/24"),    // IETF protocol assignments
	netip.MustParsePrefix("198.18.0.0/15"),   // benchmarking
	netip.MustParsePrefix("240.0.0.0/4"),     // reserved, includes broadcast
	netip.MustParsePrefix("64:ff9b::/96"),    // NAT64 can map to private IPv4
	netip.MustParsePrefix("64:ff9b:1::/48"),  // local-use NAT64
	netip.MustParsePrefix("fec0::/10"),       // deprecated site-local
	netip.MustParsePrefix("2001:db8::/32"),   // documentation
	netip.MustParsePrefix("100::/64"),        // discard-only
	netip.MustParsePrefix("2002::/16"),       // 6to4 can embed private IPv4
	netip.MustParsePrefix("2001::/32"),       // Teredo can embed private IPv4
	netip.MustParsePrefix("::ffff:0:0:0/96"), // IPv4-translated
	netip.MustParsePrefix("::/96"),           // IPv4-compatible (deprecated) can embed private IPv4
}

// documentError reports a document (client metadata or key set) answered with
// 200 whose content is refused. The owner's host gave a final answer, unlike
// an outage, so a cached copy must not outlive it. class names the broken
// rule and is safe to log; the error text can quote the document and is
// logged at debug only.
type documentError struct {
	class string
	err   error
}

func (e *documentError) Error() string { return e.err.Error() }

func (e *documentError) Unwrap() error { return e.err }

// guardOptions are the test hooks of the guard; the zero value is production.
type guardOptions struct {
	// allowLoopback lets loopback addresses through (Config.InsecureAllowLoopbackFetch).
	allowLoopback bool
	// rootCAs replaces the system roots when set (Config.InsecureFetchRootCAs).
	rootCAs *x509.CertPool
}

// guardedClient is an HTTP client that only reaches public addresses, within
// a global budget. Every fetch of a document named by an unauthenticated
// party goes through one.
type guardedClient struct {
	client *http.Client
	// allowAddr decides which resolved addresses may be dialed.
	allowAddr func(netip.Addr) bool
	budget    *bucket
	now       func() time.Time
	// followRedirects is true unless the fetched document must come from its
	// URL itself; then a redirect is a refused document.
	followRedirects bool
}

// newGuardedClient returns a client whose dials and redirects are checked by
// the SSRF guard, with its own fetch budget read on the clock now.
func newGuardedClient(opts guardOptions, now func() time.Time) *guardedClient {
	g := &guardedClient{allowAddr: isPublicAddr, budget: newBucket(fetchRate, fetchBurst), now: now, followRedirects: true}
	if opts.allowLoopback {
		g.allowAddr = func(a netip.Addr) bool { return a.IsLoopback() || isPublicAddr(a) }
	}

	dialer := &net.Dialer{Timeout: fetchTimeout, Control: g.dialControl}
	g.client = &http.Client{
		Timeout: fetchTimeout,
		Transport: &http.Transport{
			// No proxy: a proxy would dial on our behalf and bypass the guard.
			Proxy: nil,
			// Fetches are rare by design. A pooled connection would skip
			// dialControl on its next use (a host turned private stays
			// reachable), and anyone naming many hosts or ports would pin
			// one idle connection each.
			DisableKeepAlives:      true,
			DialContext:            dialer.DialContext,
			ForceAttemptHTTP2:      true,
			TLSClientConfig:        &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: opts.rootCAs},
			TLSHandshakeTimeout:    fetchTimeout,
			ResponseHeaderTimeout:  fetchTimeout,
			MaxResponseHeaderBytes: maxResponseHeaderBytes,
		},
		CheckRedirect: g.checkRedirect,
	}

	return g
}

// dialControl runs after DNS resolution, on the exact address about to be
// dialed, so DNS rebinding cannot slip a private address past a name check.
func (g *guardedClient) dialControl(_, address string, _ syscall.RawConn) error {
	ap, err := netip.ParseAddrPort(address)
	if err != nil {
		return fmt.Errorf("%w: unparsable address", errForbiddenAddress)
	}

	if !g.allowAddr(ap.Addr().Unmap()) {
		return fmt.Errorf("%w: %s", errForbiddenAddress, ap.Addr())
	}

	return nil
}

func (g *guardedClient) checkRedirect(req *http.Request, via []*http.Request) error {
	if !g.followRedirects {
		// get turns the redirect answer itself into a refused document.
		return http.ErrUseLastResponse
	}

	if len(via) > maxRedirects {
		return fmt.Errorf("mcpauth: fetch: more than %d redirects", maxRedirects)
	}

	if req.URL.Scheme != schemeHTTPS {
		return errors.New("mcpauth: fetch: redirect to a non-https scheme")
	}

	return g.checkLiteralHost(req.URL)
}

// checkLiteralHost rejects IP-literal hosts early; names are checked at dial.
func (g *guardedClient) checkLiteralHost(u *url.URL) error {
	// A parse error means a DNS name, which dialControl checks once resolved.
	if addr, err := netip.ParseAddr(u.Hostname()); err == nil && !g.allowAddr(addr.Unmap()) {
		return fmt.Errorf("%w: %s", errForbiddenAddress, addr)
	}

	return nil
}

// get fetches rawURL and returns its body and headers. It spends one token of
// the budget, insists on a 200 status, one of mediaTypes and a body of at most
// maxBytes. A refused answer is a fetchStatusError or a documentError.
func (g *guardedClient) get(ctx context.Context, rawURL string, maxBytes int64, mediaTypes ...string) ([]byte, http.Header, error) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return nil, nil, errors.New("mcpauth: fetch: not a URL")
	}

	// Callers check the scheme too, but this client is the SSRF guard: it
	// refuses plain HTTP itself, whoever calls it.
	if u.Scheme != schemeHTTPS {
		return nil, nil, errNotHTTPS
	}

	if err := g.checkLiteralHost(u); err != nil {
		return nil, nil, err
	}

	if ok, _ := g.budget.take(g.now()); !ok {
		return nil, nil, errFetchBudgetSpent
	}

	// Client ids and jwks_uri values come from requests by design: this
	// client is the SSRF guard (checkLiteralHost above, dialControl on every
	// resolved address).
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil) //nolint:gosec // G704: guarded, see above
	if err != nil {
		return nil, nil, fmt.Errorf("mcpauth: fetch: %w", err)
	}

	req.Header.Set("Accept", strings.Join(mediaTypes, ", "))

	resp, err := g.client.Do(req) //nolint:gosec // G704: guarded, see above
	if err != nil {
		return nil, nil, fmt.Errorf("mcpauth: fetch: %w", err)
	}

	defer func() { _ = resp.Body.Close() }() // read-only body; a close error changes nothing

	if !g.followRedirects && isRedirectStatus(resp.StatusCode) {
		return nil, nil, &documentError{class: fetchClassRedirect, err: errRedirectRefused}
	}

	if resp.StatusCode != http.StatusOK {
		return nil, nil, &fetchStatusError{status: resp.StatusCode}
	}

	body, err := readJSONBody(resp, maxBytes, mediaTypes...)
	if err != nil {
		return nil, nil, err
	}

	return body, resp.Header, nil
}

// isRedirectStatus reports the statuses an HTTP client follows.
func isRedirectStatus(status int) bool {
	switch status {
	case http.StatusMovedPermanently, http.StatusFound, http.StatusSeeOther,
		http.StatusTemporaryRedirect, http.StatusPermanentRedirect:
		return true
	default:
		return false
	}
}

// readJSONBody checks that resp carries one of mediaTypes and a body no larger
// than maxBytes, and returns the body. A wrong media type or an oversize body
// is the owner's final answer, not an outage. The Content-Type text is the
// sender's, so it is never quoted.
func readJSONBody(resp *http.Response, maxBytes int64, mediaTypes ...string) ([]byte, error) {
	mt, _, err := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	if err != nil || !slices.Contains(mediaTypes, mt) {
		return nil, &documentError{
			class: fetchClassContentType,
			err:   errors.New("mcpauth: fetch: content-type is not " + strings.Join(mediaTypes, " or ")),
		}
	}

	tooLarge := &documentError{class: fetchClassTooLarge, err: fmt.Errorf("mcpauth: fetch: larger than %d bytes", maxBytes)}
	if resp.ContentLength > maxBytes {
		return nil, tooLarge
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBytes+1))
	if err != nil {
		return nil, fmt.Errorf("mcpauth: fetch: read body: %w", err)
	}

	if int64(len(body)) > maxBytes {
		return nil, tooLarge
	}

	return body, nil
}

// refusedByOwner reports a failure that drops a cached document or key set:
// a 404, 410 or 400, a 200 whose content is refused, or a host that now
// resolves to a forbidden address (a rebinding or takeover signal, not an
// outage). Every other failure (outage, timeout, spent budget) is passing.
func refusedByOwner(err error) bool {
	if _, ok := errors.AsType[*documentError](err); ok {
		return true
	}

	if se, ok := errors.AsType[*fetchStatusError](err); ok {
		return se.definitive()
	}

	return errors.Is(err, errForbiddenAddress)
}

// fetchErrorClass names a fetch failure without quoting it: its text can
// repeat a refused document.
func fetchErrorClass(err error) string {
	if de, ok := errors.AsType[*documentError](err); ok {
		return de.class
	}

	if se, ok := errors.AsType[*fetchStatusError](err); ok {
		return fetchClassStatusPrefix + strconv.Itoa(se.status)
	}

	switch {
	case errors.Is(err, errForbiddenAddress):
		return fetchClassForbiddenAddress
	case errors.Is(err, errFetchBudgetSpent):
		return fetchClassBudget
	default:
		return fetchClassNetwork
	}
}

// cacheTTL reads max-age from a Cache-Control header, capped at maxCache. A
// missing, zero, negative or unparsable max-age yields defaultCacheTTL, itself
// capped at maxCache.
func cacheTTL(header string, maxCache time.Duration) time.Duration {
	fallback := min(defaultCacheTTL, maxCache)

	for directive := range strings.SplitSeq(header, ",") {
		key, val, ok := strings.Cut(strings.TrimSpace(directive), "=")
		if !ok || !strings.EqualFold(strings.TrimSpace(key), cacheControlMaxAge) {
			continue
		}

		secs, err := strconv.ParseInt(strings.Trim(strings.TrimSpace(val), `"`), 10, 64)
		if errors.Is(err, strconv.ErrRange) && secs > 0 {
			return maxCache
		}

		if err != nil || secs <= 0 {
			return fallback
		}

		if secs >= int64(maxCache/time.Second) {
			return maxCache
		}

		return time.Duration(secs) * time.Second
	}

	return fallback
}

// isPublicAddr reports whether addr is a globally routable unicast address.
func isPublicAddr(addr netip.Addr) bool {
	addr = addr.Unmap()
	if !addr.IsValid() || addr.IsLoopback() || addr.IsPrivate() || addr.IsUnspecified() ||
		addr.IsLinkLocalUnicast() || addr.IsLinkLocalMulticast() ||
		addr.IsInterfaceLocalMulticast() || addr.IsMulticast() {
		return false
	}

	for _, p := range nonPublicPrefixes {
		if p.Contains(addr) {
			return false
		}
	}

	return true
}
