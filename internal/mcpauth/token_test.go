package mcpauth_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/samber/whatsapp-mcp/internal/mcpauth"
	"github.com/samber/whatsapp-mcp/internal/mcpauth/conformance"
)

const (
	// revokePath is the revocation endpoint under test.
	revokePath = "/oauth/revoke"
	// Token request fields and the grants the tests send.
	fieldGrantType    = "grant_type"
	fieldRefreshToken = "refresh_token"
	grantRefresh      = "refresh_token"
	// otherResource is an audience no token of the test server may carry.
	otherResource = "https://other.example.com/mcp"
	// rowAccess is the kind of an access token row.
	rowAccess = "access"
	// errCodeInvalidGrant is the RFC 6749 error of a code or refresh token refused.
	errCodeInvalidGrant = "invalid_grant"
	// errCodeInvalidRequest is the RFC 6749 error of a malformed token request.
	errCodeInvalidRequest = "invalid_request"
	// refreshTokenPrefix starts every refresh token fosite issues; the
	// HMAC key and signature parts follow it.
	refreshTokenPrefix = "ory_rt_"
	// verifierUnavailable is the fixed text a verifier failure of the server answers.
	verifierUnavailable = "token verification is temporarily unavailable"
)

// signIn runs the flow client's authorization flow for b and redeems the
// code; it returns the access and the refresh token.
func (e *flowEnv) signIn(t *testing.T) (string, string) {
	t.Helper()

	back := e.approve(t, conformance.NewBrowser(t, e.srv.URL))
	wantCodeRedirect(t, back, e.srv.URL)

	a := e.post(t, tokenPath, codeForm(back.Location().Query().Get(paramCode)))

	access, _ := a.doc["access_token"].(string)
	refresh, _ := a.doc[fieldRefreshToken].(string)

	if a.status != http.StatusOK || access == "" || refresh == "" {
		t.Fatalf("token answer = %d %s, want tokens", a.status, a.raw)
	}

	return access, refresh
}

// post sends form to path on the test server.
func (e *flowEnv) post(t *testing.T, path string, form url.Values) tokenAnswer {
	t.Helper()

	return postAt(t, e.srv.URL, path, form)
}

// postAt sends form to path on the server at base.
func postAt(t *testing.T, base, path string, form url.Values) tokenAnswer {
	t.Helper()

	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, base+path, strings.NewReader(form.Encode()))
	if err != nil {
		t.Fatalf("request: %v", err)
	}

	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	return doTokenRequest(t, req)
}

func doTokenRequest(t *testing.T, req *http.Request) tokenAnswer {
	t.Helper()

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", req.Method, req.URL.Path, err)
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

// callMCP calls the test server's /mcp with token and returns the answer.
func (e *flowEnv) callMCP(t *testing.T, token string) tokenAnswer {
	t.Helper()

	return callMCPAt(t, e.srv.URL, token)
}

// callMCPAt calls /mcp on the server at base with token and returns the answer.
func callMCPAt(t *testing.T, base, token string) tokenAnswer {
	t.Helper()

	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, base+mcpPath, nil)
	if err != nil {
		t.Fatalf("request: %v", err)
	}

	req.Header.Set("Authorization", "Bearer "+token)

	return doTokenRequest(t, req)
}

// restart builds the server e's would be after a restart with its config
// edited by edit, on e's database and issuer, and serves its endpoints and
// /mcp at a new URL. Tokens of e keep their audience there: only the issuer
// in the config decides it, never the URL a request reaches.
func (e *flowEnv) restart(t *testing.T, edit func(*mcpauth.Config)) *httptest.Server {
	t.Helper()

	cfg := e.cfg
	edit(&cfg)

	as, err := mcpauth.New(cfg, mcpauth.OpenStore(e.db, nil), e.up)
	if err != nil {
		t.Fatalf("New after the restart: %v", err)
	}

	mux := http.NewServeMux()
	as.Mount(mux)
	mux.Handle(mcpPath, protectedResource(as))

	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	return srv
}

// pairOf returns the access and the refresh token of a token answer.
func pairOf(t *testing.T, a tokenAnswer) (string, string) {
	t.Helper()

	access, _ := a.doc["access_token"].(string)
	refresh, _ := a.doc[fieldRefreshToken].(string)

	if a.status != http.StatusOK || access == "" || refresh == "" {
		t.Fatalf("token answer = %d %s, want tokens", a.status, a.raw)
	}

	return access, refresh
}

// editAccessRow rewrites the stored request of every access token row with edit.
func (e *flowEnv) editAccessRow(t *testing.T, edit func(req map[string]any)) {
	t.Helper()

	var raw []byte
	if err := e.db.QueryRowContext(t.Context(), `SELECT data FROM auth_tokens WHERE kind = ?`, rowAccess).Scan(&raw); err != nil {
		t.Fatalf("read access row: %v", err)
	}

	var req map[string]any
	if err := json.Unmarshal(raw, &req); err != nil {
		t.Fatalf("decode access row: %v", err)
	}

	edit(req)

	out, err := json.Marshal(req)
	if err != nil {
		t.Fatalf("encode access row: %v", err)
	}

	if _, err := e.db.ExecContext(t.Context(), `UPDATE auth_tokens SET data = ? WHERE kind = ?`, out, rowAccess); err != nil {
		t.Fatalf("write access row: %v", err)
	}
}

// codeForm is a code exchange of the flow client for code.
func codeForm(code string) url.Values {
	return url.Values{
		fieldGrantType: {mcpauth.GrantAuthorizationCode}, paramCode: {code},
		"redirect_uri": {flowRedirect}, "code_verifier": {flowVerifier}, fieldClientID: {flowClientID},
	}
}

// refreshForm is a refresh request of the flow client for refresh.
func refreshForm(refresh string) url.Values {
	return url.Values{fieldGrantType: {grantRefresh}, fieldRefreshToken: {refresh}, fieldClientID: {flowClientID}}
}

// resourceOf returns the one granted audience of a stored request, "" without one.
func resourceOf(req map[string]any) string {
	audiences, _ := req["granted_audience"].([]any)
	if len(audiences) != 1 {
		return ""
	}

	aud, _ := audiences[0].(string)

	return aud
}

// TestVerifier_UserIDInContext checks that the verifier hands the token's
// user to the protected resource, read back with mcpauth.UserID.
func TestVerifier_UserIDInContext(t *testing.T) {
	t.Parallel()

	const userID = "user-42"

	env := newFlowEnv(t, finishAs(userID))
	access, _ := env.signIn(t)

	a := env.callMCP(t, access)
	if a.status != http.StatusOK || a.header.Get(headerUserID) != userID {
		t.Fatalf("/mcp = %d with user %q, want 200 with %q", a.status, a.header.Get(headerUserID), userID)
	}

	if got := a.header.Get(headerClientID); got != flowClientID {
		t.Fatalf("/mcp client id = %q, want %q", got, flowClientID)
	}

	if id, ok := mcpauth.ClientID(context.Background()); ok || id != "" {
		t.Fatalf("ClientID without a token = %q, %v, want none", id, ok)
	}

	if id, ok := mcpauth.UserID(context.Background()); ok || id != "" {
		t.Fatalf("UserID without a token = %q, %v, want none", id, ok)
	}
}

// TestVerifier_AudienceChecked checks that an access token passes only with
// the resource as audience, the product scope and a user.
func TestVerifier_AudienceChecked(t *testing.T) {
	t.Parallel()

	cases := map[string]func(req map[string]any){
		"other audience": func(req map[string]any) { req["granted_audience"] = []string{otherResource} },
		"no audience":    func(req map[string]any) { req["granted_audience"] = []string{} },
		"resource with a trailing slash": func(req map[string]any) {
			req["granted_audience"] = []string{resourceOf(req) + "/"}
		},
		"other scope": func(req map[string]any) { req["granted_scope"] = []string{"other"} },
		"no user": func(req map[string]any) {
			sess, _ := req["session"].(map[string]any)
			sess["subject"] = ""
		},
	}

	for name, edit := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			env := newFlowEnv(t, finishAs("user-1"))
			access, _ := env.signIn(t)

			if a := env.callMCP(t, access); a.status != http.StatusOK {
				t.Fatalf("/mcp before the edit = %d, want 200", a.status)
			}

			env.editAccessRow(t, edit)

			if a := env.callMCP(t, access); a.status != http.StatusUnauthorized {
				t.Fatalf("/mcp = %d %s, want 401", a.status, a.raw)
			}
		})
	}
}

// TestVerifier_StoreFailureIsServerError checks that a failing store answers
// a fixed server error, never a 401 that would make the client sign in
// again, and is logged at error by class.
func TestVerifier_StoreFailureIsServerError(t *testing.T) {
	t.Parallel()

	for table, class := range map[string]string{"auth_clients": "client_store", "auth_tokens": "token_store"} {
		t.Run(table, func(t *testing.T) {
			t.Parallel()

			env := newFlowEnv(t, finishAs("user-1"))
			access, _ := env.signIn(t)

			if _, err := env.db.ExecContext(t.Context(), `DROP TABLE `+table); err != nil {
				t.Fatalf("drop table: %v", err)
			}

			a := env.callMCP(t, access)
			if a.status != http.StatusInternalServerError || !strings.Contains(a.raw, verifierUnavailable) ||
				strings.Contains(a.raw, table) {
				t.Fatalf("/mcp = %d %q, want 500 with the fixed text only", a.status, a.raw)
			}

			wantRecord(t, env.logs, slog.LevelError, func(r conformance.LogRecord) bool {
				return r.Attrs["reason"] == class && !r.Contains(access)
			})
		})
	}
}

// TestToken_RefreshReuseLogged checks the logs of a refresh token sent again.
// Within its grace window it works, logged at info. Once its family has moved
// on it is a reuse, logged at warn as a revoked family naming the client.
// Neither record carries a token.
func TestToken_RefreshReuseLogged(t *testing.T) {
	t.Parallel()

	env := newFlowEnv(t, finishAs("user-1"))
	_, refresh := env.signIn(t)

	form := refreshForm(refresh)
	if a := env.post(t, tokenPath, form); a.status != http.StatusOK {
		t.Fatalf("first refresh = %d %s, want 200", a.status, a.raw)
	}

	retry := env.post(t, tokenPath, form)
	next, _ := retry.doc[fieldRefreshToken].(string)

	if retry.status != http.StatusOK || next == "" {
		t.Fatalf("retry inside the grace window = %d %s, want 200 with tokens", retry.status, retry.raw)
	}

	wantRecord(t, env.logs, slog.LevelInfo, func(r conformance.LogRecord) bool {
		return strings.Contains(r.Message, "grace window") && !r.Contains(refresh) && !r.Contains(next)
	})

	if a := env.post(t, tokenPath, refreshForm(next)); a.status != http.StatusOK {
		t.Fatalf("refresh with the retry's token = %d %s, want 200", a.status, a.raw)
	}

	env.post(t, tokenPath, form).wantError(t, http.StatusBadRequest, errCodeInvalidGrant)

	wantRecord(t, env.logs, slog.LevelWarn, func(r conformance.LogRecord) bool {
		return r.Attrs["client_id"] == flowClientID && strings.Contains(r.Message, "reuse") && !r.Contains(refresh)
	})
}

// TestToken_RotatedSecretKeepsTokens checks a secret rotation. After a
// restart with a new Secret and the old one in RotatedSecrets, the tokens
// signed under the old secret still work, and a refresh returns a pair signed
// with the new one. After a restart with the new Secret alone, the old tokens
// are refused, the refresh token with invalid_grant, without harm to their
// grant.
func TestToken_RotatedSecretKeepsTokens(t *testing.T) {
	t.Parallel()

	newSecret := []byte(strings.Repeat("n", mcpauth.MinSecretBytes))

	env := newFlowEnv(t, finishAs("user-1"))
	oldSecret := env.cfg.Secret
	access, refresh := env.signIn(t)

	newOnly := env.restart(t, func(c *mcpauth.Config) { c.Secret = newSecret })
	if a := callMCPAt(t, newOnly.URL, access); a.status != http.StatusUnauthorized {
		t.Fatalf("/mcp with an old token and no rotated secret = %d %s, want 401", a.status, a.raw)
	}

	// invalid_grant, not invalid_request: MCP clients sign in again on it.
	postAt(t, newOnly.URL, tokenPath, refreshForm(refresh)).wantError(t, http.StatusBadRequest, errCodeInvalidGrant)

	rotated := env.restart(t, func(c *mcpauth.Config) {
		c.Secret, c.RotatedSecrets = newSecret, [][]byte{oldSecret}
	})
	if a := callMCPAt(t, rotated.URL, access); a.status != http.StatusOK || a.header.Get(headerUserID) != "user-1" {
		t.Fatalf("/mcp with an old token after the rotation = %d %s, want 200 for user-1", a.status, a.raw)
	}

	nextAccess, nextRefresh := pairOf(t, postAt(t, rotated.URL, tokenPath, refreshForm(refresh)))

	// The server holding the new secret alone accepts the new pair: it is
	// signed with the new secret.
	if a := callMCPAt(t, newOnly.URL, nextAccess); a.status != http.StatusOK {
		t.Fatalf("/mcp with the refreshed token, new secret alone = %d %s, want 200", a.status, a.raw)
	}

	pairOf(t, postAt(t, newOnly.URL, tokenPath, refreshForm(nextRefresh)))
}

// TestToken_UnverifiableGrantIsInvalidGrant checks that a code or refresh
// token whose MAC this server cannot verify answers 400 invalid_grant, on
// which MCP clients sign in again: a code signed under a secret no longer
// listed, and refresh tokens that are garbage, or that carry the signature of
// a real one under a forged or empty key part. The real refresh token keeps
// working.
func TestToken_UnverifiableGrantIsInvalidGrant(t *testing.T) {
	t.Parallel()

	env := newFlowEnv(t, finishAs("user-1"))

	back := env.approve(t, conformance.NewBrowser(t, env.srv.URL))
	wantCodeRedirect(t, back, env.srv.URL)

	newOnly := env.restart(t, func(c *mcpauth.Config) { c.Secret = []byte(strings.Repeat("n", mcpauth.MinSecretBytes)) })
	postAt(t, newOnly.URL, tokenPath, codeForm(back.Location().Query().Get(paramCode))).
		wantError(t, http.StatusBadRequest, errCodeInvalidGrant)

	_, refresh := env.signIn(t)

	// An HMAC-SHA512/256 token is "<key>.<signature>", both base64url; the
	// store finds a token by its signature alone.
	_, signature, _ := strings.Cut(strings.TrimPrefix(refresh, refreshTokenPrefix), ".")
	forgedKey := base64.RawURLEncoding.EncodeToString([]byte(strings.Repeat("f", mcpauth.MinSecretBytes)))

	for name, garbage := range map[string]string{
		"no signature":      "not-a-token",
		"unknown signature": "a.b",
		"forged key":        forgedKey + "." + signature,
		"empty key":         "." + signature,
	} {
		if a := env.post(t, tokenPath, refreshForm(garbage)); a.status != http.StatusBadRequest || a.doc["error"] != errCodeInvalidGrant {
			t.Errorf("%s refresh token: answer = %d %s, want 400 %s", name, a.status, a.raw, errCodeInvalidGrant)
		}
	}

	pairOf(t, env.post(t, tokenPath, refreshForm(refresh)))
}

// TestToken_NonBase64KeyIsInvalidRequest pins the one exception to the
// invalid_grant answer: a refresh token carrying a real signature after a
// key part that is not base64url. fosite reports the decoding error itself,
// not one of its token errors, so the answer stays invalid_request. Only a
// tampered token takes this shape, and the real token keeps working.
func TestToken_NonBase64KeyIsInvalidRequest(t *testing.T) {
	t.Parallel()

	// nonBase64Key holds characters outside the base64url alphabet.
	const nonBase64Key = "!!"

	env := newFlowEnv(t, finishAs("user-1"))
	_, refresh := env.signIn(t)
	_, signature, _ := strings.Cut(strings.TrimPrefix(refresh, refreshTokenPrefix), ".")

	env.post(t, tokenPath, refreshForm(nonBase64Key+"."+signature)).wantError(t, http.StatusBadRequest, errCodeInvalidRequest)
	pairOf(t, env.post(t, tokenPath, refreshForm(refresh)))
}

// TestToken_UnparsableFormRefused checks that a body that does not parse as
// a form answers 400 invalid_request, logged by class like any refused token
// request, without quoting the body.
func TestToken_UnparsableFormRefused(t *testing.T) {
	t.Parallel()

	const marker = "unparsable-form-marker-5e21"

	env := newFlowEnv(t, finishAs("user-1"))

	env.post(t, tokenPath, url.Values{}).wantError(t, http.StatusBadRequest, errCodeInvalidRequest)

	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, env.srv.URL+tokenPath,
		strings.NewReader("grant_type=refresh_token&refresh_token="+marker+"&resource=%zz"))
	if err != nil {
		t.Fatalf("request: %v", err)
	}

	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	doTokenRequest(t, req).wantError(t, http.StatusBadRequest, errCodeInvalidRequest)

	wantRecord(t, env.logs, slog.LevelInfo, func(r conformance.LogRecord) bool {
		return strings.Contains(r.Message, "token request refused") && r.Attrs["error"] == errCodeInvalidRequest
	})

	for _, r := range env.logs.Records() {
		if r.Level > slog.LevelDebug && r.Contains(marker) {
			t.Errorf("record %q at %v quotes the body: %v", r.Message, r.Level, r.Attrs)
		}
	}
}

// TestToken_GrantKindReported checks that every issued grant reaches Metrics
// with its grant type: a code exchange, then a refresh.
func TestToken_GrantKindReported(t *testing.T) {
	t.Parallel()

	metrics := conformance.NewMetricsRecorder()
	env := newFlowEnv(t, finishAs("user-1"), func(c *mcpauth.Config) { c.Metrics = metrics })

	_, refresh := env.signIn(t)
	pairOf(t, env.post(t, tokenPath, refreshForm(refresh)))

	for kind, want := range map[string]int{
		mcpauth.GrantAuthorizationCode: 1,
		mcpauth.GrantRefreshToken:      1,
		"":                             0,
	} {
		if got := metrics.Count(conformance.MetricGrant, kind); got != want {
			t.Errorf("grants of kind %q = %d, want %d", kind, got, want)
		}
	}
}

// TestToken_RefreshAudienceExact checks that a refresh carries over only the
// resource itself as audience: an audience under it, which fosite's default
// prefix matching would accept, is refused.
func TestToken_RefreshAudienceExact(t *testing.T) {
	t.Parallel()

	env := newFlowEnv(t, finishAs("user-1"))
	_, refresh := env.signIn(t)

	if _, err := env.db.ExecContext(t.Context(), `UPDATE auth_tokens SET data = CAST(json_set(CAST(data AS TEXT),
		'$.granted_audience', json_array(?)) AS BLOB) WHERE kind = 'refresh'`, env.srv.URL+mcpPath+"/other"); err != nil {
		t.Fatalf("edit refresh row: %v", err)
	}

	form := refreshForm(refresh)
	if a := env.post(t, tokenPath, form); a.status == http.StatusOK {
		t.Fatalf("refresh with an audience under the resource = 200 %s, want a refusal", a.raw)
	}
}

// TestRevoke_StoreFailureIsUnavailable checks that a revocation the server
// cannot carry out answers as such, never with the 200 that tells the client
// its token is gone: a failing token store answers 503 (RFC 7009 section
// 2.2.1), a failing client store server_error, never invalid_client.
func TestRevoke_StoreFailureIsUnavailable(t *testing.T) {
	t.Parallel()

	for table, want := range map[string]struct {
		status int
		code   string
	}{
		"auth_tokens":  {status: http.StatusServiceUnavailable, code: "temporarily_unavailable"},
		"auth_clients": {status: http.StatusInternalServerError, code: "server_error"},
	} {
		t.Run(table, func(t *testing.T) {
			t.Parallel()

			env := newFlowEnv(t, finishAs("user-1"))
			access, _ := env.signIn(t)

			if _, err := env.db.ExecContext(t.Context(), `DROP TABLE `+table); err != nil {
				t.Fatalf("drop table: %v", err)
			}

			env.post(t, revokePath, url.Values{"token": {access}, fieldClientID: {flowClientID}}).
				wantError(t, want.status, want.code)
		})
	}
}

// TestRevoke_RequiresFormBody checks that a body that is not form-encoded is
// refused with no-store caching.
func TestRevoke_RequiresFormBody(t *testing.T) {
	t.Parallel()

	env := newFlowEnv(t, finishAs("user-1"))

	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, env.srv.URL+revokePath,
		strings.NewReader(`{"token":"x"}`))
	if err != nil {
		t.Fatalf("request: %v", err)
	}

	req.Header.Set("Content-Type", "application/json")

	a := doTokenRequest(t, req)
	a.wantError(t, http.StatusBadRequest, errCodeInvalidRequest)

	if got := a.header.Get("Cache-Control"); got != "no-store" {
		t.Errorf("Cache-Control = %q, want no-store", got)
	}
}

// wantRecord fails unless a record at level matches.
func wantRecord(t *testing.T, logs *conformance.LogRecorder, level slog.Level, match func(conformance.LogRecord) bool) {
	t.Helper()

	for _, r := range logs.Records() {
		if r.Level == level && match(r) {
			return
		}
	}

	t.Fatalf("no matching record at %v: %+v", level, logs.Records())
}
