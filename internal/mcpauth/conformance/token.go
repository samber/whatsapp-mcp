package conformance

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v3"
)

const (
	// revokePath is the RFC 7009 revocation endpoint.
	revokePath = "/oauth/revoke"
	// grantRefresh is the refresh grant type.
	grantRefresh = "refresh_token"
	// Token request, token answer and revocation request fields.
	fieldRefreshToken  = "refresh_token"
	fieldAccessToken   = "access_token"
	fieldTokenType     = "token_type"
	fieldExpiresIn     = "expires_in"
	fieldToken         = "token"
	fieldTokenTypeHint = "token_type_hint"
	// hintAccessToken and hintRefreshToken are the RFC 7009 token type hints.
	hintAccessToken  = "access_token"
	hintRefreshToken = "refresh_token"
	// tokenTypeBearer is the only token type issued.
	tokenTypeBearer = "bearer"
	// headerWWWAuthenticate carries the challenge of a refused bearer token.
	headerWWWAuthenticate = "WWW-Authenticate"
	// resourceMetadataParam names the RFC 9728 metadata URL in that challenge.
	resourceMetadataParam = "resource_metadata="
	// shortRefreshTTL is the refresh token lifetime of the lifetime case: one
	// refresh fits in it at once (fosite rounds expiries to the second), and
	// it is short enough to wait out.
	shortRefreshTTL = 2 * time.Second
	// refreshExpiryWait outlasts shortRefreshTTL plus that rounding.
	refreshExpiryWait = shortRefreshTTL + time.Second
	// refreshReuseWindow is the standard's grace window: a refresh token
	// works again for this long after its first rotation.
	refreshReuseWindow = 30 * time.Second
	// insideRefreshReuseWindow sits well inside the window: the store keeps
	// whole seconds, so a retry one second before its end could fall after it.
	insideRefreshReuseWindow = refreshReuseWindow - 10*time.Second
	// pastRefreshReuseWindow lies past the window, whole seconds included.
	pastRefreshReuseWindow = refreshReuseWindow + time.Second
	// concurrentRefreshes is how many requests send one refresh token at once:
	// enough to make an unserialized rotation likely to leave two pairs.
	concurrentRefreshes = 8
	// pastDocumentCache is beyond the longest a client document is cached (24 h).
	pastDocumentCache = 25 * time.Hour
	// refusalMemory is how long a definitive refusal of a client document
	// is remembered: within it, a use answers the refusal unfetched.
	refusalMemory = time.Minute
	// insideRefusalMemory (59 s) is a use the remembered refusal still
	// answers; pastRefusalMemory (61 s) is one that fetches again.
	insideRefusalMemory = refusalMemory - time.Second
	pastRefusalMemory   = refusalMemory + time.Second
	// documentPath is where a case publishes its client document.
	documentPath = "/client.json"
	// unknownToken is a value no server issued.
	unknownToken = "not-an-issued-token"
	// errServerError is the RFC 6749 code of a failure on the server's side.
	errServerError = "server_error"
)

// tokenPair is the access and refresh token of one token answer.
type tokenPair struct{ access, refresh string }

// wantTokenPair asserts a successful token answer with a bearer access token,
// its lifetime, a refresh token and the product scope, and returns the pair.
func wantTokenPair(t *testing.T, r tokenReply) tokenPair {
	t.Helper()

	wantTokens(t, r)

	access, _ := r.doc[fieldAccessToken].(string)
	refresh, _ := r.doc[fieldRefreshToken].(string)

	if access == "" || refresh == "" {
		t.Fatalf("token answer lacks an access or a refresh token: %s", r.raw)
	}

	if tt, _ := r.doc[fieldTokenType].(string); !strings.EqualFold(tt, tokenTypeBearer) {
		t.Errorf("token_type = %q, want %s", tt, tokenTypeBearer)
	}

	if exp, _ := r.doc[fieldExpiresIn].(float64); exp <= 0 {
		t.Errorf("expires_in = %v, want a positive lifetime", r.doc[fieldExpiresIn])
	}

	return tokenPair{access: access, refresh: refresh}
}

// wantGrantRefused asserts a 400 invalid_grant: the code or refresh token is
// spent, revoked, expired or unknown.
func wantGrantRefused(t *testing.T, r tokenReply) {
	t.Helper()

	if r.status != http.StatusBadRequest || r.doc["error"] != errInvalidGrant {
		t.Fatalf("answer = %d %s, want 400 %s", r.status, r.raw, errInvalidGrant)
	}
}

// wantInvalidTarget asserts a 400 invalid_target: the request named a
// resource this server does not serve (RFC 8707).
func wantInvalidTarget(t *testing.T, r tokenReply) {
	t.Helper()

	if r.status != http.StatusBadRequest || r.doc["error"] != errInvalidTarget {
		t.Fatalf("answer = %d %s, want 400 %s", r.status, r.raw, errInvalidTarget)
	}
}

// wantRevoked asserts the RFC 7009 success answer: 200, whether the token
// existed or not.
func wantRevoked(t *testing.T, r tokenReply) {
	t.Helper()

	if r.status != http.StatusOK {
		t.Fatalf("revocation answer = %d %s, want 200", r.status, r.raw)
	}
}

// tokenClient signs in, refreshes and revokes at srv. It is public when key
// is nil; otherwise every request carries a fresh assertion signed by key.
type tokenClient struct {
	srv *httptest.Server
	id  string
	key *keyClient
}

// authenticate adds the client's identification to form: its client_id, and
// a fresh assertion for a private_key_jwt client.
func (c tokenClient) authenticate(t *testing.T, form url.Values) url.Values {
	t.Helper()

	form.Set(fieldClientID, c.id)

	if c.key != nil {
		withAssertion(form, c.key.sign(t, c.key.claims(t, c.srv)))
	}

	return form
}

// signIn runs an authorization flow back to dcrRedirect and redeems the code.
func (c tokenClient) signIn(t *testing.T) tokenPair {
	t.Helper()

	return wantTokenPair(t, c.redeem(t, c.authorizationCode(t)))
}

// authorizationCode runs an authorization flow back to dcrRedirect and
// returns the code, not redeemed.
func (c tokenClient) authorizationCode(t *testing.T) string {
	t.Helper()

	back := flowClient{srv: c.srv, id: c.id}.connect(t, authorizeParams(c.srv, c.id, dcrRedirect))

	return back.Get(fieldCode)
}

// redeem exchanges code, sending resources as its RFC 8707 resource values.
func (c tokenClient) redeem(t *testing.T, code string, resources ...string) tokenReply {
	t.Helper()

	form := url.Values{
		fieldGrantType:    {grantAuthorization},
		fieldCode:         {code},
		fieldRedirectURI:  {dcrRedirect},
		fieldCodeVerifier: {testCodeVerifier},
	}
	if len(resources) > 0 {
		form[paramResource] = resources
	}

	return postToken(t, c.srv, c.authenticate(t, form), nil)
}

// refresh redeems refreshToken, sending resources as its RFC 8707 resource values.
func (c tokenClient) refresh(t *testing.T, refreshToken string, resources ...string) tokenReply {
	t.Helper()

	form := refreshForm(refreshToken)
	if len(resources) > 0 {
		form[paramResource] = resources
	}

	return postToken(t, c.srv, c.authenticate(t, form), nil)
}

// revoke revokes token, with a token_type_hint unless hint is empty.
func (c tokenClient) revoke(t *testing.T, token, hint string) tokenReply {
	t.Helper()

	form := url.Values{fieldToken: {token}}
	if hint != "" {
		form.Set(fieldTokenTypeHint, hint)
	}

	return postForm(t, c.srv, revokePath, c.authenticate(t, form), nil)
}

// refreshForm is a refresh request for refreshToken, without client authentication.
func refreshForm(refreshToken string) url.Values {
	return url.Values{fieldGrantType: {grantRefresh}, fieldRefreshToken: {refreshToken}}
}

// callMCP sends GET /mcp to srv with token as the bearer token and returns
// the status and the WWW-Authenticate header.
func callMCP(t *testing.T, srv *httptest.Server, token string) (int, string) {
	t.Helper()

	ctx, cancel := context.WithTimeout(context.Background(), requestTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+resourcePath, nil)
	if err != nil {
		t.Fatalf("request /mcp: %v", err)
	}

	req.Header.Set("Authorization", "Bearer "+token)

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET /mcp: %v", err)
	}

	if err := resp.Body.Close(); err != nil {
		t.Fatalf("close /mcp answer: %v", err)
	}

	return resp.StatusCode, resp.Header.Get(headerWWWAuthenticate)
}

// wantMCPAccepted asserts that /mcp let token through to the app: whatever
// the app answers, it is neither a refusal of the token nor a server error.
func wantMCPAccepted(t *testing.T, srv *httptest.Server, token string) {
	t.Helper()

	status, _ := callMCP(t, srv, token)
	if status == http.StatusUnauthorized || status == http.StatusForbidden || status >= http.StatusInternalServerError {
		t.Fatalf("/mcp answered %d, want the token accepted", status)
	}
}

// wantMCPRefused asserts that /mcp refused token as invalid: a 401 whose
// challenge points to the resource metadata, so the client signs in again.
func wantMCPRefused(t *testing.T, srv *httptest.Server, token string) {
	t.Helper()

	status, challenge := callMCP(t, srv, token)
	if status != http.StatusUnauthorized || !strings.Contains(challenge, resourceMetadataParam) {
		t.Fatalf("/mcp answered %d (WWW-Authenticate %q), want 401 with resource_metadata", status, challenge)
	}
}

// documentJSON encodes a client document.
func documentJSON(t *testing.T, doc map[string]any) []byte {
	t.Helper()

	b, err := json.Marshal(doc)
	if err != nil {
		t.Fatalf("encode document: %v", err)
	}

	return b
}

// wantCodeAndRefresh signs c in, calls /mcp, refreshes, and calls /mcp with
// the new access token.
func wantCodeAndRefresh(t *testing.T, c tokenClient) {
	t.Helper()

	first := c.signIn(t)
	wantMCPAccepted(t, c.srv, first.access)
	// A refresh token is never a bearer token.
	wantMCPRefused(t, c.srv, first.refresh)

	second := wantTokenPair(t, c.refresh(t, first.refresh))
	if second.access == first.access || second.refresh == first.refresh {
		t.Errorf("refresh returned a token of the previous pair")
	}

	wantMCPAccepted(t, c.srv, second.access)
}

func caseFlowPublicClient(t *testing.T, f Factory) {
	t.Helper()

	srv := newServer(t, f)
	wantCodeAndRefresh(t, tokenClient{srv: srv, id: registerPublicClient(t, srv)})
}

func caseFlowCIMDPrivateKeyJWT(t *testing.T, f Factory) {
	t.Helper()

	host := NewFakeClientHost(t)
	cfg := baseConfig()
	host.Trust(&cfg)
	srv := f(t, NewFakeUpstream("user-1"), cfg)

	key := newECKey(t)
	id := host.URL(documentPath)
	host.Set(documentPath, documentJSON(t, map[string]any{
		fieldClientID:     id,
		fieldClientName:   "Document App",
		fieldRedirectURIs: []string{dcrRedirect},
		fieldAuthMethod:   methodPrivateKeyJW,
		fieldJWKS:         keySet(t, key),
	}))

	wantCodeAndRefresh(t, tokenClient{srv: srv, id: id, key: &keyClient{id: id, key: key, alg: jose.ES256}})
}

func caseFlowDCRPrivateKeyJWT(t *testing.T, f Factory) {
	t.Helper()

	srv := newServer(t, f)
	kc := registerKeyClient(t, srv, newECKey(t), jose.ES256, "")
	wantCodeAndRefresh(t, tokenClient{srv: srv, id: kc.id, key: &kc})
}

// newClockedServer builds a server whose clock a case advances, with a
// registered public client.
func newClockedServer(t *testing.T, f Factory) (tokenClient, *offsetClock) {
	t.Helper()

	clock := &offsetClock{}
	cfg := baseConfig()
	cfg.Now = clock.now
	srv := f(t, NewFakeUpstream("user-1"), cfg)

	return tokenClient{srv: srv, id: registerPublicClient(t, srv)}, clock
}

// caseRefreshRotationRetiresPreviousPair pins rotation: each refresh returns
// a new pair, and the previous access token stops working at once. Once the
// new refresh token is used, the previous one is dead even inside the grace
// window: sending it is a reuse, which revokes the family.
func caseRefreshRotationRetiresPreviousPair(t *testing.T, f Factory) {
	t.Helper()

	srv := newServer(t, f)
	c := tokenClient{srv: srv, id: registerPublicClient(t, srv)}

	first := c.signIn(t)
	second := wantTokenPair(t, c.refresh(t, first.refresh))

	wantMCPRefused(t, srv, first.access)
	wantMCPAccepted(t, srv, second.access)

	third := wantTokenPair(t, c.refresh(t, second.refresh))

	wantMCPRefused(t, srv, second.access)
	wantMCPAccepted(t, srv, third.access)

	wantGrantRefused(t, c.refresh(t, first.refresh))
	wantMCPRefused(t, srv, third.access)
}

// caseRefreshReuseWithinWindowRotatesAgain pins the grace window: a refresh
// token sent again within 30 s of its rotation, as by an agent retrying after
// a timeout, gets a new working pair. Only the latest pair of a family lives,
// so the pair the first use returned stops working; its refresh token was
// never presented, so sending it is a reuse, which revokes the family.
func caseRefreshReuseWithinWindowRotatesAgain(t *testing.T, f Factory) {
	t.Helper()

	c, clock := newClockedServer(t, f)

	first := c.signIn(t)
	second := wantTokenPair(t, c.refresh(t, first.refresh))

	clock.advance(insideRefreshReuseWindow)

	third := wantTokenPair(t, c.refresh(t, first.refresh))
	if third.access == second.access || third.refresh == second.refresh {
		t.Errorf("the retry returned a token of the pair the first use returned")
	}

	wantMCPAccepted(t, c.srv, third.access)
	wantMCPRefused(t, c.srv, second.access)

	// The first use's refresh token is a reuse: the whole family is revoked.
	wantGrantRefused(t, c.refresh(t, second.refresh))
	wantMCPRefused(t, c.srv, third.access)
	wantGrantRefused(t, c.refresh(t, third.refresh))

	// A new sign-in starts a new, working family.
	wantMCPAccepted(t, c.srv, c.signIn(t).access)
}

// caseRefreshReuseAfterWindowRevokesFamily pins the price of a late reuse:
// past the window, a rotated refresh token sent again answers invalid_grant,
// and the whole family is revoked, the latest pair included (RFC 6819
// 5.2.2.3): the user signs in again.
func caseRefreshReuseAfterWindowRevokesFamily(t *testing.T, f Factory) {
	t.Helper()

	c, clock := newClockedServer(t, f)

	first := c.signIn(t)
	second := wantTokenPair(t, c.refresh(t, first.refresh))

	clock.advance(pastRefreshReuseWindow)

	wantGrantRefused(t, c.refresh(t, first.refresh))
	wantMCPRefused(t, c.srv, second.access)
	wantGrantRefused(t, c.refresh(t, second.refresh))

	// A new sign-in starts a new, working family.
	wantMCPAccepted(t, c.srv, c.signIn(t).access)
}

// caseRefreshConcurrentUseKeepsOnePair sends one refresh token in several
// requests at once, inside the window. None fails on the server's side, and
// exactly one of the pairs returned works afterwards, refresh token included.
func caseRefreshConcurrentUseKeepsOnePair(t *testing.T, f Factory) {
	t.Helper()

	srv := newServer(t, f)
	c := tokenClient{srv: srv, id: registerPublicClient(t, srv)}
	form := c.authenticate(t, refreshForm(c.signIn(t).refresh))

	replies := make([]tokenReply, concurrentRefreshes)
	errs := make([]error, concurrentRefreshes)

	var wg sync.WaitGroup
	for i := range replies {
		wg.Go(func() { replies[i], errs[i] = sendForm(srv, tokenPath, form, nil) })
	}

	wg.Wait()

	var live []tokenPair

	for i, r := range replies {
		if errs[i] != nil {
			t.Fatalf("concurrent refresh: %v", errs[i])
		}

		if r.status >= http.StatusInternalServerError {
			t.Fatalf("concurrent refresh answered %d %s, want no server error", r.status, r.raw)
		}

		if r.status != http.StatusOK {
			continue
		}

		pair := wantTokenPair(t, r)

		switch status, _ := callMCP(t, srv, pair.access); {
		case status == http.StatusUnauthorized:
		case status == http.StatusForbidden || status >= http.StatusInternalServerError:
			t.Fatalf("/mcp answered %d, want the token accepted or refused as invalid", status)
		default:
			live = append(live, pair)
		}
	}

	if len(live) != 1 {
		t.Fatalf("%d pairs work after %d concurrent refreshes with one token, want exactly one", len(live), concurrentRefreshes)
	}

	wantMCPAccepted(t, srv, wantTokenPair(t, c.refresh(t, live[0].refresh)).access)
}

// caseRefreshLifetimeFromConfig issues refresh tokens for Config.RefreshTTL:
// one works at once, and the rotated one is refused once that lifetime has
// passed (in real time: fosite checks token times against the real clock).
func caseRefreshLifetimeFromConfig(t *testing.T, f Factory) {
	t.Helper()

	cfg := baseConfig()
	cfg.RefreshTTL = shortRefreshTTL
	srv := f(t, NewFakeUpstream("user-1"), cfg)
	c := tokenClient{srv: srv, id: registerPublicClient(t, srv)}

	second := wantTokenPair(t, c.refresh(t, c.signIn(t).refresh))

	time.Sleep(refreshExpiryWait)
	wantGrantRefused(t, c.refresh(t, second.refresh))
}

// caseTokenCodeWrongResource exchanges a code naming a resource this server
// does not serve: 400 invalid_target, and the code is not spent, so it then
// exchanges with the right resource.
func caseTokenCodeWrongResource(t *testing.T, f Factory) {
	t.Helper()

	srv := newServer(t, f)
	c := tokenClient{srv: srv, id: registerPublicClient(t, srv)}
	code := c.authorizationCode(t)

	wantInvalidTarget(t, c.redeem(t, code, srv.URL+"/other"))
	wantMCPAccepted(t, srv, wantTokenPair(t, c.redeem(t, code, srv.URL+resourcePath)).access)
}

// caseTokenRefreshWrongResource refreshes naming a resource this server does
// not serve: 400 invalid_target, and nothing rotates, so the pair keeps
// working and the same refresh token then refreshes normally.
func caseTokenRefreshWrongResource(t *testing.T, f Factory) {
	t.Helper()

	srv := newServer(t, f)
	c := tokenClient{srv: srv, id: registerPublicClient(t, srv)}
	pair := c.signIn(t)

	wantInvalidTarget(t, c.refresh(t, pair.refresh, srv.URL+"/other"))
	wantMCPAccepted(t, srv, pair.access)

	next := wantTokenPair(t, c.refresh(t, pair.refresh))
	wantMCPAccepted(t, srv, next.access)
	wantMCPRefused(t, srv, pair.access)
}

// caseTokenCodeReplayRevokesGrant exchanges a code twice (RFC 6749 4.1.2):
// the second exchange answers 400 invalid_grant, and the tokens the first
// one issued are revoked, so a stolen code cannot keep a grant alive.
func caseTokenCodeReplayRevokesGrant(t *testing.T, f Factory) {
	t.Helper()

	srv := newServer(t, f)
	c := tokenClient{srv: srv, id: registerPublicClient(t, srv)}
	code := c.authorizationCode(t)

	first := wantTokenPair(t, c.redeem(t, code))
	wantMCPAccepted(t, srv, first.access)

	wantGrantRefused(t, c.redeem(t, code))
	wantMCPRefused(t, srv, first.access)
	wantGrantRefused(t, c.refresh(t, first.refresh))
}

// caseRevokeAccessAndRefresh revokes a grant (RFC 7009) by either of its
// tokens, with or without a hint: both tokens stop working. An unknown token
// answers 200; nobody revokes another client's tokens, nor without naming a
// client.
func caseRevokeAccessAndRefresh(t *testing.T, f Factory) {
	t.Helper()

	srv := newServer(t, f)
	c := tokenClient{srv: srv, id: registerPublicClient(t, srv)}

	for _, by := range []struct {
		refresh bool
		hint    string
	}{
		{refresh: false, hint: hintAccessToken},
		{refresh: true, hint: hintRefreshToken},
		{refresh: false},
		{refresh: true},
	} {
		pair := c.signIn(t)

		token := pair.access
		if by.refresh {
			token = pair.refresh
		}

		wantRevoked(t, c.revoke(t, token, by.hint))
		wantMCPRefused(t, srv, pair.access)
		wantGrantRefused(t, c.refresh(t, pair.refresh))
	}

	wantRevoked(t, c.revoke(t, unknownToken, ""))

	pair := c.signIn(t)

	other := tokenClient{srv: srv, id: registerPublicClient(t, srv)}
	if r := other.revoke(t, pair.access, hintAccessToken); r.status >= http.StatusInternalServerError {
		t.Fatalf("revocation by another client = %d %s, want no server error", r.status, r.raw)
	}

	anonymous := postForm(t, srv, revokePath, url.Values{fieldToken: {pair.access}}, nil)
	if anonymous.status != http.StatusBadRequest && anonymous.status != http.StatusUnauthorized {
		t.Fatalf("revocation naming no client = %d %s, want 400 or 401", anonymous.status, anonymous.raw)
	}

	wantMCPAccepted(t, srv, pair.access)
	wantTokenPair(t, c.refresh(t, pair.refresh))
}

// caseRevokeAssertionChecked authenticates a private_key_jwt client at the
// revocation endpoint as at the token endpoint: nothing is revoked without a
// valid, unspent assertion.
func caseRevokeAssertionChecked(t *testing.T, f Factory) {
	t.Helper()

	srv := newServer(t, f)
	kc := registerKeyClient(t, srv, newECKey(t), jose.ES256, "")
	c := tokenClient{srv: srv, id: kc.id, key: &kc}

	// spent authenticates a refresh, so its jti is used up.
	spent := kc.sign(t, kc.claims(t, srv))
	refresh := refreshForm(c.signIn(t).refresh)
	refresh.Set(fieldClientID, kc.id)
	pair := wantTokenPair(t, postToken(t, srv, withAssertion(refresh, spent), nil))

	now := time.Now()
	expired := kc.claims(t, srv)
	expired[claimIssuedAt] = now.Add(-2 * assertionTTL).Unix()
	expired[claimNotBefore] = expired[claimIssuedAt]
	expired[claimExpiry] = now.Add(-assertionTTL).Unix()

	wrongAud := kc.claims(t, srv)
	wrongAud[claimAudience] = srv.URL + revokePath

	impostor := keyClient{id: kc.id, key: newECKey(t), alg: jose.ES256}

	for _, refused := range []struct{ assertion, mention string }{
		{assertion: "", mention: "client_assertion"},
		{assertion: spent, mention: "jti"},
		{assertion: kc.sign(t, expired), mention: "exp"},
		{assertion: kc.sign(t, wrongAud), mention: "aud"},
		{assertion: impostor.sign(t, impostor.claims(t, srv))},
	} {
		form := url.Values{fieldToken: {pair.access}, fieldClientID: {kc.id}}
		if refused.assertion != "" {
			withAssertion(form, refused.assertion)
		}

		wantInvalidClient(t, postForm(t, srv, revokePath, form, nil), refused.mention)
		wantMCPAccepted(t, srv, pair.access)
	}

	wantRevoked(t, c.revoke(t, pair.access, hintAccessToken))
	wantMCPRefused(t, srv, pair.access)
	wantGrantRefused(t, c.refresh(t, pair.refresh))
}

// caseCIMDRefusedDocumentFailsClosedThenRecovers withdraws the document of a
// signed-in client. Once the cached copy expires, its tokens stop working
// without being revoked or reported invalid: /mcp, refresh and revoke answer
// a server error, never a 401 that would make the client drop them. Once the
// document is valid again and the minute its refusal is remembered has
// passed, the same tokens work. A refused document of a
// client that holds no token is an unknown client: 401 invalid_client.
func caseCIMDRefusedDocumentFailsClosedThenRecovers(t *testing.T, f Factory) {
	t.Helper()

	// refusedMarker sits only in the refused document.
	const refusedMarker = "refused-document-marker-51c9"

	host := NewFakeClientHost(t)
	clock := &offsetClock{}
	logs := NewLogRecorder()
	cfg := baseConfig()
	host.Trust(&cfg)
	cfg.Now = clock.now
	cfg.Logger = logs.Logger()
	srv := f(t, NewFakeUpstream("user-1"), cfg)

	id := host.URL(documentPath)
	valid := documentJSON(t, map[string]any{
		fieldClientID: id, fieldClientName: "Document App", fieldRedirectURIs: []string{dcrRedirect},
	})
	host.Set(documentPath, valid)

	c := tokenClient{srv: srv, id: id}
	pair := c.signIn(t)
	wantMCPAccepted(t, srv, pair.access)

	// The document turns into an invalid 200, and the cached copy expires.
	refused := documentJSON(t, map[string]any{
		fieldClientID: id, fieldClientName: refusedMarker, fieldRedirectURIs: []string{},
	})
	host.Set(documentPath, refused)
	clock.advance(pastDocumentCache)

	if status, _ := callMCP(t, srv, pair.access); status < http.StatusInternalServerError {
		t.Fatalf("/mcp answered %d while the client's document is refused, want a server error", status)
	}

	// The token and revocation endpoints log the refusal themselves.
	since := len(logs.Records())

	wantServerError(t, c.refresh(t, pair.refresh))
	wantServerError(t, c.revoke(t, pair.access, hintAccessToken))
	wantRefusalLogged(t, logs, since, id, refusedMarker)

	// The same refused document under a client id that never held a token.
	stranger := host.URL("/stranger.json")
	host.Set("/stranger.json", refused)
	wantInvalidClient(t, postToken(t, srv, codeForm(stranger), nil), "")

	// The refusal is remembered for a minute; the fixed document is read past it.
	host.Set(documentPath, valid)
	clock.advance(refusalMemory)
	wantMCPAccepted(t, srv, pair.access)
	wantMCPAccepted(t, srv, wantTokenPair(t, c.refresh(t, pair.refresh)).access)
}

// wantServerError asserts a 500 server_error: the server cannot serve the
// request now, and the client keeps what it holds.
func wantServerError(t *testing.T, r tokenReply) {
	t.Helper()

	if r.status != http.StatusInternalServerError || r.doc["error"] != errServerError {
		t.Fatalf("answer = %d %s, want 500 %s", r.status, r.raw, errServerError)
	}
}

// wantRefusalLogged asserts, among the records from since on, a warning that
// names the client and the class of its refused document; and, among all
// records, none at error (the refusal is the document's, not the server's)
// and none above debug that quotes the document.
func wantRefusalLogged(t *testing.T, logs *LogRecorder, since int, id, marker string) {
	t.Helper()

	warned := false

	for i, r := range logs.Records() {
		if r.Level > slog.LevelDebug && r.Contains(marker) {
			t.Errorf("record %q at %v quotes the refused document: %v", r.Message, r.Level, r.Attrs)
		}

		if r.Level >= slog.LevelError {
			t.Errorf("record %q at %v: a refused document is not a server failure", r.Message, r.Level)
		}

		warned = warned || (i >= since && r.Level == slog.LevelWarn &&
			r.Attrs[fieldClientID] == id && r.Attrs["reason"] == reasonInvalidMetadata)
	}

	if !warned {
		t.Errorf("no warning from the token or revocation endpoint names the client and the class of its refused document")
	}
}

// endedRecorder collects the client ids an OnGrantEnded hook was told about.
// The user id is the app's own (the fake upstream's user is replaced by the
// app's), so it is only required to be set.
type endedRecorder struct {
	mu    sync.Mutex
	pairs []string
}

func (r *endedRecorder) hook(_ context.Context, userID, clientID string) {
	r.mu.Lock()
	defer r.mu.Unlock()

	if userID == "" {
		clientID += " (no user)"
	}

	r.pairs = append(r.pairs, clientID)
}

// want fails unless the hook was told exactly the clients in want, in order.
// The server tells the hook before it answers, so no waiting is needed.
func (r *endedRecorder) want(t *testing.T, want ...string) {
	t.Helper()

	r.mu.Lock()
	defer r.mu.Unlock()

	if !slices.Equal(r.pairs, want) {
		t.Fatalf("OnGrantEnded pairs = %q, want %q", r.pairs, want)
	}
}

// caseRevokeReportsEndedGrant pins OnGrantEnded for a revocation: the pair is
// reported once the client holds no live token of the user, not while another
// grant of the same pair lives.
func caseRevokeReportsEndedGrant(t *testing.T, f Factory) {
	t.Helper()

	rec := &endedRecorder{}
	cfg := baseConfig()
	cfg.OnGrantEnded = rec.hook

	srv := f(t, NewFakeUpstream("user-1"), cfg)
	c := tokenClient{srv: srv, id: registerPublicClient(t, srv)}

	first, second := c.signIn(t), c.signIn(t)

	wantRevoked(t, c.revoke(t, first.refresh, hintRefreshToken))
	rec.want(t)

	wantRevoked(t, c.revoke(t, second.access, hintAccessToken))
	rec.want(t, c.id)

	// Another client's revocation of this client's token ends nothing.
	third := c.signIn(t)
	other := tokenClient{srv: srv, id: registerPublicClient(t, srv)}
	_ = other.revoke(t, third.access, hintAccessToken)

	rec.want(t, c.id)
}

// caseRefreshReuseReportsEndedGrant pins OnGrantEnded for the reuse of a
// refresh token past its window: the revoked family leaves the pair without a
// live token, so the pair is reported.
func caseRefreshReuseReportsEndedGrant(t *testing.T, f Factory) {
	t.Helper()

	rec := &endedRecorder{}
	clock := &offsetClock{}
	cfg := baseConfig()
	cfg.Now = clock.now
	cfg.OnGrantEnded = rec.hook

	srv := f(t, NewFakeUpstream("user-1"), cfg)
	c := tokenClient{srv: srv, id: registerPublicClient(t, srv)}

	first := c.signIn(t)
	wantTokenPair(t, c.refresh(t, first.refresh))
	rec.want(t)

	clock.advance(pastRefreshReuseWindow)

	wantGrantRefused(t, c.refresh(t, first.refresh))
	rec.want(t, c.id)
}
