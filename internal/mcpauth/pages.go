package mcpauth

import (
	"bytes"
	"crypto/sha256"
	"embed"
	"encoding/base64"
	"errors"
	"fmt"
	"html/template"
	"io/fs"
	"log/slog"
	"net/http"
	"net/url"
	"path"
	"strings"
	"time"
)

const (
	// Template names: each page file defines "title" and "main", which the
	// "layout" template of templates/layout.html wraps.
	tmplLayout  = "layout"
	tmplConsent = "consent.html"
	tmplError   = "error.html"
	// pageGlob selects page files, the package's and the app's.
	pageGlob = "*.html"

	// headerCSP is the policy of every page: no script at all, styles,
	// fonts and images from the server only, never framed (the consent page
	// is a clickjacking target). No form-action: Chrome applies it to the
	// redirects that follow a form, and the consent form's answer redirects
	// to the upstream and to the client, on any host or a private-use scheme.
	headerCSP = "default-src 'none'; style-src 'self'; font-src 'self'; img-src 'self' data:; " +
		"base-uri 'none'; frame-ancestors 'none'"
	headerNoReferer = "no-referrer"
	mediaTypeHTML   = "text/html; charset=utf-8"

	// restartMCP and restartOther end the error pages: where the user starts
	// again, from the assistant for an MCP sign-in, else where they began.
	restartMCP   = "Start again from your assistant."
	restartOther = "Start the sign-in again."
)

// pageHeaders are the security headers of every page, and of every answer
// an Upstream writes unless it set its own: no script, no framing, no
// caching of a page that carries a sign-in's ids, no Referer.
var pageHeaders = []struct{ name, value string }{
	{"Content-Security-Policy", headerCSP},
	{"X-Frame-Options", "DENY"},
	{"X-Content-Type-Options", "nosniff"},
	{"Referrer-Policy", headerNoReferer},
	{"Cache-Control", cacheControlNoStore},
}

//go:embed templates/*.html
var templatesFS embed.FS

// packagePages are the package's own pages; an app page may not reuse their names.
var packagePages = []string{tmplConsent, tmplError}

// parsePages parses each page, the package's and app's, over its own copy
// of the layout, so every page can define "title" and "main".
func parsePages(app fs.FS) (map[string]*template.Template, error) {
	layout, err := template.ParseFS(templatesFS, "templates/layout.html")
	if err != nil {
		return nil, fmt.Errorf("mcpauth: parse layout: %w", err)
	}

	pages := map[string]*template.Template{}

	for _, name := range packagePages {
		if pages[name], err = parsePage(layout, templatesFS, "templates/"+name); err != nil {
			return nil, err
		}
	}

	if app == nil {
		return pages, nil
	}

	names, err := fs.Glob(app, pageGlob)
	if err != nil {
		return nil, fmt.Errorf("mcpauth: list app pages: %w", err)
	}

	for _, name := range names {
		if _, taken := pages[name]; taken {
			return nil, fmt.Errorf("mcpauth: app page %q has the name of one of the package's pages", name)
		}

		if pages[name], err = parsePage(layout, app, name); err != nil {
			return nil, err
		}
	}

	return pages, nil
}

// parsePage parses the page file at name of fsys over a copy of layout.
func parsePage(layout *template.Template, fsys fs.FS, name string) (*template.Template, error) {
	t, err := layout.Clone()
	if err != nil {
		return nil, fmt.Errorf("mcpauth: copy layout for %s: %w", name, err)
	}

	if _, err := t.ParseFS(fsys, name); err != nil {
		return nil, fmt.Errorf("mcpauth: parse page %s: %w", name, err)
	}

	for _, block := range []string{"title", "main"} {
		if t.Lookup(block) == nil {
			return nil, fmt.Errorf("mcpauth: page %s defines no %q template", path.Base(name), block)
		}
	}

	return t, nil
}

// pageView is what every template receives: the product's identity for the
// layout, and the page's own data.
type pageView struct {
	Brand brandView
	Data  any
	// HasScript makes the layout emit an empty script element, the place
	// where renderPage puts the page's one inline script. It is true only for
	// a page rendered by RenderPageWithScript. The script text itself never
	// goes through the template engine.
	HasScript bool
}

// brandView is the product's identity as the layout shows it.
type brandView struct {
	Product string
	// Initial stands in for the logo when the product has none.
	Initial string
	// SiteURL, PrivacyURL and TermsURL are the footer's links; empty ones
	// are left out.
	SiteURL, PrivacyURL, TermsURL string
	// The versioned URLs of the assets; empty when the product has none.
	StylesHref, TokensHref, FontHref, LogoHref string
}

// newBrandView names the product, after the issuer's host when the
// branding has no name.
func newBrandView(issuer string, b Branding, a pageAssets) brandView {
	product := strings.TrimSpace(b.ProductName)
	if product == "" {
		if u, err := url.Parse(issuer); err == nil {
			product = u.Hostname()
		}
	}

	return brandView{
		Product: product, Initial: displayInitial(product),
		SiteURL: b.SiteURL, PrivacyURL: b.PrivacyURL, TermsURL: b.TermsURL,
		StylesHref: a.styles.href(), TokensHref: a.tokens.href(), FontHref: a.font.href(), LogoHref: a.logo.href(),
	}
}

// validateBranding accepts empty links or absolute http(s) URLs without
// userinfo: the footer links to them.
func validateBranding(b Branding) error {
	// A slice, not a map: the error names the first bad URL in a fixed order.
	for _, link := range []struct{ name, raw string }{
		{"site", b.SiteURL}, {"privacy", b.PrivacyURL}, {"terms", b.TermsURL},
	} {
		name, raw := link.name, link.raw
		if raw == "" {
			continue
		}

		u, err := url.Parse(raw)
		if err != nil || (u.Scheme != schemeHTTPS && u.Scheme != schemeHTTP) || u.Host == "" || u.User != nil {
			return fmt.Errorf("mcpauth: branding %s URL %q must be an absolute http(s) URL", name, raw)
		}
	}

	return nil
}

// consentView is the data of the consent page.
type consentView struct {
	// ClientName is the client's name as displayClientName shows it.
	ClientName string
	// ClientInitial stands in for the client's logo; empty for a name
	// without a letter or digit.
	ClientInitial string
	ScopeSentence string
	// NextStep is the line under the buttons; empty omits it.
	NextStep string
	// RedirectTo names where the browser goes back to, in ASCII: the host of
	// an http(s) redirect, scheme://host for a private-use one.
	RedirectTo string
	// Action, Pending and CSRF make up the form.
	Action, Pending, CSRF string
}

// errorPage is an error shown in the user's browser instead of a redirect
// to the client.
type errorPage struct {
	status  int
	Title   string
	Message string
	// retryAfter, when set, is sent as Retry-After.
	retryAfter time.Duration
}

var (
	pageExpired = &errorPage{
		status: http.StatusBadRequest, Title: "Sign-in expired",
		Message: "This sign-in request expired or was already used. " + restartMCP,
	}
	pageBadSession = &errorPage{
		status: http.StatusBadRequest, Title: "Sign-in not verified",
		Message: "This sign-in was not started in this browser, or its session cookie is missing. " + restartMCP,
	}
	pageInternal = &errorPage{
		status: http.StatusInternalServerError, Title: "Something went wrong",
		Message: "The server could not complete the sign-in. Try again in a moment.",
	}
	pageUpstreamFailed = &errorPage{
		status: http.StatusBadGateway, Title: "Sign-in failed",
		Message: "The sign-in could not be completed. " + restartMCP,
	}
	pageStepFailed = &errorPage{
		status: http.StatusBadRequest, Title: "Sign-in not completed",
		Message: "The sign-in could not be completed. " + restartMCP,
	}
	pageDeclined = &errorPage{
		status: http.StatusForbidden, Title: "Access declined",
		Message: "You declined access, so nothing was connected. " + restartMCP,
	}
	pageUnknownClient = &errorPage{
		status: http.StatusBadRequest, Title: "Unknown application",
		Message: "This application is not registered with this server, or its metadata could not be fetched.",
	}
	pageInvalidRedirect = &errorPage{
		status: http.StatusBadRequest, Title: "Invalid redirect",
		Message: "The application asked to return to an address it did not register, or one that is not allowed.",
	}
	pageMalformed = &errorPage{
		status: http.StatusBadRequest, Title: "Invalid request",
		Message: "The authorization request is malformed: a parameter is repeated or too long.",
	}
	pageResponseMode = &errorPage{
		status: http.StatusBadRequest, Title: "Unsupported request",
		Message: "This server only returns authorization responses in the query string.",
	}
	pageBadForm = &errorPage{
		status: http.StatusBadRequest, Title: "Bad request",
		Message: "The form could not be read.",
	}
)

// busyPage is shown when the global sign-in budget is spent.
func busyPage(retry time.Duration) *errorPage {
	return &errorPage{
		status: http.StatusTooManyRequests, Title: "Too many sign-ins",
		Message:    "The server is receiving too many sign-in requests. Wait a moment, then start again from your assistant.",
		retryAfter: retry,
	}
}

// forKind words pg for a sign-in of kind: one of the app's own kinds is not
// restarted from an assistant.
func (pg *errorPage) forKind(kind string) *errorPage {
	if kind == KindMCP {
		return pg
	}

	c := *pg
	c.Message = strings.ReplaceAll(c.Message, restartMCP, restartOther)

	return &c
}

// errUnknownPage reports a RenderPage call naming no page.
var errUnknownPage = errors.New("mcpauth: unknown page")

// RenderPage renders the page name, one of the package's or of
// Config.PageTemplates, with data in the shared layout and with the pages'
// security headers. The page is rendered in full before anything is sent,
// so a template error never sends half a page.
func (s *Server) RenderPage(w http.ResponseWriter, r *http.Request, status int, name string, data any) {
	s.renderPage(w, r, status, name, data, "")
}

// RenderPageWithScript is RenderPage for a page that needs one inline
// script. The page CSP gains that script's SHA-256 hash and connect-src
// 'self', so the browser runs this exact text and nothing else, and the
// script may only fetch from this server. script is fixed code the app
// ships: never build it from request data.
func (s *Server) RenderPageWithScript(w http.ResponseWriter, r *http.Request, status int, name string, data any, script string) {
	s.renderPage(w, r, status, name, data, script)
}

func (s *Server) renderPage(w http.ResponseWriter, r *http.Request, status int, name string, data any, script string) {
	var buf bytes.Buffer

	err := errUnknownPage
	if t, ok := s.pages[name]; ok {
		err = t.ExecuteTemplate(&buf, tmplLayout, pageView{Brand: s.brand, Data: data, HasScript: script != ""})
	}

	if err == nil && script != "" {
		err = placeScript(&buf, script)
	}

	if err != nil {
		s.log.ErrorContext(r.Context(), "mcpauth: render page", slog.String("template", name), slog.Any("error", err))
		http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)

		return
	}

	setPageHeaders(w.Header())

	if script != "" {
		w.Header().Set("Content-Security-Policy", scriptCSP(script))
	}

	w.WriteHeader(status)

	if _, err := buf.WriteTo(w); err != nil {
		s.log.DebugContext(r.Context(), "mcpauth: write page", slog.Any("error", err))
	}
}

// scriptPlaceholder is the empty script element the layout emits for a page
// with a script. The layout cannot carry the script itself: html/template
// would quote it as a JavaScript string, and handing it over as template.JS
// would be a trusted-type conversion of a function argument.
const scriptPlaceholder = "<script></script>"

// errScriptPlaceholder reports a layout that did not emit exactly one
// placeholder: the script would be missing or doubled.
var errScriptPlaceholder = errors.New("mcpauth: page does not carry exactly one script placeholder")

// placeScript puts script in the placeholder of the rendered page in buf. The
// page data cannot forge a second placeholder: html/template escapes every
// "<" it writes.
func placeScript(buf *bytes.Buffer, script string) error {
	if bytes.Count(buf.Bytes(), []byte(scriptPlaceholder)) != 1 {
		return errScriptPlaceholder
	}

	page := bytes.Replace(buf.Bytes(), []byte(scriptPlaceholder), []byte("<script>"+script+"</script>"), 1)
	buf.Reset()
	_, err := buf.Write(page)

	return err
}

// scriptCSP is the page CSP plus permission for script alone, by hash, and
// for requests to this server.
func scriptCSP(script string) string {
	sum := sha256.Sum256([]byte(script))

	return headerCSP + "; script-src 'sha256-" + base64.StdEncoding.EncodeToString(sum[:]) + "'; connect-src 'self'"
}

// renderError shows pg.
func (s *Server) renderError(w http.ResponseWriter, r *http.Request, pg *errorPage) {
	if pg.retryAfter > 0 {
		w.Header().Set(headerRetryAfter, retryAfterValue(pg.retryAfter))
	}

	s.RenderPage(w, r, pg.status, tmplError, pg)
}

// setPageHeaders sets the content type and the security headers of a page.
func setPageHeaders(h http.Header) {
	h.Set("Content-Type", mediaTypeHTML)

	for _, ph := range pageHeaders {
		h.Set(ph.name, ph.value)
	}
}

// setMissingPageHeaders adds each security header of the pages that h does
// not already carry: an app's answer keeps its own choices.
func setMissingPageHeaders(h http.Header) {
	for _, ph := range pageHeaders {
		if len(h.Values(ph.name)) == 0 {
			h.Set(ph.name, ph.value)
		}
	}
}
