package mcpauth

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"time"
)

const (
	// pendingTTL bounds a sign-in from its start to its end: long enough for
	// an upstream login with a second factor and an app step, short enough
	// that an abandoned one, app data included, is soon gone.
	pendingTTL = 10 * time.Minute

	// csrfCookieName binds an MCP sign-in to the browser that started it. The
	// app's kinds append "_" and the kind, so sign-ins of two kinds in one
	// browser keep their own binding. Browsers accept a __Host- cookie from
	// the host itself only (Secure, Path=/, no Domain): a sibling or parent
	// host cannot plant its own value, which would hand the user's sign-in to
	// the client of whoever planted it.
	csrfCookieName = "__Host-mcpauth_csrf"
	// cookiePath is the one path the __Host- prefix allows.
	cookiePath = "/"
	// routePrefix holds the OAuth endpoints, the upstream callback and the
	// app's step routes: every path that reads the binding cookie.
	routePrefix = "/oauth"

	// Stages of a pending sign-in. Each id answers one step only, so an id
	// seen at one step (the upstream state, say) is useless at another.
	stageConsent  = "consent"
	stageUpstream = "upstream"
	stageApp      = "app"

	// maxKindBytes bounds an app's sign-in kind, which names a cookie.
	maxKindBytes = 32
)

// kindRe is the shape of an app's sign-in kind: a valid cookie name suffix.
var kindRe = regexp.MustCompile(`^[a-z][a-z0-9_-]*$`)

// errPendingExpired reports a sign-in whose deadline passed before it could
// be saved again.
var errPendingExpired = errors.New("mcpauth: pending sign-in already expired")

// pendingState is the package's part of a stored pending sign-in
// (PendingRecord.Data); the kind and the app data have their own columns.
type pendingState struct {
	Stage    string     `json:"stage"`
	Form     url.Values `json:"form,omitempty"`
	CSRF     string     `json:"csrf"`
	Deadline time.Time  `json:"deadline"`
}

// newPending starts a sign-in of kind, under a fresh id and CSRF value.
// rand.Text carries 128 random bits, out of reach of guessing in 10 minutes.
func (s *Server) newPending(kind string, form url.Values, appData []byte) *Pending {
	return &Pending{
		ID:       rand.Text(),
		Kind:     kind,
		form:     form,
		csrf:     rand.Text(),
		deadline: s.cfg.Now().Add(pendingTTL),
		appData:  slices.Clone(appData),
	}
}

// savePending stores p at stage until its deadline.
func (s *Server) savePending(ctx context.Context, p *Pending, stage string) error {
	ttl := p.deadline.Sub(s.cfg.Now())
	if ttl <= 0 {
		return errPendingExpired
	}

	data, err := json.Marshal(pendingState{Stage: stage, Form: p.form, CSRF: p.csrf, Deadline: p.deadline})
	if err != nil {
		return fmt.Errorf("mcpauth: encode pending sign-in: %w", err)
	}

	return s.st.SavePending(ctx, p.ID, PendingRecord{Kind: p.Kind, Data: data, AppData: p.appData}, ttl)
}

// takePending consumes the pending sign-in id, which must be at stage. A
// missing, spent or expired id, or one of another stage (spent all the same),
// yields pageExpired.
func (s *Server) takePending(ctx context.Context, id, stage string) (*Pending, *errorPage) {
	if id == "" {
		return nil, pageExpired
	}

	rec, err := s.st.TakePending(ctx, id)
	if errors.Is(err, ErrNotFound) {
		return nil, pageExpired
	}

	if err != nil {
		s.log.ErrorContext(ctx, "mcpauth: take pending sign-in", slog.Any("error", err))
		return nil, pageInternal
	}

	var st pendingState
	if err := json.Unmarshal(rec.Data, &st); err != nil {
		s.log.ErrorContext(ctx, "mcpauth: decode pending sign-in", slog.Any("error", err))
		return nil, pageInternal
	}

	p := &Pending{ID: id, Kind: rec.Kind, form: st.Form, csrf: st.CSRF, deadline: st.Deadline, appData: rec.AppData}
	if rec.Kind == KindMCP {
		p.authorizeURL = s.cfg.Issuer + pathAuthorize + "?" + st.Form.Encode()
	}

	if st.Stage != stage {
		s.log.InfoContext(ctx, "mcpauth: pending sign-in used at the wrong step",
			slog.String("stage", st.Stage), slog.String("want_stage", stage))

		return nil, pageExpired.forKind(p.Kind)
	}

	if !s.cfg.Now().Before(st.Deadline) {
		return nil, pageExpired.forKind(p.Kind)
	}

	return p, nil
}

// validKind reports whether kind can name an app's own sign-ins.
func validKind(kind string) bool {
	return kind != KindMCP && len(kind) <= maxKindBytes && kindRe.MatchString(kind)
}

// bindingCookie names the cookie that binds sign-ins of kind to a browser.
func bindingCookie(kind string) string {
	if kind == KindMCP {
		return csrfCookieName
	}

	return csrfCookieName + "_" + kind
}

// bindBrowser sets p's binding cookie until p's deadline.
func (s *Server) bindBrowser(w http.ResponseWriter, p *Pending) {
	setBindingCookie(w, bindingCookie(p.Kind), p.csrf, max(int(p.deadline.Sub(s.cfg.Now())/time.Second), 1))
}

// unbindBrowser expires p's binding cookie: the sign-in is over.
func unbindBrowser(w http.ResponseWriter, p *Pending) {
	setBindingCookie(w, bindingCookie(p.Kind), "", -1)
}

func setBindingCookie(w http.ResponseWriter, name, value string, maxAge int) {
	// Always Secure, and never a Domain: the __Host- prefix needs both.
	// Browsers still accept Secure cookies on http://localhost (a secure
	// context), except Safari, which drops them on plain http.
	http.SetCookie(w, &http.Cookie{
		Name:     name,
		Value:    value,
		Path:     cookiePath,
		MaxAge:   maxAge,
		HttpOnly: true,
		Secure:   true,
		// Lax, not Strict: the cookie must come back on the upstream's
		// top-level redirect to the callback.
		SameSite: http.SameSiteLaxMode,
	})
}

// boundToBrowser reports whether r comes from the browser that started p.
// The host sets one binding cookie per kind, so a request carrying two was
// tampered with and binds nothing.
func boundToBrowser(r *http.Request, p *Pending) bool {
	cookies := r.CookiesNamed(bindingCookie(p.Kind))

	return len(cookies) == 1 && equalSecret(cookies[0].Value, p.csrf)
}

func equalSecret(got, want string) bool {
	return got != "" && subtle.ConstantTimeCompare([]byte(got), []byte(want)) == 1
}
