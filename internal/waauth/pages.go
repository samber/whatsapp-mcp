package waauth

import (
	"embed"
	"encoding/base64"
	"fmt"
	"html/template"
	"io/fs"
	"net/http"
	"strconv"
	"time"
)

// Page template names, one file each in templates/.
const (
	tmplWarning    = "whatsapp_warning.html"
	tmplPair       = "whatsapp_pair.html"
	tmplPermission = "whatsapp_permission.html"
	tmplInfo       = "whatsapp_error.html"

	// dataURIPNG prefixes the inline QR image.
	dataURIPNG = "data:image/png;base64,"
	// restart ends the pages that cannot go on.
	restart = "Start again from your assistant."
)

//go:embed templates/*.html
var templatesFS embed.FS

// PageTemplates returns the package's pages for mcpauth.Config.PageTemplates.
func PageTemplates() fs.FS {
	sub, err := fs.Sub(templatesFS, "templates")
	if err != nil {
		// The embedded directory always exists: a build bug.
		panic(fmt.Sprintf("waauth: page templates: %v", err))
	}

	return sub
}

// infoPage is a page with a title and a message, for errors and for the
// final "linked" page.
type infoPage struct {
	status  int
	Title   string
	Message string
	// RetryURL, when set, adds a button that replays the client's authorization
	// request, so the user restarts the sign-in without going back to the assistant.
	RetryURL string
	// RetryLabel is the button's text; read only when RetryURL is set.
	RetryLabel string
}

// retryLabel names the button of a refusal the user can fix by starting again.
const retryLabel = "Start the pairing again"

// withRetry returns a copy of pg that offers to start the sign-in again at
// url. An empty url (a step built without an authorization request) keeps pg.
func withRetry(pg *infoPage, url string) *infoPage {
	if url == "" {
		return pg
	}

	c := *pg
	c.RetryURL, c.RetryLabel = url, retryLabel

	return &c
}

var (
	pageUnknown = &infoPage{
		status: http.StatusBadRequest, Title: "Pairing not found",
		Message: "This pairing page was not opened in this browser, or it is no longer valid. " + restart,
	}
	pageExpired = &infoPage{
		status: http.StatusBadRequest, Title: "Pairing expired",
		Message: "This pairing page expired, and its connection to WhatsApp was closed. " + restart,
	}
	pageBusy = &infoPage{
		status: http.StatusTooManyRequests, Title: "Too many pairings",
		Message: "Too many WhatsApp pairings are in progress. Try again in a minute.",
	}
	pageTooManyStarts = &infoPage{
		status: http.StatusTooManyRequests, Title: "Too many attempts",
		Message: "This page opened its maximum of pairing attempts. " + restart,
	}
	pageStartFailed = &infoPage{
		status: http.StatusBadGateway, Title: "WhatsApp unreachable",
		Message: "The server could not reach WhatsApp to start the pairing. Try again in a minute.",
	}
	pageTooLarge = &infoPage{
		status: http.StatusRequestEntityTooLarge, Title: "Form too large",
		Message: "The form sent was too large. " + restart,
	}
	pageInternal = &infoPage{
		status: http.StatusInternalServerError, Title: "Something went wrong",
		Message: "The server could not complete the pairing. " + restart,
	}
	pageDone = &infoPage{
		status: http.StatusOK, Title: "WhatsApp is linked",
		Message: "WhatsApp is linked. You can close this page and go back to your assistant.",
	}
)

// warningNotes are the messages a re-rendered warning page carries.
type warningNotes struct {
	// AcceptError: the risk box was not ticked.
	AcceptError bool
}

// permissionNotes are the messages a re-rendered permission page carries.
type permissionNotes struct {
	// ScopeError explains a refused choice; empty when none.
	ScopeError string
	// WaitlistDone: the email was taken.
	WaitlistDone bool
	// WaitlistError explains a refused email; empty when none.
	WaitlistError string
}

// permissionView is the data of the permission page.
type permissionView struct {
	ID, CSRF string
	// CanWrite: this account may choose "Read and write".
	CanWrite bool
	permissionNotes
}

// warningView is the data of the warning page.
type warningView struct {
	ID, CSRF  string
	Retention string
	warningNotes
}

// The states of the pairing page, in its data-state attribute.
const (
	pairStateFailed  = "failed"
	pairStateWaiting = "waiting"
	pairStateCode    = "code"
)

// pairView is the data of the pairing page.
type pairView struct {
	ID, CSRF string
	Refresh  int
	// QR is the inline PNG of the current code; empty while none.
	QR template.URL
	// PhoneCode is the linking code; empty while none.
	PhoneCode  string
	PhoneError string
	// Failed: the codes ran out; CanRestart: a new pairing may start.
	Failed, CanRestart bool
	// Waiting: the connection is not showing a code yet.
	Waiting bool
	// State names what the page shows, for pairScript to tell when it changed.
	State string
}

func (u *Upstream) render(w http.ResponseWriter, r *http.Request, status int, name string, data any) {
	u.mu.Lock()
	p := u.pages
	u.mu.Unlock()

	if p == nil {
		u.log.ErrorContext(r.Context(), "waauth: no pages wired")
		http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)

		return
	}

	p.RenderPage(w, r, status, name, data)
}

func (u *Upstream) renderInfo(w http.ResponseWriter, r *http.Request, status int, pg *infoPage) {
	u.render(w, r, status, tmplInfo, pg)
}

func (u *Upstream) renderWarning(w http.ResponseWriter, r *http.Request, status int, s *slot, notes warningNotes) {
	u.render(w, r, status, tmplWarning, warningView{
		ID: s.id, CSRF: s.csrf, Retention: retentionWords(u.retention), warningNotes: notes,
	})
}

// renderPair renders the pairing page of s with phoneError, if any.
func (u *Upstream) renderPair(w http.ResponseWriter, r *http.Request, status int, s *slot, phoneError string) {
	u.mu.Lock()

	v := pairView{
		ID: s.id, CSRF: s.csrf, Refresh: qrRefreshSeconds, PhoneError: phoneError,
		PhoneCode: s.phoneCode,
		Failed:    s.state == stateFailed, CanRestart: s.starts < maxPairingStartsPerSlot,
	}

	if png := u.qrPNGLocked(s); png != nil && s.state == statePairing {
		// A data URI built here from PNG bytes, never from input: safe as a URL.
		// bearer:disable go_gosec_injection_template_injection
		v.QR = template.URL(dataURIPNG + base64.StdEncoding.EncodeToString(png)) //nolint:gosec // G203: built from our own PNG bytes
	}

	v.Waiting = !v.Failed && v.QR == ""

	switch {
	case v.Failed:
		v.State = pairStateFailed
	case v.Waiting:
		v.State = pairStateWaiting
	default:
		v.State = pairStateCode
	}
	u.mu.Unlock()

	u.mu.Lock()
	p := u.pages
	u.mu.Unlock()

	if p == nil {
		u.log.ErrorContext(r.Context(), "waauth: no pages wired")
		http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)

		return
	}

	p.RenderPageWithScript(w, r, status, tmplPair, v, pairScript)
}

// retentionWords says d in hours, or in minutes when not a whole number of
// hours: "6 hours", "1 hour", "90 minutes".
func retentionWords(d time.Duration) string {
	if d%time.Hour == 0 {
		return plural(int(d/time.Hour), "hour")
	}

	return plural(int(d/time.Minute), "minute")
}

func plural(n int, unit string) string {
	if n == 1 {
		return "1 " + unit
	}

	return strconv.Itoa(n) + " " + unit + "s"
}

// retryAfterSeconds is d as a Retry-After value: whole seconds, at least 1.
func retryAfterSeconds(d time.Duration) string {
	return strconv.Itoa(max(int(d/time.Second), 1))
}
