// Package conformance is the behavioral suite every app of the shared
// authorization server runs against its own wiring.
package conformance

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"
	"time"

	"github.com/samber/whatsapp-mcp/internal/mcpauth"
)

const (
	testScope  = "conformance"
	testSecret = "0123456789abcdef0123456789abcdef"
	// requestTimeout bounds each HTTP call a case makes.
	requestTimeout = 10 * time.Second
)

// Factory builds the app under test: an httptest server with the auth server
// mounted and /mcp guarded by its verifier. It must set Issuer (the server URL)
// and Resource (Issuer + "/mcp") on opts and pass every other field to
// mcpauth.New as given: cases set the clock, the logger, the metrics, the
// refresh lifetime and the test fetch hooks, and the fake upstream sends the
// browser back to opts.CallbackPath. The store it hands to mcpauth.New reads
// opts.Now as its clock (mcpauth.OpenStore(db, opts.Now)): the refresh cases
// move that clock past the grace window of a rotated refresh token. /mcp may
// answer a GET with a valid token however the app likes, short of 401, 403
// or a server error.
type Factory func(t *testing.T, up mcpauth.Upstream, opts mcpauth.Config) *httptest.Server

// Run executes every case against servers built by f.
func Run(t *testing.T, f Factory) {
	t.Helper()

	t.Run("Discovery/AuthorizationServerMetadata", func(t *testing.T) { caseASMetadata(t, f) })
	t.Run("Discovery/ProtectedResourceBothPaths", func(t *testing.T) { caseResourceMetadata(t, f) })
	t.Run("Discovery/UnauthenticatedMCPChallenge", func(t *testing.T) { caseMCPChallenge(t, f) })

	t.Run("DCR/PublicClient", func(t *testing.T) { caseDCRPublicClient(t, f) })
	t.Run("DCR/PrivateKeyJWTInlineJWKS", func(t *testing.T) { caseDCRPrivateKeyJWTInlineJWKS(t, f) })
	t.Run("DCR/PrivateKeyJWTJWKSURI", func(t *testing.T) { caseDCRPrivateKeyJWTJWKSURI(t, f) })
	t.Run("DCR/ClientSecretRefused", func(t *testing.T) { caseDCRClientSecretRefused(t, f) })
	t.Run("DCR/Disabled", func(t *testing.T) { caseDCRDisabled(t, f) })
	t.Run("DCR/CursorRegistration", func(t *testing.T) { caseDCRCursorRegistration(t, f) })
	t.Run("DCR/RedirectRules", func(t *testing.T) { caseDCRRedirectRules(t, f) })

	t.Run("Assertion/AudTokenURL", func(t *testing.T) { caseAssertionAudTokenURL(t, f) })
	t.Run("Assertion/AudIssuer", func(t *testing.T) { caseAssertionAudIssuer(t, f) })
	t.Run("Assertion/AudOther", func(t *testing.T) { caseAssertionAudOther(t, f) })
	t.Run("Assertion/Oversized", func(t *testing.T) { caseAssertionOversized(t, f) })
	t.Run("Assertion/SubMismatch", func(t *testing.T) { caseAssertionSubMismatch(t, f) })
	t.Run("Assertion/IATFuture", func(t *testing.T) { caseAssertionIATFuture(t, f) })
	t.Run("Assertion/NBFFuture", func(t *testing.T) { caseAssertionNBFFuture(t, f) })
	t.Run("Assertion/LifetimeOverOneHour", func(t *testing.T) { caseAssertionLifetimeOverOneHour(t, f) })
	t.Run("Assertion/Expired", func(t *testing.T) { caseAssertionExpired(t, f) })
	t.Run("Assertion/JTIReplay", func(t *testing.T) { caseAssertionJTIReplay(t, f) })
	t.Run("Assertion/JTIScopedPerClient", func(t *testing.T) { caseAssertionJTIScopedPerClient(t, f) })
	t.Run("Assertion/PublicClientSendingAssertion", func(t *testing.T) { caseAssertionPublicClientSendingAssertion(t, f) })
	t.Run("Assertion/HS256Refused", func(t *testing.T) { caseAssertionHS256Refused(t, f) })
	t.Run("Assertion/NoneAlgRefused", func(t *testing.T) { caseAssertionNoneAlgRefused(t, f) })
	t.Run("Assertion/WrongKeyRefused", func(t *testing.T) { caseAssertionWrongKeyRefused(t, f) })
	t.Run("Assertion/HeaderAlgWhenNoneDeclared", func(t *testing.T) { caseAssertionHeaderAlgWhenNoneDeclared(t, f) })
	t.Run("Assertion/CIMDClientJWKSURI", func(t *testing.T) { caseAssertionCIMDClientJWKSURI(t, f) })
	t.Run("ClientAuth/PublicClientSendingSecret", func(t *testing.T) { casePublicClientSendingSecret(t, f) })
	t.Run("ClientAuth/AssertionRequired", func(t *testing.T) { caseAssertionRequired(t, f) })

	t.Run("Authorize/StateTooLong", func(t *testing.T) { caseStateTooLong(t, f) })
	t.Run("Authorize/ParamTooLong", func(t *testing.T) { caseParamTooLong(t, f) })
	t.Run("Authorize/RepeatedParam", func(t *testing.T) { caseRepeatedParam(t, f) })
	t.Run("Authorize/ResourceRepeatedFiveTimes", func(t *testing.T) { caseResourceRepeatedFiveTimes(t, f) })
	t.Run("Authorize/NoScopeGetsProductScope", func(t *testing.T) { caseNoScopeGetsProductScope(t, f) })
	t.Run("Authorize/UnknownScopesIgnored", func(t *testing.T) { caseUnknownScopesIgnored(t, f) })
	t.Run("Authorize/NoResourceGetsMCPAudience", func(t *testing.T) { caseNoResourceGetsMCPAudience(t, f) })
	t.Run("Authorize/WrongResourceInvalidTarget", func(t *testing.T) { caseWrongResourceInvalidTarget(t, f) })
	t.Run("Authorize/PKCERequired", func(t *testing.T) { casePKCERequired(t, f) })
	t.Run("Authorize/PlainPKCERefused", func(t *testing.T) { casePlainPKCERefused(t, f) })
	t.Run("Authorize/RedirectHostCaseInsensitive", func(t *testing.T) { caseRedirectHostCaseInsensitive(t, f) })
	t.Run("Authorize/LoopbackAnyPort", func(t *testing.T) { caseLoopbackAnyPort(t, f) })
	t.Run("Authorize/NonASCIIRedirectHostRefused", func(t *testing.T) { caseNonASCIIRedirectHostRefused(t, f) })
	t.Run("Authorize/IssParameterPresent", func(t *testing.T) { caseIssParameterPresent(t, f) })
	t.Run("Authorize/CSRFCookieRequired", func(t *testing.T) { caseCSRFCookieRequired(t, f) })
	t.Run("Authorize/BindingCookieHostOnly", func(t *testing.T) { caseBindingCookieHostOnly(t, f) })
	t.Run("Authorize/UnknownClientNeverRedirects", func(t *testing.T) { caseUnknownClientNeverRedirects(t, f) })
	t.Run("Authorize/ResponseModeQueryAccepted", func(t *testing.T) { caseResponseModeQueryAccepted(t, f) })
	t.Run("Authorize/ResponseModeFormPostRefused", func(t *testing.T) { caseResponseModeFormPostRefused(t, f) })

	t.Run("Flow/PublicClientCodeAndRefresh", func(t *testing.T) { caseFlowPublicClient(t, f) })
	t.Run("Flow/CIMDPrivateKeyJWTCodeAndRefresh", func(t *testing.T) { caseFlowCIMDPrivateKeyJWT(t, f) })
	t.Run("Flow/DCRPrivateKeyJWTCodeAndRefresh", func(t *testing.T) { caseFlowDCRPrivateKeyJWT(t, f) })
	t.Run("Refresh/RotationRetiresPreviousPair", func(t *testing.T) { caseRefreshRotationRetiresPreviousPair(t, f) })
	t.Run("Refresh/ReuseWithinWindowRotatesAgain", func(t *testing.T) { caseRefreshReuseWithinWindowRotatesAgain(t, f) })
	t.Run("Refresh/ReuseAfterWindowRevokesFamily", func(t *testing.T) { caseRefreshReuseAfterWindowRevokesFamily(t, f) })
	t.Run("Refresh/ConcurrentUseKeepsOnePair", func(t *testing.T) { caseRefreshConcurrentUseKeepsOnePair(t, f) })
	t.Run("Refresh/LifetimeFromConfig", func(t *testing.T) { caseRefreshLifetimeFromConfig(t, f) })
	t.Run("Token/CodeWrongResourceInvalidTarget", func(t *testing.T) { caseTokenCodeWrongResource(t, f) })
	t.Run("Token/RefreshWrongResourceInvalidTarget", func(t *testing.T) { caseTokenRefreshWrongResource(t, f) })
	t.Run("Token/CodeReplayRevokesGrant", func(t *testing.T) { caseTokenCodeReplayRevokesGrant(t, f) })
	t.Run("Revoke/AccessAndRefresh", func(t *testing.T) { caseRevokeAccessAndRefresh(t, f) })
	t.Run("Revoke/ReportsEndedGrant", func(t *testing.T) { caseRevokeReportsEndedGrant(t, f) })
	t.Run("Refresh/ReuseReportsEndedGrant", func(t *testing.T) { caseRefreshReuseReportsEndedGrant(t, f) })
	t.Run("Revoke/AssertionChecked", func(t *testing.T) { caseRevokeAssertionChecked(t, f) })
	t.Run("CIMD/RefusedDocumentFailsClosedThenRecovers", func(t *testing.T) {
		caseCIMDRefusedDocumentFailsClosedThenRecovers(t, f)
	})

	t.Run("CIMD/InlineJWKSAccepted", func(t *testing.T) { caseCIMDInlineJWKSAccepted(t, f) })
	t.Run("CIMD/JWKSURIOtherHostAccepted", func(t *testing.T) { caseCIMDJWKSURIOtherHostAccepted(t, f) })
	t.Run("CIMD/NoneWithKeysAcceptedKeysDropped", func(t *testing.T) { caseCIMDNoneWithKeysAcceptedKeysDropped(t, f) })
	t.Run("CIMD/AuthMethodFromSupportedList", func(t *testing.T) { caseCIMDAuthMethodFromSupportedList(t, f) })
	t.Run("CIMD/SigningAlgOptional", func(t *testing.T) { caseCIMDSigningAlgOptional(t, f) })
	t.Run("CIMD/StaleOnOutageOnly", func(t *testing.T) { caseCIMDStaleOnOutageOnly(t, f) })
	t.Run("CIMD/RefusalRememberedOneMinute", func(t *testing.T) { caseCIMDRefusalRemembered(t, f) })
	t.Run("Keys/WeakRSARefused", func(t *testing.T) { caseKeysWeakRSARefused(t, f) })
	t.Run("Keys/RSAOver4096Refused", func(t *testing.T) { caseKeysRSAOver4096Refused(t, f) })
	t.Run("Keys/NonP256Refused", func(t *testing.T) { caseKeysNonP256Refused(t, f) })
	t.Run("Keys/TooManyRefused", func(t *testing.T) { caseKeysTooManyRefused(t, f) })
	t.Run("Keys/EmptyUseBecomesSig", func(t *testing.T) { caseKeysEmptyUseBecomesSig(t, f) })
	t.Run("Keys/UnknownKidRefetchThrottled", func(t *testing.T) { caseKeysUnknownKidRefetchThrottled(t, f) })
	t.Run("Fetch/LoopbackRefusedWithoutTestFlag", func(t *testing.T) { caseFetchLoopbackRefusedWithoutTestFlag(t, f) })
	t.Run("Logging/RefusedDocumentNotLogged", func(t *testing.T) { caseLoggingRefusedDocumentNotLogged(t, f) })
}

func baseConfig() mcpauth.Config {
	return mcpauth.Config{
		Scope:         testScope,
		ScopeSentence: "use the conformance product",
		RefreshTTL:    24 * time.Hour,
		EnableDCR:     true,
		CallbackPath:  CallbackPath,
		Secret:        []byte(testSecret),
		Branding:      mcpauth.Branding{ProductName: "Conformance"},
	}
}

func newServer(t *testing.T, f Factory) *httptest.Server {
	t.Helper()

	return f(t, NewFakeUpstream("user-1"), baseConfig())
}

func get(t *testing.T, url string) (*http.Response, []byte) {
	t.Helper()

	ctx, cancel := context.WithTimeout(context.Background(), requestTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		t.Fatalf("request %s: %v", url, err)
	}

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET %s: %v", url, err)
	}

	defer func() { _ = resp.Body.Close() }()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read %s: %v", url, err)
	}

	return resp, body
}

func getJSON(t *testing.T, url string) map[string]any {
	t.Helper()

	resp, body := get(t, url) //nolint:bodyclose // get closes the body
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET %s = %d, body %s", url, resp.StatusCode, body)
	}

	var doc map[string]any
	if err := json.Unmarshal(body, &doc); err != nil {
		t.Fatalf("decode %s: %v", url, err)
	}

	return doc
}

func caseASMetadata(t *testing.T, f Factory) {
	t.Helper()

	srv := newServer(t, f)
	doc := getJSON(t, srv.URL+"/.well-known/oauth-authorization-server")

	algs := []any{"RS256", "PS256", "ES256"}
	want := map[string]any{
		"issuer":                                                srv.URL,
		"authorization_endpoint":                                srv.URL + "/oauth/authorize",
		"token_endpoint":                                        srv.URL + "/oauth/token",
		"registration_endpoint":                                 srv.URL + "/oauth/register",
		"revocation_endpoint":                                   srv.URL + "/oauth/revoke",
		"code_challenge_methods_supported":                      []any{"S256"},
		"token_endpoint_auth_methods_supported":                 []any{"none", "private_key_jwt"},
		"token_endpoint_auth_signing_alg_values_supported":      algs,
		"revocation_endpoint_auth_signing_alg_values_supported": algs,
		"authorization_response_iss_parameter_supported":        true,
		"client_id_metadata_document_supported":                 true,
	}

	for key, w := range want {
		if got := doc[key]; !reflect.DeepEqual(got, w) {
			t.Errorf("%s = %v, want %v", key, got, w)
		}
	}
}

func caseResourceMetadata(t *testing.T, f Factory) {
	t.Helper()

	srv := newServer(t, f)

	root := getJSON(t, srv.URL+"/.well-known/oauth-protected-resource")
	mcp := getJSON(t, srv.URL+"/.well-known/oauth-protected-resource/mcp")

	if !reflect.DeepEqual(root, mcp) {
		t.Errorf("metadata differs between paths: %v vs %v", root, mcp)
	}

	if got, want := root["resource"], srv.URL+"/mcp"; got != want {
		t.Errorf("resource = %v, want %v", got, want)
	}
}

func caseMCPChallenge(t *testing.T, f Factory) {
	t.Helper()

	srv := newServer(t, f)

	resp, _ := get(t, srv.URL+"/mcp") //nolint:bodyclose // get closes the body
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", resp.StatusCode)
	}

	want := `Bearer resource_metadata="` + srv.URL + `/.well-known/oauth-protected-resource"`
	if got := resp.Header.Get("WWW-Authenticate"); got != want {
		t.Errorf("WWW-Authenticate = %q, want %q", got, want)
	}
}
