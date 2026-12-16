package mcpauth_test

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"io"
	"log/slog"
	"maps"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v3"

	"github.com/samber/whatsapp-mcp/internal/mcpauth"
	"github.com/samber/whatsapp-mcp/internal/mcpauth/conformance"
)

const (
	registerPath = "/oauth/register"
	dcrRedirect  = "https://client.example.com/callback"
	// dcrBurst is the registration burst: the first registrations beyond it are refused.
	dcrBurst = 20
	// Registration fields beside the ones clients_test.go names.
	fieldJWKSURI    = "jwks_uri"
	fieldSigningAlg = "token_endpoint_auth_signing_alg"
	fieldClientName = "client_name"
	fieldKeys       = "keys"
	// maxKeyIDBytes is the longest kid a key set may carry.
	maxKeyIDBytes = 256
	// oversizeKeyCount RSA-4096 keys serialize to about 11 KiB, past the
	// 8 KiB inline key set cap and within the 20 keys a set may hold.
	oversizeKeyCount = 15
	// rsaMaxBits is the largest RSA modulus a client key may have.
	rsaMaxBits = 4096
	// rsaPublicExponent is the exponent every real RSA key uses.
	rsaPublicExponent = 65537
)

// reply is a registration answer whose body has been read and closed.
type reply struct {
	status int
	header http.Header
	doc    map[string]any
}

// dcrEnv is a server with DCR on, plus the store and recorders behind it.
type dcrEnv struct {
	srv   *httptest.Server
	store *mcpauth.Store
	logs  *conformance.LogRecorder
	clock *clock
}

func newDCREnv(t *testing.T) *dcrEnv {
	t.Helper()

	env := &dcrEnv{
		logs:  conformance.NewLogRecorder(),
		clock: &clock{t: time.Unix(1_900_000_000, 0)},
	}
	env.store = mcpauth.OpenStore(openTestDB(t), env.clock.now)

	mux := http.NewServeMux()
	env.srv = httptest.NewServer(mux)
	t.Cleanup(env.srv.Close)

	as, err := mcpauth.New(mcpauth.Config{
		Issuer:     env.srv.URL,
		Scope:      "contacts",
		Secret:     []byte(strings.Repeat("k", mcpauth.MinSecretBytes)),
		RefreshTTL: flowRefreshTTL,
		EnableDCR:  true,
		Logger:     env.logs.Logger(),
		// CallbackPath is required; no case here reaches it.
		CallbackPath: conformance.CallbackPath,
		Now:          env.clock.now,
	}, env.store, conformance.NewFakeUpstream("u"))
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	as.Mount(mux)

	return env
}

// post sends raw to the registration endpoint.
func (e *dcrEnv) post(t *testing.T, raw []byte) reply {
	t.Helper()

	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, e.srv.URL+registerPath, bytes.NewReader(raw))
	if err != nil {
		t.Fatalf("request: %v", err)
	}

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST: %v", err)
	}

	defer func() { _ = resp.Body.Close() }()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read: %v", err)
	}

	var doc map[string]any
	// An unreadable answer leaves doc nil; callers check the status.
	if err := json.Unmarshal(body, &doc); err != nil {
		doc = nil
	}

	return reply{status: resp.StatusCode, header: resp.Header, doc: doc}
}

func (e *dcrEnv) register(t *testing.T, body map[string]any) reply {
	t.Helper()

	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatalf("encode: %v", err)
	}

	return e.post(t, raw)
}

func TestDCR_StoredClientIsNormalized(t *testing.T) {
	t.Parallel()

	env := newDCREnv(t)

	enc := ecJWK(t, elliptic.P256())
	enc["use"] = "enc"
	sig := ecJWK(t, elliptic.P256())

	r := env.register(t, map[string]any{
		fieldRedirectURIs: []string{dcrRedirect},
		fieldAuthMethod:   mcpauth.AuthMethodPrivateKeyJWT,
		fieldJWKS:         map[string]any{fieldKeys: []any{sig, enc}},
	})
	if r.status != http.StatusCreated {
		t.Fatalf("status = %d, body %v", r.status, r.doc)
	}

	c, err := env.store.ClientByID(context.Background(), clientID(t, r))
	if err != nil {
		t.Fatalf("ClientByID: %v", err)
	}

	keys := c.GetJSONWebKeys()
	if c.Source != mcpauth.ClientSourceDCR || c.GetTokenEndpointAuthMethod() != mcpauth.AuthMethodPrivateKeyJWT ||
		keys == nil || len(keys.Keys) != 1 || keys.Keys[0].Use != "sig" || c.JWKSURI != "" {
		t.Fatalf("stored client = %+v keys = %+v, want one sig key and no jwks_uri", c, keys)
	}
}

func TestDCR_JWKSURIWinsOverInlineKeys(t *testing.T) {
	t.Parallel()

	env := newDCREnv(t)

	r := env.register(t, map[string]any{
		fieldRedirectURIs: []string{dcrRedirect},
		fieldAuthMethod:   mcpauth.AuthMethodPrivateKeyJWT,
		fieldJWKSURI:      "https://client.example.com/jwks.json",
		fieldJWKS:         map[string]any{fieldKeys: []any{ecJWK(t, elliptic.P256())}},
	})
	if r.status != http.StatusCreated {
		t.Fatalf("status = %d, body %v", r.status, r.doc)
	}

	c, err := env.store.ClientByID(context.Background(), clientID(t, r))
	if err != nil {
		t.Fatalf("ClientByID: %v", err)
	}

	if c.GetJSONWebKeysURI() != "https://client.example.com/jwks.json" || c.GetJSONWebKeys() != nil {
		t.Fatalf("stored client = %+v, want the jwks_uri only", c)
	}
}

func TestDCR_NoneClientDropsKeys(t *testing.T) {
	t.Parallel()

	env := newDCREnv(t)

	r := env.register(t, map[string]any{
		fieldRedirectURIs: []string{dcrRedirect},
		fieldSigningAlg:   "ES256",
		fieldJWKSURI:      "https://client.example.com/jwks.json",
	})
	if r.status != http.StatusCreated {
		t.Fatalf("status = %d, body %v", r.status, r.doc)
	}

	for _, key := range []string{fieldJWKSURI, fieldJWKS, fieldSigningAlg} {
		if _, ok := r.doc[key]; ok {
			t.Errorf("none client answer carries %s", key)
		}
	}
}

func TestDCR_RefusedMetadata(t *testing.T) {
	t.Parallel()

	env := newDCREnv(t)

	privateKeyJWT := func(extra map[string]any) map[string]any {
		body := map[string]any{
			fieldRedirectURIs: []string{dcrRedirect},
			fieldAuthMethod:   mcpauth.AuthMethodPrivateKeyJWT,
		}
		maps.Copy(body, extra)

		return body
	}

	cases := map[string]map[string]any{
		"unknown auth method": {fieldRedirectURIs: []string{dcrRedirect}, fieldAuthMethod: "tls_client_auth"},
		"unsupported alg":     privateKeyJWT(map[string]any{fieldSigningAlg: "HS256", fieldJWKSURI: "https://c.example.com/k"}),
		"http jwks_uri":       privateKeyJWT(map[string]any{fieldJWKSURI: "http://c.example.com/k"}),
		"loopback jwks_uri":   privateKeyJWT(map[string]any{fieldJWKSURI: "https://127.0.0.1/k"}),
		"private jwks_uri":    privateKeyJWT(map[string]any{fieldJWKSURI: "https://10.0.0.1/k"}),
		"private key in jwks": privateKeyJWT(map[string]any{fieldJWKS: map[string]any{fieldKeys: []any{privateJWK(t)}}}),
		"empty jwks":          privateKeyJWT(map[string]any{fieldJWKS: map[string]any{fieldKeys: []any{}}}),
		"long kid":            privateKeyJWT(map[string]any{fieldJWKS: map[string]any{fieldKeys: []any{longKidJWK(t)}}}),
		"oversize jwks":       privateKeyJWT(map[string]any{fieldJWKS: map[string]any{fieldKeys: oversizeKeys(t)}}),
		"no keys":             privateKeyJWT(nil),
		"bad grant type":      {fieldRedirectURIs: []string{dcrRedirect}, "grant_types": []string{"client_credentials"}},
		"bad response type":   {fieldRedirectURIs: []string{dcrRedirect}, "response_types": []string{"token"}},
		"bad application":     {fieldRedirectURIs: []string{dcrRedirect}, "application_type": "server"},
		"long name":           {fieldRedirectURIs: []string{dcrRedirect}, fieldClientName: strings.Repeat("n", 101)},
	}

	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			r := env.register(t, body)
			if r.status != http.StatusBadRequest || r.doc["error"] != "invalid_client_metadata" {
				t.Fatalf("status %d, body %v, want 400 invalid_client_metadata", r.status, r.doc)
			}
		})
	}
}

func TestDCR_RedirectBounds(t *testing.T) {
	t.Parallel()

	env := newDCREnv(t)

	tooMany := make([]string, 11)
	for i := range tooMany {
		tooMany[i] = dcrRedirect
	}

	cases := map[string][]string{
		"too many":   tooMany,
		"too long":   {"https://client.example.com/" + strings.Repeat("a", 2<<10)},
		"bad scheme": {dcrRedirect, "javascript://client.example.com/cb"},
	}

	for name, uris := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			r := env.register(t, map[string]any{fieldRedirectURIs: uris})
			if r.status != http.StatusBadRequest || r.doc["error"] != "invalid_redirect_uri" {
				t.Fatalf("status %d, body %v, want 400 invalid_redirect_uri", r.status, r.doc)
			}
		})
	}
}

func TestDCR_BadBodies(t *testing.T) {
	t.Parallel()

	env := newDCREnv(t)

	// Valid JSON over the 64 KiB cap must hit the size branch, not the syntax one.
	for name, tc := range map[string]struct {
		raw  []byte
		desc string
	}{
		"not json":  {[]byte("<xml/>"), "request body is not a JSON object"},
		"too large": {[]byte(`{"` + fieldClientName + `":"` + strings.Repeat("a", 65<<10) + `"}`), "request body too large"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			r := env.post(t, tc.raw)
			if r.status != http.StatusBadRequest || r.doc["error"] != "invalid_client_metadata" ||
				r.doc["error_description"] != tc.desc {
				t.Fatalf("status %d, body %v, want 400 invalid_client_metadata %q", r.status, r.doc, tc.desc)
			}
		})
	}

	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, env.srv.URL+registerPath, nil)
	if err != nil {
		t.Fatalf("request: %v", err)
	}

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET: %v", err)
	}

	_ = resp.Body.Close()

	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("GET status = %d, want 405", resp.StatusCode)
	}
}

func TestDCR_BudgetSpentAnswers429(t *testing.T) {
	t.Parallel()

	env := newDCREnv(t)

	body := map[string]any{fieldRedirectURIs: []string{dcrRedirect}}

	for i := range dcrBurst {
		if r := env.register(t, body); r.status != http.StatusCreated {
			t.Fatalf("registration %d: status %d, body %v", i, r.status, r.doc)
		}
	}

	r := env.register(t, body)
	if r.status != http.StatusTooManyRequests || r.doc["error"] != "temporarily_unavailable" {
		t.Fatalf("status %d, body %v, want 429 temporarily_unavailable", r.status, r.doc)
	}

	if r.header.Get("Retry-After") == "" {
		t.Error("429 without Retry-After")
	}

	// A refused registration spends nothing: after the refill the next one passes.
	env.clock.advance(time.Second)

	if r := env.register(t, body); r.status != http.StatusCreated {
		t.Fatalf("after refill: status %d, body %v", r.status, r.doc)
	}
}

func TestDCR_RegisteredClientResolves(t *testing.T) {
	t.Parallel()

	env := newDCREnv(t)

	r := env.register(t, map[string]any{fieldRedirectURIs: []string{dcrRedirect}})
	if r.status != http.StatusCreated {
		t.Fatalf("status = %d, body %v", r.status, r.doc)
	}

	id := clientID(t, r)

	if r.doc[fieldClientName] != "client.example.com" {
		t.Errorf("client_name = %v, want the redirect host", r.doc[fieldClientName])
	}

	c, err := env.store.ClientByID(context.Background(), id)
	if err != nil || c.Name != "client.example.com" || !c.IsPublic() {
		t.Fatalf("stored = %+v, err %v, want a public client named after the redirect host", c, err)
	}
}

func TestDCR_LogsNoClientMetadata(t *testing.T) {
	t.Parallel()

	env := newDCREnv(t)

	const marker = "SECRET-MARKER-NAME"

	cases := []map[string]any{
		{fieldRedirectURIs: []string{dcrRedirect}, fieldClientName: marker},
		{fieldRedirectURIs: []string{"https://" + strings.ToLower(marker) + ".example.com/cb"}, fieldClientName: marker, "application_type": marker},
		{fieldRedirectURIs: []string{dcrRedirect}, fieldClientName: marker, fieldAuthMethod: "client_secret_basic"},
		{fieldRedirectURIs: []string{dcrRedirect}, fieldClientName: marker, fieldJWKS: marker},
	}
	for _, body := range cases {
		env.register(t, body)
	}

	env.post(t, []byte(marker))

	for _, rec := range env.logs.Records() {
		// Debug may carry detail; nothing above it may.
		if rec.Level <= slog.LevelDebug {
			continue
		}

		if rec.Contains(marker) || rec.Contains(strings.ToLower(marker)) {
			t.Errorf("log record %+v carries request metadata", rec)
		}
	}
}

// longKidJWK returns a public P-256 key whose kid is one byte too long.
func longKidJWK(t *testing.T) map[string]any {
	t.Helper()

	k := ecJWK(t, elliptic.P256())
	k["kid"] = strings.Repeat("k", maxKeyIDBytes+1)

	return k
}

// oversizeKeys returns signature keys whose set is larger than the inline
// key set cap. The RSA moduli verify nothing, which registration never
// checks, and avoid generating large keys.
func oversizeKeys(t *testing.T) []any {
	t.Helper()

	n := new(big.Int).Lsh(big.NewInt(1), rsaMaxBits-1)
	n.SetBit(n, 0, 1)

	keys := make([]any, 0, oversizeKeyCount)
	for range oversizeKeyCount {
		keys = append(keys, publicJWK(t, &rsa.PublicKey{N: n, E: rsaPublicExponent}))
	}

	return keys
}

// privateJWK returns the JWK of a fresh P-256 key including its private part.
func privateJWK(t *testing.T) map[string]any {
	t.Helper()

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate EC key: %v", err)
	}

	raw, err := json.Marshal(jose.JSONWebKey{Key: key})
	if err != nil {
		t.Fatalf("encode key: %v", err)
	}

	var jwk map[string]any
	if err := json.Unmarshal(raw, &jwk); err != nil {
		t.Fatalf("decode key: %v", err)
	}

	return jwk
}

// clientID returns the client_id of a registration answer.
func clientID(t *testing.T, r reply) string {
	t.Helper()

	id, ok := r.doc["client_id"].(string)
	if !ok || id == "" {
		t.Fatalf("answer %v has no client_id", r.doc)
	}

	return id
}
