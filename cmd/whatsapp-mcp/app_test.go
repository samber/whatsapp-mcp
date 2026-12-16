package main

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/prometheus/client_golang/prometheus"

	"github.com/samber/whatsapp-mcp/internal/config"
	"github.com/samber/whatsapp-mcp/internal/crypto"
	"github.com/samber/whatsapp-mcp/internal/mcpauth"
	"github.com/samber/whatsapp-mcp/internal/mcpauth/conformance"
	"github.com/samber/whatsapp-mcp/internal/obs"
	"github.com/samber/whatsapp-mcp/internal/store"
	"github.com/samber/whatsapp-mcp/internal/wa"
)

const (
	testKeys = "A:AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA="
	// newerKey is the key a rotation puts before testKeys' key.
	newerKey = "B:AQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQE="
	// testRateLimit is generous: no test here exercises the limits.
	testRateLimit = 1000
	// testClientRedirect is the redirect URI of the client the tests register.
	testClientRedirect = "https://client.example.com/callback"
	// fieldClientID and fieldRefreshToken name OAuth request and response fields.
	fieldClientID     = "client_id"
	fieldRefreshToken = "refresh_token"
	// tokenForm is the media type of token requests.
	tokenForm = "application/x-www-form-urlencoded"
	// stubCode is the authorization code the stub upstream hands the callback.
	stubCode = "stub-code"
)

// stubUpstream signs every browser in as the user testJID: Start redirects
// straight to the callback, as a pairing page would after the scan.
type stubUpstream struct {
	st *store.Store
	// callback is the absolute callback URL.
	callback string
	// deny makes the next Start report that the user refused.
	deny atomic.Bool
}

var _ mcpauth.Upstream = (*stubUpstream)(nil)

func (u *stubUpstream) Start(w http.ResponseWriter, r *http.Request, p *mcpauth.Pending) error {
	q := url.Values{"state": {p.ID}}
	if u.deny.CompareAndSwap(true, false) {
		q.Set("error", "access_denied")
	} else {
		q.Set("code", stubCode)
	}

	http.Redirect(w, r, u.callback+"?"+q.Encode(), http.StatusSeeOther)

	return nil
}

func (u *stubUpstream) Finish(_ http.ResponseWriter, r *http.Request, _ *mcpauth.Pending) (mcpauth.FinishResult, error) {
	user, err := u.st.UpsertUser(r.Context(), testJID)
	if err != nil {
		return mcpauth.FinishResult{}, err
	}

	return mcpauth.FinishResult{UserID: user.ID}, nil
}

// testApp is the server as serve wires it, with the pairing stubbed.
type testApp struct {
	srv *httptest.Server
	// upstream is the stub pairing; nil when the test built its own.
	upstream *stubUpstream
	st       *store.Store
	// app serves every path.
	app atomic.Pointer[http.Handler]
	// endStreams closes the built app's draining channel: it ends the
	// long-lived MCP streams.
	endStreams func()
}

// newTestApp builds the server serve builds, at a new httptest URL, with a
// stub pairing behind it. opts goes to mcpauth.New as given, apart from
// Issuer and Resource, which name the test server.
func newTestApp(t *testing.T, opts mcpauth.Config) *testApp {
	t.Helper()

	var stub *stubUpstream

	a := newTestAppWith(t, opts, func(st *store.Store, srvURL string) mcpauth.Upstream {
		stub = &stubUpstream{st: st, callback: srvURL + pairingCallbackPath}
		return stub
	})
	a.upstream = stub

	return a
}

// newTestAppWith is newTestApp with the upstream mkUpstream builds for the
// store and the server URL.
func newTestAppWith(t *testing.T, opts mcpauth.Config, mkUpstream func(st *store.Store, srvURL string) mcpauth.Upstream) *testApp {
	t.Helper()

	return newTestAppConfig(t, opts, mkUpstream, nil)
}

// newTestAppConfig is newTestAppWith with tune, when set, changing the
// configuration newApp gets.
func newTestAppConfig(t *testing.T, opts mcpauth.Config, mkUpstream func(st *store.Store, srvURL string) mcpauth.Upstream, tune func(*config.Config)) *testApp {
	t.Helper()

	a := &testApp{}
	a.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		(*a.app.Load()).ServeHTTP(w, r)
	}))
	t.Cleanup(a.srv.Close)

	a.st = openTestStore(t)

	opts.Issuer = a.srv.URL
	opts.Resource = a.srv.URL + "/mcp"
	opts.CallbackPath = pairingCallbackPath
	up := mkUpstream(a.st, a.srv.URL)

	base, err := url.Parse(a.srv.URL)
	if err != nil {
		t.Fatalf("parse server URL: %v", err)
	}

	site, err := url.Parse(testSiteURL)
	if err != nil {
		t.Fatalf("parse site URL: %v", err)
	}

	log := opts.Logger
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}

	draining, endStreams := newDraining()
	a.endStreams = endStreams

	cfg := config.Config{
		BaseURL: base, SiteURL: site,
		EnableDCR: opts.EnableDCR, RateLimitReads: testRateLimit, RateLimitWrites: testRateLimit,
		RateLimitGlobal: testRateLimit,
	}
	if tune != nil {
		tune(&cfg)
	}

	built, err := newApp(appDeps{
		cfg:       cfg,
		auth:      opts,
		st:        a.st,
		authStore: a.st.AuthStore(opts.Now),
		sessions:  pendingSessions{},
		upstream:  up,
		log:       log,
		metrics:   obs.NewMetrics(prometheus.NewRegistry()),
		draining:  draining,
	})
	if err != nil {
		t.Fatalf("newApp: %v", err)
	}

	a.app.Store(&built.handler)

	return a
}

func openTestStore(t *testing.T) *store.Store {
	t.Helper()

	kr, err := crypto.ParseKeyring(testKeys)
	if err != nil {
		t.Fatalf("ParseKeyring: %v", err)
	}

	st, err := store.Open(context.Background(), filepath.Join(t.TempDir(), "data", "db.sqlite"), kr)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}

	t.Cleanup(func() {
		if err := st.Close(); err != nil {
			t.Errorf("Close: %v", err)
		}
	})

	return st
}

// servedConfig is the configuration serve loads, for authConfig.
func servedConfig(t *testing.T) config.Config {
	t.Helper()

	site, err := url.Parse(testSiteURL)
	if err != nil {
		t.Fatalf("parse site URL: %v", err)
	}

	return config.Config{BaseURL: &url.URL{Scheme: "https", Host: "whatsapp-mcp.example.com", Path: "/"}, SiteURL: site, EnableDCR: true}
}

// servedAuthConfig is the authorization config serve builds.
func servedAuthConfig(t *testing.T, log *slog.Logger) mcpauth.Config {
	t.Helper()

	kr, err := crypto.ParseKeyring(testKeys)
	if err != nil {
		t.Fatalf("ParseKeyring: %v", err)
	}

	return authConfig(servedConfig(t), kr, log, obs.NewMetrics(prometheus.NewRegistry()))
}

// TestAuthConfig_SecretsFromKeyring: the authorization server signs with the
// HKDF secret of the active key and still verifies with the older keys', in
// keyring order, and gets whatsapp-mcp's scope, callback and refresh lifetime.
func TestAuthConfig_SecretsFromKeyring(t *testing.T) {
	t.Parallel()

	kr, err := crypto.ParseKeyring(newerKey + "," + testKeys)
	if err != nil {
		t.Fatalf("ParseKeyring: %v", err)
	}

	cfg := authConfig(servedConfig(t), kr, nil, obs.NewMetrics(prometheus.NewRegistry()))

	secret, rotated := kr.HMACSecrets("mcpauth-secret")
	if !slices.Equal(cfg.Secret, secret) || len(cfg.RotatedSecrets) != 1 || !slices.Equal(cfg.RotatedSecrets[0], rotated[0]) {
		t.Errorf("secrets = %x, %x; want the keyring's mcpauth-secret derivations", cfg.Secret, cfg.RotatedSecrets)
	}

	if cfg.CallbackPath != "/oauth/whatsapp/callback" || cfg.Scope != "whatsapp" || cfg.RefreshTTL != 180*24*time.Hour {
		t.Errorf("callback %q, scope %q, refresh %v; want /oauth/whatsapp/callback, whatsapp, 180 days",
			cfg.CallbackPath, cfg.Scope, cfg.RefreshTTL)
	}

	if cfg.Issuer != "https://whatsapp-mcp.example.com" || !cfg.EnableDCR {
		t.Errorf("issuer %q, DCR %v; want the base URL without its slash, DCR on", cfg.Issuer, cfg.EnableDCR)
	}

	if cfg.ScopeSentence != authScopeSentence || cfg.NextStep != authNextStep || cfg.Branding.SiteURL != testSiteURL {
		t.Errorf("consent lines %q, %q, site %q", cfg.ScopeSentence, cfg.NextStep, cfg.Branding.SiteURL)
	}
}

// connectClient runs an MCP client's whole sign-in against a and returns its
// access token: registration, consent, pairing, code exchange.
func connectClient(t *testing.T, a *testApp) string {
	t.Helper()

	clientID := registerClient(t, a.srv.URL)

	verifier := strings.Repeat("v", 43)
	sum := sha256.Sum256([]byte(verifier))
	b := conformance.NewBrowser(t, a.srv.URL)
	back := b.Follow(b.Consent(b.Get("/oauth/authorize?"+authorizeQuery(a, clientID, sum[:]).Encode()), conformance.ActionApprove))

	loc := back.Location()
	if loc == nil || !strings.HasPrefix(loc.String(), testClientRedirect) || loc.Query().Get("code") == "" {
		t.Fatalf("sign-in ended with %d %v, want a code for the client: %s", back.Status, loc, back.Body)
	}

	tok := send(t, http.MethodPost, a.srv.URL+"/oauth/token", tokenForm, url.Values{
		"grant_type": {"authorization_code"}, "code": {loc.Query().Get("code")}, "redirect_uri": {testClientRedirect},
		fieldClientID: {clientID}, "code_verifier": {verifier}, "resource": {a.srv.URL + "/mcp"},
	}.Encode(), http.StatusOK)

	access, ok := tok["access_token"].(string)
	if !ok || access == "" {
		t.Fatalf("token response without an access token: %v", tok)
	}

	if refresh, ok := tok[fieldRefreshToken].(string); !ok || refresh == "" {
		t.Fatalf("token response without a refresh token: %v", tok)
	}

	return access
}

// authorizeQuery is the client's authorization request with the PKCE
// challenge sum.
func authorizeQuery(a *testApp, clientID string, sum []byte) url.Values {
	return url.Values{
		"response_type": {"code"}, fieldClientID: {clientID}, "redirect_uri": {testClientRedirect},
		"state": {"client-state-1"}, "code_challenge": {base64.RawURLEncoding.EncodeToString(sum)},
		"code_challenge_method": {"S256"}, "resource": {a.srv.URL + "/mcp"},
	}
}

func registerClient(t *testing.T, base string) string {
	t.Helper()

	body, err := json.Marshal(map[string]any{
		"client_name": "Test client", "redirect_uris": []string{testClientRedirect}, "token_endpoint_auth_method": "none",
	})
	if err != nil {
		t.Fatalf("marshal registration: %v", err)
	}

	doc := send(t, http.MethodPost, base+"/oauth/register", "application/json", string(body), http.StatusCreated)

	id, ok := doc[fieldClientID].(string)
	if !ok || id == "" {
		t.Fatalf("registration without a client_id: %v", doc)
	}

	return id
}

func send(t *testing.T, method, target, contentType, body string, want int) map[string]any {
	t.Helper()

	req, err := http.NewRequestWithContext(t.Context(), method, target, strings.NewReader(body))
	if err != nil {
		t.Fatalf("request: %v", err)
	}

	req.Header.Set("Content-Type", contentType)

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, target, err)
	}

	defer func() { _ = resp.Body.Close() }()

	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read %s: %v", target, err)
	}

	if resp.StatusCode != want {
		t.Fatalf("%s %s = %d, want %d: %s", method, target, resp.StatusCode, want, raw)
	}

	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("decode %s: %v", target, err)
	}

	return doc
}

// bearer adds an access token to every request.
type bearer struct{ token string }

func (b bearer) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+b.token)

	return http.DefaultTransport.RoundTrip(r)
}

// openSession opens an MCP session on endpoint with token, as a client does.
func openSession(t *testing.T, endpoint, token string) (*mcp.ClientSession, error) {
	t.Helper()

	client := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "1"}, nil)

	cs, err := client.Connect(t.Context(), &mcp.StreamableClientTransport{
		Endpoint: endpoint, HTTPClient: &http.Client{Transport: bearer{token: token}},
		MaxRetries: -1, DisableStandaloneSSE: true,
	}, nil)
	if err != nil {
		return nil, fmt.Errorf("connect: %w", err)
	}

	t.Cleanup(func() { _ = cs.Close() })

	return cs, nil
}

// TestApp_SignInStoresUserAndOpensSession: the stub pairing's user is stored,
// and the access token the sign-in ends with opens an MCP session that lists
// the (still empty) catalog.
func TestApp_SignInStoresUserAndOpensSession(t *testing.T) {
	t.Parallel()

	a := newTestApp(t, servedAuthConfig(t, slog.New(slog.DiscardHandler)))
	token := connectClient(t, a)

	if _, err := a.st.UserByJIDOrID(context.Background(), testJID); err != nil {
		t.Fatalf("signed-in user not stored: %v", err)
	}

	cs, err := openSession(t, a.srv.URL+"/mcp", token)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := cs.ListTools(t.Context(), nil); err != nil {
		t.Errorf("ListTools: %v", err)
	}
}

// TestApp_PendingSessionsNeedPairing: until the session manager exists, every
// user is told to pair first.
func TestApp_PendingSessionsNeedPairing(t *testing.T) {
	t.Parallel()

	if _, err := (pendingSessions{}).Session(t.Context(), "user-1"); !errors.Is(err, wa.ErrNeedsPairing) {
		t.Errorf("Session err = %v, want wa.ErrNeedsPairing", err)
	}
}

// TestApp_MCPChallengeOnEveryMethod: an unauthenticated request to /mcp gets
// the RFC 9728 challenge whatever its method, so a client that opens with GET
// still discovers the authorization server.
func TestApp_MCPChallengeOnEveryMethod(t *testing.T) {
	t.Parallel()

	a := newTestApp(t, servedAuthConfig(t, nil))

	for _, method := range []string{http.MethodGet, http.MethodPost, http.MethodDelete} {
		req, err := http.NewRequestWithContext(t.Context(), method, a.srv.URL+"/mcp", nil)
		if err != nil {
			t.Fatalf("request: %v", err)
		}

		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("%s /mcp: %v", method, err)
		}

		_ = resp.Body.Close()

		if resp.StatusCode != http.StatusUnauthorized || !strings.Contains(resp.Header.Get("WWW-Authenticate"), "resource_metadata=") {
			t.Errorf("%s /mcp = %d %q, want 401 with resource_metadata", method, resp.StatusCode, resp.Header.Get("WWW-Authenticate"))
		}
	}
}

// TestApp_AccessDeniedShowsPage: a user who refuses the pairing gets the
// authorization server's "Access declined" page, and nothing is stored for
// them.
func TestApp_AccessDeniedShowsPage(t *testing.T) {
	t.Parallel()

	a := newTestApp(t, servedAuthConfig(t, nil))
	a.upstream.deny.Store(true)

	clientID := registerClient(t, a.srv.URL)
	sum := sha256.Sum256([]byte(strings.Repeat("v", 43)))
	b := conformance.NewBrowser(t, a.srv.URL)
	end := b.Follow(b.Consent(b.Get("/oauth/authorize?"+authorizeQuery(a, clientID, sum[:]).Encode()), conformance.ActionApprove))

	if end.Status != http.StatusForbidden || !strings.Contains(end.Body, "Access declined") {
		t.Fatalf("callback after access_denied = %d, want 403 with the Access declined page: %s", end.Status, end.Body)
	}

	if _, err := a.st.UserByJIDOrID(context.Background(), testJID); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("user lookup after a refusal: err = %v, want ErrNotFound", err)
	}
}

// pendingSessions is the tests' session provider: no user has a session, so
// every tool call is told to pair first. It implements wa.Provider.
type pendingSessions struct{}

var _ wa.Provider = pendingSessions{}

// Session implements wa.Provider.
func (pendingSessions) Session(context.Context, string) (wa.Session, error) {
	return nil, wa.ErrNeedsPairing
}

// TestAuthConfig_ScopeSentenceFollowsReadOnly: the consent page promises
// sending only when sending can happen.
func TestAuthConfig_ScopeSentenceFollowsReadOnly(t *testing.T) {
	t.Parallel()

	kr, err := crypto.ParseKeyring(testKeys)
	if err != nil {
		t.Fatal(err)
	}

	for readOnly, want := range map[bool]string{
		false: "read and send messages in your WhatsApp account through a linked device",
		true:  "read messages in your WhatsApp account through a linked device",
	} {
		cfg := servedConfig(t)
		cfg.ReadOnly = readOnly

		if got := authConfig(cfg, kr, nil, obs.NewMetrics(prometheus.NewRegistry())).ScopeSentence; got != want {
			t.Errorf("read-only %v: scope sentence %q, want %q", readOnly, got, want)
		}
	}
}

// TestAuthConfig_ScopeSentenceWithAllowlist: in read-only mode with an
// allowlist, every account sees the same consent sentence. It mentions
// sending as conditional, so an allowlisted account consents to it, and it
// never reveals whether this account is on the list.
func TestAuthConfig_ScopeSentenceWithAllowlist(t *testing.T) {
	t.Parallel()

	kr, err := crypto.ParseKeyring(testKeys)
	if err != nil {
		t.Fatal(err)
	}

	cfg := servedConfig(t)
	cfg.ReadOnly = true
	cfg.ReadOnlyAllowlist = []string{"+33612345678"}

	got := authConfig(cfg, kr, nil, obs.NewMetrics(prometheus.NewRegistry())).ScopeSentence
	want := "read messages in your WhatsApp account through a linked device, and send messages when this server enables sending for your account"

	if got != want {
		t.Fatalf("scope sentence %q, want %q", got, want)
	}

	if strings.Contains(got, "612345678") {
		t.Fatal("scope sentence names a number")
	}
}

// TestApp_ReadOnlyAllowlistUsesThePairedAccount: serve hands the read-only
// flag, the allowlist and the store's account lookup to the MCP endpoint, so
// the signed-in account sees send_messages only when its paired number is
// allowlisted, and never without an allowlist.
func TestApp_ReadOnlyAllowlistUsesThePairedAccount(t *testing.T) {
	t.Parallel()

	paired := "+" + strings.TrimSuffix(testJID, "@s.whatsapp.net")

	cases := []struct {
		name      string
		readOnly  bool
		allowlist []string
		want      bool
	}{
		{"not read-only", false, nil, true},
		{"read-only", true, nil, false},
		{"read-only allowlisted", true, []string{paired}, true},
		{"read-only other number", true, []string{"+4915112345678"}, false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			var stub *stubUpstream

			a := newTestAppConfig(t, servedAuthConfig(t, slog.New(slog.DiscardHandler)), func(st *store.Store, srvURL string) mcpauth.Upstream {
				stub = &stubUpstream{st: st, callback: srvURL + pairingCallbackPath}
				return stub
			}, func(c *config.Config) { c.ReadOnly, c.ReadOnlyAllowlist = tc.readOnly, tc.allowlist })
			a.upstream = stub

			cs, err := openSession(t, a.srv.URL+"/mcp", connectClient(t, a))
			if err != nil {
				t.Fatal(err)
			}

			res, err := cs.ListTools(t.Context(), nil)
			if err != nil {
				t.Fatalf("ListTools: %v", err)
			}

			got := slices.ContainsFunc(res.Tools, func(tool *mcp.Tool) bool { return tool.Name == "send_messages" })
			if got != tc.want || len(res.Tools) == 0 {
				t.Fatalf("send_messages listed = %v (of %d tools), want %v", got, len(res.Tools), tc.want)
			}
		})
	}
}

// TestSendSettings_FromConfig: serve hands the read-only flag, the allowlist
// and both global send quotas to the MCP endpoint, and refuses a malformed
// allowlist.
func TestSendSettings_FromConfig(t *testing.T) {
	t.Parallel()

	cfg := servedConfig(t)
	cfg.ReadOnly, cfg.ReadOnlyAllowlist = true, []string{"+33612345678"}
	cfg.GlobalSendPerHour, cfg.GlobalSendPerDay = 7, 9

	d, err := sendSettings(cfg)
	if err != nil {
		t.Fatalf("sendSettings: %v", err)
	}

	if !d.ReadOnly || d.ReadOnlyAllowlist.Len() != 1 || d.GlobalSendsPerHour != 7 || d.GlobalSendsPerDay != 9 {
		t.Fatalf("deps = read-only %v, allowlist %d, quotas %d/%d", d.ReadOnly, d.ReadOnlyAllowlist.Len(), d.GlobalSendsPerHour, d.GlobalSendsPerDay)
	}

	cfg.ReadOnlyAllowlist = []string{"not a number"}
	if _, err := sendSettings(cfg); err == nil {
		t.Fatal("malformed allowlist accepted")
	}
}
