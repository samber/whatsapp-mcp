package mcpauth_test

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v3"

	"github.com/samber/whatsapp-mcp/internal/mcpauth"
	"github.com/samber/whatsapp-mcp/internal/mcpauth/conformance"
)

const (
	// tokenPath is the token endpoint under test.
	tokenPath = "/oauth/token" //nolint:gosec // endpoint path, not a credential
	// jwtBearer is the RFC 7523 client_assertion_type.
	jwtBearer = "urn:ietf:params:oauth:client-assertion-type:jwt-bearer" //nolint:gosec // RFC 7523 URN, not a credential
	// keyClientID is the registered private_key_jwt client of authEnv.
	keyClientID = "registered-key-client"
	// authKeyID names the client's only key.
	authKeyID = "k1"
	// assertionLife is the lifetime of a valid test assertion.
	assertionLife = 5 * time.Minute
	// documentMarker is a string only a refused client document holds.
	documentMarker = "document-marker-7f3a"
	// weakRSABits is below the standard's RSA floor.
	weakRSABits = 1024
	// authScope is the product scope of authEnv.
	authScope = "contacts"
	// keyUseSig is the JWK use of a signature key.
	keyUseSig = "sig"
	// authRedirect is the redirect URI of authEnv's clients.
	authRedirect = "https://client.example.com/cb"
	// metric results the client authentication reports.
	resultOK        = "ok"
	resultLifetime  = "lifetime"
	resultBadAlg    = "bad_alg"
	resultJTIReused = "jti_reused"
	resultDowngrade = "downgrade"
	resultInvalid   = "invalid"
	// errCodeInvalidClient is the RFC 6749 error of a client that cannot authenticate.
	errCodeInvalidClient = "invalid_client"
)

// authEnv is a server on the real clock (fosite checks assertion times
// against it) with recorders for logs and metrics, and one registered
// private_key_jwt client.
type authEnv struct {
	srv     *httptest.Server
	db      *sql.DB
	store   *mcpauth.Store
	host    *conformance.ClientHost
	logs    *conformance.LogRecorder
	metrics *conformance.MetricsRecorder
	key     *ecdsa.PrivateKey
}

func newAuthEnv(t *testing.T) *authEnv {
	t.Helper()

	env := &authEnv{
		db:      openTestDB(t),
		host:    conformance.NewFakeClientHost(t),
		logs:    conformance.NewLogRecorder(),
		metrics: conformance.NewMetricsRecorder(),
		key:     ecKey(t),
	}
	env.store = mcpauth.OpenStore(env.db, nil)

	mux := http.NewServeMux()
	env.srv = httptest.NewServer(mux)
	t.Cleanup(env.srv.Close)

	cfg := mcpauth.Config{
		Issuer:     env.srv.URL,
		Resource:   env.srv.URL + "/mcp",
		Scope:      authScope,
		Secret:     []byte(strings.Repeat("k", mcpauth.MinSecretBytes)),
		RefreshTTL: flowRefreshTTL,
		Logger:     env.logs.Logger(),
		Metrics:    env.metrics,
		// CallbackPath is required; no case here reaches it.
		CallbackPath: conformance.CallbackPath,
	}
	env.host.Trust(&cfg)

	as, err := mcpauth.New(cfg, env.store, conformance.NewFakeUpstream("u"))
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	as.Mount(mux)

	env.saveKeyClient(t, keyClientID, &jose.JSONWebKeySet{Keys: []jose.JSONWebKey{
		{Key: &env.key.PublicKey, KeyID: authKeyID, Use: keyUseSig},
	}})

	return env
}

// saveKeyClient stores a registered private_key_jwt client with keys as its
// inline key set, as a registration (or an older row) would have left it.
func (env *authEnv) saveKeyClient(t *testing.T, id string, keys *jose.JSONWebKeySet) {
	t.Helper()

	if err := env.store.SaveClient(t.Context(), &mcpauth.Client{
		ID: id, Source: mcpauth.ClientSourceDCR, Name: "Key App",
		RedirectURIs: []string{authRedirect},
		AuthMethod:   mcpauth.AuthMethodPrivateKeyJWT, JWKS: keys,
	}); err != nil {
		t.Fatalf("SaveClient: %v", err)
	}
}

func ecKey(t *testing.T) *ecdsa.PrivateKey {
	t.Helper()

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}

	return key
}

// claimsFor returns valid assertion claims from clientID to env's token endpoint.
func (env *authEnv) claimsFor(t *testing.T, clientID string) map[string]any {
	t.Helper()

	jti := make([]byte, 16)
	if _, err := rand.Read(jti); err != nil {
		t.Fatalf("read random: %v", err)
	}

	now := time.Now()

	return map[string]any{
		"iss": clientID, "sub": clientID, "aud": env.srv.URL + tokenPath,
		"jti": hex.EncodeToString(jti), "iat": now.Unix(), "exp": now.Add(assertionLife).Unix(),
	}
}

// sign signs claims with key under authKeyID, the kid of env's client key.
func (env *authEnv) sign(t *testing.T, alg jose.SignatureAlgorithm, key any, claims map[string]any) string {
	t.Helper()

	return env.signWithKeyID(t, alg, key, authKeyID, claims)
}

// signWithKeyID signs claims with key, naming kid in the header.
func (env *authEnv) signWithKeyID(t *testing.T, alg jose.SignatureAlgorithm, key any, kid string, claims map[string]any) string {
	t.Helper()

	signer, err := jose.NewSigner(jose.SigningKey{Algorithm: alg, Key: jose.JSONWebKey{Key: key, KeyID: kid}},
		(&jose.SignerOptions{}).WithType("JWT"))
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

// tokenAnswer is a token endpoint reply.
type tokenAnswer struct {
	status int
	header http.Header
	doc    map[string]any
	raw    string
}

// post sends form to the token endpoint with the given content type.
func (env *authEnv) post(t *testing.T, contentType, body string) tokenAnswer {
	t.Helper()

	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, env.srv.URL+tokenPath, strings.NewReader(body))
	if err != nil {
		t.Fatalf("request: %v", err)
	}

	req.Header.Set("Content-Type", contentType)

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST: %v", err)
	}

	defer func() { _ = resp.Body.Close() }()

	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read: %v", err)
	}

	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		doc = nil
	}

	return tokenAnswer{status: resp.StatusCode, header: resp.Header, doc: doc, raw: string(raw)}
}

// token sends a code request for clientID, with assertion when not empty.
func (env *authEnv) token(t *testing.T, clientID, assertion string) tokenAnswer {
	t.Helper()

	form := url.Values{
		"grant_type": {"authorization_code"}, "code": {"not-issued"}, "client_id": {clientID},
		"redirect_uri": {authRedirect}, "code_verifier": {strings.Repeat("v", 43)},
	}
	if assertion != "" {
		form.Set("client_assertion_type", jwtBearer)
		form.Set("client_assertion", assertion)
	}

	return env.post(t, "application/x-www-form-urlencoded", form.Encode())
}

func (a tokenAnswer) wantError(t *testing.T, status int, code string) {
	t.Helper()

	if a.status != status || a.doc["error"] != code {
		t.Fatalf("answer = %d %s, want %d %s", a.status, a.raw, status, code)
	}
}

// noRecordAboveDebug fails when a log record above debug holds any of secrets.
func (env *authEnv) noRecordAboveDebug(t *testing.T, secrets ...string) {
	t.Helper()

	for _, rec := range env.logs.Records() {
		if rec.Level <= slog.LevelDebug {
			continue
		}

		for _, s := range secrets {
			if rec.Contains(s) {
				t.Errorf("%s record %q carries %q", rec.Level, rec.Message, s)
			}
		}
	}
}

func TestClientAuth_MetricsResults(t *testing.T) {
	t.Parallel()

	env := newAuthEnv(t)

	good := env.sign(t, jose.ES256, env.key, env.claimsFor(t, keyClientID))
	env.token(t, keyClientID, good).wantError(t, http.StatusBadRequest, "invalid_grant")
	env.token(t, keyClientID, good).wantError(t, http.StatusUnauthorized, "invalid_client")

	future := env.claimsFor(t, keyClientID)
	future["iat"] = time.Now().Add(5 * time.Second).Unix()
	env.token(t, keyClientID, env.sign(t, jose.ES256, env.key, future)).wantError(t, http.StatusUnauthorized, "invalid_client")

	hs := env.sign(t, jose.HS256, []byte(strings.Repeat("s", 32)), env.claimsFor(t, keyClientID))
	env.token(t, keyClientID, hs).wantError(t, http.StatusUnauthorized, "invalid_client")

	env.token(t, keyClientID, "").wantError(t, http.StatusUnauthorized, "invalid_client")

	env.token(t, "unknown-client", env.sign(t, jose.ES256, env.key, env.claimsFor(t, "unknown-client"))).
		wantError(t, http.StatusUnauthorized, "invalid_client")

	for result, want := range map[string]int{
		resultOK: 1, resultJTIReused: 1, resultLifetime: 1, resultBadAlg: 1, resultDowngrade: 1, resultInvalid: 1,
	} {
		if got := env.metrics.Count(conformance.MetricClientAuth, result); got != want {
			t.Errorf("client_auth{%s} = %d, want %d", result, got, want)
		}
	}
}

// TestClientAuth_RefusedDocumentNeverQuoted checks that a refused client
// document reaches neither the answer nor any log above debug.
func TestClientAuth_RefusedDocumentNeverQuoted(t *testing.T) {
	t.Parallel()

	env := newAuthEnv(t)
	id := env.host.URL("/client.json")

	doc, err := json.Marshal(map[string]any{
		fieldClientID:     "https://" + documentMarker + ".example.com/client.json",
		fieldRedirectURIs: []string{authRedirect},
		fieldAuthMethod:   mcpauth.AuthMethodPrivateKeyJWT,
		"jwks_uri":        env.host.URL("/jwks.json"),
	})
	if err != nil {
		t.Fatal(err)
	}

	env.host.Set("/client.json", doc)

	assertion := env.sign(t, jose.ES256, env.key, env.claimsFor(t, id))
	a := env.token(t, id, assertion)
	a.wantError(t, http.StatusUnauthorized, "invalid_client")

	if strings.Contains(a.raw, documentMarker) {
		t.Errorf("answer quotes the refused document: %s", a.raw)
	}

	env.noRecordAboveDebug(t, documentMarker, assertion)
}

// TestClientAuth_AssertionNeverLogged checks that neither an accepted nor a
// refused assertion appears in a log record above debug.
func TestClientAuth_AssertionNeverLogged(t *testing.T) {
	t.Parallel()

	env := newAuthEnv(t)

	good := env.sign(t, jose.ES256, env.key, env.claimsFor(t, keyClientID))
	env.token(t, keyClientID, good).wantError(t, http.StatusBadRequest, "invalid_grant")

	bad := env.claimsFor(t, keyClientID)
	bad["sub"] = "other"
	refused := env.sign(t, jose.ES256, env.key, bad)
	env.token(t, keyClientID, refused).wantError(t, http.StatusUnauthorized, "invalid_client")

	env.noRecordAboveDebug(t, good, refused)
}

// TestClientAuth_JTIStoreFailureIsServerError checks that a failing replay
// table answers server_error, never a client error that would read as a bad
// assertion, and is logged at error.
func TestClientAuth_JTIStoreFailureIsServerError(t *testing.T) {
	t.Parallel()

	env := newAuthEnv(t)

	if _, err := env.db.ExecContext(t.Context(), `DROP TABLE auth_assertion_jtis`); err != nil {
		t.Fatalf("drop table: %v", err)
	}

	env.token(t, keyClientID, env.sign(t, jose.ES256, env.key, env.claimsFor(t, keyClientID))).
		wantError(t, http.StatusInternalServerError, "server_error")

	logged := false

	for _, rec := range env.logs.Records() {
		logged = logged || rec.Level == slog.LevelError
	}

	if !logged {
		t.Error("jti store failure not logged at error")
	}
}

// lookupFailedMessage and storeFailureClass are the error-level record of a
// failed client lookup and the class it carries.
const (
	lookupFailedMessage = "mcpauth: client lookup failed"
	storeFailureClass   = "client_store"
)

// wantStoreFailureLogged checks that each failed lookup left one error-level
// record naming the store failure class, and that no record above debug
// carries secrets.
func (env *authEnv) wantStoreFailureLogged(t *testing.T, failures int, secrets ...string) {
	t.Helper()

	n := 0

	for _, rec := range env.logs.Records() {
		if rec.Level == slog.LevelError && rec.Message == lookupFailedMessage {
			n++

			if rec.Attrs["reason"] != storeFailureClass || rec.Attrs["op"] == "" {
				t.Errorf("lookup failure record attrs = %v, want reason %s and an op", rec.Attrs, storeFailureClass)
			}
		}
	}

	if n != failures {
		t.Errorf("error-level lookup failure records = %d, want %d", n, failures)
	}

	env.noRecordAboveDebug(t, secrets...)
}

// TestClientAuth_ClientStoreFailureIsServerError checks that a failing client
// store answers server_error and is logged at error by class, never as a
// refused client that would make an MCP client drop its registration, while
// an unknown client still answers invalid_client.
func TestClientAuth_ClientStoreFailureIsServerError(t *testing.T) {
	t.Parallel()

	t.Run("read", func(t *testing.T) {
		t.Parallel()

		env := newAuthEnv(t)
		env.token(t, "unknown-client", "").wantError(t, http.StatusUnauthorized, "invalid_client")

		if _, err := env.db.ExecContext(t.Context(), `DROP TABLE auth_clients`); err != nil {
			t.Fatalf("drop table: %v", err)
		}

		assertion := env.sign(t, jose.ES256, env.key, env.claimsFor(t, keyClientID))
		env.token(t, keyClientID, assertion).wantError(t, http.StatusInternalServerError, "server_error")
		env.token(t, env.host.URL("/client.json"), "").wantError(t, http.StatusInternalServerError, "server_error")
		env.wantStoreFailureLogged(t, 2, assertion)
	})

	t.Run("save", func(t *testing.T) {
		t.Parallel()

		env := newAuthEnv(t)
		id := env.host.URL("/client.json")

		doc, err := json.Marshal(map[string]any{
			fieldClientID:     id,
			"client_name":     "App " + documentMarker,
			fieldRedirectURIs: []string{authRedirect},
		})
		if err != nil {
			t.Fatal(err)
		}

		env.host.Set("/client.json", doc)

		if _, err := env.db.ExecContext(t.Context(), `CREATE TRIGGER refuse_client BEFORE INSERT ON auth_clients
			BEGIN SELECT RAISE(ABORT, 'injected store failure'); END`); err != nil {
			t.Fatalf("create trigger: %v", err)
		}

		env.token(t, id, "").wantError(t, http.StatusInternalServerError, "server_error")
		env.wantStoreFailureLogged(t, 1, documentMarker)
	})
}

// TestClientAuth_StoredKeysRechecked checks that a stored client whose inline
// keys break today's key rules cannot authenticate, whatever wrote the row.
func TestClientAuth_StoredKeysRechecked(t *testing.T) {
	t.Parallel()

	env := newAuthEnv(t)

	weak, err := rsa.GenerateKey(rand.Reader, weakRSABits) //nolint:gosec // G403: the test needs a key below the RSA floor to prove it is refused
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}

	env.saveKeyClient(t, "weak-key-client", &jose.JSONWebKeySet{Keys: []jose.JSONWebKey{
		{Key: &weak.PublicKey, KeyID: authKeyID, Use: keyUseSig},
	}})

	a := env.token(t, "weak-key-client", env.sign(t, jose.RS256, weak, env.claimsFor(t, "weak-key-client")))
	a.wantError(t, http.StatusUnauthorized, "invalid_client")
}

// TestClientAuth_StoredLongKeyIDRefused pins that the kid bound applies to
// stored rows too: a client registered before the bound with a longer kid is
// refused at authentication (401 invalid_client, counted invalid, a warning
// names it) and must register again. A kid at the bound authenticates.
func TestClientAuth_StoredLongKeyIDRefused(t *testing.T) {
	t.Parallel()

	const (
		atBound   = "kid-at-bound-client"
		overBound = "kid-over-bound-client"
	)

	env := newAuthEnv(t)
	kids := map[string]string{
		atBound:   strings.Repeat("k", maxKeyIDBytes),
		overBound: strings.Repeat("k", maxKeyIDBytes+1),
	}

	for id, kid := range kids {
		env.saveKeyClient(t, id, &jose.JSONWebKeySet{Keys: []jose.JSONWebKey{
			{Key: &env.key.PublicKey, KeyID: kid, Use: keyUseSig},
		}})
	}

	env.token(t, atBound, env.signWithKeyID(t, jose.ES256, env.key, kids[atBound], env.claimsFor(t, atBound))).
		wantError(t, http.StatusBadRequest, errCodeInvalidGrant)

	env.token(t, overBound, env.signWithKeyID(t, jose.ES256, env.key, kids[overBound], env.claimsFor(t, overBound))).
		wantError(t, http.StatusUnauthorized, errCodeInvalidClient)

	if got := env.metrics.Count(conformance.MetricClientAuth, resultInvalid); got != 1 {
		t.Errorf("client authentications counted invalid = %d, want 1", got)
	}

	wantRecord(t, env.logs, slog.LevelWarn, func(r conformance.LogRecord) bool {
		return strings.Contains(r.Message, "stored client authentication refused") && r.Attrs["client_id"] == overBound
	})
}

// TestToken_RequiresFormBody checks that a body that is not form-encoded is
// refused before any client lookup, with no-store caching.
func TestToken_RequiresFormBody(t *testing.T) {
	t.Parallel()

	env := newAuthEnv(t)

	a := env.post(t, "application/json", `{"grant_type":"authorization_code"}`)
	a.wantError(t, http.StatusBadRequest, "invalid_request")

	if got := a.header.Get("Cache-Control"); got != "no-store" {
		t.Errorf("Cache-Control = %q, want no-store", got)
	}

	if got := env.metrics.Count(conformance.MetricClientAuth, resultInvalid); got != 0 {
		t.Errorf("client_auth{invalid} = %d, want 0", got)
	}
}
