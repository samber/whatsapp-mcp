package conformance

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

const (
	// authorizePath is the authorization endpoint.
	authorizePath = "/oauth/authorize"
	// flowState is the state every case sends; fosite wants at least 8 characters.
	flowState = "conformance-state"
	// maxStateBytes, maxParamBytes and maxResourceValues are the standard's
	// authorization request caps.
	maxStateBytes     = 2 << 10
	maxParamBytes     = 4 << 10
	maxResourceValues = 4
	// resourcePath is the protected resource's path on the issuer.
	resourcePath = "/mcp"

	// Authorization request and response parameters the cases set or read.
	paramResponseType  = "response_type"
	paramScope         = "scope"
	paramState         = "state"
	paramChallenge     = "code_challenge"
	paramMethod        = "code_challenge_method"
	paramResource      = "resource"
	paramResponseMode  = "response_mode"
	paramError         = "error"
	paramIss           = "iss"
	pkceS256           = "S256"
	errInvalidTarget   = "invalid_target"
	errInvalidRequest  = "invalid_request"
	errAccessDenied    = "access_denied"
	mediaTypeHTMLStart = "text/html"
	// hostCookiePrefix is the cookie name prefix (RFC 6265bis) that browsers
	// accept only from the host itself: Secure, Path=/, no Domain.
	hostCookiePrefix = "__Host-"
)

// challengeOf is the S256 PKCE challenge of verifier.
func challengeOf(verifier string) string {
	sum := sha256.Sum256([]byte(verifier))

	return base64.RawURLEncoding.EncodeToString(sum[:])
}

// authorizeParams is a valid authorization request of clientID back to
// redirectURI, asking for the product scope and the server's resource.
func authorizeParams(srv *httptest.Server, clientID, redirectURI string) url.Values {
	return url.Values{
		paramResponseType: {"code"},
		fieldClientID:     {clientID},
		fieldRedirectURI:  {redirectURI},
		paramState:        {flowState},
		paramChallenge:    {challengeOf(testCodeVerifier)},
		paramMethod:       {pkceS256},
		paramScope:        {testScope},
		paramResource:     {srv.URL + resourcePath},
	}
}

// registerRedirects registers a public client with uris and returns its id.
func registerRedirects(t *testing.T, srv *httptest.Server, uris ...string) string {
	t.Helper()

	r := register(t, srv, map[string]any{fieldRedirectURIs: uris})
	wantStatus(t, r, http.StatusCreated)

	id, _ := r.doc[fieldClientID].(string)
	if id == "" {
		t.Fatalf("registration answer has no client_id: %v", r.doc)
	}

	return id
}

// flowClient is a server with one registered public client.
type flowClient struct {
	srv *httptest.Server
	id  string
}

func newFlowClient(t *testing.T, f Factory) flowClient {
	t.Helper()

	srv := newServer(t, f)

	return flowClient{srv: srv, id: registerPublicClient(t, srv)}
}

// params is a valid authorization request of the client back to dcrRedirect.
func (c flowClient) params() url.Values { return authorizeParams(c.srv, c.id, dcrRedirect) }

// authorize sends q to the authorization endpoint from b.
func (c flowClient) authorize(b *Browser, q url.Values) Answer {
	return b.Get(c.srv.URL + authorizePath + "?" + q.Encode())
}

// wantPage asserts an HTML error page of status that sends the browser nowhere.
func wantPage(t *testing.T, a Answer, status int) {
	t.Helper()

	if a.Status != status || a.Location() != nil {
		t.Fatalf("answer = %d (Location %v), want an error page %d: %s", a.Status, a.Location(), status, a.Body)
	}

	if ct := a.Header.Get("Content-Type"); !strings.HasPrefix(ct, mediaTypeHTMLStart) {
		t.Errorf("Content-Type = %q, want HTML", ct)
	}
}

// wantConsent asserts the consent page.
func wantConsent(t *testing.T, a Answer) {
	t.Helper()

	if a.Status != http.StatusOK || a.Location() != nil {
		t.Fatalf("answer = %d (Location %v), want the consent page: %s", a.Status, a.Location(), a.Body)
	}

	if _, form := ConsentForm(t, a); len(form) == 0 {
		t.Fatalf("consent page has no hidden fields: %s", a.Body)
	}
}

// wantClientRedirect asserts a redirect to redirectURI that carries the
// state and the RFC 9207 iss, and wantErr as error ("" for a code). It
// returns the redirect's query.
func wantClientRedirect(t *testing.T, a Answer, srv *httptest.Server, redirectURI, wantErr string) url.Values {
	t.Helper()

	loc := a.Location()
	if loc == nil || a.Status < http.StatusMultipleChoices || a.Status >= http.StatusBadRequest {
		t.Fatalf("answer = %d, want a redirect to %s: %s", a.Status, redirectURI, a.Body)
	}

	q := loc.Query()

	base := *loc
	base.RawQuery = ""

	if base.String() != redirectURI {
		t.Fatalf("redirect to %s, want %s", base.String(), redirectURI)
	}

	if q.Get(paramState) != flowState || q.Get(paramIss) != srv.URL {
		t.Errorf("state = %q, iss = %q, want %q and %q", q.Get(paramState), q.Get(paramIss), flowState, srv.URL)
	}

	if q.Get(paramError) != wantErr {
		t.Errorf("error = %q (%q), want %q", q.Get(paramError), q.Get("error_description"), wantErr)
	}

	if wantErr == "" && q.Get(fieldCode) == "" {
		t.Errorf("redirect carries no code: %s", loc)
	}

	return q
}

// connect runs a whole flow for q: authorization request, consent, the
// upstream round trip. It returns the query of the redirect to the client.
func (c flowClient) connect(t *testing.T, q url.Values) url.Values {
	t.Helper()

	b := NewBrowser(t, c.srv.URL)
	consent := c.authorize(b, q)
	wantConsent(t, consent)

	return wantClientRedirect(t, b.Follow(b.Consent(consent, ActionApprove)), c.srv, q.Get(fieldRedirectURI), "")
}

// exchange redeems code for the client at the token endpoint.
func (c flowClient) exchange(t *testing.T, redirectURI, code string) tokenReply {
	t.Helper()

	return postToken(t, c.srv, url.Values{
		fieldGrantType:    {grantAuthorization},
		fieldCode:         {code},
		fieldRedirectURI:  {redirectURI},
		fieldCodeVerifier: {testCodeVerifier},
		fieldClientID:     {c.id},
	}, nil)
}

// wantTokens asserts a successful token answer granting the product scope.
func wantTokens(t *testing.T, r tokenReply) {
	t.Helper()

	if r.status != http.StatusOK || r.doc["access_token"] == nil {
		t.Fatalf("token answer = %d %s, want tokens", r.status, r.raw)
	}

	if r.doc[paramScope] != testScope {
		t.Errorf("token scope = %v, want %q", r.doc[paramScope], testScope)
	}
}

// wantShape sends a request edited by edit(q, false), which must reach the
// consent page, then one edited by edit(q, true), which must get the error
// page before anything happens.
func wantShape(t *testing.T, f Factory, edit func(q url.Values, refuse bool)) {
	t.Helper()

	c := newFlowClient(t, f)
	b := NewBrowser(t, c.srv.URL)

	ok := c.params()
	edit(ok, false)
	wantConsent(t, c.authorize(b, ok))

	bad := c.params()
	edit(bad, true)
	wantPage(t, c.authorize(b, bad), http.StatusBadRequest)
}

// extra is 1 when the request must cross a cap, 0 when it must stay on it.
func extra(refuse bool) int {
	if refuse {
		return 1
	}

	return 0
}

func caseStateTooLong(t *testing.T, f Factory) {
	t.Helper()

	wantShape(t, f, func(q url.Values, refuse bool) {
		q.Set(paramState, strings.Repeat("s", maxStateBytes+extra(refuse)))
	})
}

// caseParamTooLong sends a scope at the cap, which is ignored as unknown,
// then one byte over it.
func caseParamTooLong(t *testing.T, f Factory) {
	t.Helper()

	wantShape(t, f, func(q url.Values, refuse bool) {
		q.Set(paramScope, strings.Repeat("x", maxParamBytes+extra(refuse)))
	})
}

func caseRepeatedParam(t *testing.T, f Factory) {
	t.Helper()

	for _, name := range []string{fieldClientID, fieldRedirectURI, paramState, paramChallenge, paramScope} {
		wantShape(t, f, func(q url.Values, refuse bool) {
			if refuse {
				q.Add(name, q.Get(name))
			}
		})
	}
}

func caseResourceRepeatedFiveTimes(t *testing.T, f Factory) {
	t.Helper()

	wantShape(t, f, func(q url.Values, refuse bool) {
		res := q.Get(paramResource)
		for range maxResourceValues - 1 + extra(refuse) {
			q.Add(paramResource, res)
		}
	})
}

// wantProductScope runs a flow whose scope edit sets and checks that the
// code redirect and the token answer report the product scope.
func wantProductScope(t *testing.T, f Factory, edit func(q url.Values)) {
	t.Helper()

	c := newFlowClient(t, f)
	q := c.params()
	edit(q)

	back := c.connect(t, q)
	if got := back.Get(paramScope); got != "" && got != testScope {
		t.Errorf("code redirect scope = %q, want %q", got, testScope)
	}

	wantTokens(t, c.exchange(t, dcrRedirect, back.Get(fieldCode)))
}

func caseNoScopeGetsProductScope(t *testing.T, f Factory) {
	t.Helper()

	wantProductScope(t, f, func(q url.Values) { q.Del(paramScope) })
}

func caseUnknownScopesIgnored(t *testing.T, f Factory) {
	t.Helper()

	wantProductScope(t, f, func(q url.Values) { q.Set(paramScope, "openid offline_access other") })
}

// caseNoResourceGetsMCPAudience runs a flow without resource to the end: the
// code and the tokens are issued.
func caseNoResourceGetsMCPAudience(t *testing.T, f Factory) {
	t.Helper()

	c := newFlowClient(t, f)
	q := c.params()
	q.Del(paramResource)

	back := c.connect(t, q)
	wantTokens(t, c.exchange(t, dcrRedirect, back.Get(fieldCode)))
}

func caseWrongResourceInvalidTarget(t *testing.T, f Factory) {
	t.Helper()

	c := newFlowClient(t, f)

	for _, resources := range [][]string{
		{c.srv.URL + "/other"},
		{c.srv.URL + resourcePath + "/"},
		{c.srv.URL + resourcePath, c.srv.URL + "/other"},
	} {
		q := c.params()
		q[paramResource] = resources
		wantClientRedirect(t, c.authorize(NewBrowser(t, c.srv.URL), q), c.srv, dcrRedirect, errInvalidTarget)
	}
}

// wantPKCERefused asserts that a request edited by edit is sent back to the
// client with invalid_request.
func wantPKCERefused(t *testing.T, f Factory, edit func(q url.Values)) {
	t.Helper()

	c := newFlowClient(t, f)
	q := c.params()
	edit(q)
	wantClientRedirect(t, c.authorize(NewBrowser(t, c.srv.URL), q), c.srv, dcrRedirect, errInvalidRequest)
}

func casePKCERequired(t *testing.T, f Factory) {
	t.Helper()

	wantPKCERefused(t, f, func(q url.Values) {
		q.Del(paramChallenge)
		q.Del(paramMethod)
	})
}

func casePlainPKCERefused(t *testing.T, f Factory) {
	t.Helper()

	wantPKCERefused(t, f, func(q url.Values) {
		q.Set(paramChallenge, testCodeVerifier)
		q.Set(paramMethod, "plain")
	})
}

// connectAndRedeem runs a flow back to redirectURI and redeems the code.
func (c flowClient) connectAndRedeem(t *testing.T, redirectURI string) {
	t.Helper()

	back := c.connect(t, authorizeParams(c.srv, c.id, redirectURI))
	wantTokens(t, c.exchange(t, redirectURI, back.Get(fieldCode)))
}

// wantRedirectRefused asserts that a request back to redirectURI gets the
// error page.
func (c flowClient) wantRedirectRefused(t *testing.T, redirectURI string) {
	t.Helper()

	b := NewBrowser(t, c.srv.URL)
	wantPage(t, c.authorize(b, authorizeParams(c.srv, c.id, redirectURI)), http.StatusBadRequest)
}

// caseRedirectHostCaseInsensitive compares the host without case and the
// path exactly.
func caseRedirectHostCaseInsensitive(t *testing.T, f Factory) {
	t.Helper()

	srv := newServer(t, f)
	c := flowClient{srv: srv, id: registerRedirects(t, srv, "https://App.Example.com/cb")}

	c.connectAndRedeem(t, "https://app.example.com/cb")
	c.connectAndRedeem(t, "https://APP.EXAMPLE.COM/cb")
	c.wantRedirectRefused(t, "https://app.example.com/CB")
	c.wantRedirectRefused(t, "https://app.example.com/cb/")
}

// caseLoopbackAnyPort ignores the port of a loopback http redirect
// (RFC 8252 section 7.3), and nothing else.
func caseLoopbackAnyPort(t *testing.T, f Factory) {
	t.Helper()

	srv := newServer(t, f)
	c := flowClient{srv: srv, id: registerRedirects(t, srv,
		"http://127.0.0.1/callback", "http://localhost:3000/callback", "http://[::1]/callback")}

	c.connectAndRedeem(t, "http://127.0.0.1:53124/callback")
	c.connectAndRedeem(t, "http://localhost:8765/callback")
	c.connectAndRedeem(t, "http://[::1]:9000/callback")
	c.wantRedirectRefused(t, "http://127.0.0.1:53124/other")
	c.wantRedirectRefused(t, "http://127.0.0.2:53124/callback")

	https := flowClient{srv: srv, id: registerRedirects(t, srv, dcrRedirect)}
	https.wantRedirectRefused(t, "https://client.example.com:8443/callback")
}

// caseNonASCIIRedirectHostRefused refuses a lookalike of a registered host,
// and a client document that lists a non-ASCII host.
func caseNonASCIIRedirectHostRefused(t *testing.T, f Factory) {
	t.Helper()

	c := newFlowClient(t, f)
	c.wantRedirectRefused(t, "https://clіent.example.com/callback") // Cyrillic і

	host := NewFakeClientHost(t)
	cfg := baseConfig()
	host.Trust(&cfg)
	srv := f(t, NewFakeUpstream("user-1"), cfg)

	const nonASCII = "https://bücher.example/callback"

	id := host.URL("/client.json")

	doc, err := json.Marshal(map[string]any{fieldClientID: id, fieldRedirectURIs: []string{nonASCII}})
	if err != nil {
		t.Fatalf("encode document: %v", err)
	}

	host.Set("/client.json", doc)

	b := NewBrowser(t, srv.URL)
	wantPage(t, b.Get(srv.URL+authorizePath+"?"+authorizeParams(srv, id, nonASCII).Encode()), http.StatusBadRequest)
}

// caseIssParameterPresent checks iss and state on a code and on a refusal.
func caseIssParameterPresent(t *testing.T, f Factory) {
	t.Helper()

	c := newFlowClient(t, f)
	c.connect(t, c.params())

	b := NewBrowser(t, c.srv.URL)
	consent := c.authorize(b, c.params())
	wantConsent(t, consent)
	wantClientRedirect(t, b.Consent(consent, ActionDeny), c.srv, dcrRedirect, errAccessDenied)
}

// caseCSRFCookieRequired binds the consent form and the upstream callback to
// the browser that sent the authorization request.
func caseCSRFCookieRequired(t *testing.T, f Factory) {
	t.Helper()

	c := newFlowClient(t, f)
	b := NewBrowser(t, c.srv.URL)

	consent := c.authorize(b, c.params())
	wantConsent(t, consent)
	wantPage(t, NewBrowser(t, c.srv.URL).Consent(consent, ActionApprove), http.StatusBadRequest)

	consent = c.authorize(b, c.params())
	target, form := ConsentForm(t, consent)
	form.Set("csrf", "forged")
	form.Set(fieldAction, ActionApprove)
	wantPage(t, b.Post(target, form), http.StatusBadRequest)

	consent = c.authorize(b, c.params())

	upstream := b.Consent(consent, ActionApprove)
	if upstream.Location() == nil {
		t.Fatalf("approval answer = %d, want a redirect to the upstream: %s", upstream.Status, upstream.Body)
	}

	stranger := NewBrowser(t, c.srv.URL)
	wantPage(t, stranger.Follow(upstream), http.StatusBadRequest)
}

// caseBindingCookieHostOnly pins the attributes of the binding cookie. The
// __Host- prefix makes browsers refuse it from any other host: a sibling or
// parent host cannot plant a value of its own in the user's browser. A cookie
// under the name without the prefix, which such a host can set, binds nothing.
func caseBindingCookieHostOnly(t *testing.T, f Factory) {
	t.Helper()

	c := newFlowClient(t, f)
	b := NewBrowser(t, c.srv.URL)

	consent := c.authorize(b, c.params())
	wantConsent(t, consent)

	cookies := (&http.Response{Header: consent.Header}).Cookies()
	if len(cookies) != 1 {
		t.Fatalf("consent page set %d cookies, want the binding cookie alone", len(cookies))
	}

	binding := cookies[0]

	if !strings.HasPrefix(binding.Name, hostCookiePrefix) {
		t.Errorf("binding cookie name = %q, want the %s prefix", binding.Name, hostCookiePrefix)
	}

	// The three conditions browsers put on a __Host- cookie; one missing and
	// they drop it.
	if binding.Path != "/" || binding.Domain != "" || !binding.Secure {
		t.Errorf("binding cookie Path=%q Domain=%q Secure=%t, want Path=/, no Domain, Secure",
			binding.Path, binding.Domain, binding.Secure)
	}

	if !binding.HttpOnly || binding.SameSite != http.SameSiteLaxMode {
		t.Errorf("binding cookie HttpOnly=%t SameSite=%d, want HttpOnly and Lax", binding.HttpOnly, binding.SameSite)
	}

	upstream := b.Consent(consent, ActionApprove)
	if upstream.Location() == nil {
		t.Fatalf("approval answer = %d, want a redirect to the upstream: %s", upstream.Status, upstream.Body)
	}

	planted := NewBrowser(t, c.srv.URL)
	planted.cookies[strings.TrimPrefix(binding.Name, hostCookiePrefix)] = binding.Value
	wantPage(t, planted.Follow(upstream), http.StatusBadRequest)
}

// caseResponseModeQueryAccepted sends response_mode=query, the mode of a
// code answer anyway: the flow runs to the tokens.
func caseResponseModeQueryAccepted(t *testing.T, f Factory) {
	t.Helper()

	c := newFlowClient(t, f)
	q := c.params()
	q.Set(paramResponseMode, "query")

	back := c.connect(t, q)
	wantTokens(t, c.exchange(t, dcrRedirect, back.Get(fieldCode)))
}

// caseResponseModeFormPostRefused refuses form_post and fragment on the
// error page: no answer in those modes ever reaches the redirect URI.
func caseResponseModeFormPostRefused(t *testing.T, f Factory) {
	t.Helper()

	c := newFlowClient(t, f)

	for _, mode := range []string{"form_post", "fragment"} {
		q := c.params()
		q.Set(paramResponseMode, mode)
		wantPage(t, c.authorize(NewBrowser(t, c.srv.URL), q), http.StatusBadRequest)
	}
}

// caseUnknownClientNeverRedirects shows the error page to the user: the
// redirect URI of an unknown client is never trusted.
func caseUnknownClientNeverRedirects(t *testing.T, f Factory) {
	t.Helper()

	srv := newServer(t, f)
	b := NewBrowser(t, srv.URL)
	wantPage(t, b.Get(srv.URL+authorizePath+"?"+authorizeParams(srv, "unknown-client", dcrRedirect).Encode()),
		http.StatusBadRequest)
}
