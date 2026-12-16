package waauth

import (
	"context"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
)

// scopesOf reads the scopes stored for the test account.
func scopesOf(t *testing.T, h *harness) []string {
	t.Helper()

	u, err := h.st.UserByJIDOrID(context.Background(), "+"+testDeviceUser)
	if err != nil {
		return nil
	}

	got, err := h.st.Scopes(context.Background(), u.ID)
	if err != nil {
		t.Fatalf("Scopes: %v", err)
	}

	return got
}

func TestPermission_ReadAndWriteStoresBothScopes(t *testing.T) {
	t.Parallel()

	h := newHarness(t, harnessOpts{})
	b, page, f := h.pairPage()
	f.succeed(testDeviceUser, 1)

	end := h.finishPairing(b, pairPath(stepForm(t, page)), valueWrite)
	if end.Status != http.StatusSeeOther {
		t.Fatalf("answer = %d, want the redirect", end.Status)
	}

	if got := scopesOf(t, h); !slices.Equal(got, []string{valueRead, valueWrite}) {
		t.Errorf("scopes = %v, want [read write]", got)
	}
}

// TestPermission_NoScopeBeforeTheChoice: the account is not claimed, so no
// user row and no scope exist while the page waits for the choice.
func TestPermission_NoScopeBeforeTheChoice(t *testing.T) {
	t.Parallel()

	h := newHarness(t, harnessOpts{})
	b, page, f := h.pairPage()
	f.succeed(testDeviceUser, 1)

	eventually(t, "permission page", func() bool {
		return strings.Contains(b.Get(pairPath(stepForm(t, page))).Body, pathPermission)
	})

	if _, err := h.st.UserByJIDOrID(context.Background(), "+"+testDeviceUser); err == nil {
		t.Error("a user exists before the user chose")
	}

	if _, _, _, adopted := f.counts(); len(adopted) != 0 {
		t.Errorf("device adopted %v before the choice", adopted)
	}
}

// TestPermission_BlockedAccountCannotChooseWrite: the disabled radio is not the
// gate; a forged form is refused and stores nothing.
func TestPermission_BlockedAccountCannotChooseWrite(t *testing.T) {
	t.Parallel()

	h := newHarness(t, harnessOpts{noWrite: true})
	b, page, f := h.pairPage()
	f.succeed(testDeviceUser, 1)

	path := pairPath(stepForm(t, page))

	perm := h.permissionAt(b, path)

	if a := h.choose(b, perm, valueWrite); a.Status != http.StatusForbidden || !strings.Contains(a.Body, msgWriteBlocked) {
		t.Fatalf("forged write choice = %d, want 403 with the message", a.Status)
	}

	if got := scopesOf(t, h); len(got) != 0 {
		t.Errorf("scopes = %v, want none after a refused choice", got)
	}

	// The step is still open: reading remains possible.
	if a := h.choose(b, perm, valueRead); a.Status != http.StatusSeeOther {
		t.Errorf("read choice after a refusal = %d, want the redirect", a.Status)
	}
}

func TestPermission_InvalidChoiceRefused(t *testing.T) {
	t.Parallel()

	for _, bad := range []string{"", "admin", "READ", "read write", "none"} {
		h := newHarness(t, harnessOpts{})
		b, page, f := h.pairPage()
		f.succeed(testDeviceUser, 1)

		perm := h.permissionAt(b, pairPath(stepForm(t, page)))

		if a := h.choose(b, perm, bad); a.Status != http.StatusBadRequest || !strings.Contains(a.Body, msgScopeInvalid) {
			t.Errorf("choice %q = %d, want 400 with the message", bad, a.Status)
		}

		if got := scopesOf(t, h); len(got) != 0 {
			t.Errorf("choice %q stored scopes %v", bad, got)
		}
	}
}

// TestPermission_AnswerIsClaimedOnce: a second submit never claims again.
func TestPermission_AnswerIsClaimedOnce(t *testing.T) {
	t.Parallel()

	h := newHarness(t, harnessOpts{})
	b, page, f := h.pairPage()
	f.succeed(testDeviceUser, 1)

	perm := h.permissionAt(b, pairPath(stepForm(t, page)))

	if a := h.choose(b, perm, valueRead); a.Status != http.StatusSeeOther {
		t.Fatalf("first answer = %d, want the redirect", a.Status)
	}

	if a := h.choose(b, perm, valueWrite); a.Status == http.StatusSeeOther {
		t.Error("second answer redirected again")
	}

	if got := scopesOf(t, h); !slices.Equal(got, []string{valueRead}) {
		t.Errorf("scopes = %v, want [read]: the second answer must not change them", got)
	}

	if _, _, _, adopted := f.counts(); len(adopted) != 1 {
		t.Errorf("adopted %d times, want 1", len(adopted))
	}
}

// TestPermission_FormBeforePairingRefused: a permission form posted while the
// step has no paired account is not accepted.
func TestPermission_FormBeforePairingRefused(t *testing.T) {
	t.Parallel()

	h := newHarness(t, harnessOpts{})
	b, page := h.signIn()

	if a := h.choose(b, page, valueRead); a.Status == http.StatusSeeOther || a.Status == http.StatusOK {
		t.Errorf("permission before pairing = %d, want a refusal", a.Status)
	}
}

// TestPermission_RepairReplacesScopes: pairing again applies the new choice.
func TestPermission_RepairReplacesScopes(t *testing.T) {
	t.Parallel()

	h := newHarness(t, harnessOpts{})

	for i, scope := range []string{valueWrite, valueRead} {
		b, page, f := h.pairPage()
		f.succeed(testDeviceUser, uint8(i+1))

		if a := h.finishPairing(b, pairPath(stepForm(t, page)), scope); a.Status != http.StatusSeeOther {
			t.Fatalf("pairing %d = %d, want the redirect", i+1, a.Status)
		}
	}

	if got := scopesOf(t, h); !slices.Equal(got, []string{valueRead}) {
		t.Errorf("scopes after the second pairing = %v, want [read]", got)
	}
}

// TestPermission_ConcurrentAnswersClaimOnce: answers that arrive together, all
// past the first state check, still claim the pairing once.
func TestPermission_ConcurrentAnswersClaimOnce(t *testing.T) {
	t.Parallel()

	const answers = 8

	h := newHarness(t, harnessOpts{})
	b, page, f := h.pairPage()
	f.succeed(testDeviceUser, 1)

	perm := h.permissionAt(b, pairPath(stepForm(t, page)))

	var wg sync.WaitGroup

	for range answers {
		wg.Add(1)

		go func() {
			defer wg.Done()

			h.choose(b, perm, valueWrite)
		}()
	}

	wg.Wait()

	if _, _, _, adopted := f.counts(); len(adopted) != 1 {
		t.Errorf("adopted %d times, want 1", len(adopted))
	}
}
