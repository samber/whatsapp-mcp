package waauth

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"html"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/samber/whatsapp-mcp/internal/mcpauth/conformance"
)

// pairedSignIn signs in, accepts the warning and shows one QR code.
func (h *harness) pairPage() (*conformance.Browser, conformance.Answer, *fakePairing) {
	h.t.Helper()

	b := conformance.NewBrowser(h.t, h.srv.URL)

	return h.pairPageIn(b, h.signInWith(b))
}

// pairPageAs is pairPage for the MCP client clientID.
func (h *harness) pairPageAs(clientID string) (*conformance.Browser, conformance.Answer, *fakePairing) {
	h.t.Helper()

	b := conformance.NewBrowser(h.t, h.srv.URL)

	return h.pairPageIn(b, h.signInAs(b, clientID))
}

// pairPageIn takes the warning page of a sign-in in b to its QR code.
func (h *harness) pairPageIn(b *conformance.Browser, page conformance.Answer) (*conformance.Browser, conformance.Answer, *fakePairing) {
	h.t.Helper()

	form := stepForm(h.t, page)
	h.link(b, form)

	f := h.client(h.clientCount() - 1)
	f.code(testQRCode)

	var pair conformance.Answer

	eventually(h.t, "QR shown", func() bool {
		pair = b.Get(pairPath(form))
		return imgSrcRe.MatchString(pair.Body)
	})

	return b, pair, f
}

// wantPairScript checks the page carries pairScript once and its CSP allows
// that script by hash alone, with no unsafe-inline.
func wantPairScript(t *testing.T, pair conformance.Answer) {
	t.Helper()

	body := pair.Body

	_, afterOpen, ok := strings.Cut(body, "<script>")
	script, _, closed := strings.Cut(afterOpen, "</script>")

	if !ok || !closed || script != pairScript {
		t.Fatalf("pair page script = %q, want pairScript", script)
	}

	csp := pair.Header.Get("Content-Security-Policy")
	sum := sha256.Sum256([]byte(script))

	for _, want := range []string{"script-src 'sha256-" + base64.StdEncoding.EncodeToString(sum[:]) + "'", "connect-src 'self'"} {
		if !strings.Contains(csp, want) {
			t.Errorf("pair page CSP %q lacks %q", csp, want)
		}
	}

	if strings.Contains(csp, "unsafe-inline") || strings.Contains(csp, "unsafe-eval") {
		t.Errorf("pair page CSP %q allows unsafe script", csp)
	}

	if strings.Count(body, "<script") != 1 {
		t.Error("pair page carries more than one script")
	}
}

func TestPair_ShowsDataURIQRAndMetaRefresh(t *testing.T) {
	t.Parallel()

	h := newHarness(t, harnessOpts{})
	_, pair, f := h.pairPage()

	m := imgSrcRe.FindStringSubmatch(pair.Body)
	if m == nil || !strings.HasPrefix(m[1], "data:image/png;base64,") {
		t.Fatalf("QR img src = %v, want a data:image/png;base64 URI", m)
	}

	png, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(html.UnescapeString(m[1]), "data:image/png;base64,"))
	if err != nil || !strings.HasPrefix(string(png), "\x89PNG") {
		t.Errorf("QR is not a PNG (%v)", err)
	}

	for _, want := range []string{`<noscript><meta http-equiv="refresh" content="5"></noscript>`, `action="/oauth/whatsapp/phone"`, `data-state="code"`, `data-slot="qr"`, `data-slot="code"`} {
		if !strings.Contains(pair.Body, want) {
			t.Errorf("pair page lacks %q", want)
		}
	}

	wantPairScript(t, pair)

	if strings.Contains(pair.Body, testQRCode) || strings.Contains(pair.Body, "fictional-qr-payload") {
		t.Error("pair page shows the QR payload as text")
	}

	if c := pair.Header.Get("Cache-Control"); c != "no-store" {
		t.Errorf("Cache-Control = %q, want no-store", c)
	}

	if s, _, _, _ := f.counts(); s != 1 {
		t.Errorf("Start calls = %d, want 1", s)
	}

	if strings.Contains(h.logs.String(), "fictional-qr-payload") {
		t.Error("the QR payload reached the logs")
	}
}

func TestPair_UnknownOrWrongCookieRefused(t *testing.T) {
	t.Parallel()

	h := newHarness(t, harnessOpts{})
	_, page := h.signIn()
	form := stepForm(t, page)

	if a := conformance.NewBrowser(t, h.srv.URL).Get(pairPath(form)); a.Status != http.StatusBadRequest {
		t.Errorf("pair page from another browser = %d, want 400", a.Status)
	}
}

func TestPair_SuccessResumesWithUserID(t *testing.T) {
	t.Parallel()

	h := newHarness(t, harnessOpts{})
	b, pair, f := h.pairPage()
	form := stepForm(t, pair)

	f.succeed(testDeviceUser, 7)

	end := h.finishPairing(b, pairPath(form), valueRead)

	if end.Status != http.StatusSeeOther {
		t.Fatalf("permission answer = %d, want the redirect to the client", end.Status)
	}

	loc := end.Location()
	if loc == nil || !strings.HasPrefix(loc.String(), testRedirect) || loc.Query().Get("code") == "" {
		t.Fatalf("resume = %d %v, want a redirect to the client with a code", end.Status, loc)
	}

	u, err := h.st.UserByJIDOrID(context.Background(), "+"+testDeviceUser)
	if err != nil {
		t.Fatalf("user keyed by the paired JID not stored: %v", err)
	}

	if u.WAJID != testDeviceUser+"@s.whatsapp.net" || u.DeviceJID != testDeviceUser+":7@s.whatsapp.net" {
		t.Errorf("user JIDs = %q, %q; want the account JID and the device JID", u.WAJID, u.DeviceJID)
	}

	if _, _, l, adopted := f.counts(); len(adopted) != 1 || adopted[0] != u.ID || l != 0 {
		t.Errorf("adopted %v (logouts %d), want [%s] and no logout", adopted, l, u.ID)
	}

	wantScopes(t, h, u.ID, valueRead)

	if logs := h.logs.String(); strings.Contains(logs, testDeviceUser) {
		t.Error("the paired number reached the logs")
	}
}

// TestPair_RepairKeepsUserAndReplacesDevice: pairing the same account again
// signs the same user in with the new device.
func TestPair_RepairKeepsUserAndReplacesDevice(t *testing.T) {
	t.Parallel()

	h := newHarness(t, harnessOpts{})

	ids := make([]string, 0, 2)

	for dev := uint8(3); dev <= 4; dev++ {
		b, pair, f := h.pairPage()
		form := stepForm(t, pair)

		f.succeed(testDeviceUser, dev)

		if end := h.finishPairing(b, pairPath(form), valueRead); end.Status != http.StatusSeeOther {
			t.Fatalf("permission answer = %d, want the redirect", end.Status)
		}

		_, _, _, adopted := f.counts()
		ids = append(ids, adopted...)
	}

	u, err := h.st.UserByJIDOrID(context.Background(), "+"+testDeviceUser)
	if err != nil {
		t.Fatal(err)
	}

	if len(ids) != 2 || ids[0] != ids[1] || ids[0] != u.ID || u.DeviceJID != testDeviceUser+":4@s.whatsapp.net" {
		t.Errorf("adopted %v, user %s device %s; want one user, the newer device", ids, u.ID, u.DeviceJID)
	}
}

// TestPair_PollKeepsPairingForTheNavigation: the script's polls answer 200
// with the page while a code shows, then 204 once paired, and never claim the
// pairing: the browser's own navigation still gets the redirect.
func TestPair_PollKeepsPairingForTheNavigation(t *testing.T) {
	t.Parallel()

	h := newHarness(t, harnessOpts{})
	b, pair, f := h.pairPage()
	form := stepForm(t, pair)
	poll := pairPath(form) + "&" + paramPoll + "=1"

	if got := b.Get(poll); got.Status != http.StatusOK || !strings.Contains(got.Body, `data-state="code"`) {
		t.Fatalf("poll while a code shows = %d, want the pairing page", got.Status)
	}

	f.succeed(testDeviceUser, 3)

	eventually(t, "poll sees pairing", func() bool { return b.Get(poll).Status == http.StatusNoContent })

	if got := b.Get(poll); got.Status != http.StatusNoContent {
		t.Errorf("second poll = %d, want 204 again: a poll never claims", got.Status)
	}

	end := h.finishPairing(b, pairPath(form), valueRead)
	if loc := end.Location(); end.Status != http.StatusSeeOther || loc == nil || loc.Query().Get("code") == "" {
		t.Errorf("answer after polls = %d %v, want the redirect to the client with a code", end.Status, loc)
	}
}

func TestPair_RefreshAfterResumeShowsDone(t *testing.T) {
	t.Parallel()

	h := newHarness(t, harnessOpts{})
	b, pair, f := h.pairPage()
	form := stepForm(t, pair)

	f.succeed(testDeviceUser, 2)

	if end := h.finishPairing(b, pairPath(form), valueRead); end.Status != http.StatusSeeOther {
		t.Fatalf("permission answer = %d, want the redirect", end.Status)
	}

	again := b.Get(pairPath(form))
	if again.Status != http.StatusOK || !strings.Contains(again.Body, "WhatsApp is linked") {
		t.Errorf("refresh after resume = %d, want the done page: %s", again.Status, again.Body)
	}

	if _, _, _, adopted := f.counts(); len(adopted) != 1 {
		t.Errorf("adopted %d times, want 1", len(adopted))
	}
}

// TestPair_AdoptFailureLogsDeviceOut: a pairing the session manager refuses
// (shutting down) leaves no device linked.
func TestPair_AdoptFailureLogsDeviceOut(t *testing.T) {
	t.Parallel()

	h := newHarness(t, harnessOpts{})
	b, pair, f := h.pairPage()
	form := stepForm(t, pair)

	f.mu.Lock()
	f.adoptErr = errors.New("shutting down")
	f.mu.Unlock()

	f.succeed(testDeviceUser, 2)

	end := h.finishPairing(b, pairPath(form), valueRead)

	if end.Status != http.StatusBadRequest {
		t.Errorf("resume with a refused adoption = %d, want the step-failed page (400)", end.Status)
	}

	if _, d, l, _ := f.counts(); l != 1 || d == 0 {
		t.Errorf("logouts %d, disconnects %d; want the device logged out", l, d)
	}
}

func TestPhone_InvalidNumberShowsExample(t *testing.T) {
	t.Parallel()

	h := newHarness(t, harnessOpts{})
	b, pair, f := h.pairPage()
	form := stepForm(t, pair)

	for _, in := range []string{
		"", "0612345678", "+0612345678", "+33 6", "+1234567890123456", "33612345678", "+33abc45678",
		strings.Repeat("1", maxPhoneInputBytes+1), "+33 612345678",
	} {
		a := b.Post(pathPhone, with(form, fieldPhone, in))
		if a.Status != http.StatusBadRequest || !strings.Contains(a.Body, testPhone) {
			t.Errorf("phone %q: %d, want 400 with the example %s", in, a.Status, testPhone)
		}

		if in != "" && strings.Contains(a.Body, html.EscapeString(in)) && !strings.Contains(testPhone, in) {
			t.Errorf("phone %q echoed back", in)
		}
	}

	f.mu.Lock()
	defer f.mu.Unlock()

	if len(f.phones) != 0 {
		t.Errorf("PairPhone called %d times for invalid numbers", len(f.phones))
	}
}

func TestPhone_ValidNumberShowsCode(t *testing.T) {
	t.Parallel()

	h := newHarness(t, harnessOpts{})
	b, pair, f := h.pairPage()
	form := stepForm(t, pair)

	a := b.Follow(b.Post(pathPhone, with(form, fieldPhone, "+33 6-12 34 56 78")))
	if a.Status != http.StatusOK || !strings.Contains(a.Body, testPhoneCode) {
		t.Fatalf("valid phone = %d, want the pair page with the code: %s", a.Status, a.Body)
	}

	f.mu.Lock()
	phones := append([]string(nil), f.phones...)
	f.mu.Unlock()

	if len(phones) != 1 || phones[0] != testPhone {
		t.Errorf("PairPhone got %v, want [%s]", phones, testPhone)
	}

	if logs := h.logs.String(); strings.Contains(logs, "612345678") || strings.Contains(logs, testPhoneCode) {
		t.Error("the number or the code reached the logs")
	}
}

func TestPhone_FourthCodeRefused(t *testing.T) {
	t.Parallel()

	h := newHarness(t, harnessOpts{})
	b, pair, f := h.pairPage()
	form := stepForm(t, pair)

	// Distinct numbers: a number in its cooldown is refused for another reason.
	numbers := []string{"+33612345601", "+33612345602", "+33612345603", "+33612345604"}

	for i := range maxPhoneCodesPerSlot {
		if a := b.Post(pathPhone, with(form, fieldPhone, numbers[i])); a.Status != http.StatusSeeOther {
			t.Fatalf("code %d = %d, want 303", i+1, a.Status)
		}
	}

	if a := b.Post(pathPhone, with(form, fieldPhone, numbers[maxPhoneCodesPerSlot])); a.Status != http.StatusTooManyRequests {
		t.Errorf("4th code = %d, want 429", a.Status)
	}

	f.mu.Lock()
	defer f.mu.Unlock()

	if len(f.phones) != maxPhoneCodesPerSlot {
		t.Errorf("PairPhone calls = %d, want %d", len(f.phones), maxPhoneCodesPerSlot)
	}
}

func TestPhone_WrongCSRFRefused(t *testing.T) {
	t.Parallel()

	h := newHarness(t, harnessOpts{})
	b, pair, f := h.pairPage()
	form := stepForm(t, pair)

	if a := b.Post(pathPhone, with(form, fieldPhone, testPhone, fieldCSRF, "wrong")); a.Status != http.StatusBadRequest {
		t.Errorf("phone with a wrong CSRF value = %d, want 400", a.Status)
	}

	f.mu.Lock()
	defer f.mu.Unlock()

	if len(f.phones) != 0 {
		t.Errorf("PairPhone called %d times", len(f.phones))
	}
}

func TestPhone_UpstreamErrorNotEchoed(t *testing.T) {
	t.Parallel()

	h := newHarness(t, harnessOpts{})
	b, pair, f := h.pairPage()
	form := stepForm(t, pair)

	f.mu.Lock()
	f.phoneErr = errors.New("bad number 4915112345678")
	f.mu.Unlock()

	a := b.Post(pathPhone, with(form, fieldPhone, "+4915112345678"))
	if a.Status != http.StatusBadGateway || strings.Contains(a.Body, "4915112345678") {
		t.Errorf("upstream refusal = %d, want 502 without the number: %s", a.Status, a.Body)
	}

	if strings.Contains(h.logs.String(), "15112345678") {
		t.Error("the number reached the logs")
	}
}

// TestPairing_ExpiredSlotClosesClient: a pairing page left open past its 10
// minutes closes the pairing connection and asks to start again.
func TestPairing_ExpiredSlotClosesClient(t *testing.T) {
	t.Parallel()

	h := newHarness(t, harnessOpts{})
	b, pair, f := h.pairPage()
	form := stepForm(t, pair)

	h.clock.advance(slotTTL - time.Second)

	if a := b.Get(pairPath(form)); a.Status != http.StatusOK {
		t.Fatalf("before expiry = %d, want 200", a.Status)
	}

	h.clock.advance(time.Second)

	a := b.Get(pairPath(form))
	if a.Status != http.StatusBadRequest || !strings.Contains(a.Body, "Start again") {
		t.Errorf("after expiry = %d, want 400 asking to start again: %s", a.Status, a.Body)
	}

	if _, d, l, _ := f.counts(); d == 0 || l != 0 {
		t.Errorf("disconnects %d, logouts %d; want the unpaired client disconnected", d, l)
	}
}

// TestPairing_SweepLogsOutUnclaimedDevice: a device paired but never claimed
// by the browser is logged out once its slot expires: no stray device.
func TestPairing_SweepLogsOutUnclaimedDevice(t *testing.T) {
	t.Parallel()

	h := newHarness(t, harnessOpts{})
	_, pair, f := h.pairPage()
	form := stepForm(t, pair)

	f.succeed(testDeviceUser, 9)
	eventually(t, "paired", func() bool { return h.up.slotState(form.Get(fieldID)) == statePaired })

	h.up.sweep(context.Background())

	if _, _, l, _ := f.counts(); l != 0 {
		t.Fatalf("logged out before expiry")
	}

	h.clock.advance(slotTTL)
	h.up.sweep(context.Background())

	if _, d, l, adopted := f.counts(); l != 1 || d == 0 || len(adopted) != 0 {
		t.Errorf("logouts %d, disconnects %d, adopted %v; want logged out, never adopted", l, d, adopted)
	}

	if h.up.slotState(form.Get(fieldID)) != stateNone {
		t.Error("expired slot still held")
	}
}

func TestPair_FailedOffersNewCode(t *testing.T) {
	t.Parallel()

	h := newHarness(t, harnessOpts{})
	b, pair, f := h.pairPage()
	form := stepForm(t, pair)

	f.fail()

	var a conformance.Answer

	eventually(t, "failed page", func() bool {
		a = b.Get(pairPath(form))
		return strings.Contains(a.Body, "expired")
	})

	if imgSrcRe.MatchString(a.Body) || !strings.Contains(a.Body, "Get a new code") {
		t.Errorf("failed page shows a QR or lacks the restart button: %s", a.Body)
	}

	if _, d, _, _ := f.counts(); d == 0 {
		t.Error("failed pairing client not disconnected")
	}
}

// TestPair_BlockedAccountPairsWithReadOnly: the waitlist is optional.
func TestPair_BlockedAccountPairsWithReadOnly(t *testing.T) {
	t.Parallel()

	h := newHarness(t, harnessOpts{noWrite: true})
	b, pair, f := h.pairPage()
	form := stepForm(t, pair)

	f.succeed(testDeviceUser, 1)

	if end := h.finishPairing(b, pairPath(form), valueRead); end.Status != http.StatusSeeOther {
		t.Fatalf("permission answer = %d, want the redirect", end.Status)
	}
}

// retryButtonHref matches the retry button's link in an error page.
var retryButtonHref = regexp.MustCompile(`<a class="button" href="([^"]+)">` + retryLabel)

// TestPairing_ExpiredPageOffersToStartAgain: the expiry page carries a button
// that replays the client's authorization request, which reaches the consent
// page again.
func TestPairing_ExpiredPageOffersToStartAgain(t *testing.T) {
	t.Parallel()

	h := newHarness(t, harnessOpts{})
	b, pair, _ := h.pairPage()
	form := stepForm(t, pair)

	h.clock.advance(slotTTL)

	a := b.Get(pairPath(form))
	if a.Status != http.StatusBadRequest {
		t.Fatalf("after expiry = %d, want 400: %s", a.Status, a.Body)
	}

	m := retryButtonHref.FindStringSubmatch(a.Body)
	if m == nil {
		t.Fatalf("expiry page has no retry button: %s", a.Body)
	}

	href := html.UnescapeString(m[1])
	if !strings.HasPrefix(href, h.srv.URL+"/oauth/authorize?") || !strings.Contains(href, "client_id="+h.clientID) {
		t.Fatalf("retry link = %q, want the client's authorization request", href)
	}

	if again := b.Get(href); again.Status != http.StatusOK || !strings.Contains(again.Body, "consent") {
		t.Fatalf("retry link answered %d, want the consent page: %s", again.Status, again.Body)
	}
}

// TestPairing_UnknownPageOffersNoRetry: a page opened in the wrong browser
// proves nothing about its sign-in, so it offers no button.
func TestPairing_UnknownPageOffersNoRetry(t *testing.T) {
	t.Parallel()

	h := newHarness(t, harnessOpts{})
	_, pair, _ := h.pairPage()
	form := stepForm(t, pair)

	other := conformance.NewBrowser(t, h.srv.URL)

	a := other.Get(pairPath(form))
	if a.Status != http.StatusBadRequest || strings.Contains(a.Body, retryLabel) {
		t.Errorf("foreign browser got %d, want 400 without a retry button: %s", a.Status, a.Body)
	}
}

// wantScopes requires the scopes stored for userID to be exactly want.
func wantScopes(t *testing.T, h *harness, userID string, want ...string) {
	t.Helper()

	if got, err := h.st.Scopes(context.Background(), userID, h.clientID); err != nil || !slices.Equal(got, want) {
		t.Errorf("stored scopes = %v, %v; want %v", got, err, want)
	}
}
