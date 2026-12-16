package waauth

import (
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/samber/whatsapp-mcp/internal/mcpauth/conformance"
)

// phoneNumber is the i-th fictional German mobile number; phoneDigits its
// digits, for log and page checks.
func phoneNumber(i int) string { return "+4915112345" + pad3(i) }

func pad3(i int) string {
	s := itoa(i)
	for len(s) < 3 {
		s = "0" + s
	}

	return s
}

// phoneHarness spreads the sign-ins over many addresses, so only the phone
// limits under test can refuse.
func phoneHarness(t *testing.T) *harness {
	t.Helper()

	var n atomic.Int64

	return newHarness(t, harnessOpts{remoteAddr: func() string { return "198.51.100." + itoa(int(n.Add(1)%250)) + ":1" }})
}

// requestCode opens a fresh pairing page and asks for a code for number.
func (h *harness) requestCode(number string) (conformance.Answer, *fakePairing) {
	h.t.Helper()

	b, pair, f := h.pairPage()

	return b.Post(pathPhone, with(stepForm(h.t, pair), fieldPhone, number)), f
}

func (h *harness) refusals() []string {
	h.mu.Lock()
	defer h.mu.Unlock()

	return slices.Clone(h.phoneRefusals)
}

func TestPhone_GlobalLimit(t *testing.T) {
	t.Parallel()

	h := phoneHarness(t)

	for i := range phoneCodeBurst {
		if a, _ := h.requestCode(phoneNumber(i)); a.Status != http.StatusSeeOther {
			t.Fatalf("code %d = %d, want 303", i+1, a.Status)
		}
	}

	a, f := h.requestCode(phoneNumber(phoneCodeBurst))
	if a.Status != http.StatusTooManyRequests || !strings.Contains(a.Body, "Too many codes") {
		t.Errorf("code past the global limit = %d, want 429: %s", a.Status, a.Body)
	}

	f.mu.Lock()
	calls := len(f.phones)
	f.mu.Unlock()

	if calls != 0 {
		t.Errorf("PairPhone called past the global limit")
	}

	if got := h.refusals(); !slices.Equal(got, []string{PhoneRefusedRate}) {
		t.Errorf("refusal hook = %v, want [%s]", got, PhoneRefusedRate)
	}

	// The bucket refills with time.
	h.clock.advance(time.Minute)

	if a, _ := h.requestCode(phoneNumber(phoneCodeBurst + 1)); a.Status != http.StatusSeeOther {
		t.Errorf("code after a minute = %d, want 303", a.Status)
	}
}

func TestPhone_PerNumberCooldown(t *testing.T) {
	t.Parallel()

	h := phoneHarness(t)
	number := phoneNumber(7)

	if a, _ := h.requestCode(number); a.Status != http.StatusSeeOther {
		t.Fatalf("first code = %d, want 303", a.Status)
	}

	// Another page, same number, still in the cooldown.
	a, f := h.requestCode(" " + number[:3] + " " + number[3:])
	if a.Status != http.StatusTooManyRequests || !strings.Contains(a.Body, "already requested") {
		t.Errorf("same number in its cooldown = %d, want 429: %s", a.Status, a.Body)
	}

	f.mu.Lock()
	calls := len(f.phones)
	f.mu.Unlock()

	if calls != 0 {
		t.Error("PairPhone called during the cooldown")
	}

	if a, _ := h.requestCode(phoneNumber(8)); a.Status != http.StatusSeeOther {
		t.Errorf("another number = %d, want 303", a.Status)
	}

	h.clock.advance(phoneCodeCooldown - time.Second)

	if a, _ := h.requestCode(number); a.Status != http.StatusTooManyRequests {
		t.Errorf("1 s before the cooldown ends = %d, want 429", a.Status)
	}

	h.clock.advance(time.Second)

	if a, _ := h.requestCode(number); a.Status != http.StatusSeeOther {
		t.Errorf("after the cooldown = %d, want 303", a.Status)
	}

	if got := h.refusals(); !slices.Equal(got, []string{PhoneRefusedCooldown, PhoneRefusedCooldown}) {
		t.Errorf("refusal hook = %v, want two %s", got, PhoneRefusedCooldown)
	}
}

// TestPhone_CooldownMessageSaysHowLong: the refusal page tells how long to
// wait, in seconds under a minute and in whole minutes (rounded up) above.
func TestPhone_CooldownMessageSaysHowLong(t *testing.T) {
	t.Parallel()

	h := phoneHarness(t)
	number := phoneNumber(9)

	if a, _ := h.requestCode(number); a.Status != http.StatusSeeOther {
		t.Fatalf("first code = %d, want 303", a.Status)
	}

	// Cumulative steps through the 180 s cooldown: 180, 150, 90, 60, 31, 1 s left.
	cases := []struct {
		step time.Duration
		want string
	}{
		{0, "in 3 minutes"},
		{30 * time.Second, "in 3 minutes"},
		{60 * time.Second, "in 2 minutes"},
		{30 * time.Second, "in 60 seconds"},
		{29 * time.Second, "in 31 seconds"},
		{30 * time.Second, "in 1 second."},
	}

	var elapsed time.Duration

	for _, c := range cases {
		h.clock.advance(c.step)
		elapsed += c.step

		a, _ := h.requestCode(number)
		if a.Status != http.StatusTooManyRequests || !strings.Contains(a.Body, c.want) {
			t.Errorf("after %s = %d, want 429 with %q: %s", elapsed, a.Status, c.want, a.Body)
		}
	}
}

// TestPhone_CooldownMapBoundedAndSwept: expired entries leave at the sweep,
// and a full map refuses new numbers instead of growing.
func TestPhone_CooldownMapBoundedAndSwept(t *testing.T) {
	t.Parallel()

	h := phoneHarness(t)
	u := h.up

	now := h.clock.now()
	for i := range maxPhoneCooldowns {
		if !u.takePhoneCooldown(phoneNumber(i%1000)+itoa(i), now) {
			t.Fatalf("cooldown %d refused before the cap", i)
		}
	}

	if u.takePhoneCooldown("+33600000000", now) {
		t.Error("cooldown map grew past its cap")
	}

	h.clock.advance(phoneCodeCooldown)
	u.sweep(t.Context())

	u.mu.Lock()
	left := len(u.phoneCooldowns)
	u.mu.Unlock()

	if left != 0 {
		t.Errorf("%d expired cooldowns left after the sweep", left)
	}
}

// TestPhone_CooldownKeyIsKeyedHash: the map holds an HMAC under a key made
// per process, never the number: two upstreams key one number differently.
func TestPhone_CooldownKeyIsKeyedHash(t *testing.T) {
	t.Parallel()

	a, b := phoneHarness(t).up, phoneHarness(t).up
	if a.phoneKey(phoneNumber(1)) == b.phoneKey(phoneNumber(1)) {
		t.Error("two upstreams derive the same key for one number")
	}

	if a.phoneKey(phoneNumber(1)) == a.phoneKey(phoneNumber(2)) {
		t.Error("two numbers share a key")
	}
}

func TestPhone_NumberNeverLoggedOrEchoed(t *testing.T) {
	t.Parallel()

	h := phoneHarness(t)

	var pages []string

	for i := range phoneCodeBurst + 1 {
		a, _ := h.requestCode(phoneNumber(i % 2))
		pages = append(pages, a.Body)
	}

	for i := range 2 {
		digits := strings.TrimPrefix(phoneNumber(i), "+")
		if strings.Contains(h.logs.String(), digits[2:]) {
			t.Errorf("number %d reached the logs", i)
		}

		for _, p := range pages {
			if strings.Contains(p, digits[2:]) {
				t.Errorf("number %d echoed on a page", i)
			}
		}
	}
}

// TestPhone_SameNumberSamePageShowsCodeAgain: asking again for the number
// whose code the page already holds redirects to that code. WhatsApp is not
// asked a second time and no refusal is counted.
func TestPhone_SameNumberSamePageShowsCodeAgain(t *testing.T) {
	t.Parallel()

	h := phoneHarness(t)
	number := phoneNumber(11)

	b, pair, f := h.pairPage()
	form := with(stepForm(t, pair), fieldPhone, number)

	if a := b.Post(pathPhone, form); a.Status != http.StatusSeeOther {
		t.Fatalf("first code = %d, want 303", a.Status)
	}

	if a := b.Post(pathPhone, form); a.Status != http.StatusSeeOther {
		t.Errorf("same number again = %d, want 303: %s", a.Status, a.Body)
	}

	f.mu.Lock()
	calls := len(f.phones)
	f.mu.Unlock()

	if calls != 1 {
		t.Errorf("PairPhone called %d times, want 1", calls)
	}

	if got := h.refusals(); len(got) != 0 {
		t.Errorf("refusal hook = %v, want none", got)
	}
}
