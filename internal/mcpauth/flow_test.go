package mcpauth_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/auth"

	"github.com/samber/whatsapp-mcp/internal/mcpauth"
	"github.com/samber/whatsapp-mcp/internal/mcpauth/conformance"
)

const (
	flowRedirect = "https://client.example.com/callback"
	flowClientID = "flow-client"
	flowState    = "flow-state-123"
	flowScope    = "contacts"
	// flowVerifier is the PKCE verifier of every flow.
	flowVerifier = "0123456789abcdef0123456789abcdef0123456789abcdef"
	// stepPath and loginPath are the app's own routes in the test mux.
	stepPath  = "/oauth/app/step"
	loginPath = "/web/login"
	// kindWeb ends in a redirect from Finish; kindWebStep in an app step.
	kindWeb     = "web"
	kindWebStep = "webstep"
	// dashboardURL is where a web sign-in ends, off the server's origin.
	dashboardURL = "https://site.example.com/dashboard"
	// webUserID is the user a web sign-in of the app's own kind ends with.
	webUserID = "web-user"
	// startedMark is what the scripted upstream appends to the app data at Start.
	startedMark = "+started"
	// loginAppData is the app data every BeginSignIn of the test mux passes.
	loginAppData = "return=/dashboard"
	// fieldPending and fieldUser are the fields of the app's step form.
	fieldPending = "pending"
	fieldUser    = "user"
	// paramCode carries an authorization code; rowCode is the kind of its token row.
	paramCode = "code"
	rowCode   = "code"
	// mcpPath is the protected resource of the test mux; headerUserID is
	// where it echoes mcpauth.UserID.
	mcpPath      = "/mcp"
	headerUserID = "X-User-ID"
	// headerClientID carries the client id the verifier put in the context.
	headerClientID = "X-Client-ID"
	// flowRefreshTTL is a product's refresh token lifetime.
	flowRefreshTTL = 180 * 24 * time.Hour
)

// flowChallenge is the S256 PKCE challenge of flowVerifier.
func flowChallenge() string {
	sum := sha256.Sum256([]byte(flowVerifier))

	return base64.RawURLEncoding.EncodeToString(sum[:])
}

// finishFunc scripts Upstream.Finish.
type finishFunc func(w http.ResponseWriter, r *http.Request, p *mcpauth.Pending) (mcpauth.FinishResult, error)

// finishCall is what one Finish was handed.
type finishCall struct{ id, kind, appData string }

// scriptedUpstream appends startedMark to the app data at Start, sends the
// browser back to the callback, and lets the test script Finish.
type scriptedUpstream struct {
	mu     sync.Mutex
	finish finishFunc
	// start, when set, runs at the end of Start, once the redirect is written.
	start func(p *mcpauth.Pending)
	calls []finishCall
}

func (u *scriptedUpstream) Start(w http.ResponseWriter, r *http.Request, p *mcpauth.Pending) error {
	p.SetAppData(append(slices.Clone(p.AppData()), startedMark...))
	q := url.Values{"state": {p.ID}, paramCode: {"upstream-code"}}
	http.Redirect(w, r, conformance.CallbackPath+"?"+q.Encode(), http.StatusSeeOther)

	u.mu.Lock()
	start := u.start
	u.mu.Unlock()

	if start != nil {
		start(p)
	}

	return nil
}

// onStart makes Start run fn on the pending sign-in after writing its redirect.
func (u *scriptedUpstream) onStart(fn func(p *mcpauth.Pending)) {
	u.mu.Lock()
	defer u.mu.Unlock()

	u.start = fn
}

func (u *scriptedUpstream) Finish(w http.ResponseWriter, r *http.Request, p *mcpauth.Pending) (mcpauth.FinishResult, error) {
	u.mu.Lock()
	u.calls = append(u.calls, finishCall{id: p.ID, kind: p.Kind, appData: string(p.AppData())})
	finish := u.finish
	u.mu.Unlock()

	return finish(w, r, p)
}

func (u *scriptedUpstream) finishCalls() []finishCall {
	u.mu.Lock()
	defer u.mu.Unlock()

	return slices.Clone(u.calls)
}

// flowEnv is a server with one registered client, the scripted upstream and
// the app routes that resume an app step and start a web sign-in.
type flowEnv struct {
	srv  *httptest.Server
	as   *mcpauth.Server
	cfg  mcpauth.Config
	db   *sql.DB
	logs *conformance.LogRecorder
	up   *scriptedUpstream

	mu sync.Mutex
	// steps is the app data each Resume handed to the app's finish.
	steps []string
}

// errStepRefused is what the app's finish answers to a step form without a user.
var errStepRefused = errors.New("app step refused")

// resumeStep is the app's step route: it resumes the pending sign-in of the
// form, recording the parked app data, as the form's user, or refuses the
// step when the form names none.
func (e *flowEnv) resumeStep(w http.ResponseWriter, r *http.Request) {
	user := r.PostFormValue(fieldUser)

	e.as.Resume(w, r, r.PostFormValue(fieldPending), func(_ context.Context, appData []byte) (string, error) {
		e.mu.Lock()
		e.steps = append(e.steps, string(appData))
		e.mu.Unlock()

		if user == "" {
			return "", errStepRefused
		}

		return user, nil
	})
}

// resumedSteps returns the app data each Resume handed to the app.
func (e *flowEnv) resumedSteps() []string {
	e.mu.Lock()
	defer e.mu.Unlock()

	return slices.Clone(e.steps)
}

func newFlowEnv(t *testing.T, finish finishFunc, opts ...func(*mcpauth.Config)) *flowEnv {
	t.Helper()

	env := &flowEnv{db: openTestDB(t), logs: conformance.NewLogRecorder(), up: &scriptedUpstream{finish: finish}}
	st := mcpauth.OpenStore(env.db, nil)

	if err := st.SaveClient(context.Background(), &mcpauth.Client{
		ID: flowClientID, Source: mcpauth.ClientSourceDCR, Name: "Flow App", RedirectURIs: []string{flowRedirect},
	}); err != nil {
		t.Fatalf("SaveClient: %v", err)
	}

	mux := http.NewServeMux()
	env.srv = httptest.NewServer(mux)
	t.Cleanup(env.srv.Close)

	cfg := mcpauth.Config{
		Issuer:        env.srv.URL,
		Scope:         flowScope,
		ScopeSentence: "read and change your test contacts",
		CallbackPath:  conformance.CallbackPath,
		EnableDCR:     true,
		Secret:        []byte(strings.Repeat("k", mcpauth.MinSecretBytes)),
		RefreshTTL:    flowRefreshTTL,
		Logger:        env.logs.Logger(),
	}
	for _, o := range opts {
		o(&cfg)
	}

	as, err := mcpauth.New(cfg, st, env.up)
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	env.as, env.cfg = as, cfg
	as.Mount(mux)
	mux.HandleFunc("POST "+stepPath, env.resumeStep)
	mux.HandleFunc("GET "+loginPath, func(w http.ResponseWriter, r *http.Request) {
		if err := as.BeginSignIn(w, r, r.URL.Query().Get("kind"), []byte(loginAppData)); err != nil {
			http.Error(w, "sign-in refused", http.StatusInternalServerError)
		}
	})
	mux.Handle(mcpPath, protectedResource(as))

	return env
}

// protectedResource is the test mux's /mcp behind the bearer check of as: it
// names the user the verifier put in the context.
func protectedResource(as *mcpauth.Server) http.Handler {
	return auth.RequireBearerToken(as.Verifier(), &auth.RequireBearerTokenOptions{
		ResourceMetadataURL: as.ResourceMetadataURL(),
	})(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if id, ok := mcpauth.UserID(r.Context()); ok {
			w.Header().Set(headerUserID, id)
		}

		if id, ok := mcpauth.ClientID(r.Context()); ok {
			w.Header().Set(headerClientID, id)
		}

		w.WriteHeader(http.StatusOK)
	}))
}

// authorizeURL is a valid authorization request of the flow client back to redirect.
func (e *flowEnv) authorizeURL(clientID, redirect string, edit ...func(url.Values)) string {
	q := url.Values{
		"response_type": {"code"}, "client_id": {clientID}, "redirect_uri": {redirect}, "state": {flowState},
		"code_challenge": {flowChallenge()}, "code_challenge_method": {"S256"}, "scope": {flowScope},
		"resource": {e.srv.URL + "/mcp"},
	}
	for _, fn := range edit {
		fn(q)
	}

	return e.srv.URL + "/oauth/authorize?" + q.Encode()
}

// approve sends the flow client's authorization request from b, approves it
// and returns the answer the browser lands on after the upstream callback.
func (e *flowEnv) approve(t *testing.T, b *conformance.Browser, edit ...func(url.Values)) conformance.Answer {
	t.Helper()

	consent := b.Get(e.authorizeURL(flowClientID, flowRedirect, edit...))
	if consent.Status != http.StatusOK {
		t.Fatalf("authorize = %d, want the consent page: %s", consent.Status, consent.Body)
	}

	return b.Follow(b.Consent(consent, conformance.ActionApprove))
}

// countTokens counts the token rows of kind, owned by user when it is not empty.
func (e *flowEnv) countTokens(t *testing.T, kind, user string) int {
	t.Helper()

	var n int
	if err := e.db.QueryRowContext(context.Background(),
		`SELECT count(*) FROM auth_tokens WHERE kind = ? AND (? = '' OR user_id = ?)`, kind, user, user).Scan(&n); err != nil {
		t.Fatalf("count tokens: %v", err)
	}

	return n
}

// wantCodeRedirect asserts a redirect to flowRedirect with a code, the state and iss.
func wantCodeRedirect(t *testing.T, a conformance.Answer, issuer string) {
	t.Helper()

	loc := a.Location()
	if loc == nil || !strings.HasPrefix(loc.String(), flowRedirect+"?") {
		t.Fatalf("answer = %d (Location %v), want a redirect to the client: %s", a.Status, loc, a.Body)
	}

	q := loc.Query()
	if q.Get(paramCode) == "" || q.Get("state") != flowState || q.Get("iss") != issuer {
		t.Fatalf("client redirect = %s, want a code, state %q and iss %q", loc, flowState, issuer)
	}
}

// wantNoRedirect asserts an error page of status that sends the browser nowhere.
func wantNoRedirect(t *testing.T, a conformance.Answer, status int) {
	t.Helper()

	if a.Status != status || a.Location() != nil {
		t.Fatalf("answer = %d (Location %v), want an error page %d: %s", a.Status, a.Location(), status, a.Body)
	}
}

// writeBody writes s for a scripted Finish; a failed write fails the test.
func writeBody(t *testing.T, w http.ResponseWriter, s string) {
	t.Helper()

	if _, err := io.WriteString(w, s); err != nil {
		t.Errorf("write: %v", err)
	}
}

func TestUpstream_AppStepThenResume(t *testing.T) {
	t.Parallel()

	const (
		stepMark = "step:"
		appGrant = "sealed upstream grant"
		userID   = "user-app"
	)

	env := newFlowEnv(t, func(w http.ResponseWriter, _ *http.Request, p *mcpauth.Pending) (mcpauth.FinishResult, error) {
		p.SetAppData([]byte(appGrant))
		writeBody(t, w, stepMark+p.ID)

		return mcpauth.FinishResult{AppStep: true}, nil
	})
	b := conformance.NewBrowser(t, env.srv.URL)

	step := env.approve(t, b)
	if step.Status != http.StatusOK || !strings.HasPrefix(step.Body, stepMark) {
		t.Fatalf("callback answer = %d %q, want the app's step page", step.Status, step.Body)
	}

	id := strings.TrimPrefix(step.Body, stepMark)
	if calls := env.up.finishCalls(); len(calls) != 1 || calls[0] != (finishCall{id: id, kind: mcpauth.KindMCP, appData: startedMark}) {
		t.Fatalf("Finish calls = %+v, want one MCP call under %q with the app data of Start", calls, id)
	}

	if n := env.countTokens(t, rowCode, ""); n != 0 {
		t.Fatalf("%d codes issued before Resume, want 0", n)
	}

	var kept []byte
	if err := env.db.QueryRowContext(t.Context(), `SELECT app_data FROM auth_pending WHERE id = ?`, id).Scan(&kept); err != nil {
		t.Fatalf("pending step %q: %v", id, err)
	}

	if string(kept) != appGrant {
		t.Fatalf("kept app data = %q, want %q", kept, appGrant)
	}

	resume := url.Values{fieldPending: {id}, fieldUser: {userID}}
	wantCodeRedirect(t, b.Post(stepPath, resume), env.srv.URL)

	if n := env.countTokens(t, rowCode, userID); n != 1 {
		t.Fatalf("%d codes owned by %s, want 1", n, userID)
	}

	if steps := env.resumedSteps(); !slices.Equal(steps, []string{appGrant}) {
		t.Fatalf("app data handed to the app's finish = %q, want [%q]", steps, appGrant)
	}

	// The sign-in was taken once: a second Resume never reaches the app.
	wantNoRedirect(t, b.Post(stepPath, resume), http.StatusBadRequest)

	// Another browser cannot resume a step it did not start.
	other := env.approve(t, b)
	stranger := conformance.NewBrowser(t, env.srv.URL)
	wantNoRedirect(t, stranger.Post(stepPath, url.Values{
		fieldPending: {strings.TrimPrefix(other.Body, stepMark)}, fieldUser: {userID},
	}), http.StatusBadRequest)

	if n := env.countTokens(t, rowCode, ""); n != 1 {
		t.Fatalf("%d codes issued, want 1", n)
	}

	if n := len(env.resumedSteps()); n != 1 {
		t.Fatalf("the app's finish ran %d times, want 1", n)
	}
}

func TestUpstream_ResumeFinishErrorEndsSignIn(t *testing.T) {
	t.Parallel()

	const (
		stepMark = "step:"
		// appGrant is the parked app data; its marker must reach no log.
		appGrant = "parked-grant-marker-3b7e"
	)

	env := newFlowEnv(t, func(w http.ResponseWriter, _ *http.Request, p *mcpauth.Pending) (mcpauth.FinishResult, error) {
		p.SetAppData([]byte(appGrant))
		writeBody(t, w, stepMark+p.ID)

		return mcpauth.FinishResult{AppStep: true}, nil
	})
	b := conformance.NewBrowser(t, env.srv.URL)
	id := strings.TrimPrefix(env.approve(t, b).Body, stepMark)

	wantNoRedirect(t, b.Post(stepPath, url.Values{fieldPending: {id}}), http.StatusBadRequest)
	wantNoRedirect(t, b.Post(stepPath, url.Values{fieldPending: {id}, fieldUser: {"user-app"}}), http.StatusBadRequest)

	if steps := env.resumedSteps(); !slices.Equal(steps, []string{appGrant}) {
		t.Fatalf("app data handed to the app's finish = %q, want it once", steps)
	}

	if n := env.countTokens(t, rowCode, ""); n != 0 {
		t.Fatalf("%d codes issued after a refused step, want 0", n)
	}

	if !slices.ContainsFunc(env.logs.Records(), func(r conformance.LogRecord) bool {
		return r.Level == slog.LevelWarn && strings.Contains(r.Message, "app step failed")
	}) {
		t.Errorf("no warning records the failed app step: %+v", env.logs.Records())
	}

	for _, r := range env.logs.Records() {
		if r.Contains(appGrant) {
			t.Errorf("record %q at %v quotes the parked app data: %v", r.Message, r.Level, r.Attrs)
		}
	}
}

func TestUpstream_NonMCPKindNeverIssuesCode(t *testing.T) {
	t.Parallel()

	env := newFlowEnv(t, func(w http.ResponseWriter, r *http.Request, p *mcpauth.Pending) (mcpauth.FinishResult, error) {
		if p.Kind == kindWebStep {
			writeBody(t, w, "web step")

			return mcpauth.FinishResult{AppStep: true}, nil
		}

		http.Redirect(w, r, dashboardURL, http.StatusSeeOther)

		return mcpauth.FinishResult{UserID: webUserID}, nil
	})
	b := conformance.NewBrowser(t, env.srv.URL)

	end := b.Follow(b.Get(loginPath + "?kind=" + kindWeb))
	if loc := end.Location(); loc == nil || loc.String() != dashboardURL {
		t.Fatalf("web sign-in ends on %d (Location %v), want the app's redirect to %s: %s", end.Status, loc, dashboardURL, end.Body)
	}

	step := b.Follow(b.Get(loginPath + "?kind=" + kindWebStep))
	if step.Status != http.StatusOK || step.Body != "web step" {
		t.Fatalf("web step answer = %d %q, want the app's step page", step.Status, step.Body)
	}

	calls := env.up.finishCalls()
	want := []finishCall{
		{id: calls[0].id, kind: kindWeb, appData: loginAppData + startedMark},
		{id: calls[len(calls)-1].id, kind: kindWebStep, appData: loginAppData + startedMark},
	}

	if !slices.Equal(calls, want) {
		t.Fatalf("Finish calls = %+v, want %+v", calls, want)
	}

	wantNoRedirect(t, b.Post(stepPath, url.Values{fieldPending: {calls[1].id}, fieldUser: {webUserID}}), http.StatusBadRequest)

	if steps := env.resumedSteps(); len(steps) != 0 {
		t.Errorf("Resume handed %q to the app for a sign-in of its own kind, want nothing", steps)
	}

	if !slices.ContainsFunc(env.logs.Records(), func(r conformance.LogRecord) bool {
		return r.Level == slog.LevelWarn && strings.Contains(r.Message, "resume refused") && r.Attrs["kind"] == kindWebStep
	}) {
		t.Errorf("no warning names the refused resumption of a %s sign-in: %+v", kindWebStep, env.logs.Records())
	}

	for _, kind := range []string{rowCode, "access", "refresh", "pkce"} {
		if n := env.countTokens(t, kind, ""); n != 0 {
			t.Errorf("%d %s rows after non-MCP sign-ins, want 0", n, kind)
		}
	}
}

// TestUpstream_StartCannotChangeIDOrKind pins that a sign-in keeps the id and
// kind it started with when Start rewrites them: the callback finds the MCP
// sign-in under the state Start sent, and a web sign-in turned into an MCP
// one still ends with the app's answer.
func TestUpstream_StartCannotChangeIDOrKind(t *testing.T) {
	t.Parallel()

	t.Run("id", func(t *testing.T) {
		t.Parallel()

		// forgedStartID is what Start leaves in Pending.ID after sending the real one upstream.
		const forgedStartID = "forged-start-id"

		env := newFlowEnv(t, finishAs("user-1"))
		env.up.onStart(func(p *mcpauth.Pending) { p.ID = forgedStartID })

		wantCodeRedirect(t, env.approve(t, conformance.NewBrowser(t, env.srv.URL)), env.srv.URL)
	})

	t.Run("kind", func(t *testing.T) {
		t.Parallel()

		env := newFlowEnv(t, func(w http.ResponseWriter, r *http.Request, _ *mcpauth.Pending) (mcpauth.FinishResult, error) {
			http.Redirect(w, r, dashboardURL, http.StatusSeeOther)

			return mcpauth.FinishResult{UserID: webUserID}, nil
		})
		env.up.onStart(func(p *mcpauth.Pending) { p.Kind = mcpauth.KindMCP })
		b := conformance.NewBrowser(t, env.srv.URL)

		end := b.Follow(b.Get(loginPath + "?kind=" + kindWeb))
		if loc := end.Location(); loc == nil || loc.String() != dashboardURL {
			t.Fatalf("web sign-in ends on %d (Location %v), want the app's redirect to %s: %s", end.Status, loc, dashboardURL, end.Body)
		}

		if calls := env.up.finishCalls(); len(calls) != 1 || calls[0].kind != kindWeb {
			t.Fatalf("Finish calls = %+v, want one %s call", calls, kindWeb)
		}

		if n := env.countTokens(t, rowCode, ""); n != 0 {
			t.Fatalf("%d codes issued for a web sign-in, want 0", n)
		}
	})
}

// TestUpstream_FinishCannotChangeKind pins that a sign-in keeps the kind it
// started with when Finish rewrites Pending.Kind: a web sign-in turned into
// an MCP one still ends with the app's answer, never with a code.
func TestUpstream_FinishCannotChangeKind(t *testing.T) {
	t.Parallel()

	env := newFlowEnv(t, func(w http.ResponseWriter, r *http.Request, p *mcpauth.Pending) (mcpauth.FinishResult, error) {
		p.Kind = mcpauth.KindMCP

		http.Redirect(w, r, dashboardURL, http.StatusSeeOther)

		return mcpauth.FinishResult{UserID: webUserID}, nil
	})
	b := conformance.NewBrowser(t, env.srv.URL)

	end := b.Follow(b.Get(loginPath + "?kind=" + kindWeb))
	if loc := end.Location(); loc == nil || loc.String() != dashboardURL {
		t.Fatalf("web sign-in ends on %d (Location %v), want the app's redirect to %s: %s", end.Status, loc, dashboardURL, end.Body)
	}

	if n := env.countTokens(t, rowCode, ""); n != 0 {
		t.Fatalf("%d codes issued for a web sign-in, want 0", n)
	}
}

// TestUpstream_FinishCannotChangeID pins that an app step is parked under
// the id Finish was handed, whatever Finish leaves in Pending.ID.
func TestUpstream_FinishCannotChangeID(t *testing.T) {
	t.Parallel()

	const (
		stepMark = "step:"
		forgedID = "forged-pending-id"
		userID   = "user-app"
	)

	env := newFlowEnv(t, func(w http.ResponseWriter, _ *http.Request, p *mcpauth.Pending) (mcpauth.FinishResult, error) {
		writeBody(t, w, stepMark+p.ID)
		p.ID = forgedID

		return mcpauth.FinishResult{AppStep: true}, nil
	})
	b := conformance.NewBrowser(t, env.srv.URL)

	id := strings.TrimPrefix(env.approve(t, b).Body, stepMark)

	wantNoRedirect(t, b.Post(stepPath, url.Values{fieldPending: {forgedID}, fieldUser: {userID}}), http.StatusBadRequest)
	wantCodeRedirect(t, b.Post(stepPath, url.Values{fieldPending: {id}, fieldUser: {userID}}), env.srv.URL)
}

func TestUpstream_BeginSignInRefusesKinds(t *testing.T) {
	t.Parallel()

	env := newFlowEnv(t, finishAs(webUserID))

	for _, kind := range []string{mcpauth.KindMCP, "", "Web Login", strings.Repeat("k", 33)} {
		rec := httptest.NewRecorder()
		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, loginPath, nil)

		if err := env.as.BeginSignIn(rec, req, kind, nil); err == nil {
			t.Errorf("BeginSignIn(%q) succeeded, want an error", kind)
		}

		if rec.Body.Len() != 0 || len(rec.Header()) != 0 {
			t.Errorf("BeginSignIn(%q) wrote %v %q, want nothing", kind, rec.Header(), rec.Body.String())
		}
	}

	if calls := env.up.finishCalls(); len(calls) != 0 {
		t.Errorf("Finish calls = %+v, want none", calls)
	}
}

// TestUpstream_BeginSignInBudgetSpent pins that BeginSignIn, once the
// sign-in budget is spent, writes nothing and returns an error that matches
// ErrTooManySignIns and carries the wait in whole seconds.
func TestUpstream_BeginSignInBudgetSpent(t *testing.T) {
	t.Parallel()

	// pendingBurst is how many sign-ins start at one instant.
	const pendingBurst = 100

	fixed := time.Unix(1_900_000_000, 0)
	env := newFlowEnv(t, finishAs(webUserID), func(c *mcpauth.Config) { c.Now = func() time.Time { return fixed } })

	begin := func() (*httptest.ResponseRecorder, error) {
		rec := httptest.NewRecorder()
		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, loginPath, nil)

		return rec, env.as.BeginSignIn(rec, req, kindWeb, []byte(loginAppData))
	}

	for i := range pendingBurst {
		if _, err := begin(); err != nil {
			t.Fatalf("sign-in %d = %v, want started", i, err)
		}
	}

	rec, err := begin()
	if !errors.Is(err, mcpauth.ErrTooManySignIns) {
		t.Fatalf("BeginSignIn over budget = %v, want ErrTooManySignIns", err)
	}

	busy, ok := errors.AsType[*mcpauth.TooManySignInsError](err)
	if !ok || busy.RetryAfter < time.Second || busy.RetryAfter%time.Second != 0 {
		t.Errorf("BeginSignIn over budget = %#v, want a wait of whole seconds, at least 1 s", err)
	}

	if rec.Body.Len() != 0 || len(rec.Header()) != 0 {
		t.Errorf("BeginSignIn over budget wrote %v %q, want nothing", rec.Header(), rec.Body.String())
	}
}

func TestUpstream_CallbackErrorSanitized(t *testing.T) {
	t.Parallel()

	const marker = "upstream-marker-91d4"

	env := newFlowEnv(t, func(http.ResponseWriter, *http.Request, *mcpauth.Pending) (mcpauth.FinishResult, error) {
		t.Error("Finish called for an upstream error")

		return mcpauth.FinishResult{}, errors.New("unexpected Finish")
	})

	for value, want := range map[string]struct {
		class  string
		status int
	}{
		`<script>alert("` + marker + `")</script>`: {"other", http.StatusBadGateway},
		"access_denied": {"access_denied", http.StatusForbidden},
	} {
		b := conformance.NewBrowser(t, env.srv.URL)
		consent := b.Get(env.authorizeURL(flowClientID, flowRedirect))

		up := b.Consent(consent, conformance.ActionApprove)
		if up.Location() == nil {
			t.Fatalf("approval = %d, want a redirect to the upstream: %s", up.Status, up.Body)
		}

		cb := b.Get(conformance.CallbackPath + "?" + url.Values{
			"state": {up.Location().Query().Get("state")}, "error": {value}, "error_description": {marker},
		}.Encode())
		wantNoRedirect(t, cb, want.status)

		if strings.Contains(cb.Body, marker) {
			t.Errorf("error page quotes the upstream error: %s", cb.Body)
		}

		if !slices.ContainsFunc(env.logs.Records(), func(r conformance.LogRecord) bool {
			return strings.Contains(r.Message, "upstream returned an error") && r.Attrs["error_class"] == want.class
		}) {
			t.Errorf("no record names the upstream error class %q: %+v", want.class, env.logs.Records())
		}
	}

	for _, r := range env.logs.Records() {
		if r.Contains(marker) {
			t.Errorf("record %q at %v quotes the upstream error: %v", r.Message, r.Level, r.Attrs)
		}
	}
}

// finishAs signs every user in as userID.
func finishAs(userID string) finishFunc {
	return func(http.ResponseWriter, *http.Request, *mcpauth.Pending) (mcpauth.FinishResult, error) {
		return mcpauth.FinishResult{UserID: userID}, nil
	}
}

func TestFlow_GrantedAudienceAndScope(t *testing.T) {
	t.Parallel()

	env := newFlowEnv(t, finishAs("user-1"))
	b := conformance.NewBrowser(t, env.srv.URL)

	wantCodeRedirect(t, env.approve(t, b), env.srv.URL)
	wantCodeRedirect(t, env.approve(t, b, func(q url.Values) { q.Del("resource") }), env.srv.URL)
	wantCodeRedirect(t, env.approve(t, b, func(q url.Values) { q.Set("scope", "openid offline_access other") }), env.srv.URL)

	rows, err := env.db.QueryContext(t.Context(), `SELECT data FROM auth_tokens WHERE kind = ?`, rowCode)
	if err != nil {
		t.Fatalf("read codes: %v", err)
	}

	defer func() { _ = rows.Close() }()

	n := 0

	for rows.Next() {
		var (
			raw []byte
			req struct {
				GrantedScope    []string `json:"granted_scope"`
				GrantedAudience []string `json:"granted_audience"`
			}
		)

		if err := rows.Scan(&raw); err != nil {
			t.Fatalf("scan: %v", err)
		}

		if err := json.Unmarshal(raw, &req); err != nil {
			t.Fatalf("decode code: %v", err)
		}

		if !slices.Equal(req.GrantedAudience, []string{env.srv.URL + "/mcp"}) || !slices.Equal(req.GrantedScope, []string{flowScope}) {
			t.Errorf("code grants audience %v and scope %v, want [%s/mcp] and [%s]", req.GrantedAudience, req.GrantedScope, env.srv.URL, flowScope)
		}

		n++
	}

	if err := rows.Err(); err != nil || n != 3 {
		t.Fatalf("read %d codes (err %v), want 3", n, err)
	}
}

func TestFlow_ConsentNamesClientAndRedirect(t *testing.T) {
	t.Parallel()

	env := newFlowEnv(t, finishAs("user-1"))
	b := conformance.NewBrowser(t, env.srv.URL)

	page := b.Get(env.authorizeURL(flowClientID, flowRedirect))
	for _, want := range []string{"Flow App", "client.example.com", "read and change your test contacts"} {
		if !strings.Contains(page.Body, want) {
			t.Errorf("consent page lacks %q: %s", want, page.Body)
		}
	}

	const cursor = "cursor://anysphere.cursor-mcp/oauth/callback"

	id := registerJSON(t, env.srv.URL, map[string]any{"redirect_uris": []string{cursor}})

	page = b.Get(env.authorizeURL(id, cursor))
	if page.Status != http.StatusOK || !strings.Contains(page.Body, "cursor://anysphere.cursor-mcp") {
		t.Errorf("consent page of a private-use redirect = %d, want it to show cursor://anysphere.cursor-mcp: %s", page.Status, page.Body)
	}
}

// registerJSON registers a client at the server's registration endpoint and returns its id.
func registerJSON(t *testing.T, base string, body map[string]any) string {
	t.Helper()

	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatalf("encode: %v", err)
	}

	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, base+"/oauth/register", bytes.NewReader(raw))
	if err != nil {
		t.Fatalf("request: %v", err)
	}

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("register: %v", err)
	}

	defer func() { _ = resp.Body.Close() }()

	var doc struct {
		ClientID string `json:"client_id"`
	}

	if err := json.NewDecoder(resp.Body).Decode(&doc); err != nil || resp.StatusCode != http.StatusCreated {
		t.Fatalf("register = %d (decode err %v)", resp.StatusCode, err)
	}

	return doc.ClientID
}

func TestFlow_ClientStoreFailureIsServerError(t *testing.T) {
	t.Parallel()

	env := newFlowEnv(t, finishAs("user-1"))
	if _, err := env.db.ExecContext(t.Context(), `DROP TABLE auth_clients`); err != nil {
		t.Fatalf("drop: %v", err)
	}

	wantNoRedirect(t, conformance.NewBrowser(t, env.srv.URL).Get(env.authorizeURL(flowClientID, flowRedirect)),
		http.StatusInternalServerError)

	if !slices.ContainsFunc(env.logs.Records(), func(r conformance.LogRecord) bool {
		return r.Level == slog.LevelError && r.Attrs["reason"] == "client_store"
	}) {
		t.Errorf("no error record names the client store: %+v", env.logs.Records())
	}
}

func TestFlow_PendingBudget(t *testing.T) {
	t.Parallel()

	// pendingBurst is how many authorization requests pass at one instant.
	const pendingBurst = 100

	fixed := time.Unix(1_900_000_000, 0)
	env := newFlowEnv(t, finishAs("user-1"), func(c *mcpauth.Config) { c.Now = func() time.Time { return fixed } })
	b := conformance.NewBrowser(t, env.srv.URL)

	for i := range pendingBurst {
		if a := b.Get(env.authorizeURL(flowClientID, flowRedirect)); a.Status != http.StatusOK {
			t.Fatalf("request %d = %d, want the consent page", i, a.Status)
		}
	}

	busy := b.Get(env.authorizeURL(flowClientID, flowRedirect))
	wantNoRedirect(t, busy, http.StatusTooManyRequests)

	if s, err := strconv.Atoi(busy.Header.Get("Retry-After")); err != nil || s < 1 {
		t.Errorf("Retry-After = %q, want whole seconds", busy.Header.Get("Retry-After"))
	}
}

func TestPending_AuthorizeURLReplaysRequest(t *testing.T) {
	t.Parallel()

	var got string

	env := newFlowEnv(t, func(_ http.ResponseWriter, _ *http.Request, p *mcpauth.Pending) (mcpauth.FinishResult, error) {
		got = p.AuthorizeURL()
		return mcpauth.FinishResult{UserID: signInUser}, nil
	})
	b := conformance.NewBrowser(t, env.srv.URL)

	wantCodeRedirect(t, env.approve(t, b), env.srv.URL)

	u, err := url.Parse(got)
	if err != nil {
		t.Fatalf("AuthorizeURL %q: %v", got, err)
	}

	if want := env.srv.URL + "/oauth/authorize"; u.Scheme+"://"+u.Host+u.Path != want {
		t.Errorf("AuthorizeURL = %q, want path %s", got, want)
	}

	q := u.Query()
	if q.Get("client_id") != flowClientID || q.Get("state") != flowState || q.Get("code_challenge") != flowChallenge() {
		t.Errorf("AuthorizeURL %q lacks the client's request", got)
	}

	// Following it starts a fresh sign-in: the consent page comes back.
	if again := b.Get(got); again.Status != http.StatusOK {
		t.Errorf("replay = %d, want the consent page: %s", again.Status, again.Body)
	}
}

func TestPending_AuthorizeURLEmptyForAppKinds(t *testing.T) {
	t.Parallel()

	if got := (&mcpauth.Pending{ID: "x", Kind: "app"}).AuthorizeURL(); got != "" {
		t.Errorf("AuthorizeURL of an app kind = %q, want empty", got)
	}
}
