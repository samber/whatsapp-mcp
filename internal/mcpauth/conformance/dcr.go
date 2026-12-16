package conformance

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-jose/go-jose/v3"
)

const (
	// registerPath is the Dynamic Client Registration endpoint.
	registerPath = "/oauth/register"
	// dcrRedirect is a redirect URI every registration case accepts.
	dcrRedirect = "https://client.example.com/callback"
	// dcrJWKSURI is a key set location registration accepts: it is never fetched there.
	dcrJWKSURI = "https://client.example.com/jwks.json"
	// errInvalidClientMetadata and errInvalidRedirectURI are the RFC 7591 codes.
	errInvalidClientMetadata = "invalid_client_metadata"
	errInvalidRedirectURI    = "invalid_redirect_uri"
	// Registration request fields and the auth method the cases name.
	fieldRedirectURIs  = "redirect_uris"
	fieldAuthMethod    = "token_endpoint_auth_method"
	methodPrivateKeyJW = "private_key_jwt"
	fieldJWKSURI       = "jwks_uri"
	fieldJWKS          = "jwks"
	fieldSigningAlg    = "token_endpoint_auth_signing_alg"
	// fieldKeys holds the keys of a JWK Set (RFC 7517 section 5).
	fieldKeys = "keys"
)

// reply is a registration answer whose body has been read and closed.
type reply struct {
	status int
	header http.Header
	doc    map[string]any
}

// register POSTs body as JSON to the registration endpoint of srv.
func register(t *testing.T, srv *httptest.Server, body map[string]any) reply {
	t.Helper()

	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatalf("encode registration: %v", err)
	}

	return registerRaw(t, srv, raw)
}

func registerRaw(t *testing.T, srv *httptest.Server, raw []byte) reply {
	t.Helper()

	ctx, cancel := context.WithTimeout(context.Background(), requestTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, srv.URL+registerPath, bytes.NewReader(raw))
	if err != nil {
		t.Fatalf("registration request: %v", err)
	}

	req.Header.Set("Content-Type", "application/json")

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST %s: %v", registerPath, err)
	}

	defer func() { _ = resp.Body.Close() }()

	out, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read registration answer: %v", err)
	}

	var doc map[string]any
	// A non-JSON answer leaves doc nil; callers assert on the status first.
	if err := json.Unmarshal(out, &doc); err != nil {
		doc = nil
	}

	return reply{status: resp.StatusCode, header: resp.Header, doc: doc}
}

// publicJWK returns the JWK of a fresh P-256 key, with the given use ("" omits it).
func publicJWK(t *testing.T, use string) map[string]any {
	t.Helper()

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}

	raw, err := json.Marshal(jose.JSONWebKey{Key: &key.PublicKey, Use: use})
	if err != nil {
		t.Fatalf("encode key: %v", err)
	}

	var jwk map[string]any
	if err := json.Unmarshal(raw, &jwk); err != nil {
		t.Fatalf("decode key: %v", err)
	}

	return jwk
}

func wantStatus(t *testing.T, r reply, want int) {
	t.Helper()

	if r.status != want {
		t.Fatalf("status = %d, want %d, body %v", r.status, want, r.doc)
	}
}

func wantError(t *testing.T, r reply, code string) {
	t.Helper()

	wantStatus(t, r, http.StatusBadRequest)

	if got := r.doc["error"]; got != code {
		t.Errorf("error = %v, want %s", got, code)
	}
}

func caseDCRPublicClient(t *testing.T, f Factory) {
	t.Helper()

	srv := newServer(t, f)
	r := register(t, srv, map[string]any{
		fieldRedirectURIs: []string{dcrRedirect},
		"client_name":     "Public App",
	})

	wantStatus(t, r, http.StatusCreated)

	if got := r.header.Get("Cache-Control"); got != "no-store" {
		t.Errorf("Cache-Control = %q, want no-store", got)
	}

	if id, _ := r.doc["client_id"].(string); id == "" || strings.HasPrefix(id, "https://") {
		t.Errorf("client_id = %v, want an opaque id", r.doc["client_id"])
	}

	if got := r.doc[fieldAuthMethod]; got != "none" {
		t.Errorf("token_endpoint_auth_method = %v, want none", got)
	}

	for _, key := range []string{"jwks", fieldJWKSURI, "client_secret"} {
		if _, ok := r.doc[key]; ok {
			t.Errorf("public client answer carries %s", key)
		}
	}
}

func caseDCRPrivateKeyJWTInlineJWKS(t *testing.T, f Factory) {
	t.Helper()

	srv := newServer(t, f)
	r := register(t, srv, map[string]any{
		fieldRedirectURIs: []string{dcrRedirect},
		fieldAuthMethod:   methodPrivateKeyJW,
		fieldJWKS: map[string]any{fieldKeys: []any{
			publicJWK(t, ""),    // no use: becomes sig
			publicJWK(t, "enc"), // not a signature key: dropped
		}},
	})

	wantStatus(t, r, http.StatusCreated)

	if got := r.doc[fieldAuthMethod]; got != methodPrivateKeyJW {
		t.Errorf("token_endpoint_auth_method = %v, want private_key_jwt", got)
	}

	jwks, _ := r.doc[fieldJWKS].(map[string]any)

	keys, _ := jwks[fieldKeys].([]any)
	if len(keys) != 1 {
		t.Fatalf("stored keys = %v, want exactly the one signature key", jwks)
	}

	if key, _ := keys[0].(map[string]any); key["use"] != "sig" {
		t.Errorf("key use = %v, want sig", key["use"])
	}

	if _, ok := r.doc[fieldJWKSURI]; ok {
		t.Error("inline key set answer carries jwks_uri")
	}
}

func caseDCRPrivateKeyJWTJWKSURI(t *testing.T, f Factory) {
	t.Helper()

	srv := newServer(t, f)
	r := register(t, srv, map[string]any{
		fieldRedirectURIs: []string{dcrRedirect},
		fieldAuthMethod:   methodPrivateKeyJW,
		fieldSigningAlg:   "ES256",
		fieldJWKSURI:      dcrJWKSURI,
		// jwks_uri wins over inline keys.
		fieldJWKS: map[string]any{fieldKeys: []any{publicJWK(t, "sig")}},
	})

	wantStatus(t, r, http.StatusCreated)

	if got := r.doc[fieldJWKSURI]; got != dcrJWKSURI {
		t.Errorf("jwks_uri = %v, want %s", got, dcrJWKSURI)
	}

	if _, ok := r.doc[fieldJWKS]; ok {
		t.Error("jwks_uri client answer carries inline jwks")
	}

	if got := r.doc[fieldSigningAlg]; got != "ES256" {
		t.Errorf("token_endpoint_auth_signing_alg = %v, want ES256", got)
	}

	// Without any key source the registration is refused.
	r = register(t, srv, map[string]any{
		fieldRedirectURIs: []string{dcrRedirect},
		fieldAuthMethod:   methodPrivateKeyJW,
	})
	wantError(t, r, errInvalidClientMetadata)
}

func caseDCRClientSecretRefused(t *testing.T, f Factory) {
	t.Helper()

	srv := newServer(t, f)

	for _, method := range []string{"client_secret_basic", "client_secret_post"} {
		r := register(t, srv, map[string]any{
			fieldRedirectURIs: []string{dcrRedirect},
			fieldAuthMethod:   method,
		})
		wantError(t, r, errInvalidClientMetadata)
	}
}

func caseDCRDisabled(t *testing.T, f Factory) {
	t.Helper()

	cfg := baseConfig()
	cfg.EnableDCR = false
	srv := f(t, NewFakeUpstream("user-1"), cfg)

	if _, ok := getJSON(t, srv.URL+"/.well-known/oauth-authorization-server")["registration_endpoint"]; ok {
		t.Error("metadata advertises registration_endpoint with DCR disabled")
	}

	r := register(t, srv, map[string]any{fieldRedirectURIs: []string{dcrRedirect}})
	wantStatus(t, r, http.StatusNotFound)
}

func caseDCRRedirectRules(t *testing.T, f Factory) {
	t.Helper()

	srv := newServer(t, f)

	accepted := []string{
		"https://client.example.com/callback",
		"http://127.0.0.1:8123/callback",
		"http://localhost/callback",
		"http://[::1]:9000/callback",
		"com.cursor.app://x",
		"cursor://anysphere.cursor-mcp/oauth/callback", // dotless scheme
		"com.example.app:/callback",
	}
	for _, uri := range accepted {
		r := register(t, srv, map[string]any{fieldRedirectURIs: []string{uri}})
		if r.status != http.StatusCreated {
			t.Errorf("redirect %q: status %d, want 201 (%v)", uri, r.status, r.doc)
		}
	}

	refused := []string{
		"http://client.example.com/callback", // http off loopback
		"http://127.0.0.1.example.com/cb",
		"https://bücher.example/callback", // non-ASCII host
		"https://client.example.com/cb#frag",
		"https://user:pass@client.example.com/cb",
		"javascript:alert(1)",
		"data:text/html,x",
		"file:///x",
		"vbscript:x",
		"blob:https://client.example.com/id",
		"about:blank",
		"JavaScript:alert(1)",
		"ms-msdt:/id",
		"search-ms://query",
		"1app://x",                 // not a valid RFC 3986 scheme
		"com.example.app:callback", // opaque, no host or path
		"/relative",
		"",
	}
	for _, uri := range refused {
		r := register(t, srv, map[string]any{fieldRedirectURIs: []string{uri}})
		if r.status != http.StatusBadRequest || r.doc["error"] != errInvalidRedirectURI {
			t.Errorf("redirect %q: status %d, body %v, want 400 %s", uri, r.status, r.doc, errInvalidRedirectURI)
		}
	}

	r := register(t, srv, map[string]any{fieldRedirectURIs: []string{}})
	wantError(t, r, errInvalidRedirectURI)
}

func caseDCRCursorRegistration(t *testing.T, f Factory) {
	t.Helper()

	srv := newServer(t, f)
	r := register(t, srv, map[string]any{
		fieldRedirectURIs: []string{
			"https://cursor.com/agents/mcp/oauth/callback",
			"http://localhost:8787/callback",
			"cursor://anysphere.cursor-mcp/oauth/callback",
		},
		"client_name": "Cursor",
	})
	wantStatus(t, r, http.StatusCreated)

	if uris, _ := r.doc[fieldRedirectURIs].([]any); len(uris) != 3 {
		t.Errorf("redirect_uris = %v, want all three", r.doc[fieldRedirectURIs])
	}
}
