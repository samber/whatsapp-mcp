package mcpauth

import (
	"bytes"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"time"
)

// KindMCP is the kind of an MCP client's sign-in, the only kind that ends in
// an authorization code.
const KindMCP = "mcp"

// Pending is a sign-in held open from its start to its end: from the
// authorization request to the code for an MCP client, from BeginSignIn to
// the callback for the app's own kinds. ID and Kind are read-only for the
// app: the server keeps the values it set, whatever Start or Finish writes
// to them.
type Pending struct {
	// ID names the sign-in. During Start it is the state to send upstream,
	// which the callback receives back. During Finish it is the id an app
	// step resumes under (Server.Resume).
	ID string
	// Kind is KindMCP, or the kind the app passed to BeginSignIn.
	Kind string

	// form holds the client's authorization request parameters; nil for the
	// app's own kinds.
	form url.Values
	// csrf binds the sign-in to the browser that started it, through a cookie.
	csrf string
	// deadline is fixed when the sign-in starts; later steps never extend it.
	deadline time.Time
	appData  []byte
	// authorizeURL replays the client's authorization request; empty for the
	// app's own kinds and for a Pending an app built by hand.
	authorizeURL string
}

// AuthorizeURL returns the URL that replays the authorization request this MCP
// sign-in serves: opening it starts a fresh sign-in for the same client, with
// the same PKCE challenge and state, so an app can offer "try again" after a
// refusal. It is empty for the app's own kinds. The request holds no secret:
// every value is in the URL the client first sent the browser to.
func (p *Pending) AuthorizeURL() string { return p.authorizeURL }

// ClientID returns the id of the client whose authorization request this MCP
// sign-in serves, so an app can bind what it learns at sign-in (a consent, a
// scope choice) to that client. It is empty for the app's own kinds.
func (p *Pending) ClientID() string {
	if p.Kind != KindMCP {
		return ""
	}

	return p.form.Get("client_id")
}

// SetAppData stores the app's own data in the pending sign-in: Start's state
// for Finish, or an app step's state for its resumption. It is stored
// unencrypted: a long-lived secret (upstream token, client secret, key) never
// goes in. Values made for this one sign-in, such as the upstream PKCE
// verifier and nonce, may: the sign-in uses them for 10 minutes at most.
func (p *Pending) SetAppData(b []byte) { p.appData = slices.Clone(b) }

// AppData returns what SetAppData, or BeginSignIn, stored.
func (p *Pending) AppData() []byte { return slices.Clone(p.appData) }

// FinishResult is what an upstream callback returns.
type FinishResult struct {
	// UserID is the app's user id once sign-in is complete. For an MCP
	// sign-in the server then writes the redirect with the code; Finish may
	// set headers (cookies) but writes no status or body.
	UserID string
	// AppStep is true when Finish wrote the response itself (an app page) and
	// the app will end the sign-in with Server.Resume once its step is done.
	// The server keeps the sign-in, with its app data, under Pending.ID.
	AppStep bool
}

// Upstream is the app's sign-in with an identity provider.
type Upstream interface {
	// Start redirects the browser to the upstream provider, with p.ID as the
	// state. Nothing it writes reaches the browser before the sign-in is
	// saved; an error makes the server answer an error page instead.
	Start(w http.ResponseWriter, r *http.Request, p *Pending) error
	// Finish handles the upstream callback once the state and the browser
	// binding are checked and the upstream sent no error. For a kind other
	// than KindMCP it writes the whole response; no code is ever issued. An
	// error ends the sign-in: what Finish wrote is sent (the app's own error
	// page), or a generic error page when it wrote nothing.
	Finish(w http.ResponseWriter, r *http.Request, p *Pending) (FinishResult, error)
}

// responseBuffer holds what an Upstream writes until the server decides what
// to send: Start's redirect only once the sign-in is saved, so the browser
// never reaches a callback for a sign-in that does not exist, and Finish's
// page only once the sign-in ends or is parked as it says.
type responseBuffer struct {
	header http.Header
	status int
	body   bytes.Buffer
}

func newResponseBuffer() *responseBuffer { return &responseBuffer{header: http.Header{}} }

// Header implements http.ResponseWriter.
func (b *responseBuffer) Header() http.Header { return b.header }

// WriteHeader implements http.ResponseWriter; the first status wins.
func (b *responseBuffer) WriteHeader(status int) {
	if b.status == 0 {
		b.status = status
	}
}

// Write implements http.ResponseWriter.
func (b *responseBuffer) Write(p []byte) (int, error) {
	b.WriteHeader(http.StatusOK)

	return b.body.Write(p)
}

// wrote reports whether a status or a body was written.
func (b *responseBuffer) wrote() bool { return b.status != 0 }

// copyHeader adds the buffered headers to w's.
func (b *responseBuffer) copyHeader(w http.ResponseWriter) {
	for k, vs := range b.header {
		for _, v := range vs {
			w.Header().Add(k, v)
		}
	}
}

// flush sends the buffered answer to w, with the pages' security headers
// the answer did not set itself.
func (b *responseBuffer) flush(w http.ResponseWriter) error {
	b.copyHeader(w)
	setMissingPageHeaders(w.Header())
	w.WriteHeader(b.status)

	if _, err := b.body.WriteTo(w); err != nil {
		return fmt.Errorf("mcpauth: send upstream answer: %w", err)
	}

	return nil
}
