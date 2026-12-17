package mcpauth

import (
	"crypto/x509"
	"io/fs"
	"log/slog"
	"time"
)

// Config holds the per-product settings of the authorization server.
type Config struct {
	// Issuer is the public origin: https, or http on a loopback host, with
	// no path, query or fragment.
	Issuer string
	// Resource is the protected resource identifier and the audience of
	// every token: Issuer + "/mcp", the only value New accepts. Empty selects it.
	Resource string
	// Scope is the single scope the product grants.
	Scope string
	// ScopeSentence is the plain sentence the consent page shows for Scope:
	// one bounded line of plain text, rendered escaped.
	ScopeSentence string
	// NextStep is the muted line under the consent buttons that says what
	// follows Allow, such as "Next, Google asks you to sign in." Bounded plain
	// text, rendered escaped; empty omits the line.
	NextStep string
	// RefreshTTL is how long a refresh token stays valid. Each refresh
	// issues a new one valid as long again, so a user who connects at least
	// once per RefreshTTL stays signed in. Required: New refuses zero or less.
	RefreshTTL time.Duration
	// EnableDCR turns on POST /oauth/register.
	EnableDCR bool
	// CallbackPath is the path of the upstream callback, such as
	// /oauth/google/callback. It must sit under /oauth/, where the sign-in
	// cookie is sent.
	CallbackPath string
	// Branding styles the consent and error pages.
	Branding Branding
	// PageTemplates holds the app's own pages for Server.RenderPage, one
	// *.html file each at its root, named by file name. A page defines a
	// "title" and a "main" template, which the shared layout wraps; it reads
	// RenderPage's data as .Data and the product's identity as .Brand.
	// Optional; a name of the package's own pages is refused.
	PageTemplates fs.FS
	// Secret keys the HMAC that signs authorization codes, access tokens and
	// refresh tokens (through a key derived by HKDF); at least MinSecretBytes.
	// It keys nothing else: the sign-in binding cookie and its CSRF value are
	// random.
	Secret []byte
	// RotatedSecrets holds earlier values of Secret, newest first; may be
	// empty. Tokens signed under one of them still verify, so replacing
	// Secret signs nobody out while its old value stays listed; new tokens
	// are always signed with Secret. Each is at least MinSecretBytes.
	RotatedSecrets [][]byte
	// OnGrantEnded, when set, is told that a user no longer holds any live
	// token of a client: the client was revoked, a refresh token was reused,
	// or the last token expired. See GrantEndedFunc.
	OnGrantEnded GrantEndedFunc
	// Logger receives structured logs; nil selects slog.Default.
	Logger *slog.Logger
	// Metrics records client-auth, key-set, document and grant outcomes; nil selects a no-op.
	Metrics Metrics
	// Now is the clock; nil selects time.Now.
	Now func() time.Time
	// InsecureAllowLoopbackFetch lets the CIMD and key-set fetchers reach loopback
	// hosts. It exists for tests only: New refuses it outside a test binary.
	InsecureAllowLoopbackFetch bool
	// InsecureFetchRootCAs replaces the system roots the CIMD and key-set
	// fetchers trust, so a test can serve documents over TLS from a local
	// host. It exists for tests only: New refuses it outside a test binary.
	InsecureFetchRootCAs *x509.CertPool
}

// Branding carries the product identity shown on the consent and error
// pages, taken from the product's website. Every field is optional.
type Branding struct {
	// ProductName heads every page; the issuer's host when empty.
	ProductName string
	// SiteURL, PrivacyURL and TermsURL are the website's home, privacy
	// policy and terms: absolute http(s) URLs the pages link to.
	SiteURL    string
	PrivacyURL string
	TermsURL   string
	// TokensCSS is the site's design tokens, embedded byte-identical. The
	// pages read the custom properties the README lists.
	TokensCSS []byte
	// FontWOFF2 is the site's text font, a variable WOFF2 font with a weight
	// axis covering 400 to 700, served by the authorization server itself.
	FontWOFF2 []byte
	// LogoSVG is the site's logo, shown in the header and as the favicon.
	LogoSVG []byte
}

// The grant types the token endpoint serves, the only ones an MCP client
// needs; Metrics.Grant receives one of them.
const (
	GrantAuthorizationCode = "authorization_code"
	GrantRefreshToken      = "refresh_token"
)

// Metrics is the recorder the package reports to; the app maps it onto its own registry.
type Metrics interface {
	ClientAuth(result string)
	KeySetFetch(result string)
	DocumentRefused(reason string)
	// Grant records one token response; kind is its grant type,
	// GrantAuthorizationCode or GrantRefreshToken.
	Grant(kind string)
}

// noopMetrics is the default recorder.
type noopMetrics struct{}

func (noopMetrics) ClientAuth(string)      {}
func (noopMetrics) KeySetFetch(string)     {}
func (noopMetrics) DocumentRefused(string) {}
func (noopMetrics) Grant(string)           {}
