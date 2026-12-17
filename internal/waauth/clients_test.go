package waauth

import (
	"context"
	"net/http"
	"slices"
	"testing"
)

// scopesOfClient reads what the paired test account allowed clientID.
func scopesOfClient(t *testing.T, h *harness, clientID string) []string {
	t.Helper()

	u, err := h.st.UserByJIDOrID(context.Background(), "+"+testDeviceUser)
	if err != nil {
		t.Fatalf("UserByJIDOrID: %v", err)
	}

	got, err := h.st.Scopes(context.Background(), u.ID, clientID)
	if err != nil {
		t.Fatalf("Scopes: %v", err)
	}

	return got
}

// pairClient pairs the test account for the MCP client clientID with the
// scope choice scope, through the permission page.
func pairClient(t *testing.T, h *harness, clientID, scope string, device uint8) {
	t.Helper()

	b, page, f := h.pairPageAs(clientID)
	f.succeed(testDeviceUser, device)

	if a := h.finishPairing(b, pairPath(stepForm(t, page)), scope); a.Status != http.StatusSeeOther {
		t.Fatalf("pairing for %s = %d, want the redirect", clientID, a.Status)
	}
}

// TestClaim_ScopesBelongToTheClient: two MCP clients pair the same phone. The
// second pairing replaces the device but keeps one user, and each client keeps
// the choice it made: the second client's Read only never downgrades the
// first client's Read and write.
func TestClaim_ScopesBelongToTheClient(t *testing.T) {
	t.Parallel()

	h := newHarness(t, harnessOpts{})

	claude := h.register()
	chatgpt := h.register()

	pairClient(t, h, claude, valueWrite, 1)
	pairClient(t, h, chatgpt, valueRead, 2)

	if got := scopesOfClient(t, h, claude); !slices.Equal(got, []string{valueRead, valueWrite}) {
		t.Errorf("first client's scopes = %v, want [read write]", got)
	}

	if got := scopesOfClient(t, h, chatgpt); !slices.Equal(got, []string{valueRead}) {
		t.Errorf("second client's scopes = %v, want [read]", got)
	}

	// The first client pairing again changes its own choice only.
	pairClient(t, h, claude, valueRead, 3)

	if got := scopesOfClient(t, h, claude); !slices.Equal(got, []string{valueRead}) {
		t.Errorf("first client's scopes after re-pair = %v, want [read]", got)
	}

	if got := scopesOfClient(t, h, chatgpt); !slices.Equal(got, []string{valueRead}) {
		t.Errorf("second client's scopes after first re-pair = %v, want [read]", got)
	}
}
