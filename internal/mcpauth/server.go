// Package mcpauth is a shared OAuth 2.1 authorization server for remote MCP servers.
package mcpauth

import (
	"context"
	"crypto/hkdf"
	"crypto/sha256"
	"errors"
	"fmt"
	"html/template"
	"log/slog"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/ory/fosite"
	"github.com/ory/fosite/compose"
)

// MinSecretBytes is the shortest Config.Secret, or rotated secret, accepted:
// 32 bytes gives a 256-bit key.
const MinSecretBytes = 32

const (
	// accessTokenTTL bounds a leaked access token; the refresh token renews it.
	accessTokenTTL = time.Hour
	// authCodeTTL is the 10-minute maximum RFC 6749 section 4.1.2 recommends.
	authCodeTTL = 10 * time.Minute
	// tokenKeyInfo labels the HKDF derivation of fosite's HMAC keys from
	// Config.Secret and Config.RotatedSecrets, so those keys differ from any
	// other key derived from the same secrets.
	tokenKeyInfo = "mcpauth fosite hmac" //nolint:gosec // G101: an HKDF label, not a credential
	// tokenKeyBytes is the key size fosite's HMAC-SHA512/256 strategy requires.
	tokenKeyBytes = 32
)

// Server is the authorization server; mount it beside the app's /mcp endpoint.
type Server struct {
	cfg Config
	st  *Store
	up  Upstream
	log *slog.Logger
	// clients resolves CIMD and registered clients.
	clients *ClientResolver
	// keys fetches the key sets named by clients' jwks_uri.
	keys *jwksFetcher
	// registrations is the global budget of registration requests.
	registrations *bucket
	// pendings is the global budget of new pending sign-ins, which are
	// written without authentication.
	pendings *bucket
	// pages holds each page, the package's and the app's, by file name.
	pages map[string]*template.Template
	// brand is the product's identity on the pages; assets are the files they load.
	brand  brandView
	assets pageAssets
	// provider serves the token endpoint; fosite is the same value as its
	// concrete type, whose DefaultClientAuthenticationStrategy
	// authenticateClient delegates to.
	provider fosite.OAuth2Provider
	fosite   *fosite.Fosite
}

// New validates cfg and builds the server.
func New(cfg Config, st *Store, up Upstream) (*Server, error) {
	if err := validateConfig(&cfg); err != nil {
		return nil, err
	}

	if st == nil || up == nil {
		return nil, errors.New("mcpauth: store and upstream are required")
	}

	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}

	if cfg.Metrics == nil {
		cfg.Metrics = noopMetrics{}
	}

	if cfg.Now == nil {
		cfg.Now = time.Now
	}

	st.SetScope(cfg.Scope)
	st.SetGrantEnded(cfg.OnGrantEnded)

	pages, err := parsePages(cfg.PageTemplates)
	if err != nil {
		return nil, err
	}

	assets := newPageAssets(cfg.Branding)

	// Documents and key sets get a guard each, so each has its own fetch budget.
	guard := guardOptions{allowLoopback: cfg.InsecureAllowLoopbackFetch, rootCAs: cfg.InsecureFetchRootCAs}
	docs := newCIMDFetcher(newGuardedClient(guard, cfg.Now), cfg.Now)

	s := &Server{
		cfg: cfg, st: st, up: up, log: cfg.Logger,
		clients: newClientResolver(st, docs, cfg.Logger, cfg.Metrics, cfg.Now),
		keys:    newJWKSFetcher(newGuardedClient(guard, cfg.Now), cfg.Logger, cfg.Metrics, cfg.Now),

		registrations: newBucket(clientCreateRate, clientCreateBurst),
		pendings:      newBucket(pendingRate, pendingBurst),
		pages:         pages,
		brand:         newBrandView(cfg.Issuer, cfg.Branding, assets),
		assets:        assets,
	}

	if err := s.buildProvider(); err != nil {
		return nil, err
	}

	return s, nil
}

// buildProvider composes fosite with the authorization code grant, the
// refresh grant and PKCE, clients resolved through s.clients and
// authenticated by authenticateClient.
func (s *Server) buildProvider() error {
	key, err := deriveTokenKey(s.cfg.Secret)
	if err != nil {
		return err
	}

	// fosite signs with GlobalSecret and verifies with it, then with each
	// rotated key in order.
	rotated := make([][]byte, 0, len(s.cfg.RotatedSecrets))

	for _, secret := range s.cfg.RotatedSecrets {
		k, err := deriveTokenKey(secret)
		if err != nil {
			return err
		}

		rotated = append(rotated, k)
	}

	tokenURL := s.cfg.Issuer + pathToken
	fcfg := &fosite.Config{
		AccessTokenLifespan:            accessTokenTTL,
		AuthorizeCodeLifespan:          authCodeTTL,
		RefreshTokenLifespan:           s.cfg.RefreshTTL,
		GlobalSecret:                   key,
		RotatedGlobalSecrets:           rotated,
		ScopeStrategy:                  fosite.ExactScopeStrategy,
		EnforcePKCE:                    true,
		EnablePKCEPlainChallengeMethod: false,
		// Empty, not nil: every grant gets a refresh token without asking for
		// an offline scope, which MCP clients never request.
		RefreshTokenScopes: []string{},
		// fosite's strict checker refuses private-use schemes, which
		// isAllowedRedirect accepts alongside https and loopback http.
		RedirectSecureChecker: func(_ context.Context, u *url.URL) bool { return isAllowedRedirect(u) },
		TokenURL:              tokenURL,
		AccessTokenIssuer:     s.cfg.Issuer,
		// Debug fields can quote a client document: never send them.
		SendDebugMessagesToClients: false,
		// fosite reads the strategy per request, so the method value may be
		// taken before s.fosite is set.
		ClientAuthenticationStrategy: s.authenticateClient,
		// fosite's default fetcher would bypass the SSRF guard.
		JWKSFetcherStrategy: s.keys,
		// fosite's default matches audiences by URL prefix, which would let
		// a client ask for any resource under Resource; only Resource itself
		// is granted.
		AudienceMatchingStrategy: fosite.ExactAudienceMatchingStrategy,
		// Introspection serves the verifier only: a refresh token is never
		// looked up as a bearer token.
		DisableRefreshTokenValidation: true,
	}

	storage := &fositeStore{Store: s.st, clients: s.clients, log: s.log, resource: s.cfg.Resource}
	provider := compose.Compose(fcfg, storage, compose.NewOAuth2HMACStrategy(fcfg),
		compose.OAuth2AuthorizeExplicitFactory,
		compose.OAuth2RefreshTokenGrantFactory,
		compose.OAuth2TokenRevocationFactory,
		compose.OAuth2TokenIntrospectionFactory,
		compose.OAuth2PKCEFactory,
	)

	f, ok := provider.(*fosite.Fosite)
	if !ok {
		return fmt.Errorf("mcpauth: compose returned %T, want *fosite.Fosite", provider)
	}

	// compose gave f the bare config; fosite reads the accepted assertion
	// audiences from f.Config on each client authentication.
	f.Config = &assertionAudienceConfig{Config: fcfg, audiences: []string{tokenURL, s.cfg.Issuer}}
	s.provider, s.fosite = provider, f

	return nil
}

// deriveTokenKey derives fosite's HMAC key from a secret of Config.Secret or
// Config.RotatedSecrets.
func deriveTokenKey(secret []byte) ([]byte, error) {
	key, err := hkdf.Key(sha256.New, secret, nil, tokenKeyInfo, tokenKeyBytes)
	if err != nil {
		return nil, fmt.Errorf("mcpauth: derive token key: %w", err)
	}

	return key, nil
}

// validateConfig refuses a config New cannot serve, and the test hooks
// outside a test binary. An empty Resource becomes Issuer + "/mcp".
func validateConfig(cfg *Config) error {
	if err := validateIssuer(cfg.Issuer); err != nil {
		return err
	}

	if cfg.Resource == "" {
		cfg.Resource = cfg.Issuer + pathMCP
	}

	if cfg.Resource != cfg.Issuer+pathMCP {
		return fmt.Errorf("mcpauth: resource %q must be the issuer followed by %s", cfg.Resource, pathMCP)
	}

	if cfg.Scope == "" {
		return errors.New("mcpauth: scope is required")
	}

	// fosite reads zero as its own 30-day default and a negative value as
	// never expiring: each product sets its lifetime explicitly.
	if cfg.RefreshTTL <= 0 {
		return errors.New("mcpauth: refresh token lifetime must be positive")
	}

	if err := validateCallbackPath(cfg.CallbackPath); err != nil {
		return err
	}

	if err := validatePageContent(cfg); err != nil {
		return err
	}

	if err := validateSecrets(cfg); err != nil {
		return err
	}

	if cfg.InsecureAllowLoopbackFetch && !testing.Testing() {
		return errors.New("mcpauth: InsecureAllowLoopbackFetch is for tests only")
	}

	if cfg.InsecureFetchRootCAs != nil && !testing.Testing() {
		return errors.New("mcpauth: InsecureFetchRootCAs is for tests only")
	}

	return nil
}

// validateSecrets requires Secret and every rotated secret to hold at least
// MinSecretBytes.
func validateSecrets(cfg *Config) error {
	if len(cfg.Secret) < MinSecretBytes {
		return fmt.Errorf("mcpauth: secret must be at least %d bytes", MinSecretBytes)
	}

	for i, secret := range cfg.RotatedSecrets {
		if len(secret) < MinSecretBytes {
			return fmt.Errorf("mcpauth: rotated secret %d must be at least %d bytes", i, MinSecretBytes)
		}
	}

	return nil
}

// maxPageSentenceRunes bounds the app's sentences on the consent page: long
// enough for one plain sentence, short enough not to push the buttons off a phone.
const maxPageSentenceRunes = 200

// validatePageContent checks what the pages show: the branding links and the
// two lines the app writes on the consent page.
func validatePageContent(cfg *Config) error {
	if err := validateBranding(cfg.Branding); err != nil {
		return err
	}

	if err := validatePlainText("scope sentence", cfg.ScopeSentence, maxPageSentenceRunes); err != nil {
		return err
	}

	return validatePlainText("next step", cfg.NextStep, maxPageSentenceRunes)
}

// validatePlainText accepts empty text or one bounded line of visible text:
// valid UTF-8, no control, format or private-use character, which could
// disguise what the consent page says. html/template escapes the rest.
func validatePlainText(what, text string, maxRunes int) error {
	switch {
	case !utf8.ValidString(text):
		return fmt.Errorf("mcpauth: %s is not valid UTF-8", what)
	case utf8.RuneCountInString(text) > maxRunes:
		return fmt.Errorf("mcpauth: %s is longer than %d characters", what, maxRunes)
	case strings.ContainsFunc(text, func(r rune) bool { return unicode.In(r, unicode.Cc, unicode.Cf, unicode.Co) }):
		return fmt.Errorf("mcpauth: %s holds a control, format or private-use character", what)
	}

	return nil
}

// callbackPathRe is the shape of Config.CallbackPath: a path under /oauth/
// (cookiePath), without the pattern syntax of http.ServeMux.
var callbackPathRe = regexp.MustCompile(`^/oauth/[A-Za-z0-9._~/-]+$`)

// validateCallbackPath accepts a clean path under cookiePath that none of
// the server's own routes uses: the sign-in's binding cookie reaches it.
func validateCallbackPath(p string) error {
	if !callbackPathRe.MatchString(p) || path.Clean(p) != p {
		return fmt.Errorf("mcpauth: callback path %q must be a clean path under %s/", p, cookiePath)
	}

	if slices.Contains([]string{pathAuthorize, pathConsent, pathToken, pathRevoke, pathRegister}, p) ||
		strings.HasPrefix(p+"/", pathAssets) {
		return fmt.Errorf("mcpauth: callback path %q is one of the server's own paths", p)
	}

	return nil
}

// validateIssuer accepts an origin alone: https, or http on a loopback host,
// with no path, query, fragment or userinfo. Every endpoint and the resource
// are built by appending a path to it.
func validateIssuer(issuer string) error {
	u, err := url.Parse(issuer)
	if err != nil || u.Host == "" || u.Opaque != "" || u.User != nil || u.Path != "" ||
		strings.ContainsAny(issuer, "?#") {
		return fmt.Errorf("mcpauth: invalid issuer %q: want an origin alone", issuer)
	}

	switch u.Scheme {
	case "https":
		return nil
	case "http":
		switch u.Hostname() {
		case "localhost", "127.0.0.1", "::1":
			return nil
		}
	}

	return fmt.Errorf("mcpauth: issuer %q must be https or loopback http", issuer)
}

// Mount registers the discovery, authorization, upstream callback, token,
// revocation and registration handlers on mux, and the files the pages load.
func (s *Server) Mount(mux *http.ServeMux) {
	prm := s.resourceMetadataHandler()
	mux.HandleFunc("GET "+pathASMetadata, s.serveASMetadata)
	mux.Handle(pathResourceMetadata, prm)
	mux.Handle(pathResourceMetadata+pathMCP, prm)
	mux.HandleFunc("GET "+pathAuthorize, s.serveAuthorize)
	mux.HandleFunc("POST "+pathConsent, s.serveConsent)
	mux.HandleFunc("GET "+s.cfg.CallbackPath, s.serveCallback)
	mux.HandleFunc("POST "+pathToken, s.serveToken)
	mux.HandleFunc("POST "+pathRevoke, s.serveRevoke)

	if s.cfg.EnableDCR {
		mux.HandleFunc("POST "+pathRegister, s.serveRegister)
	}

	for _, a := range s.assets.all() {
		mux.HandleFunc("GET "+a.path, s.serveAsset(a))
	}
}

// Clients returns the resolver fosite looks clients up with.
func (s *Server) Clients() *ClientResolver { return s.clients }

// ResourceMetadataURL is the RFC 9728 URL that 401 answers on the resource point to.
func (s *Server) ResourceMetadataURL() string {
	return s.cfg.Issuer + pathResourceMetadata
}
