package conformance

import (
	"crypto"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v3"
)

const (
	// fieldAuthMethods is the CIMD list of token endpoint auth methods.
	fieldAuthMethods = "token_endpoint_auth_methods_supported"
	// methodNone is the auth method of a public client.
	methodNone = "none"
	// documentStaleness is how long past its expiry a cached document still
	// answers while its host is down.
	documentStaleness = 7 * 24 * time.Hour
	// reasonInvalidMetadata, reasonInvalidKeys and reasonAuthMethod are
	// classes of a refused document the logs and metrics carry.
	reasonInvalidMetadata = "invalid_metadata"
	reasonInvalidKeys     = "invalid_keys"
	reasonAuthMethod      = "auth_method"
	// hintNeedsAssertion is part of the refusal of a private_key_jwt client
	// that sent no assertion: the client resolved, and with that method.
	hintNeedsAssertion = "client_assertion"
)

// documentEnv is a server that fetches client documents from host, on the
// offset clock, with recorders for logs and metrics.
type documentEnv struct {
	srv     *httptest.Server
	host    *ClientHost
	clock   *offsetClock
	logs    *LogRecorder
	metrics *MetricsRecorder
}

// newDocumentEnv builds the server; it trusts host and every host in more.
func newDocumentEnv(t *testing.T, f Factory, more ...*ClientHost) *documentEnv {
	t.Helper()

	env := &documentEnv{
		host: NewFakeClientHost(t), clock: &offsetClock{}, logs: NewLogRecorder(), metrics: NewMetricsRecorder(),
	}

	cfg := baseConfig()
	cfg.Now = env.clock.now
	cfg.Logger = env.logs.Logger()
	cfg.Metrics = env.metrics
	env.host.Trust(&cfg)

	for _, h := range more {
		h.Trust(&cfg)
	}

	env.srv = f(t, NewFakeUpstream("user-1"), cfg)

	return env
}

// publish serves doc at path on the env's host, with client_id and
// redirect_uris filled in unless doc sets them, and returns the client id.
func (env *documentEnv) publish(t *testing.T, path string, doc map[string]any) string {
	t.Helper()

	id := env.host.URL(path)
	full := map[string]any{fieldClientID: id, fieldRedirectURIs: []string{dcrRedirect}}
	maps.Copy(full, doc)
	env.host.Set(path, documentJSON(t, full))

	return id
}

// keyDocument is a private_key_jwt document whose inline key set holds key.
func keyDocument(t *testing.T, key crypto.Signer) map[string]any {
	t.Helper()

	return map[string]any{fieldAuthMethod: methodPrivateKeyJW, fieldJWKS: keySet(t, key)}
}

// token sends a code request for id, signed by key when it is not nil; the
// code is not issued, so a client that authenticates gets invalid_grant.
func (env *documentEnv) token(t *testing.T, id string, key *keyClient) tokenReply {
	t.Helper()

	form := codeForm(id)
	if key != nil {
		withAssertion(form, key.sign(t, key.claims(t, env.srv)))
	}

	return postToken(t, env.srv, form, nil)
}

// wantPublic asserts that id resolves as a public client: a request without
// an assertion authenticates, one with an assertion is refused.
func (env *documentEnv) wantPublic(t *testing.T, id string, key crypto.Signer) {
	t.Helper()

	wantAuthenticated(t, env.token(t, id, nil))
	wantInvalidClient(t, env.token(t, id, &keyClient{id: id, key: key, alg: jose.ES256}), "")
}

// wantKeyClient asserts that id resolves as a private_key_jwt client signing
// with key: a request without an assertion is refused as such, one with an
// assertion authenticates.
func (env *documentEnv) wantKeyClient(t *testing.T, id string, key *keyClient) {
	t.Helper()

	wantInvalidClient(t, env.token(t, id, nil), hintNeedsAssertion)
	wantAuthenticated(t, env.token(t, id, key))
}

// wantEitherClient asserts that id resolves as a client that may authenticate
// either way: without an assertion (public, PKCE only) or with one signed by
// key. An assertion signed by another key is still refused.
func (env *documentEnv) wantEitherClient(t *testing.T, id string, key *keyClient) {
	t.Helper()

	wantAuthenticated(t, env.token(t, id, nil))
	wantAuthenticated(t, env.token(t, id, key))
	wantInvalidClient(t, env.token(t, id, &keyClient{id: id, key: newECKey(t), alg: jose.ES256}), "")
}

// wantRefusedDocument asserts that the document of id is refused: the
// client cannot authenticate, and the refusal is counted under reason.
func (env *documentEnv) wantRefusedDocument(t *testing.T, id, reason string) {
	t.Helper()

	before := env.metrics.Count(MetricDocumentRefused, reason)

	r := env.token(t, id, nil)
	wantInvalidClient(t, r, "")

	if desc, _ := r.doc["error_description"].(string); strings.Contains(desc, hintNeedsAssertion) {
		t.Fatalf("refusal of %s = %q, want the client unknown, not a missing assertion", id, desc)
	}

	if n := env.metrics.Count(MetricDocumentRefused, reason) - before; n != 1 {
		t.Fatalf("refused documents counted %d times under %s, want 1", n, reason)
	}
}

func caseCIMDInlineJWKSAccepted(t *testing.T, f Factory) {
	t.Helper()

	env := newDocumentEnv(t, f)
	key := newECKey(t)
	id := env.publish(t, documentPath, keyDocument(t, key))

	env.wantKeyClient(t, id, &keyClient{id: id, key: key, alg: jose.ES256})

	if n := env.host.Hits(documentPath); n != 1 {
		t.Fatalf("document fetched %d times, want 1: it is cached", n)
	}
}

// caseCIMDJWKSURIOtherHostAccepted takes keys from a jwks_uri on another
// server and host name than the document's.
func caseCIMDJWKSURIOtherHostAccepted(t *testing.T, f Factory) {
	t.Helper()

	keys := NewFakeClientHost(t)
	env := newDocumentEnv(t, f, keys)
	key := newECKey(t)
	keys.Set("/jwks.json", documentJSON(t, keySet(t, key)))

	id := env.publish(t, documentPath, map[string]any{
		fieldAuthMethod: methodPrivateKeyJW,
		fieldJWKSURI:    keys.LocalhostURL("/jwks.json"),
	})

	env.wantKeyClient(t, id, &keyClient{id: id, key: key, alg: jose.ES256})
}

// caseCIMDNoneWithKeysAcceptedKeysDropped accepts a public document that
// declares keys anyway, and ignores the keys.
func caseCIMDNoneWithKeysAcceptedKeysDropped(t *testing.T, f Factory) {
	t.Helper()

	env := newDocumentEnv(t, f)
	key := newECKey(t)
	id := env.publish(t, documentPath, map[string]any{
		fieldAuthMethod: methodNone,
		fieldSigningAlg: string(jose.ES256),
		fieldJWKS:       keySet(t, key),
		fieldJWKSURI:    "https://keys.example.com/jwks.json",
	})

	env.wantPublic(t, id, key)
}

// caseCIMDAuthMethodFromSupportedList takes the singular method when the
// list names it too; otherwise the list decides, none before private_key_jwt.
// A singular private_key_jwt with none listed too is a client that may use either.
func caseCIMDAuthMethodFromSupportedList(t *testing.T, f Factory) {
	t.Helper()

	env := newDocumentEnv(t, f)
	key := newECKey(t)

	for i, tc := range []struct {
		singular string
		listed   []string
		public   bool
		either   bool
	}{
		{listed: []string{methodNone, methodPrivateKeyJW}, public: true},
		{listed: []string{methodPrivateKeyJW, methodNone}, public: true},
		{listed: []string{methodPrivateKeyJW}},
		{singular: methodPrivateKeyJW, listed: []string{methodNone, methodPrivateKeyJW}, either: true},
		{singular: methodPrivateKeyJW, listed: []string{methodNone}, public: true},
		{singular: methodNone, listed: []string{methodPrivateKeyJW}},
	} {
		doc := map[string]any{fieldAuthMethods: tc.listed, fieldJWKS: keySet(t, key)}
		if tc.singular != "" {
			doc[fieldAuthMethod] = tc.singular
		}

		id := env.publish(t, "/method-"+strconv.Itoa(i)+".json", doc)

		switch {
		case tc.public:
			env.wantPublic(t, id, key)
		case tc.either:
			env.wantEitherClient(t, id, &keyClient{id: id, key: key, alg: jose.ES256})
		default:
			env.wantKeyClient(t, id, &keyClient{id: id, key: key, alg: jose.ES256})
		}
	}
}

// caseCIMDSigningAlgOptional accepts a document without a signing algorithm:
// any allowed algorithm the key supports then works. A declared algorithm
// outside the allow-list refuses the document.
func caseCIMDSigningAlgOptional(t *testing.T, f Factory) {
	t.Helper()

	env := newDocumentEnv(t, f)
	key := rsaKey(t)
	id := env.publish(t, documentPath, keyDocument(t, key))

	for _, alg := range []jose.SignatureAlgorithm{jose.RS256, jose.PS256} {
		wantAuthenticated(t, env.token(t, id, &keyClient{id: id, key: key, alg: alg}))
	}

	hs := env.publish(t, "/hs256.json", map[string]any{
		fieldAuthMethod: methodPrivateKeyJW, fieldSigningAlg: string(jose.HS256), fieldJWKS: keySet(t, key),
	})
	env.wantRefusedDocument(t, hs, reasonAuthMethod)
}

// caseCIMDStaleOnOutageOnly serves a cached document past its expiry while
// its host fails (up to a week), and drops it at once on a final answer.
func caseCIMDStaleOnOutageOnly(t *testing.T, f Factory) {
	t.Helper()

	env := newDocumentEnv(t, f)
	id := env.publish(t, documentPath, nil)
	wantAuthenticated(t, env.token(t, id, nil))

	for _, status := range []int{http.StatusServiceUnavailable, http.StatusInternalServerError, http.StatusTooManyRequests} {
		env.host.SetStatus(documentPath, status)
		env.clock.advance(pastDocumentCache)
		wantAuthenticated(t, env.token(t, id, nil))
	}

	env.clock.advance(documentStaleness)
	wantInvalidClient(t, env.token(t, id, nil), "")

	for _, status := range []int{http.StatusNotFound, http.StatusGone, http.StatusBadRequest} {
		withdrawn := newDocumentEnv(t, f)
		wid := withdrawn.publish(t, documentPath, nil)
		wantAuthenticated(t, withdrawn.token(t, wid, nil))

		withdrawn.host.SetStatus(documentPath, status)
		withdrawn.clock.advance(pastDocumentCache)
		withdrawn.wantRefusedDocument(t, wid, "status_"+strconv.Itoa(status))

		// The cached copy is gone: past the minute the refusal is
		// remembered, an outage has nothing to fall back on.
		withdrawn.host.SetStatus(documentPath, http.StatusServiceUnavailable)
		withdrawn.clock.advance(refusalMemory)
		wantInvalidClient(t, withdrawn.token(t, wid, nil), "")

		withdrawn.publish(t, documentPath, nil)
		wantAuthenticated(t, withdrawn.token(t, wid, nil))
	}
}

// caseCIMDRefusalRemembered refuses a client document, then fixes it: for a
// minute every use answers the same refusal without fetching the document
// or counting the refusal again; past that minute the next use reads the
// fixed document. An outage is never remembered: each use fetches again.
func caseCIMDRefusalRemembered(t *testing.T, f Factory) {
	t.Helper()

	env := newDocumentEnv(t, f)
	id := env.publish(t, documentPath, map[string]any{fieldRedirectURIs: []string{}})
	env.wantRefusedDocument(t, id, reasonInvalidMetadata)

	hits := env.host.Hits(documentPath)

	env.publish(t, documentPath, nil)
	env.clock.advance(insideRefusalMemory)
	wantInvalidClient(t, env.token(t, id, nil), "")

	if n := env.host.Hits(documentPath) - hits; n != 0 {
		t.Fatalf("document fetched %d times within the minute, want 0", n)
	}

	if n := env.metrics.Count(MetricDocumentRefused, reasonInvalidMetadata); n != 1 {
		t.Fatalf("refused documents counted %d times, want 1", n)
	}

	env.clock.advance(pastRefusalMemory - insideRefusalMemory)
	wantAuthenticated(t, env.token(t, id, nil))

	outage := newDocumentEnv(t, f)
	oid := outage.host.URL(documentPath)
	outage.host.SetStatus(documentPath, http.StatusServiceUnavailable)

	for range 2 {
		wantInvalidClient(t, outage.token(t, oid, nil), "")
	}

	if n := outage.host.Hits(documentPath); n != 2 {
		t.Fatalf("document fetched %d times during the outage, want 2", n)
	}

	outage.publish(t, documentPath, nil)
	wantAuthenticated(t, outage.token(t, oid, nil))
}

// caseFetchLoopbackRefusedWithoutTestFlag refuses a client document on a
// loopback host, by IP literal or by name, without ever connecting to it,
// unless the test-only flag allows it.
func caseFetchLoopbackRefusedWithoutTestFlag(t *testing.T, f Factory) {
	t.Helper()

	host := NewFakeClientHost(t)
	cfg := baseConfig()
	host.Trust(&cfg)
	cfg.InsecureAllowLoopbackFetch = false
	srv := f(t, NewFakeUpstream("user-1"), cfg)

	for _, id := range []string{host.URL(documentPath), host.LocalhostURL(documentPath)} {
		host.Set(documentPath, documentJSON(t, map[string]any{fieldClientID: id, fieldRedirectURIs: []string{dcrRedirect}}))

		wantInvalidClient(t, postToken(t, srv, codeForm(id), nil), "")
		wantPage(t, NewBrowser(t, srv.URL).Get(srv.URL+authorizePath+"?"+authorizeParams(srv, id, dcrRedirect).Encode()),
			http.StatusBadRequest)
	}

	if n := host.Hits(documentPath); n != 0 {
		t.Fatalf("the loopback host saw %d requests, want 0", n)
	}
}

// caseLoggingRefusedDocumentNotLogged refuses the document of a signed-in
// client and uses it everywhere: no record above debug quotes the document,
// and one names the client and the error class.
func caseLoggingRefusedDocumentNotLogged(t *testing.T, f Factory) {
	t.Helper()

	// refusedMarker sits only in the refused document.
	const refusedMarker = "refused-document-marker-7f3a"

	env := newDocumentEnv(t, f)
	id := env.publish(t, documentPath, nil)
	c := tokenClient{srv: env.srv, id: id}
	pair := c.signIn(t)

	env.publish(t, documentPath, map[string]any{fieldClientName: refusedMarker, fieldRedirectURIs: []string{refusedMarker}})
	env.clock.advance(pastDocumentCache)

	if status, _ := callMCP(t, env.srv, pair.access); status < http.StatusInternalServerError {
		t.Fatalf("/mcp answered %d while the client's document is refused, want a server error", status)
	}

	wantServerError(t, c.refresh(t, pair.refresh))
	wantServerError(t, c.revoke(t, pair.access, hintAccessToken))
	wantPage(t, NewBrowser(t, env.srv.URL).Get(env.srv.URL+authorizePath+"?"+authorizeParams(env.srv, id, dcrRedirect).Encode()),
		http.StatusBadRequest)

	var summary, detail bool

	for _, r := range env.logs.Records() {
		if r.Level < slog.LevelInfo {
			detail = detail || r.Contains(refusedMarker)

			continue
		}

		if r.Contains(refusedMarker) {
			t.Errorf("record %q at %v quotes the refused document: %v", r.Message, r.Level, r.Attrs)
		}

		summary = summary || (r.Attrs[fieldClientID] == id && r.Attrs["reason"] == reasonInvalidMetadata)
	}

	if !summary {
		t.Errorf("no record at info or above names the client and the error class")
	}

	if !detail {
		t.Error("no debug record holds the refusal detail, so this case proves nothing")
	}
}
