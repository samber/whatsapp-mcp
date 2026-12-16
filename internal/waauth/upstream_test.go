package waauth

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/samber/whatsapp-mcp/internal/mcpauth"
	"github.com/samber/whatsapp-mcp/internal/mcpauth/conformance"
)

func TestStart_RedirectsToOwnCallback(t *testing.T) {
	t.Parallel()

	u := New(Deps{
		Store: nil, Issuer: "https://wa.example.com", Callback: testCallback, Retention: testRetention,
		NewPairingClient: func() (PairingClient, error) { return newFakePairing(), nil },
	})

	w := httptest.NewRecorder()
	r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/oauth/consent", nil)

	if err := u.Start(w, r, &mcpauth.Pending{ID: "pending/1"}); err != nil {
		t.Fatalf("Start: %v", err)
	}

	loc, err := url.Parse(w.Header().Get("Location"))
	if err != nil {
		t.Fatalf("Location: %v", err)
	}

	if w.Code != http.StatusSeeOther || loc.Scheme+"://"+loc.Host+loc.Path != "https://wa.example.com"+testCallback ||
		loc.Query().Get("state") != "pending/1" || len(loc.Query()) != 1 {
		t.Errorf("Start = %d %s, want 303 to the own callback with the state only", w.Code, loc)
	}
}

// TestFinish_RendersWarningAndParksStep: the callback ends on the warning
// page, with every disclosure item, and the sign-in waits for the app step.
func TestFinish_RendersWarningAndParksStep(t *testing.T) {
	t.Parallel()

	h := newHarness(t, harnessOpts{})
	_, page := h.signIn()

	for _, want := range []string{
		"linked device", "WhatsApp Web", "whatsmeow", "unofficial", "ban",
		"violates WhatsApp's Terms of Service",
		"6 hours", "memory only", "never written to disk or to logs",
		"180 days", "contact data and message ids",
		`name="` + fieldAccept + `"`, `type="checkbox"`,
	} {
		if !strings.Contains(page.Body, want) {
			t.Errorf("warning page lacks %q", want)
		}
	}

	for _, banned := range []string{"24 hours", "<script", "Sending is disabled"} {
		if strings.Contains(page.Body, banned) {
			t.Errorf("warning page contains %q", banned)
		}
	}

	if h.clientCount() != 0 {
		t.Errorf("pairing clients before the warning was accepted: %d", h.clientCount())
	}

	if c := page.Header.Get("Cache-Control"); c != "no-store" {
		t.Errorf("Cache-Control = %q, want no-store", c)
	}

	cookie := strings.Join(page.Header.Values("Set-Cookie"), "\n")
	for _, want := range []string{stepCookiePrefix, "Path=" + cookiePath, "HttpOnly", "Secure", "SameSite=Lax"} {
		if !strings.Contains(cookie, want) {
			t.Errorf("Set-Cookie lacks %q: %s", want, cookie)
		}
	}
}

func TestFinish_RetentionFollowsConfig(t *testing.T) {
	t.Parallel()

	for d, want := range map[time.Duration]string{
		6 * time.Hour: "6 hours", time.Hour: "1 hour", 90 * time.Minute: "90 minutes", 5 * time.Minute: "5 minutes",
	} {
		if got := retentionWords(d); got != want {
			t.Errorf("retentionWords(%v) = %q, want %q", d, got, want)
		}
	}
}

func TestLink_WithoutAcceptRerendersWarning(t *testing.T) {
	t.Parallel()

	h := newHarness(t, harnessOpts{})
	b, page := h.signIn()
	form := stepForm(t, page)

	for _, accept := range []string{"", "no", "YES "} {
		f := with(form)
		if accept != "" {
			f.Set(fieldAccept, accept)
		}

		a := b.Post(pathLink, f)
		if a.Status != http.StatusBadRequest || !strings.Contains(a.Body, `action="/oauth/whatsapp/link"`) ||
			!strings.Contains(a.Body, "Tick the box") {
			t.Errorf("accept=%q: %d, want 400 with the warning again: %s", accept, a.Status, a.Body)
		}
	}

	if h.clientCount() != 0 {
		t.Errorf("pairing clients created without the accept box: %d", h.clientCount())
	}
}

func TestLink_UnknownSlotOrWrongCookie(t *testing.T) {
	t.Parallel()

	h := newHarness(t, harnessOpts{})
	_, page := h.signIn()
	form := stepForm(t, page)

	stranger := conformance.NewBrowser(t, h.srv.URL)

	cases := map[string]struct {
		b    *conformance.Browser
		form url.Values
	}{
		"other browser, no cookie": {stranger, with(form, fieldAccept, valueYes)},
		"unknown id":               {stranger, with(form, fieldAccept, valueYes, fieldID, "nope")},
	}

	// A browser holding the cookie of another sign-in.
	other, otherPage := h.signIn()
	cases["cookie of another sign-in"] = struct {
		b    *conformance.Browser
		form url.Values
	}{other, with(form, fieldAccept, valueYes)}

	_ = otherPage

	for name, c := range cases {
		a := c.b.Post(pathLink, c.form)
		if a.Status != http.StatusBadRequest || !strings.Contains(a.Body, "Start again") {
			t.Errorf("%s: %d, want 400 asking to start again: %s", name, a.Status, a.Body)
		}
	}

	if h.clientCount() != 0 {
		t.Errorf("pairing clients created: %d", h.clientCount())
	}
}

// TestLink_WrongCSRFRefused: the cookie alone is not enough, the form must
// carry the step's CSRF value.
func TestLink_WrongCSRFRefused(t *testing.T) {
	t.Parallel()

	h := newHarness(t, harnessOpts{})
	b, page := h.signIn()
	form := stepForm(t, page)

	for _, csrf := range []string{"", "wrong"} {
		a := b.Post(pathLink, with(form, fieldAccept, valueYes, fieldCSRF, csrf))
		if a.Status != http.StatusBadRequest {
			t.Errorf("csrf=%q: %d, want 400", csrf, a.Status)
		}
	}

	if h.clientCount() != 0 {
		t.Errorf("pairing clients created: %d", h.clientCount())
	}
}

func TestLink_CapReached(t *testing.T) {
	t.Parallel()

	var n atomic.Int64

	h := newHarness(t, harnessOpts{remoteAddr: func() string { return "198.51.100." + itoa(int(n.Add(1)%250)) + ":1234" }})

	for range maxConcurrentPairings {
		b, page := h.signIn()
		h.link(b, stepForm(t, page))
	}

	b, page := h.signIn()

	a := b.Post(pathLink, with(stepForm(t, page), fieldAccept, valueYes))
	if a.Status != http.StatusTooManyRequests || !strings.Contains(a.Body, "Try again in a minute") || a.Header.Get("Retry-After") == "" {
		t.Errorf("21st pairing = %d, want 429 with Retry-After: %s", a.Status, a.Body)
	}

	if got := h.clientCount(); got != maxConcurrentPairings {
		t.Errorf("pairing clients = %d, want %d", got, maxConcurrentPairings)
	}
}

func TestLink_PerIPCap(t *testing.T) {
	t.Parallel()

	h := newHarness(t, harnessOpts{remoteAddr: func() string { return "203.0.113.7:4444" }})

	for range maxPairingsPerIP {
		b, page := h.signIn()
		h.link(b, stepForm(t, page))
	}

	b, page := h.signIn()
	if a := b.Post(pathLink, with(stepForm(t, page), fieldAccept, valueYes)); a.Status != http.StatusTooManyRequests {
		t.Errorf("pairing past the per-address cap = %d, want 429", a.Status)
	}

	if got := h.clientCount(); got != maxPairingsPerIP {
		t.Errorf("pairing clients = %d, want %d", got, maxPairingsPerIP)
	}
}

// TestLink_CapFreedWhenPairingEnds: a pairing whose codes ran out no longer
// counts toward the caps.
func TestLink_CapFreedWhenPairingEnds(t *testing.T) {
	t.Parallel()

	h := newHarness(t, harnessOpts{remoteAddr: func() string { return "203.0.113.8:4444" }})

	for i := range maxPairingsPerIP {
		b, page := h.signIn()
		form := stepForm(t, page)
		h.link(b, form)
		h.client(i).fail()
		eventually(t, "pairing failed", func() bool { return strings.Contains(b.Get(pairPath(form)).Body, "expired") })
	}

	b, page := h.signIn()
	if a := b.Post(pathLink, with(stepForm(t, page), fieldAccept, valueYes)); a.Status != http.StatusSeeOther {
		t.Errorf("pairing after the others ended = %d, want 303", a.Status)
	}
}

func TestLink_SecondLinkReusesRunningPairing(t *testing.T) {
	t.Parallel()

	h := newHarness(t, harnessOpts{})
	b, page := h.signIn()
	form := stepForm(t, page)
	h.link(b, form)

	if a := b.Post(pathLink, with(form, fieldAccept, valueYes)); a.Status != http.StatusSeeOther {
		t.Fatalf("second link = %d, want 303", a.Status)
	}

	if h.clientCount() != 1 {
		t.Errorf("pairing clients = %d, want 1", h.clientCount())
	}
}

func TestLink_RestartLimitedPerSlot(t *testing.T) {
	t.Parallel()

	h := newHarness(t, harnessOpts{})
	b, page := h.signIn()
	form := stepForm(t, page)

	for i := range maxPairingStartsPerSlot {
		h.link(b, form)
		h.client(i).fail()
		eventually(t, "pairing failed", func() bool { return strings.Contains(b.Get(pairPath(form)).Body, "expired") })
	}

	if a := b.Post(pathLink, with(form, fieldAccept, valueYes)); a.Status != http.StatusTooManyRequests {
		t.Errorf("start past the per-page limit = %d, want 429", a.Status)
	}

	if h.clientCount() != maxPairingStartsPerSlot {
		t.Errorf("pairing clients = %d, want %d", h.clientCount(), maxPairingStartsPerSlot)
	}
}

func TestLink_BodyTooLarge(t *testing.T) {
	t.Parallel()

	h := newHarness(t, harnessOpts{})
	b, page := h.signIn()

	a := b.Post(pathLink, with(stepForm(t, page), fieldAccept, valueYes, "pad", strings.Repeat("x", maxFormBytes)))
	if a.Status != http.StatusRequestEntityTooLarge || h.clientCount() != 0 {
		t.Errorf("oversized form = %d (%d clients), want 413 and no client", a.Status, h.clientCount())
	}
}

func TestUpstream_NotMCPKindRefused(t *testing.T) {
	t.Parallel()

	u := New(Deps{
		Issuer: "https://wa.example.com", Callback: testCallback, Retention: testRetention,
		NewPairingClient: func() (PairingClient, error) { return newFakePairing(), nil },
	})

	_, err := u.Finish(httptest.NewRecorder(), httptest.NewRequestWithContext(t.Context(), http.MethodGet, testCallback, nil),
		&mcpauth.Pending{ID: "x", Kind: "website"})
	if !errors.Is(err, errKindNotSupported) {
		t.Errorf("Finish for another kind: err = %v, want errKindNotSupported", err)
	}
}

func TestNew_RequiresFactoryAndRetention(t *testing.T) {
	t.Parallel()

	for name, d := range map[string]Deps{
		"no factory":   {Retention: testRetention},
		"no retention": {NewPairingClient: func() (PairingClient, error) { return nil, errors.New("x") }},
	} {
		func() {
			defer func() {
				if recover() == nil {
					t.Errorf("%s: New did not panic", name)
				}
			}()

			New(d)
		}()
	}
}

// TestRun_ClosesSlotsAtStop: when Run ends, a running pairing is
// disconnected and a paired, unclaimed device is logged out.
func TestRun_ClosesSlotsAtStop(t *testing.T) {
	t.Parallel()

	h := newHarness(t, harnessOpts{})

	b1, p1 := h.signIn()
	h.link(b1, stepForm(t, p1))

	b2, p2 := h.signIn()
	f2 := stepForm(t, p2)
	h.link(b2, f2)
	h.client(1).succeed(testDeviceUser, 4)
	eventually(t, "paired", func() bool { return h.up.slotState(f2.Get(fieldID)) == statePaired })

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})

	go func() {
		h.up.Run(ctx)
		close(done)
	}()

	cancel()
	<-done

	if _, d, l, _ := h.client(0).counts(); d == 0 || l != 0 {
		t.Errorf("unpaired client: %d disconnects, %d logouts; want a disconnect, no logout", d, l)
	}

	if _, d, l, _ := h.client(1).counts(); d == 0 || l != 1 {
		t.Errorf("paired client: %d disconnects, %d logouts; want a logout and a disconnect", d, l)
	}
}

func itoa(n int) string {
	const digits = "0123456789"
	if n < 10 {
		return digits[n : n+1]
	}

	return itoa(n/10) + digits[n%10:n%10+1]
}
