package main

import (
	"context"
	"crypto/sha256"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"go.mau.fi/whatsmeow/types"

	"github.com/samber/whatsapp-mcp/internal/mcpauth"
	"github.com/samber/whatsapp-mcp/internal/mcpauth/conformance"
	"github.com/samber/whatsapp-mcp/internal/store"
	"github.com/samber/whatsapp-mcp/internal/wa"
	"github.com/samber/whatsapp-mcp/internal/waauth"
)

const (
	// e2eAccount is the fictional WhatsApp account the scripted pairing links.
	e2eAccount = "15555550199"
	// e2eDevice is the device number the scripted pairing links by default.
	e2eDevice = 5
	// e2eWait bounds the wait for the scripted pairing's events.
	e2eWait = 5 * time.Second
)

// waitForPermissionPage polls the pair page until it shows the permission
// form, at most e2eWait.
func waitForPermissionPage(b *conformance.Browser, pairURL string) conformance.Answer {
	var page conformance.Answer

	for deadline := time.Now().Add(e2eWait); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		if page = b.Get(pairURL); strings.Contains(page.Body, `action="/oauth/whatsapp/permission"`) {
			break
		}
	}

	return page
}

// scriptedPairing shows one QR code, then pairs as e2eAccount when the test
// sends the success event on events.
type scriptedPairing struct {
	events chan waauth.PairEvent

	mu      sync.Mutex
	adopted []string
	// result is what Adopt reports about the replaced device.
	result wa.AdoptResult
	// device is the linked device's number; zero is e2eDevice.
	device uint8
}

func (p *scriptedPairing) Start(context.Context) (<-chan waauth.PairEvent, error) {
	p.events <- waauth.PairEvent{Kind: waauth.EventCode, Code: "2@scripted"}
	return p.events, nil
}

func (p *scriptedPairing) PairPhone(context.Context, string) (string, error) { return "", nil }

func (p *scriptedPairing) DeviceJID() (types.JID, bool) {
	if p.device != 0 {
		return types.NewADJID(e2eAccount, 0, p.device), true
	}

	return types.NewADJID(e2eAccount, 0, e2eDevice), true
}

func (p *scriptedPairing) Adopt(_ context.Context, userID, _ string) (wa.AdoptResult, error) {
	p.mu.Lock()
	defer p.mu.Unlock()

	p.adopted = append(p.adopted, userID)

	return p.result, nil
}

func (p *scriptedPairing) Logout(context.Context) error { return nil }
func (p *scriptedPairing) Disconnect()                  {}

// TestApp_PairingSignInEndToEnd runs a whole sign-in through the real
// WhatsApp upstream as serve wires it, with a scripted pairing client:
// consent, warning, pairing, code, token, then an MCP session.
func TestApp_PairingSignInEndToEnd(t *testing.T) {
	t.Parallel()

	pc := &scriptedPairing{events: make(chan waauth.PairEvent, 2)}

	a := newTestAppWith(t, servedAuthConfig(t, slog.New(slog.DiscardHandler)), func(st *store.Store, srvURL string) mcpauth.Upstream {
		return waauth.New(waauth.Deps{
			Store: st, Issuer: srvURL, Callback: pairingCallbackPath, Retention: 6 * time.Hour,
			NewPairingClient: func() (waauth.PairingClient, error) { return pc, nil },
		})
	})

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

	pair := b.Follow(b.Post("/oauth/whatsapp/link", form))
	if pair.Status != http.StatusOK {
		t.Fatalf("link = %d: %s", pair.Status, pair.Body)
	}

	pc.events <- waauth.PairEvent{Kind: waauth.EventSuccess}

	pairURL := "/oauth/whatsapp/pair?" + url.Values{"id": {form.Get("id")}}.Encode()

	// The link leads to the permission page; the user's answer ends the sign-in.
	perm := waitForPermissionPage(b, pairURL)

	_, answer := conformance.ConsentForm(t, perm)
	answer.Set("scope", "write")

	back := b.Post("/oauth/whatsapp/permission", answer)

	loc := back.Location()
	if loc == nil || !strings.HasPrefix(loc.String(), testClientRedirect) || loc.Query().Get("code") == "" {
		t.Fatalf("pairing ended with %d %v, want a code for the client: %s", back.Status, loc, back.Body)
	}

	tok := send(t, http.MethodPost, a.srv.URL+"/oauth/token", tokenForm, url.Values{
		"grant_type": {"authorization_code"}, "code": {loc.Query().Get("code")}, "redirect_uri": {testClientRedirect},
		fieldClientID: {clientID}, "code_verifier": {verifier}, "resource": {a.srv.URL + "/mcp"},
	}.Encode(), http.StatusOK)

	access, _ := tok["access_token"].(string)
	if _, err := openSession(t, a.srv.URL+"/mcp", access); err != nil {
		t.Fatalf("MCP session with the paired user's token: %v", err)
	}

	u, err := a.st.UserByJIDOrID(context.Background(), "+"+e2eAccount)
	if err != nil {
		t.Fatalf("paired user not stored: %v", err)
	}

	pc.mu.Lock()
	defer pc.mu.Unlock()

	if len(pc.adopted) != 1 || pc.adopted[0] != u.ID {
		t.Errorf("adopted %v, want [%s]", pc.adopted, u.ID)
	}
}
