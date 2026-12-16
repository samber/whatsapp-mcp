package mcpauth

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/go-jose/go-jose/v3"
	"github.com/ory/fosite"
)

const (
	// clientAssertionTypeJWTBearer is the RFC 7523 client assertion type.
	clientAssertionTypeJWTBearer = "urn:ietf:params:oauth:client-assertion-type:jwt-bearer" //nolint:gosec // an RFC 7523 URN, not a credential
	// maxAssertionBytes bounds a client assertion; real ones are under 2 KiB.
	maxAssertionBytes = 8 << 10
	// maxJTIBytes bounds the jti, which is hashed and stored.
	maxJTIBytes = 256
	// maxClaimSeconds is far beyond any real timestamp (year 36812) and keeps
	// the float to integer conversion of a claim safe.
	maxClaimSeconds = 1 << 40
	// jwtSegments is the number of dot-separated parts of a compact JWS.
	jwtSegments = 3
)

// Names of the token request fields and assertion claims read here.
const (
	paramClientID            = "client_id"
	paramClientSecret        = "client_secret"
	paramClientAssertion     = "client_assertion"
	paramClientAssertionType = "client_assertion_type"
	claimExpiry              = "exp"
	claimIssuedAt            = "iat"
	claimNotBefore           = "nbf"
	claimTokenID             = "jti"
	claimSubject             = "sub"
)

// Hints sent to the client with invalid_client. Each differs from fosite's own
// text, so a test can tell which layer refused a request, and each names the
// claim or field at fault. None quotes the request.
const (
	hintSecretRefused       = "Client secrets are not accepted."
	hintAssertionRequired   = "This client must authenticate with a client_assertion."
	hintAssertionUnexpected = "This client does not authenticate with a client_assertion."
	hintAssertionType       = "The client_assertion_type is not supported."
	hintAssertionTooLarge   = "The client_assertion is too large."
	hintAssertionMalformed  = "The client_assertion is malformed."
	hintAlgRefused          = "The client_assertion signing algorithm is not allowed."
	hintExpInvalid          = "The client_assertion exp claim is missing or already past."
	hintLifetime            = "The client_assertion exp claim is more than one hour ahead."
	hintIatFuture           = "The client_assertion iat claim is in the future."
	hintNbfFuture           = "The client_assertion nbf claim is in the future."
	hintJTIInvalid          = "The client_assertion jti claim is missing or too long."
	hintJTIReused           = "The client_assertion jti was already used."
	hintSubMismatch         = "The client_assertion sub claim does not match client_id."
	hintClientConfig        = "The client authentication configuration is invalid."
	hintAssertionVerify     = "The client_assertion could not be verified."
	hintDocumentUnusable    = "The client's metadata document cannot be used right now; retry later."
)

// Results reported to Metrics.ClientAuth.
const (
	clientAuthOK               = "ok"
	clientAuthDowngrade        = "downgrade"
	clientAuthBadAlg           = "bad_alg"
	clientAuthLifetime         = "lifetime"
	clientAuthJTIReused        = "jti_reused"
	clientAuthKeysUnavailable  = "keys_unavailable"
	clientAuthInvalid          = "invalid"
	clientAuthError            = "error"
	clientAuthDocumentUnusable = "document_unusable"
)

// errHeldDocumentUnusable marks the server_error of a client whose document
// cannot be used while it holds tokens. authenticateClient has logged it at
// warn; the endpoints do not log it again as a server failure.
var errHeldDocumentUnusable = errors.New("mcpauth: client document unusable while the client holds tokens")

// assertionInfo is what precheckAssertion read from an unverified assertion.
type assertionInfo struct {
	alg, kid, sub string
	// lifetime is how long from now the assertion stays valid.
	lifetime time.Duration
}

// refusal is a request client authentication refuses before fosite: the
// fixed hint sent to the client and the metric result.
type refusal struct{ hint, result string }

func refuse(hint, result string) *refusal { return &refusal{hint: hint, result: result} }

// precheckAssertion reads an unverified client assertion and refuses what no
// valid one can be: a wrong type, an oversize or malformed token, an algorithm
// outside allowedSigningAlgs, a bad exp, iat, nbf, jti or sub. It never
// accepts an assertion; fosite verifies the signature and the other claims.
//
// iat and nbf may not lie after now: there is no clock skew allowance, as
// fosite's own checks have none (verifyIat, verifyNbf). Without this check
// fosite answers a future iat with a plain error, which it writes as a 500.
func precheckAssertion(form url.Values, now time.Time) (assertionInfo, *refusal) {
	jws, ref := parseAssertion(form)
	if ref != nil {
		return assertionInfo{}, ref
	}

	header := jws.Signatures[0].Protected
	if !slices.Contains(allowedSigningAlgs, header.Algorithm) {
		return assertionInfo{}, refuse(hintAlgRefused, clientAuthBadAlg)
	}

	claims, ref := unverifiedClaims(jws)
	if ref != nil {
		return assertionInfo{}, ref
	}

	lifetime, ref := checkTimes(claims, now)
	if ref != nil {
		return assertionInfo{}, ref
	}

	sub, ref := checkIdentity(claims, form.Get(paramClientID))
	if ref != nil {
		return assertionInfo{}, ref
	}

	return assertionInfo{alg: header.Algorithm, kid: header.KeyID, sub: sub, lifetime: lifetime}, nil
}

// parseAssertion checks the type, size and shape of the assertion in form and
// parses it. The parse only reads the header and claims, to refuse early;
// nothing here verifies the signature.
func parseAssertion(form url.Values) (*jose.JSONWebSignature, *refusal) {
	if form.Get(paramClientAssertionType) != clientAssertionTypeJWTBearer {
		return nil, refuse(hintAssertionType, clientAuthInvalid)
	}

	assertion := form.Get(paramClientAssertion)

	switch {
	case assertion == "":
		return nil, refuse(hintAssertionMalformed, clientAuthInvalid)
	case len(assertion) > maxAssertionBytes:
		return nil, refuse(hintAssertionTooLarge, clientAuthInvalid)
	case strings.Count(assertion, ".") != jwtSegments-1:
		return nil, refuse(hintAssertionMalformed, clientAuthInvalid)
	}

	jws, err := jose.ParseSigned(assertion)
	if err != nil || len(jws.Signatures) != 1 {
		return nil, refuse(hintAssertionMalformed, clientAuthInvalid)
	}

	return jws, nil
}

// unverifiedClaims decodes the claims of jws, whose signature is not checked.
func unverifiedClaims(jws *jose.JSONWebSignature) (map[string]any, *refusal) {
	var claims map[string]any
	if err := json.Unmarshal(jws.UnsafePayloadWithoutVerification(), &claims); err != nil || claims == nil {
		return nil, refuse(hintAssertionMalformed, clientAuthInvalid)
	}

	return claims, nil
}

// checkTimes applies the exp, iat and nbf rules and returns the time left to
// exp. The lifetime counts from now, not from iat: what a stolen assertion
// buys, and how long its jti row lives, is the time left before exp.
func checkTimes(claims map[string]any, now time.Time) (time.Duration, *refusal) {
	exp, ok := claims[claimExpiry].(float64)
	if !ok || exp <= 0 {
		return 0, refuse(hintExpInvalid, clientAuthLifetime)
	}

	if exp > maxClaimSeconds {
		return 0, refuse(hintLifetime, clientAuthLifetime)
	}

	left := time.Unix(int64(exp), 0).Sub(now)

	switch {
	case left <= 0:
		return 0, refuse(hintExpInvalid, clientAuthLifetime)
	case left > maxAssertionLifetime:
		return 0, refuse(hintLifetime, clientAuthLifetime)
	}

	if ref := checkNotAfterNow(claims, claimIssuedAt, hintIatFuture, now); ref != nil {
		return 0, ref
	}

	if ref := checkNotAfterNow(claims, claimNotBefore, hintNbfFuture, now); ref != nil {
		return 0, ref
	}

	return left, nil
}

// checkNotAfterNow refuses an optional timestamp claim that is not a number or
// lies after now.
func checkNotAfterNow(claims map[string]any, name, futureHint string, now time.Time) *refusal {
	raw, present := claims[name]
	if !present {
		return nil
	}

	ts, isNumber := raw.(float64)
	if !isNumber {
		return refuse(hintAssertionMalformed, clientAuthInvalid)
	}

	if ts > maxClaimSeconds || time.Unix(int64(ts), 0).After(now) {
		return refuse(futureHint, clientAuthLifetime)
	}

	return nil
}

// checkIdentity applies the jti and sub rules and returns the sub. A form
// client_id, when present, must equal it.
func checkIdentity(claims map[string]any, formClientID string) (string, *refusal) {
	if jti, ok := claims[claimTokenID].(string); !ok || jti == "" || len(jti) > maxJTIBytes {
		return "", refuse(hintJTIInvalid, clientAuthInvalid)
	}

	sub, ok := claims[claimSubject].(string)
	if !ok || sub == "" || (formClientID != "" && formClientID != sub) {
		return "", refuse(hintSubMismatch, clientAuthInvalid)
	}

	return sub, nil
}

// clientSecretSent reports whether the request carries a client secret, in the
// form or as a non-empty Basic password. Basic with an empty password is what
// some HTTP clients send for a public client, so it passes.
func clientSecretSent(r *http.Request, form url.Values) bool {
	if form.Get(paramClientSecret) != "" {
		return true
	}

	_, password, ok := r.BasicAuth()

	return ok && password != ""
}

// requestClientID returns the client id a request names, as fosite reads it:
// with an assertion, the form's client_id or else the assertion's sub;
// without one, the Basic username or else the form's client_id.
func requestClientID(r *http.Request, form url.Values, hasAssertion bool, sub string) string {
	if hasAssertion {
		if id := form.Get(paramClientID); id != "" {
			return id
		}

		return sub
	}

	if user, _, ok := r.BasicAuth(); ok {
		if id, err := url.QueryUnescape(user); err == nil {
			return id
		}

		return ""
	}

	return form.Get(paramClientID)
}

// authenticateClient is fosite's client authentication strategy. It refuses
// what a valid request can never be, checks that the request matches the
// client's declared method (no downgrade either way), then lets fosite verify
// the assertion with the jti scoped to the client. Only the none and
// private_key_jwt methods exist; client secrets are refused.
func (s *Server) authenticateClient(ctx context.Context, r *http.Request, form url.Values) (fosite.Client, error) {
	hasAssertion := form.Get(paramClientAssertionType) != "" || form.Get(paramClientAssertion) != ""

	info, err := s.screenRequest(form, r, hasAssertion)
	if err != nil {
		return nil, err
	}

	id := requestClientID(r, form, hasAssertion, info.sub)
	if id == "" {
		// Nothing names a client: fosite's own refusal applies.
		s.cfg.Metrics.ClientAuth(clientAuthInvalid)

		return s.fosite.DefaultClientAuthenticationStrategy(ctx, r, form)
	}

	client, err := s.authClient(ctx, id, hasAssertion)
	if err != nil {
		return nil, err
	}

	// fosite looks the client up again while it verifies; this hands it the
	// client checked here, with the assertion's alg for a client that
	// declared none. The value names its client and lives as long as ctx.
	ctx = context.WithValue(ctx, authClientKey{}, authClient{clientID: id, client: client, alg: info.alg})
	if hasAssertion {
		ctx = WithAssertionClient(ctx, id)
	}

	verified, err := s.fosite.DefaultClientAuthenticationStrategy(ctx, r, form)
	if err != nil {
		return nil, s.delegateFailure(ctx, hasAssertion, err)
	}

	s.cfg.Metrics.ClientAuth(clientAuthOK)

	if hasAssertion {
		s.log.DebugContext(ctx, "mcpauth: client authenticated",
			slog.String("client_id", id), slog.String("alg", info.alg), slog.String("kid", info.kid),
			slog.Int64("assertion_lifetime_seconds", int64(info.lifetime/time.Second)))
	}

	return verified, nil
}

// screenRequest refuses a request that sends a client secret or carries an
// assertion no valid one can be. It returns what the assertion revealed, the
// zero value without one.
func (s *Server) screenRequest(form url.Values, r *http.Request, hasAssertion bool) (assertionInfo, error) {
	if clientSecretSent(r, form) {
		return assertionInfo{}, s.refuseAuth(clientAuthInvalid, hintSecretRefused)
	}

	if !hasAssertion {
		return assertionInfo{}, nil
	}

	info, ref := precheckAssertion(form, s.cfg.Now())
	if ref != nil {
		return assertionInfo{}, s.refuseAuth(ref.result, ref.hint)
	}

	return info, nil
}

// authClient resolves client id, re-checks its stored authentication and
// refuses a request whose shape does not match the client's method.
func (s *Server) authClient(ctx context.Context, id string, hasAssertion bool) (*Client, error) {
	resolved, err := s.clients.GetClient(ctx, id)
	if isClientStoreFailure(err) {
		return nil, s.lookupFailed(ctx, id, lookupClassStore, err)
	}

	if isDocumentFailure(err) {
		if ferr := s.heldDocumentFailure(ctx, id, err); ferr != nil {
			return nil, ferr
		}
	}

	if err != nil {
		// The resolver's error can quote a refused client document: debug only,
		// and never in the answer (fosite sends no debug field to clients).
		s.log.DebugContext(ctx, "mcpauth: client authentication lookup failed detail",
			slog.String("client_id", id), slog.Any("error", err))
		s.cfg.Metrics.ClientAuth(clientAuthInvalid)

		return nil, fosite.ErrInvalidClient.WithWrap(err)
	}

	c, ok := resolved.(*Client)
	if !ok {
		return nil, s.lookupFailed(ctx, id, lookupClassClientType,
			fmt.Errorf("mcpauth: resolved client has type %T", resolved))
	}

	checked, err := checkStoredAuth(c)
	if err != nil {
		// checkStoredAuth's texts are fixed: they never quote the client's metadata.
		s.log.WarnContext(ctx, "mcpauth: stored client authentication refused",
			slog.String("client_id", id), slog.String("reason", err.Error()))

		return nil, s.refuseAuth(clientAuthInvalid, hintClientConfig)
	}

	return s.matchRequestShape(checked, hasAssertion)
}

// matchRequestShape refuses a request whose shape does not match the client's
// method: no assertion from a private_key_jwt client, an assertion from a
// public one. A private_key_jwt client that also allows none, and sends no
// assertion, is returned as a public client, bound by PKCE like any other:
// fosite then sees no keys to verify.
func (s *Server) matchRequestShape(checked *Client, hasAssertion bool) (*Client, error) {
	switch method := checked.GetTokenEndpointAuthMethod(); {
	case method == AuthMethodPrivateKeyJWT && !hasAssertion && checked.AllowNone:
		return checked.asPublic(), nil
	case method == AuthMethodPrivateKeyJWT && !hasAssertion:
		return nil, s.refuseAuth(clientAuthDowngrade, hintAssertionRequired)
	case method == AuthMethodNone && hasAssertion:
		return nil, s.refuseAuth(clientAuthDowngrade, hintAssertionUnexpected)
	}

	return checked, nil
}

// isDocumentFailure reports whether err, from ClientResolver.GetClient, says a
// client document cannot be used now: refused by its host (a final status, a
// refused 200, a redirect, a forbidden address) or unreachable without a
// usable cached copy. An unknown id, an id that breaks the client_id rules and
// a failing store are not.
func isDocumentFailure(err error) bool {
	return err != nil && !isClientStoreFailure(err) &&
		!errors.Is(err, fosite.ErrNotFound) && !errors.Is(err, errInvalidClientID)
}

// heldDocumentFailure answers a client whose document cannot be used now
// while it still holds tokens: server_error, so it retries, never
// invalid_client, which would make it drop tokens that work again once the
// document is valid. A client without tokens is unknown: nil lets the caller
// answer invalid_client. The warning carries the class only; the cause can
// quote the document and goes to debug.
func (s *Server) heldDocumentFailure(ctx context.Context, id string, err error) error {
	held, herr := s.st.clientHoldsTokens(ctx, id)
	if herr != nil {
		return s.lookupFailed(ctx, id, lookupClassStore, &clientStoreError{op: storeOpReadClientTokens, err: herr})
	}

	if !held {
		return nil
	}

	s.cfg.Metrics.ClientAuth(clientAuthDocumentUnusable)
	s.log.WarnContext(ctx, "mcpauth: client document unusable, its tokens are kept",
		slog.String("client_id", id), slog.String("reason", lookupClass(err)))
	s.log.DebugContext(ctx, "mcpauth: client document unusable detail",
		slog.String("client_id", id), slog.Any("error", err))

	return fosite.ErrServerError.WithWrap(fmt.Errorf("%w: %w", errHeldDocumentUnusable, err)).WithHint(hintDocumentUnusable)
}

// Classes of a client lookup that failed on the server's side, safe to log.
const (
	lookupClassStore      = "client_store"
	lookupClassClientType = "client_type"
)

// lookupFailed counts, logs and answers a client lookup that failed on the
// server's side: server_error, never invalid_client, which would make an MCP
// client drop a registration that is fine. The error record carries the
// class and, for a store failure, its fixed operation; the cause, and the
// request's client id, go to debug.
func (s *Server) lookupFailed(ctx context.Context, id, class string, err error) error {
	attrs := []any{slog.String("reason", class)}
	if se, ok := errors.AsType[*clientStoreError](err); ok {
		attrs = append(attrs, slog.String("op", se.op))
	}

	s.cfg.Metrics.ClientAuth(clientAuthError)
	s.log.ErrorContext(ctx, "mcpauth: client lookup failed", attrs...)
	s.log.DebugContext(ctx, "mcpauth: client lookup failed detail",
		slog.String("client_id", id), slog.Any("error", err))

	return fosite.ErrServerError.WithWrap(err)
}

// checkStoredAuth re-applies the registration rules to the authentication of
// a stored client, so a row written under older rules (or copied in by a
// migration) cannot bypass them. A client with inline keys is returned as a
// copy holding the validated, normalized set; c is never modified. A
// jwks_uri set is validated by the key-set fetcher on every fetch.
func checkStoredAuth(c *Client) (*Client, error) {
	switch c.GetTokenEndpointAuthMethod() {
	case AuthMethodNone:
		return c, nil
	case AuthMethodPrivateKeyJWT:
	default:
		return nil, errUnsupportedAuthMethod
	}

	if c.SigningAlg != "" && !slices.Contains(allowedSigningAlgs, c.SigningAlg) {
		return nil, errUnsupportedSigningAlg
	}

	switch {
	case c.JWKSURI != "":
		return c, nil
	case c.JWKS != nil:
		set := &jose.JSONWebKeySet{Keys: slices.Clone(c.JWKS.Keys)}
		if err := ValidateKeySet(set); err != nil {
			return nil, err
		}

		checked := *c
		checked.JWKS = set

		return &checked, nil
	default:
		return nil, errNoClientKeys
	}
}

// refuseAuth counts and returns an invalid_client refusal with a fixed hint.
func (s *Server) refuseAuth(result, hint string) error {
	s.cfg.Metrics.ClientAuth(result)

	return fosite.ErrInvalidClient.WithHint(hint)
}

// delegateFailure counts a failure of fosite's verification and shapes it for
// the client. A replayed jti and every refused assertion answer invalid_client
// (RFC 7521 section 4.2.1), whatever fosite calls them: invalid_request for an
// unknown kid, a plain error for a failed claim check. The unavailable key
// set keeps its own invalid_client hint. A failure of the jti store, or any
// other internal failure, is logged and answers server_error.
func (s *Server) delegateFailure(ctx context.Context, hasAssertion bool, err error) error {
	switch {
	case errors.Is(err, fosite.ErrJTIKnown):
		return s.refuseAuth(clientAuthJTIReused, hintJTIReused)
	case isKeysUnavailable(err):
		s.cfg.Metrics.ClientAuth(clientAuthKeysUnavailable)

		return err
	case isJTIStoreFailure(err):
		s.cfg.Metrics.ClientAuth(clientAuthError)
		s.log.ErrorContext(ctx, "mcpauth: client assertion replay check failed", slog.Any("error", err))

		return fosite.ErrServerError.WithWrap(err)
	case hasAssertion && isRefusedAssertion(err):
		return s.refuseAuth(clientAuthInvalid, hintAssertionVerify)
	}

	if _, isRFC := errors.AsType[*fosite.RFC6749Error](err); !isRFC {
		// fosite would name a plain error "error" with a 500; answer a plain
		// server_error instead, and keep the cause in the log.
		s.cfg.Metrics.ClientAuth(clientAuthError)
		s.log.ErrorContext(ctx, "mcpauth: client authentication failed internally", slog.Any("error", err))

		return fosite.ErrServerError.WithWrap(err)
	}

	s.cfg.Metrics.ClientAuth(clientAuthInvalid)

	return err
}

// isRefusedAssertion reports whether err, from the verification of an
// assertion, says the assertion is bad rather than the server: fosite's
// invalid_request wording of a key lookup failure, or the plain error of its
// claim validation.
func isRefusedAssertion(err error) bool {
	if _, isRFC := errors.AsType[*fosite.RFC6749Error](err); !isRFC {
		return true
	}

	return errors.Is(err, fosite.ErrInvalidRequest)
}

// isKeysUnavailable reports whether err is the generic refusal of a client
// whose key set cannot be used. errors.Is cannot tell it from any other
// invalid_client (fosite compares only the error name), so the fixed hint does.
func isKeysUnavailable(err error) bool {
	if !errors.Is(err, fosite.ErrInvalidClient) {
		return false
	}

	return fosite.ErrorToRFC6749Error(err).HintField == errKeysUnavailable.HintField
}

// jtiStoreError marks a failure of the jti store itself, as opposed to a
// refused assertion: fosite returns SetClientAssertionJWT's error as is, and
// would otherwise answer it like any plain error.
type jtiStoreError struct{ err error }

func (e *jtiStoreError) Error() string { return e.err.Error() }

func (e *jtiStoreError) Unwrap() error { return e.err }

func isJTIStoreFailure(err error) bool {
	_, ok := errors.AsType[*jtiStoreError](err)

	return ok
}

// authClientKey carries, as an authClient, the client authenticateClient
// checked, so fosite's own lookup in the same request gets it.
type authClientKey struct{}

// authClient is the context value under authClientKey. It names the client
// it belongs to, so a value set for one client id never reaches another.
type authClient struct {
	clientID string
	client   *Client
	// alg is the header alg of the assertion being verified; empty without one.
	alg string
}

// fositeStore is the storage fosite runs on: the package store, with clients
// resolved through the ClientResolver (CIMD documents are fetched on first
// use) and handed to fosite as providerClients. Token lookups resolve the
// token's client the same way (token.go).
type fositeStore struct {
	*Store

	clients *ClientResolver
	log     *slog.Logger
	// resource is the one audience every client may be granted.
	resource string
}

// GetClient implements fosite.ClientManager.
func (f *fositeStore) GetClient(ctx context.Context, id string) (fosite.Client, error) {
	if a, ok := ctx.Value(authClientKey{}).(authClient); ok && a.clientID == id {
		return &providerClient{Client: a.client, audience: f.resource, assertionAlg: a.alg}, nil
	}

	if a, ok := ctx.Value(authorizeClientKey{}).(authorizeClient); ok && a.clientID == id {
		return &providerClient{Client: a.client, audience: f.resource, approvedRedirect: a.redirect}, nil
	}

	resolved, err := f.clients.GetClient(ctx, id)
	if err != nil {
		f.noteOpenTxRefusal(ctx, err)

		return nil, err
	}

	return f.wrap(resolved)
}

// noteOpenTxRefusal logs, at error, a client or assertion statement refused
// because it ran inside the open token transaction: a fosite change moved
// one there, and every request taking that path now fails.
func (f *fositeStore) noteOpenTxRefusal(ctx context.Context, err error) {
	if errors.Is(err, errOutsideOpenTx) {
		f.log.ErrorContext(ctx, "mcpauth: client store statement inside the open token transaction refused")
	}
}

// wrap hands a resolved client to fosite as a providerClient.
func (f *fositeStore) wrap(resolved fosite.Client) (*providerClient, error) {
	c, ok := resolved.(*Client)
	if !ok {
		return nil, fmt.Errorf("mcpauth: resolved client has type %T", resolved)
	}

	return &providerClient{Client: c, audience: f.resource}, nil
}

// ClientAssertionJWTValid implements fosite.ClientManager. It is advisory:
// fosite turns any error from it into a replay refusal, so only a replay is
// passed on. On any other failure SetClientAssertionJWT, whose conditional
// insert is the replay guard, runs next, fails the same way and is reported
// as a server error.
func (f *fositeStore) ClientAssertionJWTValid(ctx context.Context, jti string) error {
	err := f.Store.ClientAssertionJWTValid(ctx, jti)
	if err == nil || errors.Is(err, fosite.ErrJTIKnown) {
		return err
	}

	f.noteOpenTxRefusal(ctx, err)

	f.log.DebugContext(ctx, "mcpauth: advisory jti check failed", slog.Any("error", err))

	return nil
}

// SetClientAssertionJWT implements fosite.ClientManager. A failure of the
// store is tagged so client authentication can tell it from a refused
// assertion; fosite's own errors (a replay, an exp too far ahead) pass as is.
func (f *fositeStore) SetClientAssertionJWT(ctx context.Context, jti string, exp time.Time) error {
	err := f.Store.SetClientAssertionJWT(ctx, jti, exp)
	if err == nil {
		return nil
	}

	f.noteOpenTxRefusal(ctx, err)

	if _, isRFC := errors.AsType[*fosite.RFC6749Error](err); isRFC {
		return err
	}

	return &jtiStoreError{err: err}
}

// providerClient is the client fosite sees. It embeds *Client, so every
// fosite.OpenIDConnectClient method stays visible: fosite refuses
// private_key_jwt for a client that is not one.
type providerClient struct {
	*Client

	// audience is the protected resource, the one audience the client may be granted.
	audience string
	// assertionAlg is the header alg of the assertion being verified; empty
	// outside a token request that carries one.
	assertionAlg string
	// approvedRedirect is the redirect URI the authorization endpoint matched
	// to a registered one; empty outside an authorization request.
	approvedRedirect string
}

var (
	_ fosite.OpenIDConnectClient = (*providerClient)(nil)
	_ fosite.ResponseModeClient  = (*providerClient)(nil)
)

// GetAudience implements fosite.Client. fosite matches a requested audience,
// and the audience a refresh carries over, against this list, exactly
// (fosite.ExactAudienceMatchingStrategy): the resource is the only one.
func (c *providerClient) GetAudience() fosite.Arguments { return fosite.Arguments{c.audience} }

// GetResponseModes implements fosite.ResponseModeClient. fosite refuses any
// explicit response_mode of a client without it; query is the one mode a
// code answer uses, so it is the only one listed.
func (c *providerClient) GetResponseModes() []fosite.ResponseModeType {
	return []fosite.ResponseModeType{fosite.ResponseModeQuery}
}

// GetRedirectURIs implements fosite.Client. fosite matches redirect URIs as
// exact strings, and ignores the port of IP literals only; the URI the
// authorization endpoint already matched (host without case, any port on
// localhost) is added for that one request.
func (c *providerClient) GetRedirectURIs() []string {
	uris := c.Client.GetRedirectURIs()
	if c.approvedRedirect == "" || slices.Contains(uris, c.approvedRedirect) {
		return uris
	}

	return append(slices.Clip(uris), c.approvedRedirect)
}

// GetTokenEndpointAuthSigningAlgorithm implements fosite.OpenIDConnectClient.
// fosite requires the assertion's alg to equal this value exactly, so a
// client that declared no algorithm gets the alg of the assertion at hand.
// Any alg outside allowedSigningAlgs, declared or not, yields "": the
// allow-list is enforced here, in one place.
func (c *providerClient) GetTokenEndpointAuthSigningAlgorithm() string {
	alg := c.SigningAlg
	if alg == "" {
		alg = c.assertionAlg
	}

	if !slices.Contains(allowedSigningAlgs, alg) {
		return ""
	}

	return alg
}

// assertionAudienceConfig widens the audiences a client assertion may name.
// fosite's own configuration offers the token URL only; current drafts of the
// JWT client authentication profile tell clients to name the issuer, so both
// are accepted. Matching is exact: the issuer with a trailing slash is refused.
type assertionAudienceConfig struct {
	*fosite.Config

	audiences []string
}

// GetTokenURLs implements fosite.Configurator.
func (c *assertionAudienceConfig) GetTokenURLs(context.Context) []string {
	return slices.Clone(c.audiences)
}
