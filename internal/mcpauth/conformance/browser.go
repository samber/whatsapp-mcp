package conformance

import (
	"context"
	"errors"
	"html"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"testing"
)

const (
	// maxRedirectHops bounds Follow, so a redirect loop fails the case
	// instead of hanging it.
	maxRedirectHops = 10
	// fieldAction is the consent form button that carries the user's choice.
	fieldAction = "action"
	// ActionApprove is the consent page's choice that grants access.
	ActionApprove = "approve"
	// ActionDeny is the consent page's choice that refuses access.
	ActionDeny = "deny"
)

var (
	// formActionRe finds the consent form's target.
	formActionRe = regexp.MustCompile(`<form[^>]*\saction="([^"]*)"`)
	// hiddenInputRe finds the hidden inputs of a form, whatever their
	// attribute order.
	hiddenInputRe = regexp.MustCompile(`<input[^>]*type="hidden"[^>]*>`)
	inputNameRe   = regexp.MustCompile(`\sname="([^"]*)"`)
	inputValueRe  = regexp.MustCompile(`\svalue="([^"]*)"`)
)

// Browser is the user agent of an authorization flow. It keeps every cookie
// the server sets, Secure ones included (the test server is plain http on a
// loopback address), and follows a redirect only when asked.
type Browser struct {
	t      *testing.T
	origin *url.URL
	client *http.Client
	// mu guards cookies: a case may drive one Browser from several goroutines
	// (concurrent submissions of one flow), and the race detector caught
	// those writes.
	mu      sync.Mutex
	cookies map[string]string
}

// Answer is a response whose body has been read and closed.
type Answer struct {
	Status int
	Header http.Header
	Body   string
	// location is the redirect target resolved against the request URL; nil
	// when the answer carries none.
	location *url.URL
}

// Location returns the redirect target of the answer, nil when it has none.
func (a Answer) Location() *url.URL { return a.location }

// NewBrowser returns a browser without cookies for the server at origin.
func NewBrowser(t *testing.T, origin string) *Browser {
	t.Helper()

	u, err := url.Parse(origin)
	if err != nil {
		t.Fatalf("parse origin %q: %v", origin, err)
	}

	return &Browser{
		t:      t,
		origin: u,
		client: &http.Client{
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
		cookies: map[string]string{},
	}
}

// Get requests target, an absolute URL or a path on the origin.
func (b *Browser) Get(target string) Answer {
	b.t.Helper()

	return b.do(http.MethodGet, target, nil)
}

// Post submits form to target, an absolute URL or a path on the origin.
func (b *Browser) Post(target string, form url.Values) Answer {
	b.t.Helper()

	return b.do(http.MethodPost, target, form)
}

// Consent submits the form of the consent page with action, ActionApprove
// or ActionDeny, and returns the answer to that submission.
func (b *Browser) Consent(page Answer, action string) Answer {
	b.t.Helper()

	target, form := ConsentForm(b.t, page)
	form.Set(fieldAction, action)

	return b.Post(target, form)
}

// Follow follows the redirects of a that stay on the origin and returns the
// first answer that is not one: a page, or a redirect that leaves the
// origin, such as the one to an MCP client.
func (b *Browser) Follow(a Answer) Answer {
	b.t.Helper()

	for range maxRedirectHops {
		loc := a.Location()
		if loc == nil || loc.Scheme != b.origin.Scheme || loc.Host != b.origin.Host {
			return a
		}

		a = b.Get(loc.String())
	}

	b.t.Fatalf("more than %d redirects on the origin", maxRedirectHops)

	return a
}

func (b *Browser) do(method, target string, form url.Values) Answer {
	b.t.Helper()

	ref, err := url.Parse(target)
	if err != nil {
		b.t.Fatalf("parse %q: %v", target, err)
	}

	u := b.origin.ResolveReference(ref)

	ctx, cancel := context.WithTimeout(context.Background(), requestTimeout)
	defer cancel()

	var body io.Reader
	if form != nil {
		body = strings.NewReader(form.Encode())
	}

	req, err := http.NewRequestWithContext(ctx, method, u.String(), body)
	if err != nil {
		b.t.Fatalf("request %s %s: %v", method, u, err)
	}

	if form != nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}

	// The Cookie header is written by hand, not with AddCookie: scanners
	// report any http.Cookie literal without HttpOnly and Secure, attributes
	// a request cookie never carries.
	if header := b.cookieHeader(); header != "" {
		req.Header.Set("Cookie", header)
	}

	resp, err := b.client.Do(req)
	if err != nil {
		b.t.Fatalf("%s %s: %v", method, u, err)
	}

	defer func() { _ = resp.Body.Close() }()

	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		b.t.Fatalf("read %s %s: %v", method, u, err)
	}

	b.keep(resp.Cookies())

	loc, err := resp.Location()
	if err != nil && !errors.Is(err, http.ErrNoLocation) {
		b.t.Fatalf("%s %s: bad Location: %v", method, u, err)
	}

	return Answer{Status: resp.StatusCode, Header: resp.Header, Body: string(raw), location: loc}
}

// cookieHeader returns the Cookie header value for the cookies kept so far,
// empty when there are none.
func (b *Browser) cookieHeader() string {
	b.mu.Lock()
	defer b.mu.Unlock()

	pairs := make([]string, 0, len(b.cookies))
	for name, value := range b.cookies {
		pairs = append(pairs, name+"="+value)
	}

	return strings.Join(pairs, "; ")
}

// keep stores the cookies an answer set and forgets the ones it expired.
func (b *Browser) keep(cookies []*http.Cookie) {
	b.mu.Lock()
	defer b.mu.Unlock()

	for _, c := range cookies {
		if c.MaxAge < 0 || c.Value == "" {
			delete(b.cookies, c.Name)
			continue
		}

		b.cookies[c.Name] = c.Value
	}
}

// ConsentForm returns the target and the hidden fields of the form on a
// consent page.
func ConsentForm(t *testing.T, page Answer) (string, url.Values) {
	t.Helper()

	m := formActionRe.FindStringSubmatch(page.Body)
	if m == nil {
		t.Fatalf("no form on the page (status %d): %s", page.Status, page.Body)
	}

	form := url.Values{}

	for _, input := range hiddenInputRe.FindAllString(page.Body, -1) {
		name := inputNameRe.FindStringSubmatch(input)
		value := inputValueRe.FindStringSubmatch(input)

		if name == nil || value == nil {
			t.Fatalf("hidden input without name or value: %s", input)
		}

		form.Set(html.UnescapeString(name[1]), html.UnescapeString(value[1]))
	}

	return html.UnescapeString(m[1]), form
}
