package conformance

import (
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v3"
)

const (
	// tokenPath is the token endpoint.
	tokenPath = "/oauth/token" //nolint:gosec // endpoint path, not a credential
	// jwtBearerType is the RFC 7523 client_assertion_type.
	jwtBearerType = "urn:ietf:params:oauth:client-assertion-type:jwt-bearer" //nolint:gosec // RFC 7523 URN, not a credential
	// bogusCode is an authorization code no server issued: a request that
	// passes client authentication fails on it with invalid_grant.
	bogusCode = "not-an-issued-code"
	// assertionTTL is the lifetime of a well-formed test assertion.
	assertionTTL = 5 * time.Minute
	// clockAhead is how far ahead a client clock runs in the future-time cases.
	clockAhead = 5 * time.Second
	// maxAssertionBytes is the largest assertion the standard accepts.
	maxAssertionBytes = 8 << 10
	// maxAssertionLifetime is the longest an assertion may stay valid.
	maxAssertionLifetime = time.Hour
	// rsaTestBits is the smallest RSA key size the standard accepts.
	rsaTestBits = 2048
	// hmacTestKeyBytes sizes the shared secret of the HS256 case.
	hmacTestKeyBytes = 32
	// jtiBytes of randomness make each test assertion's jti unique.
	jtiBytes = 16
	// testKeyID names the single key of each test client.
	testKeyID = "k1"
	// paddingHeader is an unregistered header parameter that only changes an
	// assertion's size.
	paddingHeader jose.HeaderKey = "x-pad"
	// maxPaddingSteps bounds the search for an assertion of an exact size.
	maxPaddingSteps = 16

	errInvalidClient = "invalid_client"
	errInvalidGrant  = "invalid_grant"

	// Token request and claim fields the cases set.
	fieldGrantType     = "grant_type"
	fieldCode          = "code"
	fieldRedirectURI   = "redirect_uri"
	fieldCodeVerifier  = "code_verifier"
	fieldClientID      = "client_id"
	fieldClientSecret  = "client_secret"
	fieldAssertion     = "client_assertion"
	fieldAssertionType = "client_assertion_type"
	fieldClientName    = "client_name"
	grantAuthorization = "authorization_code"
	testCodeVerifier   = "0123456789abcdef0123456789abcdef0123456789abcdef"
	claimIssuer        = "iss"
	claimSubject       = "sub"
	claimAudience      = "aud"
	claimTokenID       = "jti"
	claimIssuedAt      = "iat"
	claimNotBefore     = "nbf"
	claimExpiry        = "exp"
	claimPadding       = "pad"
)

// sharedRSAKey is generated once: RSA generation is slow and every case may
// use the same key under a different client.
var sharedRSAKey = sync.OnceValues(func() (*rsa.PrivateKey, error) {
	return rsa.GenerateKey(rand.Reader, rsaTestBits)
})

// tokenReply is a token endpoint answer whose body has been read and closed.
type tokenReply struct {
	status int
	doc    map[string]any
	raw    string
}

// basicAuth is the optional HTTP Basic credential of a token request.
type basicAuth struct{ user, password string }

// postToken POSTs form to the token endpoint of srv.
func postToken(t *testing.T, srv *httptest.Server, form url.Values, basic *basicAuth) tokenReply {
	t.Helper()

	return postForm(t, srv, tokenPath, form, basic)
}

// postForm POSTs form to path on srv: the token or the revocation endpoint,
// which answer alike.
func postForm(t *testing.T, srv *httptest.Server, path string, form url.Values, basic *basicAuth) tokenReply {
	t.Helper()

	r, err := sendForm(srv, path, form, basic)
	if err != nil {
		t.Fatal(err)
	}

	return r
}

// sendForm is postForm without the test: it returns the transport failure,
// so a goroutine other than the test's can send.
func sendForm(srv *httptest.Server, path string, form url.Values, basic *basicAuth) (tokenReply, error) {
	ctx, cancel := context.WithTimeout(context.Background(), requestTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, srv.URL+path, strings.NewReader(form.Encode()))
	if err != nil {
		return tokenReply{}, fmt.Errorf("request %s: %w", path, err)
	}

	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	if basic != nil {
		req.SetBasicAuth(basic.user, basic.password)
	}

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return tokenReply{}, fmt.Errorf("POST %s: %w", path, err)
	}

	defer func() { _ = resp.Body.Close() }()

	out, err := io.ReadAll(resp.Body)
	if err != nil {
		return tokenReply{}, fmt.Errorf("read %s answer: %w", path, err)
	}

	var doc map[string]any
	// A non-JSON answer leaves doc nil; the assertions report raw.
	if err := json.Unmarshal(out, &doc); err != nil {
		doc = nil
	}

	return tokenReply{status: resp.StatusCode, doc: doc, raw: string(out)}, nil
}

// codeForm is an authorization code request for clientID carrying a code no
// server issued.
func codeForm(clientID string) url.Values {
	return url.Values{
		fieldGrantType:    {grantAuthorization},
		fieldCode:         {bogusCode},
		fieldRedirectURI:  {dcrRedirect},
		fieldCodeVerifier: {testCodeVerifier},
		fieldClientID:     {clientID},
	}
}

// withAssertion adds assertion to form as an RFC 7523 client assertion.
func withAssertion(form url.Values, assertion string) url.Values {
	form.Set(fieldAssertionType, jwtBearerType)
	form.Set(fieldAssertion, assertion)

	return form
}

// wantAuthenticated asserts that the request passed client authentication
// and reached the grant, which refuses the unissued code.
func wantAuthenticated(t *testing.T, r tokenReply) {
	t.Helper()

	if r.status != http.StatusBadRequest || r.doc["error"] != errInvalidGrant {
		t.Fatalf("answer = %d %s, want 400 %s (client authenticated, code refused)", r.status, r.raw, errInvalidGrant)
	}
}

// wantInvalidClient asserts a 401 invalid_client whose description mentions
// mention, when mention is not empty.
func wantInvalidClient(t *testing.T, r tokenReply, mention string) {
	t.Helper()

	if r.status != http.StatusUnauthorized || r.doc["error"] != errInvalidClient {
		t.Fatalf("answer = %d %s, want 401 %s", r.status, r.raw, errInvalidClient)
	}

	if desc, _ := r.doc["error_description"].(string); mention != "" && !strings.Contains(desc, mention) {
		t.Errorf("error_description = %q, want it to name %q", desc, mention)
	}
}

// keyClient is a private_key_jwt client and the key it signs with.
type keyClient struct {
	id  string
	key crypto.Signer
	alg jose.SignatureAlgorithm
	// kid names the key in the assertion header; empty selects testKeyID.
	kid string
}

// newECKey returns a fresh P-256 key.
func newECKey(t *testing.T) *ecdsa.PrivateKey {
	t.Helper()

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}

	return key
}

// rsaKey returns the shared RSA key.
func rsaKey(t *testing.T) *rsa.PrivateKey {
	t.Helper()

	key, err := sharedRSAKey()
	if err != nil {
		t.Fatalf("generate RSA key: %v", err)
	}

	return key
}

// keySet is the JWK Set holding the public half of key under testKeyID.
func keySet(t *testing.T, key crypto.Signer) map[string]any {
	t.Helper()

	raw, err := json.Marshal(jose.JSONWebKey{Key: key.Public(), KeyID: testKeyID, Use: "sig"})
	if err != nil {
		t.Fatalf("encode key: %v", err)
	}

	var jwk map[string]any
	if err := json.Unmarshal(raw, &jwk); err != nil {
		t.Fatalf("decode key: %v", err)
	}

	return map[string]any{fieldKeys: []any{jwk}}
}

// registerKeyClient registers a private_key_jwt client with key as its inline
// key set; declaredAlg, when set, is its token_endpoint_auth_signing_alg.
// The client signs with alg.
func registerKeyClient(t *testing.T, srv *httptest.Server, key crypto.Signer, alg jose.SignatureAlgorithm, declaredAlg string) keyClient {
	t.Helper()

	body := map[string]any{
		fieldRedirectURIs: []string{dcrRedirect},
		fieldAuthMethod:   methodPrivateKeyJW,
		fieldJWKS:         keySet(t, key),
		fieldClientName:   "Key App",
	}
	if declaredAlg != "" {
		body[fieldSigningAlg] = declaredAlg
	}

	r := register(t, srv, body)
	wantStatus(t, r, http.StatusCreated)

	id, _ := r.doc["client_id"].(string)
	if id == "" {
		t.Fatalf("registration answer has no client_id: %v", r.doc)
	}

	return keyClient{id: id, key: key, alg: alg}
}

// registerPublicClient registers a public client and returns its id.
func registerPublicClient(t *testing.T, srv *httptest.Server) string {
	t.Helper()

	r := register(t, srv, map[string]any{fieldRedirectURIs: []string{dcrRedirect}})
	wantStatus(t, r, http.StatusCreated)

	id, _ := r.doc["client_id"].(string)
	if id == "" {
		t.Fatalf("registration answer has no client_id: %v", r.doc)
	}

	return id
}

// randomJTI returns a fresh jti.
func randomJTI(t *testing.T) string {
	t.Helper()

	b := make([]byte, jtiBytes)
	if _, err := rand.Read(b); err != nil {
		t.Fatalf("read random: %v", err)
	}

	return hex.EncodeToString(b)
}

// claims returns the claims of a valid assertion from c to the token
// endpoint of srv.
func (c keyClient) claims(t *testing.T, srv *httptest.Server) map[string]any {
	t.Helper()

	now := time.Now()

	return map[string]any{
		claimIssuer:    c.id,
		claimSubject:   c.id,
		claimAudience:  srv.URL + tokenPath,
		claimTokenID:   randomJTI(t),
		claimIssuedAt:  now.Unix(),
		claimExpiry:    now.Add(assertionTTL).Unix(),
		claimNotBefore: now.Unix(),
	}
}

// sign returns claims signed by c as a compact JWS.
func (c keyClient) sign(t *testing.T, claims map[string]any) string {
	t.Helper()

	kid := c.kid
	if kid == "" {
		kid = testKeyID
	}

	return signWith(t, jose.SigningKey{Algorithm: c.alg, Key: jose.JSONWebKey{Key: c.key, KeyID: kid}}, claims, 0)
}

// signWith signs claims with key; headerPad adds that many bytes in an
// unregistered header parameter.
func signWith(t *testing.T, key jose.SigningKey, claims map[string]any, headerPad int) string {
	t.Helper()

	opts := (&jose.SignerOptions{}).WithType("JWT")
	if headerPad > 0 {
		opts = opts.WithHeader(paddingHeader, strings.Repeat("h", headerPad))
	}

	signer, err := jose.NewSigner(key, opts)
	if err != nil {
		t.Fatalf("signer: %v", err)
	}

	payload, err := json.Marshal(claims)
	if err != nil {
		t.Fatalf("encode claims: %v", err)
	}

	jws, err := signer.Sign(payload)
	if err != nil {
		t.Fatalf("sign: %v", err)
	}

	out, err := jws.CompactSerialize()
	if err != nil {
		t.Fatalf("serialize: %v", err)
	}

	return out
}

// sizedAssertion returns a valid ES256 assertion from c of exactly size
// bytes, grown by a padding claim and a padding header parameter (base64url
// cannot reach every length through one part alone).
func (c keyClient) sizedAssertion(t *testing.T, srv *httptest.Server, size int) string {
	t.Helper()

	key := jose.SigningKey{Algorithm: c.alg, Key: jose.JSONWebKey{Key: c.key, KeyID: testKeyID}}
	claims := c.claims(t, srv)

	for headerPad := range maxPaddingSteps {
		claims[claimPadding] = ""
		base := len(signWith(t, key, claims, headerPad))
		// Each payload byte adds 4/3 of a base64url character.
		start := max((size-base)*3/4-maxPaddingSteps/2, 0)

		for n := start; n < start+maxPaddingSteps; n++ {
			claims[claimPadding] = strings.Repeat("p", n)
			if out := signWith(t, key, claims, headerPad); len(out) == size {
				return out
			}
		}
	}

	t.Fatalf("no assertion of exactly %d bytes found", size)

	return ""
}

// unsignedAssertion returns claims under the alg "none", with an empty signature.
func unsignedAssertion(t *testing.T, claims map[string]any) string {
	t.Helper()

	payload, err := json.Marshal(claims)
	if err != nil {
		t.Fatalf("encode claims: %v", err)
	}

	enc := base64.RawURLEncoding

	return enc.EncodeToString([]byte(`{"alg":"none","typ":"JWT"}`)) + "." + enc.EncodeToString(payload) + "."
}

func caseAssertionAudTokenURL(t *testing.T, f Factory) {
	t.Helper()

	srv := newServer(t, f)
	c := registerKeyClient(t, srv, newECKey(t), jose.ES256, "")

	claims := c.claims(t, srv)
	wantAuthenticated(t, postToken(t, srv, withAssertion(codeForm(c.id), c.sign(t, claims)), nil))

	// The same audience as a one-element array.
	claims = c.claims(t, srv)
	claims[claimAudience] = []string{srv.URL + tokenPath}
	wantAuthenticated(t, postToken(t, srv, withAssertion(codeForm(c.id), c.sign(t, claims)), nil))
}

func caseAssertionAudIssuer(t *testing.T, f Factory) {
	t.Helper()

	srv := newServer(t, f)
	c := registerKeyClient(t, srv, newECKey(t), jose.ES256, "")

	claims := c.claims(t, srv)
	claims[claimAudience] = srv.URL
	wantAuthenticated(t, postToken(t, srv, withAssertion(codeForm(c.id), c.sign(t, claims)), nil))
}

func caseAssertionAudOther(t *testing.T, f Factory) {
	t.Helper()

	srv := newServer(t, f)
	c := registerKeyClient(t, srv, newECKey(t), jose.ES256, "")

	// Matching is exact: no trailing slash, no other path, no other host.
	for _, aud := range []string{
		"https://other.example.com/oauth/token",
		srv.URL + "/",
		srv.URL + tokenPath + "/",
		srv.URL + "/oauth/revoke",
	} {
		claims := c.claims(t, srv)
		claims[claimAudience] = aud
		wantInvalidClient(t, postToken(t, srv, withAssertion(codeForm(c.id), c.sign(t, claims)), nil), "aud")
	}
}

func caseAssertionOversized(t *testing.T, f Factory) {
	t.Helper()

	srv := newServer(t, f)
	c := registerKeyClient(t, srv, newECKey(t), jose.ES256, "")

	wantAuthenticated(t, postToken(t, srv,
		withAssertion(codeForm(c.id), c.sizedAssertion(t, srv, maxAssertionBytes)), nil))
	wantInvalidClient(t, postToken(t, srv,
		withAssertion(codeForm(c.id), c.sizedAssertion(t, srv, maxAssertionBytes+1)), nil), "too large")
}

func caseAssertionSubMismatch(t *testing.T, f Factory) {
	t.Helper()

	srv := newServer(t, f)
	c := registerKeyClient(t, srv, newECKey(t), jose.ES256, "")

	claims := c.claims(t, srv)
	claims[claimSubject] = "someone-else"
	wantInvalidClient(t, postToken(t, srv, withAssertion(codeForm(c.id), c.sign(t, claims)), nil), "sub")
}

// caseAssertionIATFuture is a client whose clock runs 5 s ahead: refused as
// a client error naming iat, never as a server error.
func caseAssertionIATFuture(t *testing.T, f Factory) {
	t.Helper()

	srv := newServer(t, f)
	c := registerKeyClient(t, srv, newECKey(t), jose.ES256, "")

	claims := c.claims(t, srv)
	claims[claimIssuedAt] = time.Now().Add(clockAhead).Unix()
	delete(claims, claimNotBefore)

	r := postToken(t, srv, withAssertion(codeForm(c.id), c.sign(t, claims)), nil)
	if r.status >= http.StatusInternalServerError {
		t.Fatalf("answer = %d %s, want a client error", r.status, r.raw)
	}

	wantInvalidClient(t, r, "iat")
}

func caseAssertionNBFFuture(t *testing.T, f Factory) {
	t.Helper()

	srv := newServer(t, f)
	c := registerKeyClient(t, srv, newECKey(t), jose.ES256, "")

	claims := c.claims(t, srv)
	claims[claimNotBefore] = time.Now().Add(clockAhead).Unix()
	wantInvalidClient(t, postToken(t, srv, withAssertion(codeForm(c.id), c.sign(t, claims)), nil), "nbf")
}

func caseAssertionLifetimeOverOneHour(t *testing.T, f Factory) {
	t.Helper()

	srv := newServer(t, f)
	c := registerKeyClient(t, srv, newECKey(t), jose.ES256, "")

	claims := c.claims(t, srv)
	claims[claimExpiry] = time.Now().Add(maxAssertionLifetime + time.Minute).Unix()
	wantInvalidClient(t, postToken(t, srv, withAssertion(codeForm(c.id), c.sign(t, claims)), nil), "exp")
}

func caseAssertionExpired(t *testing.T, f Factory) {
	t.Helper()

	srv := newServer(t, f)
	c := registerKeyClient(t, srv, newECKey(t), jose.ES256, "")

	claims := c.claims(t, srv)
	claims[claimIssuedAt] = time.Now().Add(-2 * assertionTTL).Unix()
	claims[claimNotBefore] = claims[claimIssuedAt]
	claims[claimExpiry] = time.Now().Add(-assertionTTL).Unix()
	wantInvalidClient(t, postToken(t, srv, withAssertion(codeForm(c.id), c.sign(t, claims)), nil), "exp")
}

func caseAssertionJTIReplay(t *testing.T, f Factory) {
	t.Helper()

	srv := newServer(t, f)
	c := registerKeyClient(t, srv, newECKey(t), jose.ES256, "")
	assertion := c.sign(t, c.claims(t, srv))

	wantAuthenticated(t, postToken(t, srv, withAssertion(codeForm(c.id), assertion), nil))
	wantInvalidClient(t, postToken(t, srv, withAssertion(codeForm(c.id), assertion), nil), "jti")
}

// caseAssertionJTIScopedPerClient checks that a jti is spent per client: two
// clients using the same value each succeed once.
func caseAssertionJTIScopedPerClient(t *testing.T, f Factory) {
	t.Helper()

	srv := newServer(t, f)
	a := registerKeyClient(t, srv, newECKey(t), jose.ES256, "")
	b := registerKeyClient(t, srv, newECKey(t), jose.ES256, "")
	jti := randomJTI(t)

	for _, c := range []keyClient{a, b} {
		claims := c.claims(t, srv)
		claims[claimTokenID] = jti
		wantAuthenticated(t, postToken(t, srv, withAssertion(codeForm(c.id), c.sign(t, claims)), nil))
	}

	claims := a.claims(t, srv)
	claims[claimTokenID] = jti
	wantInvalidClient(t, postToken(t, srv, withAssertion(codeForm(a.id), a.sign(t, claims)), nil), "jti")
}

func caseAssertionPublicClientSendingAssertion(t *testing.T, f Factory) {
	t.Helper()

	srv := newServer(t, f)
	id := registerPublicClient(t, srv)
	c := keyClient{id: id, key: newECKey(t), alg: jose.ES256}

	wantInvalidClient(t, postToken(t, srv, withAssertion(codeForm(id), c.sign(t, c.claims(t, srv))), nil), "")
}

// casePublicClientSendingSecret checks that no client authenticates with a
// secret, in the form or as a Basic password, while a public client naming
// itself without one reaches the grant.
func casePublicClientSendingSecret(t *testing.T, f Factory) {
	t.Helper()

	srv := newServer(t, f)
	id := registerPublicClient(t, srv)

	wantAuthenticated(t, postToken(t, srv, codeForm(id), nil))

	form := codeForm(id)
	form.Set(fieldClientSecret, "s3cret")
	wantInvalidClient(t, postToken(t, srv, form, nil), "secret")

	form = codeForm(id)
	form.Del(fieldClientID)
	wantInvalidClient(t, postToken(t, srv, form, &basicAuth{user: id, password: "s3cret"}), "secret")

	// Some HTTP stacks send Basic with an empty password for public clients.
	wantAuthenticated(t, postToken(t, srv, form, &basicAuth{user: id}))
}

// caseAssertionRequired checks that a private_key_jwt client cannot fall back
// to no authentication.
func caseAssertionRequired(t *testing.T, f Factory) {
	t.Helper()

	srv := newServer(t, f)
	c := registerKeyClient(t, srv, newECKey(t), jose.ES256, "")

	wantInvalidClient(t, postToken(t, srv, codeForm(c.id), nil), "client_assertion")
}

func caseAssertionHS256Refused(t *testing.T, f Factory) {
	t.Helper()

	srv := newServer(t, f)
	c := registerKeyClient(t, srv, newECKey(t), jose.ES256, "")
	secret := []byte(strings.Repeat("s", hmacTestKeyBytes))

	assertion := signWith(t, jose.SigningKey{Algorithm: jose.HS256, Key: secret}, c.claims(t, srv), 0)
	wantInvalidClient(t, postToken(t, srv, withAssertion(codeForm(c.id), assertion), nil), "algorithm")
}

func caseAssertionNoneAlgRefused(t *testing.T, f Factory) {
	t.Helper()

	srv := newServer(t, f)
	c := registerKeyClient(t, srv, newECKey(t), jose.ES256, "")

	assertion := unsignedAssertion(t, c.claims(t, srv))
	wantInvalidClient(t, postToken(t, srv, withAssertion(codeForm(c.id), assertion), nil), "")
}

func caseAssertionWrongKeyRefused(t *testing.T, f Factory) {
	t.Helper()

	srv := newServer(t, f)
	c := registerKeyClient(t, srv, newECKey(t), jose.ES256, "")
	impostor := keyClient{id: c.id, key: newECKey(t), alg: jose.ES256}

	wantInvalidClient(t, postToken(t, srv,
		withAssertion(codeForm(c.id), impostor.sign(t, impostor.claims(t, srv))), nil), "")
}

// caseAssertionHeaderAlgWhenNoneDeclared checks that a client without a
// declared signing algorithm may use any allowed one its key supports, and
// that a declared algorithm is enforced.
func caseAssertionHeaderAlgWhenNoneDeclared(t *testing.T, f Factory) {
	t.Helper()

	srv := newServer(t, f)

	for _, alg := range []jose.SignatureAlgorithm{jose.RS256, jose.PS256} {
		c := registerKeyClient(t, srv, rsaKey(t), alg, "")
		wantAuthenticated(t, postToken(t, srv, withAssertion(codeForm(c.id), c.sign(t, c.claims(t, srv))), nil))
	}

	declared := registerKeyClient(t, srv, rsaKey(t), jose.RS256, string(jose.PS256))
	wantInvalidClient(t, postToken(t, srv,
		withAssertion(codeForm(declared.id), declared.sign(t, declared.claims(t, srv))), nil), "")
}

// caseAssertionCIMDClientJWKSURI authenticates a CIMD client whose keys sit
// behind its document's jwks_uri.
func caseAssertionCIMDClientJWKSURI(t *testing.T, f Factory) {
	t.Helper()

	host := NewFakeClientHost(t)
	cfg := baseConfig()
	host.Trust(&cfg)
	srv := f(t, NewFakeUpstream("user-1"), cfg)

	key := newECKey(t)
	id := host.URL("/client.json")

	doc, err := json.Marshal(map[string]any{
		fieldClientID:     id,
		fieldClientName:   "Document App",
		fieldRedirectURIs: []string{dcrRedirect},
		fieldAuthMethod:   methodPrivateKeyJW,
		fieldJWKSURI:      host.URL("/jwks.json"),
	})
	if err != nil {
		t.Fatalf("encode document: %v", err)
	}

	keys, err := json.Marshal(keySet(t, key))
	if err != nil {
		t.Fatalf("encode key set: %v", err)
	}

	host.Set("/client.json", doc)
	host.Set("/jwks.json", keys)

	c := keyClient{id: id, key: key, alg: jose.ES256}
	wantAuthenticated(t, postToken(t, srv, withAssertion(codeForm(id), c.sign(t, c.claims(t, srv))), nil))
}
