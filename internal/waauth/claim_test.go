package waauth

import (
	"context"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/samber/whatsapp-mcp/internal/mcpauth/conformance"
	"github.com/samber/whatsapp-mcp/internal/store"
)

// recordingUsers is the real store, recording the device deletions.
type recordingUsers struct {
	*store.Store

	mu      sync.Mutex
	deleted []string
}

func (r *recordingUsers) DeleteDevice(ctx context.Context, deviceJID string) error {
	r.mu.Lock()
	r.deleted = append(r.deleted, deviceJID)
	r.mu.Unlock()

	return r.Store.DeleteDevice(ctx, deviceJID)
}

func (r *recordingUsers) deletions() []string {
	r.mu.Lock()
	defer r.mu.Unlock()

	return slices.Clone(r.deleted)
}

// gate makes f's Adopt block until the returned release runs.
func gate(f *fakePairing) (entered <-chan struct{}, release func()) {
	g, e := make(chan struct{}), make(chan struct{})

	f.mu.Lock()
	f.adoptGate, f.adoptEntered = g, e
	f.mu.Unlock()

	var once sync.Once

	return e, func() { once.Do(func() { close(g) }) }
}

// pairedTab is a pairing page whose device WhatsApp just linked.
type pairedTab struct {
	b    *conformance.Browser
	form string
	f    *fakePairing
	// perm is the permission page of the step.
	perm conformance.Answer
}

func (h *harness) pairedTab(dev uint8) pairedTab {
	h.t.Helper()

	b, pair, f := h.pairPage()
	form := stepForm(h.t, pair)

	f.succeed(testDeviceUser, dev)
	eventually(h.t, "paired", func() bool { return h.up.slotState(form.Get(fieldID)) == statePaired })

	path := pairPath(form)

	// Reaching the permission page is the browser's navigation after the
	// link; answering it is what claims the pairing.
	perm := b.Get(path)
	if !strings.Contains(perm.Body, `action="`+pathPermission+`"`) {
		h.t.Fatalf("paired tab got %d, want the permission page: %s", perm.Status, perm.Body)
	}

	return pairedTab{b: b, form: path, f: f, perm: perm}
}

// TestClaim_SameAccountSerialized: two pairings of one account claimed at
// once run one after the other, so the users row, the session kept and the
// devices deleted agree: the device adopted last is the one stored, and only
// the other one is deleted.
func TestClaim_SameAccountSerialized(t *testing.T) {
	t.Parallel()

	h := newHarness(t, harnessOpts{})
	users := &recordingUsers{Store: h.st}
	h.up.users = users

	a, b := h.pairedTab(3), h.pairedTab(4)
	aEntered, releaseA := gate(a.f)

	defer releaseA()

	doneA, doneB := make(chan conformance.Answer, 1), make(chan conformance.Answer, 1)

	go func() { doneA <- h.choose(a.b, a.perm, valueRead) }()

	<-aEntered

	go func() { doneB <- h.choose(b.b, b.perm, valueRead) }()

	// While A's adoption is held, B's claim must not reach Adopt.
	time.Sleep(300 * time.Millisecond)

	if _, _, _, adopted := b.f.counts(); len(adopted) != 0 {
		t.Fatal("second claim of the account ran while the first one was adopting")
	}

	releaseA()

	for name, ch := range map[string]chan conformance.Answer{"A": doneA, "B": doneB} {
		if ans := <-ch; ans.Status != http.StatusSeeOther {
			t.Errorf("tab %s = %d, want the redirect to the client", name, ans.Status)
		}
	}

	u, err := h.st.UserByJIDOrID(context.Background(), "+"+testDeviceUser)
	if err != nil {
		t.Fatal(err)
	}

	_, _, _, adoptedA := a.f.counts()
	_, _, _, adoptedB := b.f.counts()

	if len(adoptedA) != 1 || len(adoptedB) != 1 {
		t.Fatalf("adopted A %v, B %v; want one each", adoptedA, adoptedB)
	}

	devA, devB := testDeviceUser+":3@s.whatsapp.net", testDeviceUser+":4@s.whatsapp.net"
	if u.DeviceJID != devB {
		t.Errorf("stored device = %s, want the last adopted one %s", u.DeviceJID, devB)
	}

	if got := users.deletions(); !slices.Equal(got, []string{devA}) {
		t.Errorf("deleted devices = %v, want only the replaced one [%s]", got, devA)
	}

	h.up.mu.Lock()
	locks := len(h.up.claimLocks)
	h.up.mu.Unlock()

	if locks != 0 {
		t.Errorf("%d account locks left after the claims, want none", locks)
	}
}

// TestClaim_AdoptGetsPreviousDevice: the claim tells Adopt which device the
// account had, so an idle one is logged out; a first pairing passes none.
func TestClaim_AdoptGetsPreviousDevice(t *testing.T) {
	t.Parallel()

	h := newHarness(t, harnessOpts{})
	ctx := context.Background()

	first := h.pairedTab(2)
	if ans := h.choose(first.b, first.perm, valueRead); ans.Status != http.StatusSeeOther {
		t.Fatalf("first claim = %d, want the redirect to the client", ans.Status)
	}

	u, err := h.st.UserByJIDOrID(ctx, "+"+testDeviceUser)
	if err != nil {
		t.Fatal(err)
	}

	second := h.pairedTab(3)
	if ans := h.choose(second.b, second.perm, valueRead); ans.Status != http.StatusSeeOther {
		t.Fatalf("second claim = %d, want the redirect to the client", ans.Status)
	}

	first.f.mu.Lock()
	got1 := append([]string(nil), first.f.prevDevices...)
	first.f.mu.Unlock()

	second.f.mu.Lock()
	got2 := append([]string(nil), second.f.prevDevices...)
	second.f.mu.Unlock()

	if !slices.Equal(got1, []string{""}) {
		t.Errorf("first pairing got previous devices %q, want one empty", got1)
	}

	if !slices.Equal(got2, []string{u.DeviceJID}) {
		t.Errorf("second pairing got previous devices %q, want [%s]", got2, u.DeviceJID)
	}
}

// TestClaim_FailedAdoptKeepsNewerDevice: a failed adoption restores the
// previous device only if no newer device was stored meanwhile.
func TestClaim_FailedAdoptKeepsNewerDevice(t *testing.T) {
	t.Parallel()

	h := newHarness(t, harnessOpts{})
	ctx := context.Background()

	u, err := h.st.UpsertUser(ctx, testDeviceUser+"@s.whatsapp.net")
	if err != nil {
		t.Fatal(err)
	}

	if _, err := h.st.SetDevice(ctx, u.ID, testDeviceUser+":1@s.whatsapp.net"); err != nil {
		t.Fatal(err)
	}

	tab := h.pairedTab(2)
	entered, release := gate(tab.f)

	tab.f.mu.Lock()
	tab.f.adoptErr = context.Canceled
	tab.f.mu.Unlock()

	done := make(chan conformance.Answer, 1)

	go func() { done <- h.choose(tab.b, tab.perm, valueRead) }()

	<-entered

	// Another path (an operator, an older code path) stores a newer device
	// while the adoption is held.
	newer := testDeviceUser + ":9@s.whatsapp.net"
	if _, err := h.st.SetDevice(ctx, u.ID, newer); err != nil {
		t.Fatal(err)
	}

	release()

	if ans := <-done; ans.Status != http.StatusBadRequest {
		t.Errorf("failed adoption = %d, want the step-failed page", ans.Status)
	}

	if got, err := h.st.Device(ctx, u.ID); err != nil || got != newer {
		t.Errorf("device after a failed adoption = %q (%v), want the newer %q kept", got, err, newer)
	}
}

// TestClaim_SweepDuringAdoptDoesNotLogOut: a slot reaching its deadline
// while its device is being adopted is not logged out by the sweep.
func TestClaim_SweepDuringAdoptDoesNotLogOut(t *testing.T) {
	t.Parallel()

	h := newHarness(t, harnessOpts{})
	tab := h.pairedTab(5)
	entered, release := gate(tab.f)

	defer release()

	done := make(chan conformance.Answer, 1)

	go func() { done <- h.choose(tab.b, tab.perm, valueRead) }()

	<-entered

	h.clock.advance(slotTTL)
	h.up.sweep(context.Background())

	if _, d, l, _ := tab.f.counts(); l != 0 || d != 0 {
		t.Fatalf("sweep during adoption: %d logouts, %d disconnects; want none", l, d)
	}

	release()

	if ans := <-done; ans.Status != http.StatusSeeOther {
		t.Errorf("claim = %d, want the redirect", ans.Status)
	}

	if _, d, l, adopted := tab.f.counts(); l != 0 || d != 0 || len(adopted) != 1 {
		t.Errorf("after the claim: %d logouts, %d disconnects, adopted %v; want adopted, never logged out", l, d, adopted)
	}
}

// TestPair_TwoTabsOneBrowser: a second sign-in in the same browser keeps
// the first tab's pairing step usable.
func TestPair_TwoTabsOneBrowser(t *testing.T) {
	t.Parallel()

	h := newHarness(t, harnessOpts{})
	b := conformance.NewBrowser(t, h.srv.URL)

	first := stepForm(t, h.signInWith(b))
	second := stepForm(t, h.signInWith(b))

	// An ordered slice, not a map: pairing client i belongs to the i-th link,
	// and a map's random iteration order would pair the QR code of client 0
	// with the wrong tab.
	for _, tab := range []struct {
		name string
		form url.Values
	}{{"first", first}, {"second", second}} {
		a := b.Post(pathLink, with(tab.form, fieldAccept, valueYes))
		if a.Status != http.StatusSeeOther {
			t.Fatalf("%s tab link = %d, want 303: %s", tab.name, a.Status, a.Body)
		}
	}

	for i, form := range []url.Values{first, second} {
		h.client(i).code(testQRCode)

		eventually(t, "QR in tab", func() bool {
			a := b.Get(pairPath(form))
			return a.Status == http.StatusOK && imgSrcRe.MatchString(a.Body)
		})
	}

	if a := b.Get(pairPath(first)); strings.Contains(a.Body, "Pairing not found") {
		t.Error("the second sign-in broke the first tab")
	}
}
