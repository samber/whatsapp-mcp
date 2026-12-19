package mcpauth

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/ory/fosite"
)

const (
	// Consent form fields.
	fieldPending = "pending"
	fieldCSRF    = "csrf"
	fieldAction  = "action"
	// actionApprove is the consent button value that grants access; any other value denies.
	actionApprove = "approve"

	// Authorization request parameters this server keeps or reads.
	paramResponseType        = "response_type"
	paramRedirectURI         = "redirect_uri"
	paramScope               = "scope"
	paramState               = "state"
	paramResource            = "resource"
	paramResponseMode        = "response_mode"
	paramCodeChallenge       = "code_challenge"
	paramCodeChallengeMethod = "code_challenge_method"
	// paramIss is the RFC 9207 issuer parameter added to every redirect to the client.
	paramIss = "iss"
	// paramError carries an upstream's refusal on its callback.
	paramError = "error"
	// responseModeQuery is the only response mode accepted besides the
	// default: form_post would render the redirect URI into a page.
	responseModeQuery = "query"

	// minPKCEChallenge and maxPKCEChallenge are the RFC 7636 section 4.2 length bounds.
	minPKCEChallenge = 43
	maxPKCEChallenge = 128
	// maxStateBytes caps state, stored in the pending row before any
	// authentication. ChatGPT sends a state of about 765 bytes; 2 KiB leaves
	// room for a longer one while keeping the stored row small.
	maxStateBytes = 2 << 10
	// maxAuthorizeParamBytes caps every other parameter for the same reason;
	// the longest real one is a redirect URI, at most 2 KiB at registration.
	maxAuthorizeParamBytes = 4 << 10
	// maxResourceValues is how many resource parameters a request may carry:
	// RFC 8707 allows several, and each must be this server's.
	maxResourceValues = 4

	// errInvalidTarget is the RFC 8707 error for a resource this server does not serve.
	errInvalidTarget = "invalid_target"
	// upstreamAccessDenied is the RFC 6749 code of a user who declined upstream.
	upstreamAccessDenied = "access_denied"
	// upstreamErrorOther is the log class of an upstream error value outside
	// the RFC 6749 codes.
	upstreamErrorOther = "other"
	// Classes of an unknown client at the authorization endpoint, safe to log.
	lookupClassNotFound  = "not_found"
	lookupClassInvalidID = "invalid_client_id"
)

// authorizeParamNames are the authorization request parameters kept in a
// pending sign-in; anything else a client sends is dropped.
var authorizeParamNames = []string{
	paramResponseType, paramClientID, paramRedirectURI, paramScope, paramState,
	paramCodeChallenge, paramCodeChallengeMethod, paramResource, paramResponseMode,
}

// upstreamErrorCodes are the RFC 6749 section 4.1.2.1 error codes: the only
// upstream error values logged as they are.
var upstreamErrorCodes = []string{
	"invalid_request", "unauthorized_client", upstreamAccessDenied, "unsupported_response_type",
	"invalid_scope", "server_error", "temporarily_unavailable",
}

// pkceChallengeRe is the RFC 7636 unreserved character set.
var pkceChallengeRe = regexp.MustCompile(`^[A-Za-z0-9._~-]+$`)

// ErrTooManySignIns reports that BeginSignIn found the global sign-in budget
// spent; the app answers 429. BeginSignIn returns it as a
// *TooManySignInsError, which carries the wait.
var ErrTooManySignIns = errors.New("mcpauth: too many sign-ins, retry later")

// TooManySignInsError is the error BeginSignIn returns when the global
// sign-in budget is spent; errors.Is matches it to ErrTooManySignIns.
type TooManySignInsError struct {
	// RetryAfter is how long until the budget allows one more sign-in, in
	// whole seconds and at least 1 s: the unit of a Retry-After header.
	RetryAfter time.Duration
}

// Error returns the text of ErrTooManySignIns.
func (e *TooManySignInsError) Error() string { return ErrTooManySignIns.Error() }

// Is reports whether target is ErrTooManySignIns.
func (e *TooManySignInsError) Is(target error) bool { return target == ErrTooManySignIns }

// errUpstreamNoAnswer reports an Upstream.Start that returned without
// writing the redirect.
var errUpstreamNoAnswer = errors.New("mcpauth: upstream start wrote no answer")

// upstreamError marks a failure Upstream.Start reported, as opposed to one of
// the server's own.
type upstreamError struct{ err error }

func (e *upstreamError) Error() string { return "mcpauth: upstream start: " + e.err.Error() }

func (e *upstreamError) Unwrap() error { return e.err }

// serveAuthorize serves GET /oauth/authorize: it checks the request, keeps
// it as a pending sign-in and shows the consent page.
func (s *Server) serveAuthorize(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()

	query := r.URL.Query()
	if offender := authorizeShapeOffender(query); offender != "" {
		// Name, value count and longest length only: values can hold a
		// redirect URI or a client state.
		s.log.WarnContext(ctx, "mcpauth: authorization request refused as malformed",
			slog.String("param", offender),
			slog.Int("values", len(query[offender])),
			slog.Int("max_len", longestValue(query[offender])))
		s.renderError(w, r, pageMalformed)

		return
	}

	form := pickAuthorizeParams(query)

	ar, pg, err := s.parseAuthorize(ctx, form)
	if pg != nil || err != nil {
		s.authorizeFailed(w, r, ar, pg, err)
		return
	}

	// The pending row is written without authentication, so a global budget
	// bounds how fast anyone can fill the table.
	if ok, retry := s.pendings.take(s.cfg.Now()); !ok {
		s.log.WarnContext(ctx, "mcpauth: sign-in budget spent, refusing")
		s.renderError(w, r, busyPage(retry))

		return
	}

	p := s.newPending(KindMCP, form, nil)
	if err := s.savePending(ctx, p, stageConsent); err != nil {
		s.fail(w, r, "save pending sign-in", err)
		return
	}

	s.bindBrowser(w, p)
	s.RenderPage(w, r, http.StatusOK, tmplConsent, s.consentView(ar, p))
}

// consentView names the client and where its redirect goes. The name is the
// client's own (client_name, or a host when it has none), stripped of what
// can disguise it; the host when nothing visible is left.
func (s *Server) consentView(ar fosite.AuthorizeRequester, p *Pending) consentView {
	to := redirectDisplayHost(ar.GetRedirectURI())

	name := ""
	if pc, ok := ar.GetClient().(*providerClient); ok {
		name = displayClientName(pc.Name)
	}

	if name == "" {
		name = to
	}

	return consentView{
		ClientName: name, ClientInitial: displayInitial(name), ScopeSentence: s.cfg.ScopeSentence, NextStep: s.cfg.NextStep, RedirectTo: to,
		Action: pathConsent, Pending: p.ID, CSRF: p.csrf,
	}
}

// serveConsent serves POST /oauth/consent: deny sends access_denied to the
// client, approve starts the upstream sign-in.
func (s *Server) serveConsent(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()

	r.Body = http.MaxBytesReader(w, r.Body, maxFormBody)
	if err := r.ParseForm(); err != nil {
		s.renderError(w, r, pageBadForm)
		return
	}

	p, pg := s.takePending(ctx, r.PostForm.Get(fieldPending), stageConsent)
	if pg != nil {
		s.renderError(w, r, pg)
		return
	}

	if !boundToBrowser(r, p) || !equalSecret(r.PostForm.Get(fieldCSRF), p.csrf) {
		s.renderError(w, r, pageBadSession)
		return
	}

	ar, pg, err := s.parseAuthorize(ctx, p.form)
	if pg != nil || err != nil {
		unbindBrowser(w, p)
		s.authorizeFailed(w, r, ar, pg, err)

		return
	}

	if r.PostForm.Get(fieldAction) != actionApprove {
		unbindBrowser(w, p)
		s.writeAuthorizeError(ctx, w, r, ar, fosite.ErrAccessDenied.WithHint("The user denied the request."))

		return
	}

	// The consent id is spent; the upstream leg runs under a fresh one, which
	// the upstream sees as its state.
	p.ID = rand.Text()

	if err := s.startUpstream(w, r, p); err != nil {
		unbindBrowser(w, p)

		pg := pageInternal
		if _, ok := errors.AsType[*upstreamError](err); ok {
			pg = pageUpstreamFailed
		}

		s.renderError(w, r, pg)
	}
}

// BeginSignIn starts a sign-in of the app's own kind (a website login, say)
// through the same upstream and callback as MCP sign-ins: it spends the
// sign-in budget, binds the browser and sends what Upstream.Start writes.
// At the callback, Upstream.Finish writes the whole answer; no code is ever
// issued for such a sign-in. kind is lowercase letters, digits, '-' and '_',
// at most 32 bytes, and not KindMCP. On error nothing is written. A spent
// budget returns a *TooManySignInsError, which errors.Is matches to
// ErrTooManySignIns: its RetryAfter goes into the app's 429 Retry-After.
func (s *Server) BeginSignIn(w http.ResponseWriter, r *http.Request, kind string, appData []byte) error {
	if !validKind(kind) {
		return fmt.Errorf("mcpauth: invalid sign-in kind %q", kind)
	}

	if ok, retry := s.pendings.take(s.cfg.Now()); !ok {
		s.log.WarnContext(r.Context(), "mcpauth: sign-in budget spent, refusing", slog.String("kind", kind))
		return &TooManySignInsError{RetryAfter: retryWait(retry)}
	}

	return s.startUpstream(w, r, s.newPending(kind, nil, appData))
}

// startUpstream runs Upstream.Start for p, saves p for the callback, binds
// the browser, then sends what Start wrote. On error nothing is sent.
func (s *Server) startUpstream(w http.ResponseWriter, r *http.Request, p *Pending) error {
	ctx := r.Context()
	buf := newResponseBuffer()

	// Start gets p itself and could rewrite its id or kind: the sign-in keeps
	// the ones it was started with.
	id, kind := p.ID, p.Kind
	err := s.up.Start(buf, r, p)
	p.ID, p.Kind = id, kind

	if err != nil {
		// The app's error can carry upstream details: its text goes to debug.
		s.log.WarnContext(ctx, "mcpauth: upstream sign-in did not start", slog.String("kind", kind))
		s.log.DebugContext(ctx, "mcpauth: upstream sign-in did not start detail", slog.Any("error", err))

		return &upstreamError{err: err}
	}

	if !buf.wrote() {
		s.log.ErrorContext(ctx, "mcpauth: upstream start wrote no answer", slog.String("kind", kind))
		return errUpstreamNoAnswer
	}

	if err := s.savePending(ctx, p, stageUpstream); err != nil {
		s.log.ErrorContext(ctx, "mcpauth: save pending sign-in", slog.Any("error", err))
		return err
	}

	s.bindBrowser(w, p)
	s.sendBuffered(w, r, buf)

	return nil
}

// serveCallback serves the upstream callback: it checks the state and the
// browser, then hands the callback to Upstream.Finish. An MCP sign-in ends
// with the code, unless the app runs a step first.
func (s *Server) serveCallback(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	q := r.URL.Query()

	p, pg := s.takePending(ctx, q.Get(paramState), stageUpstream)
	if pg != nil {
		s.renderError(w, r, pg)
		return
	}

	if !boundToBrowser(r, p) {
		s.renderError(w, r, pageBadSession.forKind(p.Kind))
		return
	}

	if q.Has(paramError) {
		unbindBrowser(w, p)
		s.upstreamRefused(w, r, p, q.Get(paramError))

		return
	}

	var ar fosite.AuthorizeRequester

	if p.Kind == KindMCP {
		var err error

		// The client is checked again before the upstream finishes: it may
		// have changed its document since the consent.
		ar, pg, err = s.parseAuthorize(ctx, p.form)
		if pg != nil || err != nil {
			unbindBrowser(w, p)
			s.authorizeFailed(w, r, ar, pg, err)

			return
		}
	}

	s.finishUpstream(w, r, p, ar)
}

// upstreamRefused ends a sign-in the upstream answered with an error. The
// value comes from whoever crafted the callback URL: only its class is
// logged, and the page never quotes it.
func (s *Server) upstreamRefused(w http.ResponseWriter, r *http.Request, p *Pending, value string) {
	class := upstreamErrorOther
	if slices.Contains(upstreamErrorCodes, value) {
		class = value
	}

	s.log.InfoContext(r.Context(), "mcpauth: upstream returned an error",
		slog.String("error_class", class), slog.String("kind", p.Kind))

	pg := pageUpstreamFailed
	if class == upstreamAccessDenied {
		pg = pageDeclined
	}

	s.renderError(w, r, pg.forKind(p.Kind))
}

// finishUpstream runs Upstream.Finish for p and ends the sign-in, or parks it
// for an app step, as the result says. ar is p's checked authorization
// request; nil for the app's own kinds.
func (s *Server) finishUpstream(w http.ResponseWriter, r *http.Request, p *Pending, ar fosite.AuthorizeRequester) {
	ctx := r.Context()

	// The callback's id is spent; an app step resumes under a fresh one.
	p.ID = rand.Text()
	buf := newResponseBuffer()

	// Finish gets p itself and could rewrite its id or kind: an app step is
	// parked under the id Finish was handed, and only an MCP sign-in from the
	// start ends with a code (ar is nil for the app's own kinds).
	id, kind := p.ID, p.Kind
	res, err := s.up.Finish(buf, r, p)
	p.ID, p.Kind = id, kind

	switch {
	case err != nil:
		s.finishFailed(w, r, p, buf, err)
	case res.AppStep:
		s.parkAppStep(w, r, p, buf)
	case kind != KindMCP:
		unbindBrowser(w, p)
		s.sendAppAnswer(w, r, buf)
	case res.UserID == "":
		s.log.ErrorContext(ctx, "mcpauth: upstream finished an MCP sign-in without a user id")
		unbindBrowser(w, p)
		s.renderError(w, r, pageInternal)
	default:
		if buf.wrote() {
			s.log.WarnContext(ctx, "mcpauth: upstream wrote an answer for a completed MCP sign-in; it was dropped")
		}

		unbindBrowser(w, p)
		buf.copyHeader(w)
		s.issueCode(w, r, ar, res.UserID)
	}
}

// finishFailed ends a sign-in Finish refused: with its own page when it
// wrote one, else with the generic one.
func (s *Server) finishFailed(w http.ResponseWriter, r *http.Request, p *Pending, buf *responseBuffer, err error) {
	ctx := r.Context()

	// The app's error can carry upstream details: its text goes to debug.
	s.log.WarnContext(ctx, "mcpauth: upstream sign-in failed", slog.String("kind", p.Kind))
	s.log.DebugContext(ctx, "mcpauth: upstream sign-in failed detail", slog.Any("error", err))
	unbindBrowser(w, p)

	if buf.wrote() {
		s.sendBuffered(w, r, buf)
		return
	}

	s.renderError(w, r, pageUpstreamFailed.forKind(p.Kind))
}

// parkAppStep keeps p, with the app data Finish set, for Server.Resume, and
// sends the app's step page. The browser binding stays for the resumption.
func (s *Server) parkAppStep(w http.ResponseWriter, r *http.Request, p *Pending, buf *responseBuffer) {
	ctx := r.Context()

	if !buf.wrote() {
		s.log.ErrorContext(ctx, "mcpauth: upstream asked for an app step without writing it", slog.String("kind", p.Kind))
		unbindBrowser(w, p)
		s.renderError(w, r, pageInternal)

		return
	}

	if err := s.savePending(ctx, p, stageApp); err != nil {
		unbindBrowser(w, p)
		s.fail(w, r, "save app step", err)

		return
	}

	s.sendBuffered(w, r, buf)
}

// sendAppAnswer sends what Finish wrote for a sign-in of the app's own kind.
func (s *Server) sendAppAnswer(w http.ResponseWriter, r *http.Request, buf *responseBuffer) {
	if !buf.wrote() {
		s.log.ErrorContext(r.Context(), "mcpauth: upstream finished a sign-in of its own kind without an answer")
		s.renderError(w, r, pageInternal)

		return
	}

	s.sendBuffered(w, r, buf)
}

// Resume ends an MCP sign-in whose Finish ran an app step. It takes the
// sign-in once, so a second Resume with the same id gets an error page, then
// hands its parked app data to finish, the app's completion of its step,
// and issues the code for the user id finish returns, redirecting to the
// client. An error from finish ends the sign-in on an error page; the
// sign-in cannot be resumed again.
//
// pendingID is the Pending.ID Finish saw. The app's step form carries it in a
// field and posts to a route under /oauth/; the browser sends the sign-in's
// binding cookie with it. Another browser, a spent or expired id, or a
// sign-in of the app's own kind gets an error page and finish never runs.
func (s *Server) Resume(w http.ResponseWriter, r *http.Request, pendingID string,
	finish func(ctx context.Context, appData []byte) (userID string, err error),
) {
	ctx := r.Context()

	if finish == nil {
		s.log.ErrorContext(ctx, "mcpauth: resume without a finish function")
		s.renderError(w, r, pageInternal)

		return
	}

	p, pg := s.takePending(ctx, pendingID, stageApp)
	if pg != nil {
		s.renderError(w, r, pg)
		return
	}

	if !boundToBrowser(r, p) {
		s.renderError(w, r, pageBadSession.forKind(p.Kind))
		return
	}

	unbindBrowser(w, p)

	if p.Kind != KindMCP {
		s.log.WarnContext(ctx, "mcpauth: resume refused for a sign-in of the app's own kind", slog.String("kind", p.Kind))
		s.renderError(w, r, pageExpired.forKind(p.Kind))

		return
	}

	// The client is checked again before the app acts on its step.
	ar, pg, err := s.parseAuthorize(ctx, p.form)
	if pg != nil || err != nil {
		s.authorizeFailed(w, r, ar, pg, err)
		return
	}

	userID, err := finish(ctx, p.AppData())
	if err != nil {
		// The app's error can quote its own data: its text goes to debug.
		s.log.WarnContext(ctx, "mcpauth: app step failed", slog.String("kind", p.Kind))
		s.log.DebugContext(ctx, "mcpauth: app step failed detail", slog.Any("error", err))
		s.renderError(w, r, pageStepFailed)

		return
	}

	if userID == "" {
		s.log.ErrorContext(ctx, "mcpauth: app step finished without a user id")
		s.renderError(w, r, pageInternal)

		return
	}

	s.issueCode(w, r, ar, userID)
}

// issueCode ends an MCP sign-in: the code for userID goes to the client's
// redirect URI, with iss.
func (s *Server) issueCode(w http.ResponseWriter, r *http.Request, ar fosite.AuthorizeRequester, userID string) {
	ctx := r.Context()

	// The subject becomes auth_tokens.user_id, which DeleteUserRows relies on.
	resp, err := s.provider.NewAuthorizeResponse(ctx, ar, &fosite.DefaultSession{Subject: userID})
	if err != nil {
		s.writeAuthorizeError(ctx, w, r, ar, err)
		return
	}

	s.log.InfoContext(ctx, "mcpauth: user connected",
		slog.String("user_id", userID), slog.String("client_id", ar.GetClient().GetID()))
	s.provider.WriteAuthorizeResponse(ctx, &issWriter{ResponseWriter: w, iss: s.cfg.Issuer}, ar, resp)
}

// parseAuthorize checks an authorization request. It returns a page when the
// error must be shown to the user, the redirect URI being unverified, or a
// fosite error to send to the verified redirect URI.
func (s *Server) parseAuthorize(ctx context.Context, form url.Values) (fosite.AuthorizeRequester, *errorPage, error) {
	if rm := form.Get(paramResponseMode); rm != "" && rm != responseModeQuery {
		return nil, pageResponseMode, nil
	}

	approved, pg := s.approveRedirect(ctx, form)
	if pg != nil {
		return nil, pg, nil
	}

	ctx = context.WithValue(ctx, authorizeClientKey{}, approved)

	// Scopes this server does not know (openid, offline_access, another
	// product's) are ignored, never refused: fosite sees the product scope,
	// the one scope the client is granted.
	fform := maps.Clone(form)
	fform.Set(paramScope, s.cfg.Scope)

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, s.cfg.Issuer+pathAuthorize+"?"+fform.Encode(), nil)
	if err != nil {
		return nil, nil, fosite.ErrServerError.WithWrap(err)
	}

	ar, err := s.provider.NewAuthorizeRequest(ctx, req)
	if err != nil {
		return ar, nil, err
	}
	// fosite checks PKCE only when it issues the code, after the upstream
	// sign-in; checking it here fails before the user signs in for nothing.
	if err := checkPKCE(form); err != nil {
		return ar, nil, err
	}

	if err := s.checkResource(form); err != nil {
		return ar, nil, err
	}
	// A request without resource still gets the MCP audience, which the
	// verifier always checks.
	ar.GrantAudience(s.cfg.Resource)
	ar.GrantScope(s.cfg.Scope)

	return ar, nil, nil
}

// checkResource refuses any resource but this server's (RFC 8707).
func (s *Server) checkResource(form url.Values) error {
	for _, res := range form[paramResource] {
		if res != s.cfg.Resource {
			return &fosite.RFC6749Error{
				ErrorField:       errInvalidTarget,
				DescriptionField: "The requested resource is not served by this authorization server.",
				HintField:        "Use resource=" + s.cfg.Resource + ".",
				CodeField:        http.StatusBadRequest,
			}
		}
	}

	return nil
}

// authorizeClientKey carries, as an authorizeClient, the client and redirect
// URI approveRedirect accepted, to fosite's client lookup in the same request.
type authorizeClientKey struct{}

// authorizeClient is the context value under authorizeClientKey. It names
// the client it belongs to, so it never reaches another client id.
type authorizeClient struct {
	clientID string
	client   *Client
	redirect string
}

// approveRedirect resolves the client of an authorization request and the
// redirect URI it may be sent back to, or returns the page to show: until
// this check passes, no error goes to a redirect URI (RFC 9700 section
// 4.11.2). The redirect URI goes through the registration rules again, so a
// stored registration made under older rules cannot bypass them.
func (s *Server) approveRedirect(ctx context.Context, form url.Values) (authorizeClient, *errorPage) {
	id := form.Get(paramClientID)

	c, pg := s.authorizeLookup(ctx, id)
	if pg != nil {
		return authorizeClient{}, pg
	}

	redirect := form.Get(paramRedirectURI)
	if redirect == "" && len(c.RedirectURIs) == 1 {
		redirect = c.RedirectURIs[0]
	}

	u, err := checkRedirectURI(redirect)
	if err != nil || !redirectMatches(c.RedirectURIs, u) {
		s.log.InfoContext(ctx, "mcpauth: redirect uri refused", slog.String("client_id", id))
		return authorizeClient{}, pageInvalidRedirect
	}

	return authorizeClient{clientID: id, client: c, redirect: redirect}, nil
}

// authorizeLookup resolves the client of an authorization request. A failure
// of the server answers 500, a spent fetch budget 429, anything else the
// unknown-client page. Lookup errors can quote a client document: only their
// class goes above debug.
func (s *Server) authorizeLookup(ctx context.Context, id string) (*Client, *errorPage) {
	resolved, err := s.clients.GetClient(ctx, id)
	c, isClient := resolved.(*Client)

	switch {
	case isClientStoreFailure(err):
		attrs := []any{slog.String("reason", lookupClassStore)}
		if se, ok := errors.AsType[*clientStoreError](err); ok {
			attrs = append(attrs, slog.String("op", se.op))
		}

		s.log.ErrorContext(ctx, "mcpauth: authorization client lookup failed", attrs...)
		s.log.DebugContext(ctx, "mcpauth: authorization client lookup failed detail",
			slog.String("client_id", id), slog.Any("error", err))

		return nil, pageInternal
	case errors.Is(err, errFetchBudgetSpent):
		s.log.WarnContext(ctx, "mcpauth: client metadata fetch budget spent", slog.String("client_id", id))
		return nil, busyPage(minRetryAfter)
	case err != nil:
		s.log.InfoContext(ctx, "mcpauth: unknown client", slog.String("client_id", id), slog.String("reason", lookupClass(err)))
		s.log.DebugContext(ctx, "mcpauth: unknown client detail", slog.String("client_id", id), slog.Any("error", err))

		return nil, pageUnknownClient
	case !isClient:
		s.log.ErrorContext(ctx, "mcpauth: authorization client lookup failed", slog.String("reason", lookupClassClientType))
		return nil, pageInternal
	}

	return c, nil
}

// lookupClass names why a client is unknown without quoting the error.
func lookupClass(err error) string {
	switch {
	case errors.Is(err, fosite.ErrNotFound):
		return lookupClassNotFound
	case errors.Is(err, errInvalidClientID):
		return lookupClassInvalidID
	default:
		return fetchErrorClass(err)
	}
}

// redirectMatches reports whether requested names one of registered: same
// scheme, host compared without case, path and query exact. On a loopback
// http host the port is ignored too (RFC 8252 section 7.3): native clients
// listen on an ephemeral port.
func redirectMatches(registered []string, requested *url.URL) bool {
	for _, raw := range registered {
		reg, err := url.Parse(raw)
		if err != nil || reg.User != nil || reg.Scheme != requested.Scheme || reg.Opaque != requested.Opaque ||
			reg.EscapedPath() != requested.EscapedPath() || reg.RawQuery != requested.RawQuery {
			continue
		}

		if requested.Scheme == schemeHTTP && isLoopbackHost(requested.Hostname()) {
			if strings.EqualFold(reg.Hostname(), requested.Hostname()) {
				return true
			}

			continue
		}

		if strings.EqualFold(reg.Host, requested.Host) {
			return true
		}
	}

	return false
}

// checkPKCE requires an S256 code challenge (RFC 7636 section 4.2: 43 to
// 128 characters of the unreserved set).
func checkPKCE(form url.Values) error {
	challenge := form.Get(paramCodeChallenge)
	if form.Get(paramCodeChallengeMethod) != pkceMethodS256 {
		return fosite.ErrInvalidRequest.WithHint("code_challenge_method must be S256.")
	}

	if len(challenge) < minPKCEChallenge || len(challenge) > maxPKCEChallenge || !pkceChallengeRe.MatchString(challenge) {
		return fosite.ErrInvalidRequest.WithHint("A valid S256 code_challenge is required.")
	}

	return nil
}

// authorizeShapeOK refuses an authorization request whose parameters could
// make the pending row large: a parameter repeated (resource up to
// maxResourceValues times), or a value over its cap. It runs on the raw
// query, before anything is stored. It returns the first offending parameter
// name, or "" when the request fits.
func authorizeShapeOffender(q url.Values) string {
	for _, k := range authorizeParamNames {
		vals := q[k]

		limit, maxValues := maxAuthorizeParamBytes, 1
		if k == paramState {
			limit = maxStateBytes
		}

		if k == paramResource {
			maxValues = maxResourceValues
		}

		if len(vals) > maxValues || slices.ContainsFunc(vals, func(v string) bool { return len(v) > limit }) {
			return k
		}
	}

	return ""
}

// longestValue is the byte length of the longest of vals.
func longestValue(vals []string) int {
	longest := 0

	for _, v := range vals {
		longest = max(longest, len(v))
	}

	return longest
}

// pickAuthorizeParams keeps the parameters of authorizeParamNames.
func pickAuthorizeParams(q url.Values) url.Values {
	out := url.Values{}

	for _, k := range authorizeParamNames {
		if v, ok := q[k]; ok {
			out[k] = v
		}
	}

	return out
}

// authorizeFailed shows pg, or sends err as writeAuthorizeError does.
func (s *Server) authorizeFailed(w http.ResponseWriter, r *http.Request, ar fosite.AuthorizeRequester, pg *errorPage, err error) {
	if pg != nil {
		s.renderError(w, r, pg)
		return
	}

	s.writeAuthorizeError(r.Context(), w, r, ar, err)
}

// writeAuthorizeError sends err to the client's redirect URI, with iss, or
// shows it as a page when no redirect URI was verified. Logs carry its class;
// the hint and cause, which can quote the request, go to debug.
func (s *Server) writeAuthorizeError(ctx context.Context, w http.ResponseWriter, r *http.Request, ar fosite.AuthorizeRequester, err error) {
	rfc := fosite.ErrorToRFC6749Error(err)

	level := slog.LevelInfo
	if rfc.CodeField >= http.StatusInternalServerError {
		level = slog.LevelError
	}

	s.log.Log(ctx, level, "mcpauth: authorization request refused", slog.String("error", rfc.ErrorField))
	s.log.DebugContext(ctx, "mcpauth: authorization request refused detail",
		slog.String("hint", rfc.HintField), slog.Any("cause", rfc.Cause()))

	if ar == nil || !ar.IsRedirectURIValid() {
		s.renderError(w, r, &errorPage{
			status: max(rfc.CodeField, http.StatusBadRequest), Title: "Authorization failed",
			Message: "The application sent an invalid authorization request (" + rfc.ErrorField + ").",
		})

		return
	}

	s.provider.WriteAuthorizeError(ctx, &issWriter{ResponseWriter: w, iss: s.cfg.Issuer}, ar, err)
}

// issWriter adds the RFC 9207 iss parameter to the redirect fosite writes.
// Only query-mode redirects reach it: other response modes are refused.
type issWriter struct {
	http.ResponseWriter

	iss string
}

func (w *issWriter) WriteHeader(code int) {
	if code >= http.StatusMultipleChoices && code < http.StatusBadRequest {
		if loc, err := url.Parse(w.Header().Get("Location")); err == nil {
			q := loc.Query()
			q.Set(paramIss, w.iss)
			loc.RawQuery = q.Encode()
			w.Header().Set("Location", loc.String())
		}
	}

	w.ResponseWriter.WriteHeader(code)
}

// sendBuffered sends what an Upstream wrote. A failed write means the
// browser went away; there is nothing left to send it.
func (s *Server) sendBuffered(w http.ResponseWriter, r *http.Request, buf *responseBuffer) {
	if err := buf.flush(w); err != nil {
		s.log.DebugContext(r.Context(), "mcpauth: write upstream answer", slog.Any("error", err))
	}
}

// fail logs an internal failure and shows the generic page.
func (s *Server) fail(w http.ResponseWriter, r *http.Request, op string, err error) {
	s.log.ErrorContext(r.Context(), "mcpauth: "+op, slog.Any("error", err))
	s.renderError(w, r, pageInternal)
}
