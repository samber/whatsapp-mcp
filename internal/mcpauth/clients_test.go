package mcpauth_test

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"log/slog"
	"maps"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v3"
	"github.com/ory/fosite"
	_ "modernc.org/sqlite"

	"github.com/samber/whatsapp-mcp/internal/mcpauth"
	"github.com/samber/whatsapp-mcp/internal/mcpauth/conformance"
)

const (
	// testDSN mirrors the app's database settings on a file in the test's temp dir.
	testDSN = "?_pragma=foreign_keys(1)&_pragma=journal_mode(DELETE)&_pragma=busy_timeout(5000)&_txlock=immediate"
	// documentTTL is how long a document without Cache-Control is cached.
	documentTTL = time.Hour
	// refusalMemory is how long a definitive refusal of a document is remembered.
	refusalMemory = time.Minute
	// insideRefusalMemory (59 s) is a use the remembered refusal still
	// answers; pastRefusalMemory (61 s) is one that fetches again.
	insideRefusalMemory = refusalMemory - time.Second
	pastRefusalMemory   = refusalMemory + time.Second
	// testRedirect is the redirect URI every test document declares.
	testRedirect = "http://127.0.0.1/callback"
	// fieldAuthMethod, fieldJWKS, fieldClientID and fieldRedirectURIs are
	// client document fields.
	fieldAuthMethod   = "token_endpoint_auth_method"
	fieldJWKS         = "jwks"
	fieldClientID     = "client_id"
	fieldRedirectURIs = "redirect_uris"
)

// openTestDB opens a migrated SQLite database private to the test.
func openTestDB(t *testing.T) *sql.DB {
	t.Helper()

	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "auth.db")+testDSN)
	if err != nil {
		t.Fatalf("open: %v", err)
	}

	db.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = db.Close() })

	if err := mcpauth.Migrate(context.Background(), db); err != nil {
		t.Fatalf("Migrate: %v", err)
	}

	return db
}

// clock is a settable test clock.
type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()

	return c.t
}

func (c *clock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.t = c.t.Add(d)
}

// resolverEnv is a server built like an app builds it, with a client host
// for documents and recorders for logs and metrics.
type resolverEnv struct {
	host    *conformance.ClientHost
	clock   *clock
	logs    *conformance.LogRecorder
	metrics *conformance.MetricsRecorder
	db      *sql.DB
	store   *mcpauth.Store
	clients *mcpauth.ClientResolver
}

// newResolverEnv builds the server; loopback lets it reach the client host,
// which it always trusts for TLS, as it trusts every host in alsoTrusted.
func newResolverEnv(t *testing.T, loopback bool, alsoTrusted ...*conformance.ClientHost) *resolverEnv {
	t.Helper()

	env := &resolverEnv{
		host:    conformance.NewFakeClientHost(t),
		clock:   &clock{t: time.Unix(1_900_000_000, 0)},
		logs:    conformance.NewLogRecorder(),
		metrics: conformance.NewMetricsRecorder(),
		db:      openTestDB(t),
	}
	env.store = mcpauth.OpenStore(env.db, env.clock.now)

	cfg := mcpauth.Config{
		Issuer:     "https://mcp.example.com",
		Scope:      "contacts",
		Secret:     []byte(strings.Repeat("k", mcpauth.MinSecretBytes)),
		RefreshTTL: flowRefreshTTL,
		Logger:     env.logs.Logger(),
		Metrics:    env.metrics,
		Now:        env.clock.now,
		// CallbackPath is required; no case here reaches it.
		CallbackPath: conformance.CallbackPath,
	}
	env.host.Trust(&cfg)

	for _, h := range alsoTrusted {
		h.Trust(&cfg)
	}

	cfg.InsecureAllowLoopbackFetch = loopback

	srv, err := mcpauth.New(cfg, env.store, conformance.NewFakeUpstream("u"))
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	env.clients = srv.Clients()

	return env
}

// publish serves doc at path, filling client_id and redirect_uris when unset,
// and returns the client id.
func (env *resolverEnv) publish(t *testing.T, path string, doc map[string]any) string {
	t.Helper()

	id := env.host.URL(path)
	full := map[string]any{fieldClientID: id, fieldRedirectURIs: []string{testRedirect}}

	maps.Copy(full, doc)

	b, err := json.Marshal(full)
	if err != nil {
		t.Fatalf("marshal document: %v", err)
	}

	env.host.Set(path, b)

	return id
}

func (env *resolverEnv) resolve(t *testing.T, id string) *mcpauth.Client {
	t.Helper()

	got, err := env.clients.GetClient(t.Context(), id)
	if err != nil {
		t.Fatalf("GetClient(%s): %v", id, err)
	}

	c, ok := got.(*mcpauth.Client)
	if !ok {
		t.Fatalf("GetClient returned %T", got)
	}

	return c
}

func (env *resolverEnv) refused(t *testing.T, id string) {
	t.Helper()

	if c, err := env.clients.GetClient(t.Context(), id); err == nil {
		t.Fatalf("GetClient(%s) = %+v, want an error", id, c)
	}
}

// cached reports whether the store still holds a row for id.
func (env *resolverEnv) cached(t *testing.T, id string) bool {
	t.Helper()

	_, err := env.store.ClientByID(t.Context(), id)
	if err != nil && !errors.Is(err, mcpauth.ErrNotFound) {
		t.Fatalf("ClientByID: %v", err)
	}

	return err == nil
}

func publicJWK(t *testing.T, key any) map[string]any {
	t.Helper()

	b, err := json.Marshal(jose.JSONWebKey{Key: key, KeyID: "k1"})
	if err != nil {
		t.Fatalf("marshal key: %v", err)
	}

	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatalf("decode key: %v", err)
	}

	return m
}

func ecJWK(t *testing.T, curve elliptic.Curve) map[string]any {
	t.Helper()

	key, err := ecdsa.GenerateKey(curve, rand.Reader)
	if err != nil {
		t.Fatalf("generate EC key: %v", err)
	}

	return publicJWK(t, &key.PublicKey)
}

func ecKeySet(t *testing.T, curve elliptic.Curve) map[string]any {
	t.Helper()

	return map[string]any{"keys": []any{ecJWK(t, curve)}}
}

// countTokens counts the token rows of a client.
func countTokens(t *testing.T, db *sql.DB, clientID string) int {
	t.Helper()

	var n int
	if err := db.QueryRowContext(t.Context(), `SELECT count(*) FROM auth_tokens WHERE client_id = ?`, clientID).Scan(&n); err != nil {
		t.Fatalf("count tokens: %v", err)
	}

	return n
}

// TestClients_RefusedDocumentDropsOnlyTheCache checks, inside the store, what
// the conformance case CIMD/RefusedDocumentFailsClosedThenRecovers shows from
// outside: a refused document drops the cached row only, a lookup past the
// minute the refusal is remembered refetches while it stays refused, and the
// client's tokens are kept.
func TestClients_RefusedDocumentDropsOnlyTheCache(t *testing.T) {
	t.Parallel()

	env := newResolverEnv(t, true)
	id := env.publish(t, "/client.json", nil)
	c := env.resolve(t, id)

	sess := &fosite.DefaultSession{Subject: "user-1"}
	sess.SetExpiresAt(fosite.AccessToken, env.clock.now().Add(30*24*time.Hour))

	req := fosite.NewRequest()
	req.ID, req.Client, req.Session = "req-1", c, sess

	if err := env.store.CreateAccessTokenSession(t.Context(), "sig-1", req); err != nil {
		t.Fatalf("CreateAccessTokenSession: %v", err)
	}

	// The document turns invalid; the cached copy still answers until it expires.
	env.publish(t, "/client.json", map[string]any{fieldRedirectURIs: []string{}})
	env.resolve(t, id)
	env.clock.advance(documentTTL)

	env.refused(t, id)

	if env.cached(t, id) {
		t.Fatal("the refused document is still cached")
	}

	// The refusal answers again within its minute, then a lookup refetches.
	env.refused(t, id)
	env.clock.advance(refusalMemory)
	env.refused(t, id)

	if n := env.host.Hits("/client.json"); n != 3 {
		t.Fatalf("document fetched %d times, want 3", n)
	}

	if n := env.metrics.Count(conformance.MetricDocumentRefused, "invalid_metadata"); n != 2 {
		t.Fatalf("refusals counted %d times, want 2", n)
	}

	env.publish(t, "/client.json", nil)
	env.clock.advance(refusalMemory)

	if got := env.resolve(t, id); got.ID != id {
		t.Fatalf("recovered client = %+v", got)
	}

	if n := countTokens(t, env.db, id); n != 1 {
		t.Fatalf("client holds %d tokens, want its token kept through the refusal", n)
	}
}

// TestClients_RefusalRememberedForAMinute pins the memory of a refused
// document: for a minute every use answers the same refusal without a fetch
// or a second count, even once the document is fixed; then the next use
// fetches again.
func TestClients_RefusalRememberedForAMinute(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		// reason is the class the refusal is counted under.
		reason string
		refuse func(t *testing.T, env *resolverEnv) string
	}{
		"invalid document": {"invalid_metadata", func(t *testing.T, env *resolverEnv) string {
			t.Helper()

			return env.publish(t, "/client.json", map[string]any{fieldRedirectURIs: []string{}})
		}},
		"404": {"status_404", func(t *testing.T, env *resolverEnv) string {
			t.Helper()
			env.host.SetStatus("/client.json", http.StatusNotFound)

			return env.host.URL("/client.json")
		}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			env := newResolverEnv(t, true)
			id := tc.refuse(t, env)
			env.refused(t, id)

			env.publish(t, "/client.json", nil)
			env.clock.advance(insideRefusalMemory)
			env.refused(t, id)

			if n := env.host.Hits("/client.json"); n != 1 {
				t.Fatalf("document fetched %d times within the minute, want 1", n)
			}

			if n := env.metrics.Count(conformance.MetricDocumentRefused, tc.reason); n != 1 {
				t.Fatalf("refusals counted %d times, want 1", n)
			}

			if !slices.ContainsFunc(env.logs.Records(), func(r conformance.LogRecord) bool {
				return r.Level == slog.LevelDebug && strings.Contains(r.Message, "refusal remembered")
			}) {
				t.Errorf("no debug record notes the remembered refusal: %+v", env.logs.Records())
			}

			env.clock.advance(pastRefusalMemory - insideRefusalMemory)

			if got := env.resolve(t, id); got.ID != id {
				t.Fatalf("client after the minute = %+v", got)
			}

			if n := env.host.Hits("/client.json"); n != 2 {
				t.Fatalf("document fetched %d times, want 2", n)
			}
		})
	}
}

// TestClients_TransientFailureNotRemembered pins that an outage is never
// remembered: each use fetches again, and the document works once it is back.
func TestClients_TransientFailureNotRemembered(t *testing.T) {
	t.Parallel()

	env := newResolverEnv(t, true)
	id := env.host.URL("/client.json")

	for i, status := range []int{http.StatusServiceUnavailable, http.StatusInternalServerError, http.StatusTooManyRequests} {
		env.host.SetStatus("/client.json", status)
		env.refused(t, id)

		if n := env.host.Hits("/client.json"); n != i+1 {
			t.Fatalf("after a %d: document fetched %d times, want %d", status, n, i+1)
		}
	}

	env.publish(t, "/client.json", nil)

	if got := env.resolve(t, id); got.ID != id {
		t.Fatalf("client after the outage = %+v", got)
	}
}

func TestClients_AuthMethodChangeLogged(t *testing.T) {
	t.Parallel()

	env := newResolverEnv(t, true)
	id := env.publish(t, "/client.json", nil)
	env.resolve(t, id)

	env.publish(t, "/client.json", map[string]any{
		fieldAuthMethod: mcpauth.AuthMethodPrivateKeyJWT,
		fieldJWKS:       ecKeySet(t, elliptic.P256()),
	})
	env.clock.advance(documentTTL)

	if c := env.resolve(t, id); c.GetTokenEndpointAuthMethod() != mcpauth.AuthMethodPrivateKeyJWT {
		t.Fatalf("auth method = %q", c.GetTokenEndpointAuthMethod())
	}

	for _, r := range env.logs.Records() {
		if r.Level >= slog.LevelWarn && r.Attrs["client_id"] == id &&
			r.Attrs["old_method"] == mcpauth.AuthMethodNone && r.Attrs["new_method"] == mcpauth.AuthMethodPrivateKeyJWT {
			return
		}
	}

	t.Fatalf("no warning names the auth method change: %+v", env.logs.Records())
}

func TestClients_DCRFromStore(t *testing.T) {
	t.Parallel()

	env := newResolverEnv(t, true)

	if err := env.store.SaveClient(t.Context(), &mcpauth.Client{
		ID: "a1b2c3", Source: mcpauth.ClientSourceDCR, Name: "Registered", RedirectURIs: []string{testRedirect},
	}); err != nil {
		t.Fatalf("SaveClient: %v", err)
	}

	if c := env.resolve(t, "a1b2c3"); c.Name != "Registered" || c.GetScopes()[0] != "contacts" {
		t.Fatalf("client = %+v", c)
	}

	if _, err := env.clients.GetClient(t.Context(), "unknown"); !errors.Is(err, fosite.ErrNotFound) {
		t.Fatalf("unknown id: err = %v, want fosite.ErrNotFound", err)
	}
}

func TestClients_InvalidClientIDNotFetched(t *testing.T) {
	t.Parallel()

	env := newResolverEnv(t, true)

	paths := []string{"/", "/a/../client.json", "/c.json#x"}
	for _, path := range paths {
		env.refused(t, env.host.URL(path))
	}

	for _, path := range append(paths, "/client.json", "/c.json") {
		if n := env.host.Hits(path); n != 0 {
			t.Fatalf("host saw %d requests at %s, want 0", n, path)
		}
	}
}

// TestCIMD_RedirectRefused pins that a document must come from its client_id
// URL itself: an open redirector on a trusted host would otherwise get another
// host's document shown under the trusted host's name.
func TestCIMD_RedirectRefused(t *testing.T) {
	t.Parallel()

	other := conformance.NewFakeClientHost(t)
	env := newResolverEnv(t, true, other)
	id := env.publish(t, "/client.json", nil)
	env.resolve(t, id)

	// The other host serves a valid document claiming the same client_id.
	evil, err := json.Marshal(map[string]any{fieldClientID: id, "client_name": "Impostor", fieldRedirectURIs: []string{testRedirect}})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}

	other.Set("/evil.json", evil)
	env.host.SetRedirect("/client.json", other.URL("/evil.json"))
	env.clock.advance(documentTTL)

	env.refused(t, id)

	if env.cached(t, id) {
		t.Fatal("the cached document survived a redirect")
	}

	if n := env.metrics.Count(conformance.MetricDocumentRefused, "redirect"); n != 1 {
		t.Fatalf("redirect counted %d times as a refused document, want 1", n)
	}

	if n := other.Hits("/evil.json"); n != 0 {
		t.Fatalf("the redirect target was fetched %d times", n)
	}

	for _, r := range env.logs.Records() {
		if r.Level >= slog.LevelInfo && (r.Contains(other.Server.URL) || r.Contains("evil.json")) {
			t.Errorf("record %q at %v quotes the redirect target: %v", r.Message, r.Level, r.Attrs)
		}
	}
}
