package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/samber/whatsapp-mcp/internal/mcpauth"
	"github.com/samber/whatsapp-mcp/internal/mcpauth/conformance"
	"github.com/samber/whatsapp-mcp/internal/store"
	"github.com/samber/whatsapp-mcp/internal/wa"
	"github.com/samber/whatsapp-mcp/internal/waauth"
)

const (
	// paramCode and paramResource name OAuth request parameters.
	paramCode     = "code"
	paramResource = "resource"
	// paramGrantType names the OAuth grant parameter.
	paramGrantType = "grant_type"
	// paramRedirectURI names the OAuth redirect parameter.
	paramRedirectURI = "redirect_uri"
)

// pairingQueue hands the pairing upstream the scripted client of each
// sign-in, in order.
type pairingQueue struct {
	mu   sync.Mutex
	next []*scriptedPairing
}

func (q *pairingQueue) push(pc *scriptedPairing) {
	q.mu.Lock()
	defer q.mu.Unlock()

	q.next = append(q.next, pc)
}

func (q *pairingQueue) pop() (waauth.PairingClient, error) {
	q.mu.Lock()
	defer q.mu.Unlock()

	pc := q.next[0]
	q.next = q.next[1:]

	return pc, nil
}

// signedIn is what an MCP client holds after its sign-in.
type signedIn struct {
	clientID, access, refresh string
}

// pairAs runs the whole sign-in of a new MCP client through the real
// authorization server and WhatsApp upstream, with pc as the pairing client
// and scope as the answer of the permission page ("read" or "write").
func pairAs(t *testing.T, a *testApp, q *pairingQueue, pc *scriptedPairing, scope string) signedIn {
	t.Helper()

	pc.events = make(chan waauth.PairEvent, 2)
	q.push(pc)

	clientID := registerClient(t, a.srv.URL)
	verifier := strings.Repeat("v", 43)
	sum := sha256.Sum256([]byte(verifier))
	b := conformance.NewBrowser(t, a.srv.URL)

	warning := b.Follow(b.Consent(b.Get("/oauth/authorize?"+authorizeQuery(a, clientID, sum[:]).Encode()), conformance.ActionApprove))
	if warning.Status != http.StatusOK || !strings.Contains(warning.Body, "unofficial") {
		t.Fatalf("after consent = %d, want the warning page: %s", warning.Status, warning.Body)
	}

	_, form := conformance.ConsentForm(t, warning)
	form.Set("accept", "yes")

	if pair := b.Follow(b.Post("/oauth/whatsapp/link", form)); pair.Status != http.StatusOK {
		t.Fatalf("link = %d: %s", pair.Status, pair.Body)
	}

	pc.events <- waauth.PairEvent{Kind: waauth.EventSuccess}

	perm := waitForPermissionPage(b, "/oauth/whatsapp/pair?"+url.Values{"id": {form.Get("id")}}.Encode())

	_, answer := conformance.ConsentForm(t, perm)
	answer.Set("scope", scope)

	back := b.Post("/oauth/whatsapp/permission", answer)

	loc := back.Location()
	if loc == nil || !strings.HasPrefix(loc.String(), testClientRedirect) || loc.Query().Get(paramCode) == "" {
		t.Fatalf("pairing ended with %d %v, want a code for the client: %s", back.Status, loc, back.Body)
	}

	tok := send(t, http.MethodPost, a.srv.URL+"/oauth/token", tokenForm, url.Values{
		paramGrantType: {"authorization_code"}, paramCode: {loc.Query().Get(paramCode)}, paramRedirectURI: {testClientRedirect},
		fieldClientID: {clientID}, "code_verifier": {verifier}, paramResource: {a.srv.URL + "/mcp"},
	}.Encode(), http.StatusOK)

	access, _ := tok["access_token"].(string)
	refresh, _ := tok[fieldRefreshToken].(string)

	if access == "" || refresh == "" {
		t.Fatalf("token response without tokens: %v", tok)
	}

	return signedIn{clientID: clientID, access: access, refresh: refresh}
}

// refreshStatus asks for new tokens with the client's refresh token and
// returns the status.
func refreshStatus(t *testing.T, a *testApp, c signedIn) int {
	t.Helper()

	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, a.srv.URL+"/oauth/token", strings.NewReader(url.Values{
		paramGrantType: {fieldRefreshToken}, fieldRefreshToken: {c.refresh}, fieldClientID: {c.clientID}, paramResource: {a.srv.URL + "/mcp"},
	}.Encode()))
	if err != nil {
		t.Fatalf("request: %v", err)
	}

	req.Header.Set("Content-Type", tokenForm)

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("refresh: %v", err)
	}

	_ = resp.Body.Close()

	return resp.StatusCode
}

// repairApp is the server with the real authorization server and pairing
// upstream and a real store; WhatsApp is scripted.
func repairApp(t *testing.T) (*testApp, *pairingQueue) {
	t.Helper()

	q := &pairingQueue{}

	a := newTestAppWith(t, servedAuthConfig(t, slog.New(slog.DiscardHandler)), func(st *store.Store, srvURL string) mcpauth.Upstream {
		return waauth.New(waauth.Deps{
			Store: st, Issuer: srvURL, Callback: pairingCallbackPath, Retention: 6 * time.Hour,
			NewPairingClient: q.pop,
		})
	})

	return a, q
}

// TestRepair_RemovedDeviceEndsTheOtherClient is the audit's scenario: client A
// pairs, the owner removes the device on the phone while the session is idle
// (the server learns nothing), then client B pairs the same account. A holds
// nothing any more; B works with the scopes it chose.
func TestRepair_RemovedDeviceEndsTheOtherClient(t *testing.T) {
	t.Parallel()

	a, q := repairApp(t)
	ctx := context.Background()

	clientA := pairAs(t, a, q, &scriptedPairing{}, "write")

	if _, err := openSession(t, a.srv.URL+"/mcp", clientA.access); err != nil {
		t.Fatalf("client A before the repair: %v", err)
	}

	u, err := a.st.UserByJIDOrID(ctx, "+"+e2eAccount)
	if err != nil {
		t.Fatalf("user not stored: %v", err)
	}

	// The phone removed the device: the logout of the old one finds it gone.
	clientB := pairAs(t, a, q, &scriptedPairing{device: e2eDevice + 1, result: wa.AdoptResult{PreviousDeviceRemoved: true}}, "read")

	if _, err := openSession(t, a.srv.URL+"/mcp", clientA.access); err == nil {
		t.Error("client A's access token still opens a session after the device was removed on the phone")
	}

	if got := refreshStatus(t, a, clientA); got == http.StatusOK {
		t.Errorf("client A's refresh token still rotates (status %d)", got)
	}

	if sc, err := a.st.Scopes(ctx, u.ID, clientA.clientID); err != nil || len(sc) != 0 {
		t.Errorf("client A scopes = %v, %v; want none", sc, err)
	}

	if _, err := openSession(t, a.srv.URL+"/mcp", clientB.access); err != nil {
		t.Errorf("client B after pairing: %v", err)
	}

	if sc, err := a.st.Scopes(ctx, u.ID, clientB.clientID); err != nil || !slices.Equal(sc, []string{store.ScopeRead}) {
		t.Errorf("client B scopes = %v, %v; want [read], the choice of the permission page", sc, err)
	}

	same, err := a.st.UserByJIDOrID(ctx, "+"+e2eAccount)
	if err != nil || same.ID != u.ID {
		t.Errorf("user after the repair = %v, %v; want the same user %s", same.ID, err, u.ID)
	}
}

// TestRepair_LiveDeviceKeepsTheOtherClient is the control: the previous
// device was alive and is logged out normally, the documented multi-client
// behavior, so client A keeps its tokens and scopes.
func TestRepair_LiveDeviceKeepsTheOtherClient(t *testing.T) {
	t.Parallel()

	a, q := repairApp(t)
	ctx := context.Background()

	clientA := pairAs(t, a, q, &scriptedPairing{}, "write")
	clientB := pairAs(t, a, q, &scriptedPairing{device: e2eDevice + 1}, "read")

	u, err := a.st.UserByJIDOrID(ctx, "+"+e2eAccount)
	if err != nil {
		t.Fatalf("user not stored: %v", err)
	}

	if _, err := openSession(t, a.srv.URL+"/mcp", clientA.access); err != nil {
		t.Errorf("client A after another client paired: %v", err)
	}

	if got := refreshStatus(t, a, clientA); got != http.StatusOK {
		t.Errorf("client A's refresh token = %d, want it to rotate", got)
	}

	if sc, err := a.st.Scopes(ctx, u.ID, clientA.clientID); err != nil || !slices.Equal(sc, []string{store.ScopeRead, store.ScopeWrite}) {
		t.Errorf("client A scopes = %v, %v; want read and write kept", sc, err)
	}

	if _, err := openSession(t, a.srv.URL+"/mcp", clientB.access); err != nil {
		t.Errorf("client B after pairing: %v", err)
	}
}

// abandonedUnlinker is the session manager's unlink check on a real store
// (store.DeleteUserIfAbandoned), without a device to log out.
type abandonedUnlinker struct{ st *store.Store }

func (u abandonedUnlinker) UnlinkIfAbandoned(ctx context.Context, userID, exceptClientID string, grace time.Duration) (wa.UnlinkResult, bool, error) {
	deleted, _, err := u.st.DeleteUserIfAbandoned(ctx, userID, exceptClientID, grace)

	return wa.UnlinkResult{}, deleted, err
}

// TestRepair_GrantEndedHookDoesNotUnlinkTheFreshlyPairedUser: the end of the
// old client reaches the grant-ended hook (a late expiry sweep, a revoke
// replayed) while the pairing client has no live token yet, only the scopes
// it just chose. The pairing grace keeps the user linked.
func TestRepair_GrantEndedHookDoesNotUnlinkTheFreshlyPairedUser(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	st := openTestStore(t)

	u, err := st.UpsertUser(ctx, "+"+e2eAccount)
	if err != nil {
		t.Fatalf("UpsertUser: %v", err)
	}

	if _, err := st.SetDevice(ctx, u.ID, "device-new"); err != nil {
		t.Fatalf("SetDevice: %v", err)
	}

	const oldClient, pairingClient = "old-client", "pairing-client"

	for _, c := range []string{oldClient, pairingClient} {
		if err := st.SetScopes(ctx, u.ID, c, []string{store.ScopeRead}); err != nil {
			t.Fatalf("SetScopes: %v", err)
		}
	}

	// What the repair does, then the hook for the client it ended.
	if n, err := st.EndOtherClients(ctx, u.ID, pairingClient); err != nil || n != 1 {
		t.Fatalf("EndOtherClients = %d, %v; want 1", n, err)
	}

	var logs bytes.Buffer

	e := clientEnder{scopes: st, unlinker: abandonedUnlinker{st: st}, log: slog.New(slog.NewTextHandler(&logs, nil))}
	e.handle(ctx, u.ID, oldClient)

	if _, err := st.Device(ctx, u.ID); err != nil {
		t.Fatalf("user after the hook: %v, want it linked: %s", err, logs.String())
	}

	if sc, err := st.Scopes(ctx, u.ID, pairingClient); err != nil || len(sc) != 1 {
		t.Errorf("pairing client scopes after the hook = %v, %v; want kept", sc, err)
	}
}
