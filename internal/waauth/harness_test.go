package waauth

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.mau.fi/whatsmeow/types"

	"github.com/samber/whatsapp-mcp/internal/crypto"
	"github.com/samber/whatsapp-mcp/internal/mcpauth"
	"github.com/samber/whatsapp-mcp/internal/mcpauth/conformance"
	"github.com/samber/whatsapp-mcp/internal/store"
	"github.com/samber/whatsapp-mcp/internal/wa"
)

const (
	testKeys     = "A:AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA="
	testRedirect = "https://client.example.com/callback"
	testCallback = "/oauth/whatsapp/callback"
	// testPhone is a fictional E.164 number (French mobile range).
	testPhone = "+33612345678"
	// testDevice is the fictional device the fake pairing ends with.
	testDeviceUser = "15555550123"
	// waitFor bounds the polls on the fake's asynchronous events.
	waitFor = 5 * time.Second
	// testRetention is the default message retention the pages describe.
	testRetention = 6 * time.Hour
	// testQRCode is a fictional QR payload; the page must never show it as text.
	testQRCode = "2@fictional-qr-payload,abc,def,ghi"
	// testPhoneCode is a fictional linking code.
	testPhoneCode = "ABCD-EFGH"
)

// fakePairing is a scripted pairing client.
type fakePairing struct {
	mu          sync.Mutex
	events      chan PairEvent
	starts      int
	disconnects int
	logouts     int
	adopted     []string
	// prevDevices holds the previous device each Adopt was given.
	prevDevices []string
	phones      []string
	adoptErr    error
	// adoptResult is what Adopt reports about the replaced device.
	adoptResult wa.AdoptResult
	phoneErr    error
	jid         *types.JID
	// adoptGate, when set, holds Adopt until it is closed; adoptEntered is
	// closed once Adopt waits on it.
	adoptGate    chan struct{}
	adoptEntered chan struct{}
}

var _ PairingClient = (*fakePairing)(nil)

func newFakePairing() *fakePairing {
	return &fakePairing{events: make(chan PairEvent, 8)}
}

func (f *fakePairing) Start(context.Context) (<-chan PairEvent, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.starts++

	return f.events, nil
}

func (f *fakePairing) PairPhone(_ context.Context, phone string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.phones = append(f.phones, phone)
	if f.phoneErr != nil {
		return "", f.phoneErr
	}

	return testPhoneCode, nil
}

func (f *fakePairing) DeviceJID() (types.JID, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()

	if f.jid == nil {
		return types.JID{}, false
	}

	return *f.jid, true
}

func (f *fakePairing) Adopt(_ context.Context, userID, prevDevice string) (wa.AdoptResult, error) {
	f.mu.Lock()
	gate, entered := f.adoptGate, f.adoptEntered
	f.mu.Unlock()

	if gate != nil {
		close(entered)
		<-gate
	}

	f.mu.Lock()
	defer f.mu.Unlock()

	if f.adoptErr != nil {
		return wa.AdoptResult{}, f.adoptErr
	}

	f.adopted = append(f.adopted, userID)
	f.prevDevices = append(f.prevDevices, prevDevice)

	return f.adoptResult, nil
}

func (f *fakePairing) Logout(context.Context) error {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.logouts++

	return nil
}

func (f *fakePairing) Disconnect() {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.disconnects++
}

// code sends a QR code event.
func (f *fakePairing) code(c string) { f.events <- PairEvent{Kind: EventCode, Code: c} }

// succeed pairs the fake as device dev of account user.
func (f *fakePairing) succeed(user string, dev uint8) {
	j := types.NewADJID(user, 0, dev)

	f.mu.Lock()
	f.jid = &j
	f.mu.Unlock()

	f.events <- PairEvent{Kind: EventSuccess}
}

// fail ends the pairing as the codes running out do.
func (f *fakePairing) fail() { f.events <- PairEvent{Kind: EventFailed, Reason: "timeout"} }

func (f *fakePairing) counts() (starts, disconnects, logouts int, adopted []string) {
	f.mu.Lock()
	defer f.mu.Unlock()

	return f.starts, f.disconnects, f.logouts, append([]string(nil), f.adopted...)
}

// clock is a settable test clock.
type clock struct{ at atomic.Int64 }

func newClock() *clock {
	c := &clock{}
	c.at.Store(time.Now().UnixNano())

	return c
}

func (c *clock) now() time.Time          { return time.Unix(0, c.at.Load()) }
func (c *clock) advance(d time.Duration) { c.at.Add(int64(d)) }

// logBuffer collects every log line at every level.
type logBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (l *logBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()

	return l.buf.Write(p)
}

func (l *logBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()

	return l.buf.String()
}

// harness is the authorization server with the WhatsApp upstream mounted, as
// serve wires them, with scripted pairing clients.
type harness struct {
	t     *testing.T
	srv   *httptest.Server
	st    *store.Store
	up    *Upstream
	clock *clock
	logs  *logBuffer

	mu            sync.Mutex
	clients       []*fakePairing
	phoneRefusals []string
	// clientID is the registered MCP client, shared by every sign-in: the
	// registration budget is smaller than some tests' sign-in count.
	clientID string
}

type harnessOpts struct {
	// noWrite makes Deps.CanWrite refuse every account.
	noWrite  bool
	waitlist WaitlistStore
	// remoteAddr, when set, replaces every request's remote address.
	remoteAddr func() string
	// proxy, when set, edits each request as a reverse proxy would.
	proxy func(r *http.Request)
	// trustedHeader is Deps.TrustedProxyHeader.
	trustedHeader string
}

func newHarness(t *testing.T, o harnessOpts) *harness {
	t.Helper()

	h := &harness{t: t, clock: newClock(), logs: &logBuffer{}}

	kr, err := crypto.ParseKeyring(testKeys)
	if err != nil {
		t.Fatalf("ParseKeyring: %v", err)
	}

	h.st, err = store.Open(context.Background(), filepath.Join(t.TempDir(), "data", "db.sqlite"), kr)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}

	t.Cleanup(func() { _ = h.st.Close() })

	var handler atomic.Pointer[http.Handler]

	h.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if o.remoteAddr != nil {
			r.RemoteAddr = o.remoteAddr()
		}

		if o.proxy != nil {
			o.proxy(r)
		}

		(*handler.Load()).ServeHTTP(w, r)
	}))
	t.Cleanup(h.srv.Close)

	log := slog.New(slog.NewTextHandler(h.logs, &slog.HandlerOptions{Level: slog.LevelDebug}))

	var wl WaitlistStore = h.st
	if o.waitlist != nil {
		wl = o.waitlist
	}

	h.up = New(Deps{
		Store:              h.st,
		Waitlist:           wl,
		Issuer:             h.srv.URL,
		Callback:           testCallback,
		CanWrite:           canWriteFor(o.noWrite),
		Retention:          testRetention,
		TrustedProxyHeader: o.trustedHeader,
		PhoneCodeRefused: func(reason string) {
			h.mu.Lock()
			h.phoneRefusals = append(h.phoneRefusals, reason)
			h.mu.Unlock()
		},
		NewPairingClient: func() (PairingClient, error) {
			f := newFakePairing()

			h.mu.Lock()
			h.clients = append(h.clients, f)
			h.mu.Unlock()

			return f, nil
		},
		Log: log,
		Now: h.clock.now,
	})

	as, err := mcpauth.New(mcpauth.Config{
		Issuer: h.srv.URL, Scope: "whatsapp", ScopeSentence: "read your chats",
		RefreshTTL: 24 * time.Hour, EnableDCR: true, CallbackPath: testCallback,
		PageTemplates: PageTemplates(), Secret: []byte("0123456789abcdef0123456789abcdef"),
		Logger: log,
	}, h.st.AuthStore(nil), h.up)
	if err != nil {
		t.Fatalf("mcpauth.New: %v", err)
	}

	h.up.UsePages(as)

	mux := http.NewServeMux()
	as.Mount(mux)
	h.up.Mount(mux)

	var hh http.Handler = mux
	handler.Store(&hh)

	return h
}

// client returns the i-th pairing client created.
func (h *harness) client(i int) *fakePairing {
	h.t.Helper()

	h.mu.Lock()
	defer h.mu.Unlock()

	if i >= len(h.clients) {
		h.t.Fatalf("pairing client %d not created (%d so far)", i, len(h.clients))
	}

	return h.clients[i]
}

func (h *harness) clientCount() int {
	h.mu.Lock()
	defer h.mu.Unlock()

	return len(h.clients)
}

// signIn runs an MCP client's sign-in up to the WhatsApp warning page and
// returns the browser and that page.
func (h *harness) signIn() (*conformance.Browser, conformance.Answer) {
	h.t.Helper()

	b := conformance.NewBrowser(h.t, h.srv.URL)

	return b, h.signInWith(b)
}

// signInWith runs a sign-in of the shared MCP client in browser b, which may
// hold other sign-ins.
func (h *harness) signInWith(b *conformance.Browser) conformance.Answer {
	h.t.Helper()

	h.mu.Lock()
	if h.clientID == "" {
		h.clientID = h.register()
	}

	clientID := h.clientID
	h.mu.Unlock()

	return h.signInAs(b, clientID)
}

// signInAs runs a sign-in of the MCP client clientID in browser b.
func (h *harness) signInAs(b *conformance.Browser, clientID string) conformance.Answer {
	h.t.Helper()

	sum := sha256.Sum256([]byte(strings.Repeat("v", 43)))
	q := url.Values{
		"response_type": {"code"}, "client_id": {clientID}, "redirect_uri": {testRedirect},
		"state": {"client-state"}, "code_challenge": {base64.RawURLEncoding.EncodeToString(sum[:])},
		"code_challenge_method": {"S256"}, "resource": {h.srv.URL + "/mcp"},
	}

	page := b.Follow(b.Consent(b.Get("/oauth/authorize?"+q.Encode()), conformance.ActionApprove))

	if page.Status != http.StatusOK || !strings.Contains(page.Body, `action="/oauth/whatsapp/link"`) {
		h.t.Fatalf("sign-in ended with %d, want the warning page: %s", page.Status, page.Body)
	}

	return page
}

func (h *harness) register() string {
	h.t.Helper()

	body, err := json.Marshal(map[string]any{
		"client_name": "Test client", "redirect_uris": []string{testRedirect}, "token_endpoint_auth_method": "none",
	})
	if err != nil {
		h.t.Fatalf("marshal: %v", err)
	}

	req, err := http.NewRequestWithContext(h.t.Context(), http.MethodPost, h.srv.URL+"/oauth/register", bytes.NewReader(body))
	if err != nil {
		h.t.Fatalf("request: %v", err)
	}

	req.Header.Set("Content-Type", "application/json")

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		h.t.Fatalf("register: %v", err)
	}

	defer func() { _ = resp.Body.Close() }()

	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		h.t.Fatalf("read: %v", err)
	}

	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		h.t.Fatalf("decode %s: %v", raw, err)
	}

	id, ok := doc["client_id"].(string)
	if !ok {
		h.t.Fatalf("no client_id: %s", raw)
	}

	return id
}

// stepForm returns the hidden fields of the pairing forms on page.
func stepForm(t *testing.T, page conformance.Answer) url.Values {
	t.Helper()

	_, form := conformance.ConsentForm(t, page)
	if form.Get(fieldID) == "" || form.Get(fieldCSRF) == "" {
		t.Fatalf("page without the step fields: %s", page.Body)
	}

	return form
}

// with returns a copy of form with extra fields set.
func with(form url.Values, kv ...string) url.Values {
	c := url.Values{}
	for k, v := range form {
		c[k] = append([]string(nil), v...)
	}

	for i := 0; i+1 < len(kv); i += 2 {
		c.Set(kv[i], kv[i+1])
	}

	return c
}

// link accepts the warning and returns the pair page.
func (h *harness) link(b *conformance.Browser, form url.Values) conformance.Answer {
	h.t.Helper()

	a := b.Post(pathLink, with(form, fieldAccept, valueYes))
	if a.Status != http.StatusSeeOther {
		h.t.Fatalf("link = %d, want 303: %s", a.Status, a.Body)
	}

	return b.Follow(a)
}

// pairPath is the pair page of the step in form.
func pairPath(form url.Values) string {
	return pathPair + "?" + url.Values{fieldID: {form.Get(fieldID)}}.Encode()
}

// eventually polls cond until it holds or waitFor passes.
func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()

	deadline := time.Now().Add(waitFor)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}

		time.Sleep(10 * time.Millisecond)
	}

	t.Fatalf("timed out waiting for %s", what)
}

var imgSrcRe = regexp.MustCompile(`<img[^>]*class="qr"[^>]*src="([^"]*)"`)

// canWriteFor is Deps.CanWrite for the harness: nil lets every account write.
func canWriteFor(noWrite bool) func(string) bool {
	if !noWrite {
		return nil
	}

	return func(string) bool { return false }
}

// permissionPage signs in, links and pairs an account, and returns the
// browser with the permission page the pairing leads to.
func (h *harness) permissionPage() (*conformance.Browser, conformance.Answer) {
	h.t.Helper()

	tab := h.pairedTab(1)

	page := tab.b.Get(tab.form)
	if page.Status != http.StatusOK || !strings.Contains(page.Body, `action="`+pathPermission+`"`) {
		h.t.Fatalf("pairing ended with %d, want the permission page: %s", page.Status, page.Body)
	}

	return tab.b, page
}

// choose answers the permission page of tab's step with scope.
func (h *harness) choose(b *conformance.Browser, page conformance.Answer, scope string) conformance.Answer {
	h.t.Helper()

	return b.Post(pathPermission, with(stepForm(h.t, page), fieldScope, scope))
}

// finishPairing waits until the pairing at path reaches the permission page,
// then answers it with scope and returns that answer.
func (h *harness) finishPairing(b *conformance.Browser, path, scope string) conformance.Answer {
	h.t.Helper()

	var page conformance.Answer

	eventually(h.t, "permission page", func() bool {
		page = b.Get(path)
		return strings.Contains(page.Body, `action="`+pathPermission+`"`)
	})

	return h.choose(b, page, scope)
}

// permissionAt waits for the permission page at path and returns it.
func (h *harness) permissionAt(b *conformance.Browser, path string) conformance.Answer {
	h.t.Helper()

	var page conformance.Answer

	eventually(h.t, "permission page", func() bool {
		page = b.Get(path)
		return strings.Contains(page.Body, `action="`+pathPermission+`"`)
	})

	return page
}
