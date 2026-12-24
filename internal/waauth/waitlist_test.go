package waauth

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/samber/whatsapp-mcp/internal/mcpauth/conformance"
	"github.com/samber/whatsapp-mcp/internal/store"
)

const (
	// waitlistThanks is the confirmation the waitlist form answers with.
	waitlistThanks = "Thank you. We will email you once when sending is available."
)

// recordingWaitlist records the emails it receives, then defers to the store.
type recordingWaitlist struct {
	mu     sync.Mutex
	emails []string
	next   WaitlistStore
}

func (r *recordingWaitlist) AddWaitlist(ctx context.Context, email string, now time.Time) error {
	r.mu.Lock()
	r.emails = append(r.emails, email)
	r.mu.Unlock()

	return r.next.AddWaitlist(ctx, email, now)
}

func (r *recordingWaitlist) got() []string {
	r.mu.Lock()
	defer r.mu.Unlock()

	return append([]string(nil), r.emails...)
}

// fullWaitlist refuses every email.
type fullWaitlist struct{}

func (fullWaitlist) AddWaitlist(context.Context, string, time.Time) error {
	return store.ErrWaitlistFull
}

// waitlistHarness is a read-only harness whose waitlist records the emails.
func waitlistHarness(t *testing.T) (*harness, *recordingWaitlist) {
	t.Helper()

	rec := &recordingWaitlist{}
	h := newHarness(t, harnessOpts{noWrite: true, waitlist: rec})
	rec.next = h.st

	return h, rec
}

func submit(t *testing.T, b *conformance.Browser, page conformance.Answer, kv ...string) conformance.Answer {
	t.Helper()

	return b.Post(pathWaitlist, with(stepForm(t, page), kv...))
}

func TestWaitlist_StoresNormalizedEmail(t *testing.T) {
	t.Parallel()

	h, rec := waitlistHarness(t)
	b, page := h.permissionPage()

	a := submit(t, b, page, fieldEmail, "  A@B.co ", fieldConsent, valueYes)
	if a.Status != http.StatusOK || !strings.Contains(a.Body, waitlistThanks) {
		t.Fatalf("waitlist = %d, want 200 with the thanks: %s", a.Status, a.Body)
	}

	if got := rec.got(); len(got) != 1 || got[0] != "a@b.co" {
		t.Errorf("stored %v, want [a@b.co]", got)
	}

	if strings.Contains(a.Body, "a@b.co") {
		t.Error("the confirmation echoes the email")
	}
}

func TestWaitlist_DuplicateIsSuccess(t *testing.T) {
	t.Parallel()

	h, rec := waitlistHarness(t)
	b, page := h.permissionPage()

	var first conformance.Answer

	for i := range 2 {
		a := submit(t, b, page, fieldEmail, "a@b.co", fieldConsent, valueYes)
		if i == 0 {
			first = a
		}

		if a.Status != http.StatusOK || !strings.Contains(a.Body, waitlistThanks) {
			t.Errorf("submission %d = %d, want the same confirmation", i+1, a.Status)
		}
	}

	if len(rec.got()) != 2 || first.Status != http.StatusOK {
		t.Errorf("store calls = %d, want 2", len(rec.got()))
	}
}

func TestWaitlist_InvalidEmailsRefused(t *testing.T) {
	t.Parallel()

	long := strings.Repeat("a", 255-len("@b.co")) + "@b.co"

	for _, in := range []string{"", "a@", "Name <a@b.co>", long, "a@bé.co", "a@xn--b.coé", "   ", "a b@c.co", "(c) a@b.co"} {
		h, rec := waitlistHarness(t)
		b, page := h.permissionPage()

		a := submit(t, b, page, fieldEmail, in, fieldConsent, valueYes)
		if a.Status != http.StatusBadRequest || !strings.Contains(a.Body, "name@example.com") {
			t.Errorf("email %q: %d, want 400 with an example", in, a.Status)
		}

		if len(rec.got()) != 0 {
			t.Errorf("email %q reached the store", in)
		}
	}
}

func TestWaitlist_ExactLimitAccepted(t *testing.T) {
	t.Parallel()

	h, rec := waitlistHarness(t)
	b, page := h.permissionPage()
	email := strings.Repeat("a", 64) + "@" + strings.Repeat("b", 254-64-1-len(".co")) + ".co"

	if len(email) != maxEmailBytes {
		t.Fatalf("test email is %d bytes, want %d", len(email), maxEmailBytes)
	}

	a := submit(t, b, page, fieldEmail, email, fieldConsent, valueYes)
	if a.Status != http.StatusOK || len(rec.got()) != 1 {
		t.Errorf("254-byte email = %d (%d stored), want accepted", a.Status, len(rec.got()))
	}
}

func TestWaitlist_RequiresConsentCheckbox(t *testing.T) {
	t.Parallel()

	h, rec := waitlistHarness(t)
	b, page := h.permissionPage()

	for _, consent := range []string{"", "no", "on"} {
		kv := []string{fieldEmail, "a@b.co"}
		if consent != "" {
			kv = append(kv, fieldConsent, consent)
		}

		a := submit(t, b, page, kv...)
		if a.Status != http.StatusBadRequest || !strings.Contains(a.Body, `action="/oauth/whatsapp/waitlist"`) {
			t.Errorf("consent=%q: %d, want 400 with the form again", consent, a.Status)
		}
	}

	if len(rec.got()) != 0 {
		t.Errorf("emails stored without consent: %v", rec.got())
	}
}

func TestWaitlist_WrongCookieRefused(t *testing.T) {
	t.Parallel()

	h, rec := waitlistHarness(t)
	_, page := h.permissionPage()
	stranger := conformance.NewBrowser(t, h.srv.URL)

	if a := submit(t, stranger, page, fieldEmail, "a@b.co", fieldConsent, valueYes); a.Status != http.StatusBadRequest {
		t.Errorf("waitlist from another browser = %d, want 400", a.Status)
	}

	b, page2 := h.permissionPage()
	if a := submit(t, b, page2, fieldEmail, "a@b.co", fieldConsent, valueYes, fieldCSRF, "wrong"); a.Status != http.StatusBadRequest {
		t.Errorf("waitlist with a wrong CSRF value = %d, want 400", a.Status)
	}

	if len(rec.got()) != 0 {
		t.Errorf("emails stored: %v", rec.got())
	}
}

func TestWaitlist_NotShownWhenNotReadOnly(t *testing.T) {
	t.Parallel()

	h := newHarness(t, harnessOpts{})
	b, page := h.permissionPage()

	for _, banned := range []string{pathWaitlist, "Sending is disabled", "email"} {
		if strings.Contains(page.Body, banned) {
			t.Errorf("warning page outside read-only mode contains %q", banned)
		}
	}

	if a := submit(t, b, page, fieldEmail, "a@b.co", fieldConsent, valueYes); a.Status != http.StatusNotFound {
		t.Errorf("waitlist POST outside read-only mode = %d, want 404", a.Status)
	}
}

// TestWaitlist_FullRefusesNew: the store's cap shows a clear page.
func TestWaitlist_FullRefusesNew(t *testing.T) {
	t.Parallel()

	h := newHarness(t, harnessOpts{noWrite: true, waitlist: fullWaitlist{}})
	b, page := h.permissionPage()

	a := submit(t, b, page, fieldEmail, "a@b.co", fieldConsent, valueYes)
	if a.Status != http.StatusServiceUnavailable || strings.Contains(a.Body, waitlistThanks) {
		t.Errorf("full waitlist = %d, want 503 without the thanks", a.Status)
	}
}

func TestWaitlist_PerSlotAndBodyLimits(t *testing.T) {
	t.Parallel()

	h, rec := waitlistHarness(t)
	b, page := h.permissionPage()

	for i := range maxWaitlistPerSlot {
		if a := submit(t, b, page, fieldEmail, "a@b.co", fieldConsent, valueYes); a.Status != http.StatusOK {
			t.Fatalf("submission %d = %d, want 200", i+1, a.Status)
		}
	}

	if a := submit(t, b, page, fieldEmail, "c@d.co", fieldConsent, valueYes); a.Status != http.StatusTooManyRequests {
		t.Errorf("4th submission = %d, want 429", a.Status)
	}

	b2, page2 := h.permissionPage()

	a := submit(t, b2, page2, fieldEmail, "e@f.co", fieldConsent, valueYes, "pad", strings.Repeat("x", maxWaitlistBodyBytes))
	if a.Status != http.StatusRequestEntityTooLarge {
		t.Errorf("oversized body = %d, want 413", a.Status)
	}

	if got := rec.got(); len(got) != maxWaitlistPerSlot {
		t.Errorf("store calls = %d, want %d", len(got), maxWaitlistPerSlot)
	}
}

// TestWaitlist_GlobalRate: past the global bucket, submissions are refused
// whatever the slot.
func TestWaitlist_GlobalRate(t *testing.T) {
	t.Parallel()

	// Every request comes from a new address: the pairing cap per address
	// would otherwise stop the test before the waitlist bucket.
	var n atomic.Int64

	rec := &recordingWaitlist{}
	h := newHarness(t, harnessOpts{noWrite: true, waitlist: rec, remoteAddr: func() string {
		i := n.Add(1)
		return fmt.Sprintf("10.%d.%d.1:4444", i/250, i%250)
	}})
	rec.next = h.st

	accepted, refused := 0, 0

	for range waitlistPerMinute + 2 {
		b, page := h.permissionPage()

		switch submit(t, b, page, fieldEmail, "a@b.co", fieldConsent, valueYes).Status {
		case http.StatusOK:
			accepted++
		case http.StatusTooManyRequests:
			refused++
		}
	}

	if accepted != waitlistPerMinute || refused != 2 || len(rec.got()) != waitlistPerMinute {
		t.Errorf("accepted %d, refused %d, stored %d; want %d, 2, %d", accepted, refused, len(rec.got()), waitlistPerMinute, waitlistPerMinute)
	}
}

func TestWaitlist_EmailNeverInLogs(t *testing.T) {
	t.Parallel()

	h, _ := waitlistHarness(t)
	b, page := h.permissionPage()

	submit(t, b, page, fieldEmail, "secret.person@example.org", fieldConsent, valueYes)
	submit(t, b, page, fieldEmail, "Bad <secret.other@example.org>", fieldConsent, valueYes)

	if logs := h.logs.String(); strings.Contains(logs, "secret.person") || strings.Contains(logs, "secret.other") {
		t.Errorf("an email reached the logs: %s", logs)
	}
}

func TestPermissionPage_BlockedAccountSeesWaitlistAndDisabledWrite(t *testing.T) {
	t.Parallel()

	h, _ := waitlistHarness(t)
	_, page := h.permissionPage()

	for _, want := range []string{
		`action="/oauth/whatsapp/permission"`, `value="read" checked`, `value="write" disabled`,
		`action="/oauth/whatsapp/waitlist"`, `type="email"`,
		"I agree to be contacted once, by email, when sending is available", "365 days",
	} {
		if !strings.Contains(page.Body, want) {
			t.Errorf("permission page of a blocked account lacks %q", want)
		}
	}

	if strings.Contains(strings.ToLower(page.Body), "allowlist") {
		t.Error("permission page contains \"allowlist\"")
	}

	// The loader script is the only one (TestPermissionPage_ShowsLoaderScript).
	if strings.Count(page.Body, "<script") != 1 {
		t.Errorf("permission page carries %d scripts, want 1", strings.Count(page.Body, "<script"))
	}
}

// TestPermissionPage_AllowedAccountHasNoWaitlist: an account that may write
// sees both choices enabled and no waitlist form.
func TestPermissionPage_AllowedAccountHasNoWaitlist(t *testing.T) {
	t.Parallel()

	h := newHarness(t, harnessOpts{})
	_, page := h.permissionPage()

	if !strings.Contains(page.Body, `value="write">`) || strings.Contains(page.Body, `value="write" disabled`) {
		t.Errorf("Read and write is not enabled: %s", page.Body)
	}

	for _, banned := range []string{pathWaitlist, `type="email"`} {
		if strings.Contains(page.Body, banned) {
			t.Errorf("permission page of an allowed account contains %q", banned)
		}
	}
}

// TestWarningPage_NoSendingNotice: the warning page comes before pairing, when
// the account is unknown, so it carries no sending notice and no waitlist.
func TestWarningPage_NoSendingNotice(t *testing.T) {
	t.Parallel()

	h := newHarness(t, harnessOpts{noWrite: true})
	_, page := h.signIn()

	for _, banned := range []string{"Sending is disabled", pathWaitlist, `type="email"`} {
		if strings.Contains(page.Body, banned) {
			t.Errorf("warning page contains %q", banned)
		}
	}
}

func TestWaitlist_SignupHookCounts(t *testing.T) {
	t.Parallel()

	h, _ := waitlistHarness(t)
	n := 0
	h.up.onSignup = func() { n++ }

	b, page := h.permissionPage()
	submit(t, b, page, fieldEmail, "a@b.co", fieldConsent, valueYes)
	submit(t, b, page, fieldEmail, "bad", fieldConsent, valueYes)

	if n != 1 {
		t.Errorf("signup hook ran %d times, want 1", n)
	}
}
