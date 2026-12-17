package mcpauth_test

import (
	"context"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"

	"github.com/samber/whatsapp-mcp/internal/mcpauth"
	"github.com/samber/whatsapp-mcp/internal/mcpauth/conformance"
)

const (
	// clientC1 and clientC2 are extra registered clients, so a token's client
	// differs from the flow client.
	clientC1 = "c1"
	clientC2 = "c2"

	// signInUser is the user the scripted sign-ins of these tests end with.
	signInUser = "user-1"
)

// clientIDLog collects the client ids the scripted Finish saw, by sign-in kind.
type clientIDLog struct {
	mu  sync.Mutex
	ids map[string][]string
}

func (l *clientIDLog) add(kind, id string) {
	l.mu.Lock()
	defer l.mu.Unlock()

	if l.ids == nil {
		l.ids = map[string][]string{}
	}

	l.ids[kind] = append(l.ids[kind], id)
}

func (l *clientIDLog) of(kind string) []string {
	l.mu.Lock()
	defer l.mu.Unlock()

	return append([]string(nil), l.ids[kind]...)
}

// registerClient saves a client allowed to redirect to flowRedirect.
func registerClient(t *testing.T, e *flowEnv, id string) {
	t.Helper()

	if err := mcpauth.OpenStore(e.db, nil).SaveClient(context.Background(), &mcpauth.Client{
		ID: id, Source: mcpauth.ClientSourceDCR, Name: id, RedirectURIs: []string{flowRedirect},
	}); err != nil {
		t.Fatalf("SaveClient %s: %v", id, err)
	}
}

// signInAs runs the authorization flow for clientID and redeems the code for
// the client's access token.
func (e *flowEnv) signInAs(t *testing.T, clientID string) string {
	t.Helper()

	b := conformance.NewBrowser(t, e.srv.URL)

	consent := b.Get(e.authorizeURL(clientID, flowRedirect))
	if consent.Status != http.StatusOK {
		t.Fatalf("authorize %s = %d, want the consent page: %s", clientID, consent.Status, consent.Body)
	}

	back := b.Follow(b.Consent(consent, conformance.ActionApprove))
	wantCodeRedirect(t, back, e.srv.URL)

	form := codeForm(back.Location().Query().Get(paramCode))
	form.Set(fieldClientID, clientID)

	access, _ := pairOf(t, e.post(t, tokenPath, form))

	return access
}

func TestPending_ClientID_FromAuthorizationRequest(t *testing.T) {
	t.Parallel()

	seen := &clientIDLog{}
	env := newFlowEnv(t, func(_ http.ResponseWriter, _ *http.Request, p *mcpauth.Pending) (mcpauth.FinishResult, error) {
		seen.add(p.Kind, p.ClientID())

		return mcpauth.FinishResult{UserID: signInUser}, nil
	})

	wantCodeRedirect(t, env.approve(t, conformance.NewBrowser(t, env.srv.URL)), env.srv.URL)

	if got := seen.of(mcpauth.KindMCP); len(got) != 1 || got[0] != flowClientID {
		t.Fatalf("Pending.ClientID at Finish = %q, want [%q]", got, flowClientID)
	}
}

func TestPending_ClientID_EmptyForAppKinds(t *testing.T) {
	t.Parallel()

	seen := &clientIDLog{}
	env := newFlowEnv(t, func(w http.ResponseWriter, r *http.Request, p *mcpauth.Pending) (mcpauth.FinishResult, error) {
		seen.add(p.Kind, p.ClientID())
		http.Redirect(w, r, dashboardURL, http.StatusSeeOther)

		return mcpauth.FinishResult{UserID: webUserID}, nil
	})
	b := conformance.NewBrowser(t, env.srv.URL)

	b.Follow(b.Get(loginPath + "?kind=" + kindWeb))

	if got := seen.of(kindWeb); len(got) != 1 || got[0] != "" {
		t.Fatalf("Pending.ClientID of an app kind = %q, want [\"\"]", got)
	}
}

func TestPending_ClientID_SurvivesParkAndResume(t *testing.T) {
	t.Parallel()

	const stepMark = "step:"

	seen := &clientIDLog{}
	env := newFlowEnv(t, func(w http.ResponseWriter, _ *http.Request, p *mcpauth.Pending) (mcpauth.FinishResult, error) {
		seen.add(p.Kind, p.ClientID())
		writeBody(t, w, stepMark+p.ID)

		return mcpauth.FinishResult{AppStep: true}, nil
	})
	registerClient(t, env, clientC1)

	b := conformance.NewBrowser(t, env.srv.URL)

	consent := b.Get(env.authorizeURL(clientC1, flowRedirect))
	step := b.Follow(b.Consent(consent, conformance.ActionApprove))

	if got := seen.of(mcpauth.KindMCP); len(got) != 1 || got[0] != clientC1 {
		t.Fatalf("Pending.ClientID at the app step = %q, want [%q]", got, clientC1)
	}

	// Resume reloads the parked sign-in from storage and parses its stored
	// authorization request: the code it issues is bound to that client only.
	id := strings.TrimPrefix(step.Body, stepMark)
	back := b.Post(stepPath, url.Values{fieldPending: {id}, fieldUser: {"user-app"}})
	wantCodeRedirect(t, back, env.srv.URL)

	form := codeForm(back.Location().Query().Get(paramCode))
	form.Set(fieldClientID, clientC1)

	access, _ := pairOf(t, env.post(t, tokenPath, form))

	if a := env.callMCP(t, access); a.header.Get(headerClientID) != clientC1 {
		t.Fatalf("token client after resume = %q, want %q", a.header.Get(headerClientID), clientC1)
	}
}

func TestVerifier_ClientIDInContext(t *testing.T) {
	t.Parallel()

	env := newFlowEnv(t, finishAs("user-42"))
	registerClient(t, env, clientC1)

	a := env.callMCP(t, env.signInAs(t, clientC1))
	if a.status != http.StatusOK || a.header.Get(headerClientID) != clientC1 {
		t.Fatalf("/mcp = %d with client %q, want 200 with %q", a.status, a.header.Get(headerClientID), clientC1)
	}
}

func TestVerifier_ClientIDDiffersPerClient(t *testing.T) {
	t.Parallel()

	env := newFlowEnv(t, finishAs("user-42"))
	registerClient(t, env, clientC1)
	registerClient(t, env, clientC2)

	t1, t2 := env.signInAs(t, clientC1), env.signInAs(t, clientC2)

	for token, want := range map[string]string{t1: clientC1, t2: clientC2} {
		a := env.callMCP(t, token)
		if a.header.Get(headerUserID) != "user-42" || a.header.Get(headerClientID) != want {
			t.Fatalf("/mcp = user %q client %q, want user-42 and %q", a.header.Get(headerUserID), a.header.Get(headerClientID), want)
		}
	}
}

func TestVerifier_ClientIDMissingWithoutToken(t *testing.T) {
	t.Parallel()

	if id, ok := mcpauth.ClientID(context.Background()); ok || id != "" {
		t.Fatalf("ClientID without a token = %q, %v, want none", id, ok)
	}

	env := newFlowEnv(t, finishAs("user-42"))

	a := env.callMCP(t, "not-a-token")
	if a.status != http.StatusUnauthorized || a.header.Get(headerClientID) != "" {
		t.Fatalf("/mcp with a bad token = %d with client %q, want 401 and none", a.status, a.header.Get(headerClientID))
	}
}

// A refreshed access token keeps the client id: the app selects the grant by
// it, so a refresh must never move a connection to another grant.
func TestVerifier_RefreshedTokenKeepsClientID(t *testing.T) {
	t.Parallel()

	env := newFlowEnv(t, finishAs("user-42"))
	_, refresh := env.signIn(t)

	a := env.post(t, tokenPath, refreshForm(refresh))
	if a.status != http.StatusOK {
		t.Fatalf("refresh = %d %s", a.status, a.raw)
	}

	access, _ := a.doc["access_token"].(string)
	if access == "" {
		t.Fatalf("refresh answer has no access token: %s", a.raw)
	}

	if got := env.callMCP(t, access); got.status != http.StatusOK || got.header.Get(headerClientID) != flowClientID || got.header.Get(headerUserID) != "user-42" {
		t.Fatalf("/mcp with the refreshed token = %d client %q user %q, want 200, %q, user-42",
			got.status, got.header.Get(headerClientID), got.header.Get(headerUserID), flowClientID)
	}
}
