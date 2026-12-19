package waauth

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"

	"go.mau.fi/whatsmeow/types"

	"github.com/samber/whatsapp-mcp/internal/store"
	"github.com/samber/whatsapp-mcp/internal/wa"
)

const (
	// repairOld and repairPairing are the MCP clients of the repair tests: the
	// one that holds the account before, and the one that pairs again.
	repairOld     = "https://old-client.example.com/client.json"
	repairPairing = "https://pairing-client.example.com/client.json"
)

// endRecorder is the real store, recording the calls to EndOtherClients and
// optionally failing them.
type endRecorder struct {
	*store.Store

	mu    sync.Mutex
	calls [][2]string
	// err, when set, is returned in place of running the call.
	err error
}

func (r *endRecorder) EndOtherClients(ctx context.Context, userID, exceptClientID string) (int, error) {
	r.mu.Lock()
	r.calls = append(r.calls, [2]string{userID, exceptClientID})
	err := r.err
	r.mu.Unlock()

	if err != nil {
		return 0, err
	}

	return r.Store.EndOtherClients(ctx, userID, exceptClientID)
}

func (r *endRecorder) callList() [][2]string {
	r.mu.Lock()
	defer r.mu.Unlock()

	return slices.Clone(r.calls)
}

// repairFixture is a user that an old client holds, with a stored device, and
// a pairing client about to claim a new device of the same account.
type repairFixture struct {
	h      *harness
	rec    *endRecorder
	userID string
	prev   string
	f      *fakePairing
	// ended collects what the end hook was told.
	mu    sync.Mutex
	ended []int
	errs  []error
}

func newRepairFixture(t *testing.T, result wa.AdoptResult) *repairFixture {
	t.Helper()

	h := newHarness(t, harnessOpts{})
	ctx := context.Background()
	rec := &endRecorder{Store: h.st}
	h.up.users = rec

	u, err := h.st.UpsertUser(ctx, testDeviceUser+"@s.whatsapp.net")
	if err != nil {
		t.Fatal(err)
	}

	prev := types.NewADJID(testDeviceUser, 0, 1).String()
	if _, err := h.st.SetDevice(ctx, u.ID, prev); err != nil {
		t.Fatal(err)
	}

	if err := h.st.SetScopes(ctx, u.ID, repairOld, []string{store.ScopeRead, store.ScopeWrite}); err != nil {
		t.Fatal(err)
	}

	f := newFakePairing()
	f.adoptResult = result

	fx := &repairFixture{h: h, rec: rec, userID: u.ID, prev: prev, f: f}
	h.up.onOthersEnded = func(n int, err error) {
		fx.mu.Lock()
		defer fx.mu.Unlock()

		fx.ended = append(fx.ended, n)
		fx.errs = append(fx.errs, err)
	}
	h.up.endRetryWait = 0

	return fx
}

func (fx *repairFixture) claim(t *testing.T) (string, error) {
	t.Helper()

	return fx.h.up.claimDevice(context.Background(), fx.f, types.NewADJID(testDeviceUser, 0, 2), repairPairing, []string{store.ScopeRead})
}

func (fx *repairFixture) oldScopes(t *testing.T) []string {
	t.Helper()

	sc, err := fx.h.st.Scopes(context.Background(), fx.userID, repairOld)
	if err != nil {
		t.Fatal(err)
	}

	return sc
}

// The previous device was found removed on the phone: the old client loses its
// grant, the pairing client keeps the scopes it chose, the user is the same.
func TestClaim_RemovedPreviousDeviceEndsTheOtherClients(t *testing.T) {
	t.Parallel()

	fx := newRepairFixture(t, wa.AdoptResult{PreviousDeviceRemoved: true})

	userID, err := fx.claim(t)
	if err != nil {
		t.Fatalf("claim: %v", err)
	}

	if userID != fx.userID {
		t.Errorf("user = %q, want the same user %q", userID, fx.userID)
	}

	if got := fx.rec.callList(); !slices.Equal(got, [][2]string{{fx.userID, repairPairing}}) {
		t.Errorf("EndOtherClients calls = %v, want one for the user except the pairing client", got)
	}

	if sc := fx.oldScopes(t); len(sc) != 0 {
		t.Errorf("old client scopes = %v, want none", sc)
	}

	if sc, err := fx.h.st.Scopes(context.Background(), fx.userID, repairPairing); err != nil || !slices.Equal(sc, []string{store.ScopeRead}) {
		t.Errorf("pairing client scopes = %v, %v; want [read]", sc, err)
	}

	if len(fx.ended) != 1 || fx.ended[0] != 1 || fx.errs[0] != nil {
		t.Errorf("end hook saw %v, %v; want one run that ended 1 client", fx.ended, fx.errs)
	}

	fx.checkLog(t)
}

// checkLog wants the fixed line with the internal user id and the count, and
// no account number or client id.
func (fx *repairFixture) checkLog(t *testing.T) {
	t.Helper()

	logs := fx.h.logs.String()
	if !strings.Contains(logs, "other clients ended") || !strings.Contains(logs, "user_id="+fx.userID) || !strings.Contains(logs, "clients=1") {
		t.Errorf("log lacks the fixed line with the user id and the count:\n%s", logs)
	}

	if strings.Contains(logs, testDeviceUser) || strings.Contains(logs, repairOld) {
		t.Errorf("log names the account or a client:\n%s", logs)
	}
}

// Control: the previous device was alive and logged out normally, the
// documented multi-client behavior: the old client keeps its scopes.
func TestClaim_LivePreviousDeviceKeepsTheOtherClients(t *testing.T) {
	t.Parallel()

	fx := newRepairFixture(t, wa.AdoptResult{})

	if _, err := fx.claim(t); err != nil {
		t.Fatalf("claim: %v", err)
	}

	if got := fx.rec.callList(); len(got) != 0 {
		t.Errorf("EndOtherClients calls = %v, want none", got)
	}

	if sc := fx.oldScopes(t); !slices.Equal(sc, []string{store.ScopeRead, store.ScopeWrite}) {
		t.Errorf("old client scopes = %v, want read and write kept", sc)
	}

	if len(fx.ended) != 0 {
		t.Errorf("end hook ran %v times, want never", fx.ended)
	}
}

// Tokens left behind by a failed revoke do not fail a pairing that has
// succeeded: the scope rows are gone, so the registry refuses those clients.
func TestClaim_TokenRevokeFailureKeepsThePairing(t *testing.T) {
	t.Parallel()

	fx := newRepairFixture(t, wa.AdoptResult{PreviousDeviceRemoved: true})
	fx.rec.err = errors.Join(store.ErrTokensNotRevoked, errors.New("disk"))

	if _, err := fx.claim(t); err != nil {
		t.Fatalf("claim: %v, want the pairing kept", err)
	}

	if len(fx.errs) != 1 || !errors.Is(fx.errs[0], store.ErrTokensNotRevoked) {
		t.Errorf("end hook errors = %v, want one wrapping ErrTokensNotRevoked", fx.errs)
	}
}

// When the other clients cannot be cut off at all, the pairing fails and the
// state returns to what it was, as for a failed adoption: no new device
// stored, the pairing client's scopes undone.
func TestClaim_EndFailureFailsThePairing(t *testing.T) {
	t.Parallel()

	fx := newRepairFixture(t, wa.AdoptResult{PreviousDeviceRemoved: true})
	fx.rec.err = errors.New("database is locked")

	if _, err := fx.claim(t); err == nil {
		t.Fatal("claim = nil, want the failure")
	}

	if n := len(fx.rec.callList()); n != endAttempts {
		t.Errorf("EndOtherClients attempts = %d, want %d", n, endAttempts)
	}

	if got, err := fx.h.st.Device(context.Background(), fx.userID); err != nil || got != fx.prev {
		t.Errorf("device after the failure = %q, %v; want the previous one %q", got, err, fx.prev)
	}

	if sc, err := fx.h.st.Scopes(context.Background(), fx.userID, repairPairing); err != nil || len(sc) != 0 {
		t.Errorf("pairing client scopes after the failure = %v, %v; want none", sc, err)
	}

	if len(fx.errs) != 1 || fx.errs[0] == nil {
		t.Errorf("end hook errors = %v, want the failure reported once", fx.errs)
	}
}
