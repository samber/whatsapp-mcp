package mcpauth_test

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"testing"
	"testing/fstest"
	"unicode/utf8"

	"github.com/samber/whatsapp-mcp/internal/mcpauth"
	"github.com/samber/whatsapp-mcp/internal/mcpauth/conformance"
)

const (
	pagesSiteURL = "https://site.example.com"
	pagesProduct = "Test Contacts"
	pagesDesign  = ":root{--desk:#fafafa}"
	pagesFont    = "wOF2 test font"
	pagesLogo    = `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 32 32"><rect width="32" height="32"/></svg>`
	// maxShownName is the most characters of a client name the consent page shows.
	maxShownName = 80
	// appPage is the app's own template in the layout tests.
	appPage = "email.html"
	// flowRedirectHost is the host of flowRedirect, as the consent page shows it.
	flowRedirectHost = "client.example.com"
	// clientName is a plain client name the sanitiser leaves alone.
	clientName = "Claude"
	// pagesIssuer is the issuer of servers built only to check New.
	pagesIssuer = "https://mcp.example.com"
)

// pagesConfig is a valid config of a server built only to check New.
func pagesConfig() mcpauth.Config {
	return mcpauth.Config{
		Issuer: pagesIssuer, Scope: "s", Secret: []byte(strings.Repeat("k", mcpauth.MinSecretBytes)),
		CallbackPath: "/oauth/google/callback", RefreshTTL: flowRefreshTTL,
	}
}

// pagesBranding is a product identity with every field set.
func pagesBranding() mcpauth.Branding {
	return mcpauth.Branding{
		ProductName: pagesProduct,
		SiteURL:     pagesSiteURL,
		PrivacyURL:  pagesSiteURL + "/privacy",
		TermsURL:    pagesSiteURL + "/terms",
		TokensCSS:   []byte(pagesDesign),
		FontWOFF2:   []byte(pagesFont),
		LogoSVG:     []byte(pagesLogo),
	}
}

func withBranding(c *mcpauth.Config) { c.Branding = pagesBranding() }

// saveClient stores a DCR client named name with the flow redirect URI.
func saveClient(t *testing.T, env *flowEnv, id, name, redirect string) {
	t.Helper()

	if err := mcpauth.OpenStore(env.db, nil).SaveClient(context.Background(), &mcpauth.Client{
		ID: id, Source: mcpauth.ClientSourceDCR, Name: name, RedirectURIs: []string{redirect},
	}); err != nil {
		t.Fatalf("SaveClient: %v", err)
	}
}

var (
	// hostRe finds the text of the element that names where the redirect goes.
	hostRe = regexp.MustCompile(`class="host"[^>]*>(?:\s*<svg.*?</svg>)?\s*([^<]*?)\s*<`)
	// nameRe finds every rendering of the client name.
	nameRe = regexp.MustCompile(`<span class="name">([^<]*)</span>`)
	// refRe finds every URL a page makes the browser load or follow.
	refRe = regexp.MustCompile(`\s(?:href|src|action)="([^"]*)"`)
	// eventAttrRe finds an inline event handler such as onclick=.
	eventAttrRe = regexp.MustCompile(`\son[a-z]+=`)
	// cssURLRe finds every url() of a stylesheet.
	cssURLRe = regexp.MustCompile(`url\(\s*['"]?([^'")]*)`)
)

// shownHost returns the host the consent page names as the redirect target.
func shownHost(t *testing.T, page conformance.Answer) string {
	t.Helper()

	m := hostRe.FindStringSubmatch(page.Body)
	if m == nil {
		t.Fatalf("consent page has no host element: %s", page.Body)
	}

	return m[1]
}

// pageRefs returns the URLs a page references.
func pageRefs(body string) []string {
	var refs []string
	for _, m := range refRe.FindAllStringSubmatch(body, -1) {
		refs = append(refs, strings.ReplaceAll(m[1], "&amp;", "&"))
	}

	return refs
}

// fetch returns the status, headers and body of a GET on the test server.
func fetch(t *testing.T, base, path string) (int, http.Header, []byte) {
	t.Helper()

	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, base+path, nil)
	if err != nil {
		t.Fatalf("request %s: %v", path, err)
	}

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET %s: %v", path, err)
	}

	defer func() { _ = resp.Body.Close() }()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}

	return resp.StatusCode, resp.Header, body
}

// wantPageHeaders asserts the security headers of a page.
func wantPageHeaders(t *testing.T, what string, h http.Header) {
	t.Helper()

	csp := h.Get("Content-Security-Policy")
	for _, want := range []string{
		"default-src 'none'", "style-src 'self'", "font-src 'self'", "img-src 'self' data:", "frame-ancestors 'none'",
	} {
		if !strings.Contains(csp, want) {
			t.Errorf("%s: Content-Security-Policy %q lacks %q", what, csp, want)
		}
	}

	// No script at all; no form-action, which would block the redirects that
	// follow the consent form to the upstream and to the client.
	for _, absent := range []string{"script-src", "form-action", "unsafe-inline"} {
		if strings.Contains(csp, absent) {
			t.Errorf("%s: Content-Security-Policy %q holds %q", what, csp, absent)
		}
	}

	for name, want := range map[string]string{
		"X-Frame-Options": "DENY", "Referrer-Policy": "no-referrer", "X-Content-Type-Options": "nosniff",
		"Cache-Control": "no-store",
	} {
		if got := h.Get(name); got != want {
			t.Errorf("%s: %s = %q, want %q", what, name, got, want)
		}
	}
}

func TestPages_SecurityHeaders(t *testing.T) {
	t.Parallel()

	const stepMark = "step page"

	env := newFlowEnv(t, func(w http.ResponseWriter, _ *http.Request, _ *mcpauth.Pending) (mcpauth.FinishResult, error) {
		writeBody(t, w, stepMark)

		return mcpauth.FinishResult{AppStep: true}, nil
	}, withBranding)
	b := conformance.NewBrowser(t, env.srv.URL)

	consent := b.Get(env.authorizeURL(flowClientID, flowRedirect))
	if consent.Status != http.StatusOK {
		t.Fatalf("authorize = %d, want the consent page", consent.Status)
	}

	wantPageHeaders(t, "consent page", consent.Header)
	wantPageHeaders(t, "error page", b.Get(env.authorizeURL("unknown-client", flowRedirect)).Header)

	// The app's step page, written through the upstream seam, gets the same headers.
	step := b.Follow(b.Consent(consent, conformance.ActionApprove))
	if step.Body != stepMark {
		t.Fatalf("callback answer = %d %q, want the app's step page", step.Status, step.Body)
	}

	wantPageHeaders(t, "app step page", step.Header)
}

func TestPages_AppHeadersKept(t *testing.T) {
	t.Parallel()

	const appCSP = "default-src 'self'"

	env := newFlowEnv(t, func(w http.ResponseWriter, _ *http.Request, _ *mcpauth.Pending) (mcpauth.FinishResult, error) {
		w.Header().Set("Content-Security-Policy", appCSP)
		writeBody(t, w, "step")

		return mcpauth.FinishResult{AppStep: true}, nil
	})
	b := conformance.NewBrowser(t, env.srv.URL)

	step := env.approve(t, b)
	if got := step.Header.Values("Content-Security-Policy"); !slices.Equal(got, []string{appCSP}) {
		t.Errorf("app step Content-Security-Policy = %q, want the app's own %q only", got, appCSP)
	}

	if got := step.Header.Get("X-Frame-Options"); got != "DENY" {
		t.Errorf("app step X-Frame-Options = %q, want the default DENY", got)
	}
}

func TestPages_ConsentShowsClientHost(t *testing.T) {
	t.Parallel()

	env := newFlowEnv(t, finishAs("user-1"), withBranding)
	b := conformance.NewBrowser(t, env.srv.URL)

	if got := shownHost(t, b.Get(env.authorizeURL(flowClientID, flowRedirect))); got != flowRedirectHost {
		t.Errorf("consent host = %q, want %s", got, flowRedirectHost)
	}

	// A name that looks like another host never hides where the code goes.
	const impostor = "https://evil.example/callback"

	saveClient(t, env, "impostor", "claude.ai", impostor)

	page := b.Get(env.authorizeURL("impostor", impostor))
	if got := shownHost(t, page); got != "evil.example" {
		t.Errorf("consent host of a client named claude.ai = %q, want evil.example", got)
	}

	if names := nameRe.FindAllStringSubmatch(page.Body, -1); len(names) == 0 || names[0][1] != "claude.ai" {
		t.Errorf("client names shown = %q, want claude.ai", names)
	}

	const cursor = "cursor://anysphere.cursor-mcp/oauth/callback"

	saveClient(t, env, "cursor", "Cursor", cursor)

	if got := shownHost(t, b.Get(env.authorizeURL("cursor", cursor))); got != "cursor://anysphere.cursor-mcp" {
		t.Errorf("consent host of a private-use redirect = %q, want cursor://anysphere.cursor-mcp", got)
	}
}

// TestPages_HostileClientName shows a client name built to disguise the
// client escaped, stripped and cut, next to its host in ASCII.
func TestPages_HostileClientName(t *testing.T) {
	t.Parallel()

	t.Run("consent page", hostileNameOnConsentPage)
	t.Run("names", hostileNameRules)
	t.Run("hosts", hostileHostRules)
}

func hostileNameOnConsentPage(t *testing.T) {
	t.Parallel()

	// hidden are bidi overrides and isolates, zero-width characters and a BOM.
	hidden := []string{"\u202e", "\u202d", "\u2066", "\u2069", "\u200b", "\u200d", "\u2060", "\ufeff", "\u00ad", "\u061c"}

	env := newFlowEnv(t, finishAs("user-1"), withBranding)
	name := "\u202eEvil\u200b \u2066Corp\u2069\ufeff<img src=x>" + strings.Repeat("A", 300)
	saveClient(t, env, "hostile", name, flowRedirect)

	page := conformance.NewBrowser(t, env.srv.URL).Get(env.authorizeURL("hostile", flowRedirect))
	if page.Status != http.StatusOK {
		t.Fatalf("authorize = %d, want the consent page: %s", page.Status, page.Body)
	}

	for _, r := range hidden {
		if strings.Contains(page.Body, r) {
			t.Errorf("consent page holds %U", []rune(r)[0])
		}
	}

	if strings.Contains(page.Body, "<img src=x>") {
		t.Errorf("consent page renders the client name as markup")
	}

	names := nameRe.FindAllStringSubmatch(page.Body, -1)
	if len(names) == 0 {
		t.Fatalf("consent page shows no client name: %s", page.Body)
	}

	for _, m := range names {
		shown := strings.ReplaceAll(strings.ReplaceAll(m[1], "&lt;", "<"), "&gt;", ">")
		if n := utf8.RuneCountInString(shown); n > maxShownName || !strings.HasPrefix(shown, "Evil Corp<img src=x>AAA") {
			t.Errorf("shown name %q (%d characters), want Evil Corp... cut to at most %d", shown, n, maxShownName)
		}
	}

	if got := shownHost(t, page); got != flowRedirectHost {
		t.Errorf("consent host = %q, want %s", got, flowRedirectHost)
	}
}

func hostileNameRules(t *testing.T) {
	t.Parallel()

	for in, want := range map[string]string{
		clientName:                                  clientName,
		"  Claude\tDesktop\n":                       "Claude Desktop",
		"\u202eedualC":                              "edualC",
		"Cl\u200bau\u200dde\u2060":                  "Claude",
		"\u2066\u2067\u2068x\u2069\u202c":           "x",
		"\u202e\u200b":                              "",
		"\u3164\u115f\u1160\uffa0":                  "",
		"Cl\u3164a\u034fude\ue000":                  "Claude",
		"\u0301\u0301":                              "",
		"\u2800\u2800":                              "",
		" \u2800 \u0301":                            "",
		"\u2800Claude":                              "\u2800Claude",
		"Zalgo\u0301\u0302\u0303\u0304\u0305\u0306": "Zalgo\u0301\u0302\u0303\u0304",
		"bad\xffutf8":                               "badutf8",
		strings.Repeat("\u00e9", 100):               strings.Repeat("\u00e9", maxShownName-1) + "\u2026",
	} {
		if got := mcpauth.DisplayClientName(in); got != want {
			t.Errorf("DisplayClientName(%q) = %q, want %q", in, got, want)
		}
	}
}

func hostileHostRules(t *testing.T) {
	t.Parallel()

	for raw, want := range map[string]string{
		"https://Client.Example.com/cb":          flowRedirectHost,
		"https://b\u00fccher.example/cb":         "xn--bcher-kva.example",
		"https://\u0430pple.com/cb":              "xn--pple-43d.com",
		"http://127.0.0.1:8080/cb":               "127.0.0.1",
		"cursor://anysphere.cursor-mcp/callback": "cursor://anysphere.cursor-mcp",
		"com.example.app:/callback":              "com.example.app",
	} {
		u, err := url.Parse(raw)
		if err != nil {
			t.Fatalf("parse %q: %v", raw, err)
		}

		got := mcpauth.RedirectDisplayHost(u)
		if got != want {
			t.Errorf("RedirectDisplayHost(%q) = %q, want %q", raw, got, want)
		}

		if strings.ContainsFunc(got, func(r rune) bool { return r >= utf8.RuneSelf }) {
			t.Errorf("RedirectDisplayHost(%q) = %q holds a non-ASCII character", raw, got)
		}
	}
}

// wantOwnRefs asserts that every URL of a page is on the issuer's origin or the product's website.
func wantOwnRefs(t *testing.T, what, issuer, body string) {
	t.Helper()

	refs := pageRefs(body)
	if len(refs) == 0 {
		t.Fatalf("%s references nothing: %s", what, body)
	}

	for _, ref := range refs {
		own := (strings.HasPrefix(ref, "/") && !strings.HasPrefix(ref, "//")) ||
			strings.HasPrefix(ref, issuer+"/") || ref == pagesSiteURL || strings.HasPrefix(ref, pagesSiteURL+"/")
		if !own {
			t.Errorf("%s references %q, outside the issuer and the product's website", what, ref)
		}
	}
}

func TestPages_NoThirdPartyURL(t *testing.T) {
	t.Parallel()

	env := newFlowEnv(t, finishAs("user-1"), withBranding)
	b := conformance.NewBrowser(t, env.srv.URL)

	consent := b.Get(env.authorizeURL(flowClientID, flowRedirect))
	wantOwnRefs(t, "consent page", env.srv.URL, consent.Body)
	wantOwnRefs(t, "error page", env.srv.URL, b.Get(env.authorizeURL("unknown-client", flowRedirect)).Body)

	for _, want := range []string{pagesSiteURL + "/privacy", pagesSiteURL + "/terms"} {
		if !slices.Contains(pageRefs(consent.Body), want) {
			t.Errorf("consent page does not link %s", want)
		}
	}

	for _, ref := range pageRefs(consent.Body) {
		if !strings.HasSuffix(strings.SplitN(ref, "?", 2)[0], ".css") {
			continue
		}

		status, _, css := fetch(t, env.srv.URL, ref)
		if status != http.StatusOK {
			t.Fatalf("GET %s = %d", ref, status)
		}

		for _, m := range cssURLRe.FindAllStringSubmatch(string(css), -1) {
			if u := m[1]; strings.Contains(u, "//") || (strings.HasPrefix(u, "/") && !strings.HasPrefix(u, "/oauth/")) {
				t.Errorf("%s loads %q, outside the issuer", ref, u)
			}
		}

		if strings.Contains(string(css), "@import") {
			t.Errorf("%s imports another stylesheet", ref)
		}
	}
}

// TestPages_NoInlineCode pins what the page CSP would silently block: inline
// scripts, style elements and style attributes.
func TestPages_NoInlineCode(t *testing.T) {
	t.Parallel()

	env := newFlowEnv(t, finishAs("user-1"), withBranding)
	b := conformance.NewBrowser(t, env.srv.URL)

	for what, body := range map[string]string{
		"consent page": b.Get(env.authorizeURL(flowClientID, flowRedirect)).Body,
		"error page":   b.Get(env.authorizeURL("unknown-client", flowRedirect)).Body,
	} {
		for _, banned := range []string{"<script", "<style", " style="} {
			if strings.Contains(body, banned) {
				t.Errorf("%s holds %q, which the page CSP blocks", what, banned)
			}
		}

		if eventAttrRe.MatchString(body) {
			t.Errorf("%s holds an event handler attribute, which the page CSP blocks", what)
		}
	}
}

func TestPages_Assets(t *testing.T) {
	t.Parallel()

	env := newFlowEnv(t, finishAs("user-1"), withBranding)
	consent := conformance.NewBrowser(t, env.srv.URL).Get(env.authorizeURL(flowClientID, flowRedirect))

	for path, want := range map[string]struct{ body, mediaType string }{
		"/oauth/assets/tokens.css": {pagesDesign, "text/css"},
		"/oauth/assets/font.woff2": {pagesFont, "font/woff2"},
		"/oauth/assets/logo.svg":   {pagesLogo, "image/svg+xml"},
		"/oauth/assets/pages.css":  {"", "text/css"},
	} {
		i := slices.IndexFunc(pageRefs(consent.Body), func(r string) bool { return strings.HasPrefix(r, path+"?v=") })
		if i < 0 {
			t.Errorf("consent page does not reference %s with a version", path)
			continue
		}

		ref := pageRefs(consent.Body)[i]

		status, h, body := fetch(t, env.srv.URL, ref)
		if status != http.StatusOK || (want.body != "" && string(body) != want.body) || len(body) == 0 {
			t.Errorf("GET %s = %d %q, want the branding's bytes", ref, status, body)
		}

		if ct := h.Get("Content-Type"); !strings.HasPrefix(ct, want.mediaType) {
			t.Errorf("GET %s Content-Type = %q, want %s", ref, ct, want.mediaType)
		}

		if cc := h.Get("Cache-Control"); !strings.Contains(cc, "max-age=31536000") || !strings.Contains(cc, "immutable") {
			t.Errorf("GET %s Cache-Control = %q, want a year, immutable", ref, cc)
		}

		if h.Get("X-Content-Type-Options") != "nosniff" {
			t.Errorf("GET %s lacks nosniff", ref)
		}
	}
}

// TestPages_NoAssetsWithoutBranding serves no tokens, font or logo for a
// product without them, and its pages name none.
func TestPages_NoAssetsWithoutBranding(t *testing.T) {
	t.Parallel()

	bare := newFlowEnv(t, finishAs("user-1"))
	page := conformance.NewBrowser(t, bare.srv.URL).Get(bare.authorizeURL(flowClientID, flowRedirect))

	for _, path := range []string{"/oauth/assets/font.woff2", "/oauth/assets/logo.svg", "/oauth/assets/tokens.css"} {
		if strings.Contains(page.Body, path) {
			t.Errorf("page without branding references %s", path)
		}

		if status, _, _ := fetch(t, bare.srv.URL, path); status != http.StatusNotFound {
			t.Errorf("GET %s without branding = %d, want 404", path, status)
		}
	}
}

func TestPages_ErrorPageInLayout(t *testing.T) {
	t.Parallel()

	env := newFlowEnv(t, finishAs("user-1"), withBranding)
	page := conformance.NewBrowser(t, env.srv.URL).Get(env.authorizeURL("unknown-client", flowRedirect))

	for _, want := range []string{"Unknown application", pagesProduct, pagesSiteURL + "/privacy", "/oauth/assets/pages.css"} {
		if !strings.Contains(page.Body, want) {
			t.Errorf("error page lacks %q: %s", want, page.Body)
		}
	}
}

// TestPages_RenderPageWithScript: a page rendered with a script carries it
// once, allowed by its hash alone; RenderPage never adds a script.
func TestPages_RenderPageWithScript(t *testing.T) {
	t.Parallel()

	const script = "document.title = 'x';"

	pages := fstest.MapFS{appPage: {Data: []byte(`{{define "title"}}T{{end}}{{define "main"}}<p>{{.Data}}</p>{{end}}`)}}
	env := newFlowEnv(t, finishAs("user-1"), withBranding, func(c *mcpauth.Config) { c.PageTemplates = pages })
	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/oauth/app/step", nil)

	withScript := httptest.NewRecorder()
	env.as.RenderPageWithScript(withScript, req, http.StatusOK, appPage, "d", script)

	if !strings.Contains(withScript.Body.String(), "<script>"+script+"</script>") {
		t.Errorf("page lacks its script: %s", withScript.Body)
	}

	sum := sha256.Sum256([]byte(script))
	csp := withScript.Header().Get("Content-Security-Policy")

	for _, want := range []string{"default-src 'none'", "script-src 'sha256-" + base64.StdEncoding.EncodeToString(sum[:]) + "'", "connect-src 'self'", "frame-ancestors 'none'"} {
		if !strings.Contains(csp, want) {
			t.Errorf("CSP %q lacks %q", csp, want)
		}
	}

	if strings.Contains(csp, "unsafe-") {
		t.Errorf("CSP %q allows unsafe script", csp)
	}

	plain := httptest.NewRecorder()
	env.as.RenderPage(plain, req, http.StatusOK, appPage, "d")

	if strings.Contains(plain.Body.String(), "<script") {
		t.Errorf("RenderPage added a script: %s", plain.Body)
	}

	wantPageHeaders(t, "plain app page", plain.Header())
}

func TestPages_AppPageUsesLayout(t *testing.T) {
	t.Parallel()

	const field = "app-field-7c2"

	pages := fstest.MapFS{appPage: {Data: []byte(
		`{{define "title"}}Your e-mail{{end}}{{define "main"}}<form method="post" action="/oauth/app/step"><p>{{.Data}}</p></form>{{end}}`,
	)}}
	env := newFlowEnv(t, finishAs("user-1"), withBranding, func(c *mcpauth.Config) { c.PageTemplates = pages })

	rec := httptest.NewRecorder()
	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/oauth/app/step", nil)
	env.as.RenderPage(rec, req, http.StatusOK, appPage, field)

	body := rec.Body.String()
	for _, want := range []string{field, "Your e-mail", pagesProduct, "/oauth/assets/pages.css", pagesSiteURL + "/terms"} {
		if !strings.Contains(body, want) {
			t.Errorf("app page lacks %q: %s", want, body)
		}
	}

	wantPageHeaders(t, "app page", rec.Header())

	// An app page without "title" or "main" cannot be laid out.
	for name, page := range map[string]string{
		"no main":  `{{define "title"}}x{{end}}`,
		"no title": `{{define "main"}}x{{end}}`,
	} {
		cfg := pagesConfig()
		cfg.PageTemplates = fstest.MapFS{appPage: {Data: []byte(page)}}

		if _, err := mcpauth.New(cfg, mcpauth.OpenStore(env.db, nil), conformance.NewFakeUpstream("u")); err == nil {
			t.Errorf("New accepted an app page with %s", name)
		}
	}

	// An app page cannot replace one of the package's own.
	cfg := pagesConfig()
	cfg.PageTemplates = fstest.MapFS{"consent.html": {Data: []byte(`{{define "title"}}x{{end}}{{define "main"}}x{{end}}`)}}

	if _, err := mcpauth.New(cfg, mcpauth.OpenStore(env.db, nil), conformance.NewFakeUpstream("u")); err == nil {
		t.Error("New accepted an app page named consent.html")
	}
}

func TestPages_BrandingURLsChecked(t *testing.T) {
	t.Parallel()

	for name, b := range map[string]mcpauth.Branding{
		"javascript site": {SiteURL: "javascript:alert(1)"},
		"relative terms":  {TermsURL: "/terms"},
		"userinfo":        {PrivacyURL: "https://user@site.example.com/privacy"},
	} {
		cfg := pagesConfig()
		cfg.Branding = b

		if _, err := mcpauth.New(cfg, mcpauth.OpenStore(nil, nil), conformance.NewFakeUpstream("u")); err == nil {
			t.Errorf("%s: New accepted branding %+v", name, b)
		}
	}
}

// TestPages_BrandingErrorNamesFirstBadURL pins which URL the error names
// when several are bad: the site's, then the privacy policy's, then the terms'.
func TestPages_BrandingErrorNamesFirstBadURL(t *testing.T) {
	t.Parallel()

	for range 20 {
		cfg := pagesConfig()
		cfg.Branding = mcpauth.Branding{SiteURL: "/site", PrivacyURL: "/privacy", TermsURL: "/terms"}

		_, err := mcpauth.New(cfg, mcpauth.OpenStore(nil, nil), conformance.NewFakeUpstream("u"))
		if err == nil || !strings.Contains(err.Error(), "branding site URL") {
			t.Fatalf("New error = %v, want it to name the site URL", err)
		}

		cfg.Branding.SiteURL = ""

		_, err = mcpauth.New(cfg, mcpauth.OpenStore(nil, nil), conformance.NewFakeUpstream("u"))
		if err == nil || !strings.Contains(err.Error(), "branding privacy URL") {
			t.Fatalf("New error = %v, want it to name the privacy URL", err)
		}
	}
}

// TestPages_NextStep shows the app's line under the buttons, escaped, and
// omits the element without one.
func TestPages_NextStep(t *testing.T) {
	t.Parallel()

	const nextClass = `class="next"`

	env := newFlowEnv(t, finishAs("user-1"), withBranding, func(c *mcpauth.Config) {
		c.NextStep = "Next, <b>Google</b> asks you to sign in."
	})
	page := conformance.NewBrowser(t, env.srv.URL).Get(env.authorizeURL(flowClientID, flowRedirect))

	if !strings.Contains(page.Body, "Next, &lt;b&gt;Google&lt;/b&gt; asks you to sign in.") || strings.Contains(page.Body, "<b>Google") {
		t.Errorf("consent page does not show the next-step line escaped: %s", page.Body)
	}

	form, next, note := strings.Index(page.Body, "</form>"), strings.Index(page.Body, nextClass), strings.Index(page.Body, `class="note"`)
	if form < 0 || next < form || note < next {
		t.Errorf("next-step line at %d, want it after the form (%d) and before the note (%d)", next, form, note)
	}

	bare := newFlowEnv(t, finishAs("user-1"), withBranding)
	if body := conformance.NewBrowser(t, bare.srv.URL).Get(bare.authorizeURL(flowClientID, flowRedirect)).Body; strings.Contains(body, nextClass) {
		t.Errorf("consent page without a next step renders the element: %s", body)
	}
}

func TestPages_NextStepChecked(t *testing.T) {
	t.Parallel()

	for name, line := range map[string]string{
		"too long":        strings.Repeat("a", 300),
		"control":         "Next,\x00 sign in.",
		"line break":      "Next,\nsign in.",
		"invalid utf-8":   "Next,\xff sign in.",
		"bidi override":   "Next, \u202esign in.",
		"zero-width char": "Next,\u200b sign in.",
	} {
		cfg := pagesConfig()
		cfg.NextStep = line

		if _, err := mcpauth.New(cfg, mcpauth.OpenStore(nil, nil), conformance.NewFakeUpstream("u")); err == nil {
			t.Errorf("%s: New accepted next step %q", name, line)
		}
	}
}

// TestPages_HeaderLinkOpensNewTab keeps the sign-in tab open when the logo is clicked.
func TestPages_HeaderLinkOpensNewTab(t *testing.T) {
	t.Parallel()

	env := newFlowEnv(t, finishAs("user-1"), withBranding)
	body := conformance.NewBrowser(t, env.srv.URL).Get(env.authorizeURL(flowClientID, flowRedirect)).Body

	if !regexp.MustCompile(`<a class="brand" href="` + regexp.QuoteMeta(pagesSiteURL) + `" target="_blank" rel="noopener noreferrer">`).MatchString(body) {
		t.Errorf("header link does not open in a new tab with rel=noopener noreferrer: %s", body)
	}
}

// TestPages_NameIsBidiIsolated keeps a client name's right-to-left letters
// from reordering the text around it.
func TestPages_NameIsBidiIsolated(t *testing.T) {
	t.Parallel()

	env := newFlowEnv(t, finishAs("user-1"), withBranding)
	_, _, css := fetch(t, env.srv.URL, "/oauth/assets/pages.css")

	if !regexp.MustCompile(`\.name\s*\{[^}]*unicode-bidi:\s*isolate`).Match(css) {
		t.Errorf("pages.css .name rule lacks unicode-bidi: isolate")
	}
}
