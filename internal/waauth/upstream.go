// Package waauth is the authorization server's upstream sign-in for
// WhatsApp: instead of redirecting to an identity provider, it shows a warning
// page, then pairs the user's WhatsApp account as a linked device (QR code or
// phone-number code), and signs in the user keyed by the paired account. In
// read-only mode the warning page also offers an email waitlist.
package waauth

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"sync"
	"time"

	"go.mau.fi/whatsmeow/types"
	"golang.org/x/time/rate"

	"github.com/samber/whatsapp-mcp/internal/logerr"
	"github.com/samber/whatsapp-mcp/internal/mcpauth"
	"github.com/samber/whatsapp-mcp/internal/store"
)

const (
	// slotTTL is how long a pairing step lives after the callback: mcpauth
	// keeps an app step 10 minutes from the sign-in's start, so a slot never
	// needs to outlive it.
	slotTTL = 10 * time.Minute
	// slotSweepInterval is how often expired slots are closed; a pairing
	// socket outlives its slot by at most this much.
	slotSweepInterval = 30 * time.Second
	// maxSlots bounds the steps held in memory; mcpauth's sign-in budget
	// refuses new sign-ins long before a legitimate load reaches it.
	maxSlots = 1000
	// maxConcurrentPairings bounds the pairings in progress: each holds a
	// WhatsApp socket opened for an unauthenticated visitor.
	maxConcurrentPairings = 20
	// maxPairingsPerIP bounds the pairings in progress from one remote
	// address: one person links one account, with a retry or two at most.
	maxPairingsPerIP = 3
	// maxPairingStartsPerSlot bounds the pairing connections one page opens:
	// each lasts about 160 s of QR codes before WhatsApp closes it.
	maxPairingStartsPerSlot = 3
	// capRetryAfter is the wait a refused pairing is told: pairings last
	// minutes, so a slot frees up within one.
	capRetryAfter = time.Minute
	// closeTimeout bounds the logout of a device paired but never claimed.
	closeTimeout = 15 * time.Second
	// maxFormBytes bounds every form this package reads: its fields are an id,
	// a CSRF value and one short input.
	maxFormBytes = 4 << 10

	// stepCookiePrefix starts the cookie binding a pairing step to the
	// browser that reached the callback. Each step has its own name (prefix
	// plus a random tag), so a second sign-in in the same browser does not
	// replace the first one's cookie. cookiePath scopes it to these routes.
	stepCookiePrefix = "wa_pairing_"
	cookiePath       = "/oauth/whatsapp"

	pathLink       = cookiePath + "/link"
	pathPair       = cookiePath + "/pair"
	pathPhone      = cookiePath + "/phone"
	pathWaitlist   = cookiePath + "/waitlist"
	pathPermission = cookiePath + "/permission"

	fieldID      = "id"
	fieldCSRF    = "csrf"
	fieldAccept  = "accept"
	fieldPhone   = "phone"
	fieldEmail   = "email"
	fieldConsent = "consent"
	// fieldScope names the permission choice: valueRead or valueWrite.
	fieldScope = "scope"
	valueRead  = "read"
	valueWrite = "write"
	// valueYes is the value of a ticked confirmation box.
	valueYes = "yes"

	paramState = "state"
)

// slotState is where a pairing step stands.
type slotState int

const (
	// stateNone: no such slot (expired, closed or never existed).
	stateNone slotState = iota
	// stateWarning: the warning page is shown, nothing connected.
	stateWarning
	// stateStarting: a pairing client is being created and connected.
	stateStarting
	// statePairing: the pairing connection shows codes.
	statePairing
	// stateFailed: the codes ran out or WhatsApp refused; a new start is possible.
	stateFailed
	// statePaired: WhatsApp confirmed the link; waiting for the browser.
	statePaired
	// stateChoosing: the browser reached the permission page; the user has
	// not chosen what to allow yet.
	stateChoosing
	// stateDone: the sign-in was handed back to the authorization server.
	stateDone
)

// holdsSocket reports whether a slot in state s counts toward the caps.
func (s slotState) holdsSocket() bool {
	return s == stateStarting || s == statePairing || s == statePaired || s == stateChoosing
}

var (
	errKindNotSupported = errors.New("waauth: only MCP sign-ins are supported")
	errTooManySlots     = errors.New("waauth: too many pairing steps in progress")
	errNotPaired        = errors.New("waauth: no paired device for this step")
)

// userStore is what a claim needs from the store; *store.Store implements it.
type userStore interface {
	UpsertUser(ctx context.Context, waJID string) (store.User, error)
	Scopes(ctx context.Context, userID, clientID string) ([]string, error)
	SetScopes(ctx context.Context, userID, clientID string, scopes []string) error
	DeleteClientScopes(ctx context.Context, userID, clientID string) error
	EndOtherClients(ctx context.Context, userID, exceptClientID string) (int, error)
	SetDevice(ctx context.Context, userID, deviceJID string) (string, error)
	CompareAndSetDevice(ctx context.Context, userID, expected, device string) (bool, error)
	DeleteDevice(ctx context.Context, deviceJID string) error
}

// WaitlistStore stores waitlist emails; *store.Store implements it.
type WaitlistStore interface {
	AddWaitlist(ctx context.Context, email string, now time.Time) error
}

// Pages is the authorization server's side of an app step; *mcpauth.Server
// implements it.
type Pages interface {
	RenderPage(w http.ResponseWriter, r *http.Request, status int, name string, data any)
	RenderPageWithScript(w http.ResponseWriter, r *http.Request, status int, name string, data any, script string)
	Resume(w http.ResponseWriter, r *http.Request, pendingID string,
		finish func(ctx context.Context, appData []byte) (userID string, err error))
}

// Deps are the Upstream's collaborators and settings.
type Deps struct {
	// Store records users and their devices; required by a completed pairing.
	Store *store.Store
	// Waitlist stores the emails of the read-only waitlist; nil (nullable)
	// uses Store.
	Waitlist WaitlistStore
	// Issuer is the authorization server's origin, Callback its upstream
	// callback path: Start sends the browser there.
	Issuer, Callback string
	// CanWrite says whether the paired account may choose "Read and write"
	// on the permission page: the account JID WhatsApp proved, never typed
	// input. Nil (nullable) lets every account choose it. An account it
	// refuses sees the choice disabled and the waitlist form.
	CanWrite func(accountJID string) bool
	// Retention is the message retention window the warning page states.
	// Required.
	Retention time.Duration
	// NewPairingClient opens a new pairing client, one per pairing start.
	// Required.
	NewPairingClient func() (PairingClient, error)
	// OtherClientsEnded runs after a pairing found the account's previous
	// device already removed on the phone and tried to end the other MCP
	// clients: n clients were ended (or found), err is nil when the grants
	// are fully revoked. For a metric; nullable.
	OtherClientsEnded func(n int, err error)
	// WaitlistSignup runs once per accepted waitlist submission; nullable.
	WaitlistSignup func()
	// PhoneCodeRefused runs once per refused linking-code request with a
	// fixed reason (PhoneRefusedRate, PhoneRefusedCooldown, PhoneRefusedFull),
	// for a metric; nullable.
	PhoneCodeRefused func(reason string)
	// TrustedProxyHeader names the header in which the reverse proxy writes
	// the client address (config.TrustedProxyHeader); empty uses the
	// connection's address.
	TrustedProxyHeader string
	// Log is nullable: nil discards.
	Log *slog.Logger
	// Now is nullable: nil uses time.Now.
	Now func() time.Time
}

// slot is one pairing step: the warning page, then a pairing connection,
// bound to the browser by a cookie and to its forms by a CSRF value.
type slot struct {
	id string
	// tag names the step's cookie (stepCookiePrefix + tag); not a secret.
	tag      string
	secret   string // cookie value
	csrf     string // form value
	deadline time.Time
	state    slotState
	// ip is the remote address that started the pairing.
	ip string
	// client is the pairing connection, nil when none runs or once adopted.
	client PairingClient
	// cancel ends the pairing connection's QR stream.
	cancel context.CancelFunc
	// jid is the paired device, set in statePaired.
	jid types.JID
	// clientID is the MCP client whose sign-in this step serves; what the
	// user chose below is saved for that client only.
	clientID string
	// scopes are what the user chose on the permission page; saved with the
	// claim.
	scopes []string
	// retryURL replays the client's authorization request, for the retry
	// button of a refusal; empty when the step has none. Not a secret.
	retryURL string
	// qr is the current QR payload and qrPNG its image, rendered once per
	// code. Secrets: never logged, never in a URL, never on disk.
	qr    string
	qrPNG []byte
	// phoneCode is the linking code WhatsApp returned. A secret too.
	phoneCode string
	// phoneCodeKey is phoneKey of the number phoneCode was issued for, so a
	// repeated request for that number shows the same code again.
	phoneCodeKey [sha256.Size]byte
	phoneCodes   int
	starts       int
	waitlisted   int
}

// Upstream is the WhatsApp pairing upstream of the authorization server.
type Upstream struct {
	st        *store.Store
	waitlist  WaitlistStore
	issuer    string
	callback  string
	canWrite  func(accountJID string) bool
	retention time.Duration
	newClient func() (PairingClient, error)
	onSignup  func()
	// users is the store claims go through: Store, replaced in tests.
	users        userStore
	proxyHeader  string
	phoneRefused func(reason string)
	// phoneCodes is the global bucket of linking-code requests.
	phoneCodes *rate.Limiter
	// phoneSecret keys the HMAC that names a number in phoneCooldowns: made
	// per process, never stored, so the map holds no number.
	phoneSecret []byte
	log         *slog.Logger
	now         func() time.Time
	// onOthersEnded runs after each repair that tried to end the other
	// clients of a user; nullable.
	onOthersEnded func(n int, err error)
	// endRetryWait is the wait before the first retry of that repair, doubled
	// for the next; tests set it to zero.
	endRetryWait time.Duration
	// signups is the global waitlist bucket.
	signups *rate.Limiter

	mu    sync.Mutex
	pages Pages
	slots map[string]*slot
	// phoneCooldowns holds, per keyed hash of a number, when it may get a
	// new linking code. In RAM only.
	phoneCooldowns map[[sha256.Size]byte]time.Time
	// claimLocks serializes the claims of one WhatsApp account.
	claimLocks map[string]*claimLock
}

// claimLock is one account's claim mutex; refs counts its holders and
// waiters, so the map entry goes with the last of them.
type claimLock struct {
	mu   sync.Mutex
	refs int
}

var _ mcpauth.Upstream = (*Upstream)(nil)

// New returns the upstream. It panics without a pairing client factory or a
// retention: wiring bugs, better caught at startup.
func New(d Deps) *Upstream {
	switch {
	case d.NewPairingClient == nil:
		panic("waauth: New requires a pairing client factory")
	case d.Retention <= 0:
		panic("waauth: New requires the message retention")
	}

	if d.Log == nil {
		d.Log = slog.New(slog.DiscardHandler)
	}

	if d.Now == nil {
		d.Now = time.Now
	}

	var users userStore

	if d.Store != nil {
		users = d.Store

		if d.Waitlist == nil {
			d.Waitlist = d.Store
		}
	}

	secret := make([]byte, phoneKeyBytes)
	// crypto/rand.Read never fails (it panics on a broken system source).
	_, _ = rand.Read(secret)

	return &Upstream{
		st: d.Store, waitlist: d.Waitlist, issuer: d.Issuer, callback: d.Callback,
		canWrite: d.CanWrite, retention: d.Retention, newClient: d.NewPairingClient,
		onSignup: d.WaitlistSignup, users: users, proxyHeader: d.TrustedProxyHeader,
		phoneRefused: d.PhoneCodeRefused, phoneSecret: secret,
		phoneCodes: rate.NewLimiter(rate.Every(time.Minute/phoneCodesPerMinute), phoneCodeBurst),
		log:        d.Log, now: d.Now, endRetryWait: endRetryWait, onOthersEnded: d.OtherClientsEnded,
		signups:        rate.NewLimiter(rate.Every(time.Minute/waitlistPerMinute), waitlistPerMinute),
		slots:          make(map[string]*slot),
		phoneCooldowns: make(map[[sha256.Size]byte]time.Time),
		claimLocks:     make(map[string]*claimLock),
	}
}

// UsePages hands the upstream the authorization server it renders pages and
// resumes sign-ins with; call it before serving.
func (u *Upstream) UsePages(p Pages) {
	u.mu.Lock()
	defer u.mu.Unlock()

	u.pages = p
}

// Mount registers the pairing routes.
func (u *Upstream) Mount(mux *http.ServeMux) {
	mux.HandleFunc("POST "+pathLink, u.serveLink)
	mux.HandleFunc("GET "+pathPair, u.servePair)
	mux.HandleFunc("POST "+pathPhone, u.servePhone)
	mux.HandleFunc("POST "+pathPermission, u.servePermission)
	mux.HandleFunc("POST "+pathWaitlist, u.serveWaitlist)
}

// Start implements mcpauth.Upstream: there is no external provider, so the
// browser goes straight to the callback, which shows the warning page.
func (u *Upstream) Start(w http.ResponseWriter, r *http.Request, p *mcpauth.Pending) error {
	http.Redirect(w, r, u.issuer+u.callback+"?"+url.Values{paramState: {p.ID}}.Encode(), http.StatusSeeOther)
	return nil
}

// Finish implements mcpauth.Upstream: it opens a pairing step for p and
// shows the warning page; the step ends with Pages.Resume.
func (u *Upstream) Finish(w http.ResponseWriter, r *http.Request, p *mcpauth.Pending) (mcpauth.FinishResult, error) {
	if p.Kind != mcpauth.KindMCP {
		return mcpauth.FinishResult{}, errKindNotSupported
	}

	s, err := u.openSlot(p.ID, p.AuthorizeURL(), p.ClientID())
	if err != nil {
		u.log.WarnContext(r.Context(), "waauth: pairing step refused", slog.String("reason", "too_many_steps"))
		w.Header().Set("Retry-After", retryAfterSeconds(capRetryAfter))
		u.renderInfo(w, r, http.StatusTooManyRequests, withRetry(pageBusy, p.AuthorizeURL()))

		return mcpauth.FinishResult{}, err
	}

	setStepCookie(w, s.cookieName(), s.secret, slotTTL)
	u.renderWarning(w, r, http.StatusOK, s, warningNotes{})

	return mcpauth.FinishResult{AppStep: true}, nil
}

// openSlot creates the step of pending sign-in id.
func (u *Upstream) openSlot(id, retryURL, clientID string) (*slot, error) {
	u.mu.Lock()
	defer u.mu.Unlock()

	if len(u.slots) >= maxSlots {
		return nil, errTooManySlots
	}

	s := &slot{
		id: id, tag: rand.Text(), secret: rand.Text(), csrf: rand.Text(),
		deadline: u.now().Add(slotTTL), state: stateWarning, retryURL: retryURL,
		clientID: clientID,
	}
	u.slots[id] = s

	return s, nil
}

// cookieName is the name of s's step cookie.
func (s *slot) cookieName() string { return stepCookiePrefix + s.tag }

// setStepCookie binds a step to the browser for ttl.
func setStepCookie(w http.ResponseWriter, name, value string, ttl time.Duration) {
	// Always Secure, as mcpauth's own cookie: browsers accept Secure cookies
	// on http://localhost.
	http.SetCookie(w, &http.Cookie{
		Name:     name,
		Value:    value,
		Path:     cookiePath,
		MaxAge:   max(int(ttl/time.Second), 1),
		HttpOnly: true,
		Secure:   true,
		// Lax: the cookie must come with the top-level navigations of the
		// step (the meta refresh, the redirect after a form).
		SameSite: http.SameSiteLaxMode,
	})
}

func equalSecret(got, want string) bool {
	return got != "" && subtle.ConstantTimeCompare([]byte(got), []byte(want)) == 1
}

// lookup returns the live step id for r, checking the browser binding and,
// for a form, its CSRF value. An expired step is closed. The page it returns
// on failure is what to show.
func (u *Upstream) lookup(r *http.Request, id, csrf string, form bool) (*slot, *infoPage) {
	u.mu.Lock()
	s := u.slots[id]

	if s != nil && !u.now().Before(s.deadline) {
		u.mu.Unlock()
		u.closeSlot(r.Context(), s)

		return nil, withRetry(pageExpired, s.retryURL)
	}

	u.mu.Unlock()

	if s == nil {
		return nil, pageUnknown
	}

	cookie := ""
	if c, err := r.Cookie(s.cookieName()); err == nil {
		cookie = c.Value
	}

	switch {
	case !equalSecret(cookie, s.secret):
		return nil, pageUnknown
	case form && !equalSecret(csrf, s.csrf):
		return nil, pageUnknown
	}

	return s, nil
}

// closeSlot forgets s and ends its pairing connection: a device already
// paired but never claimed is logged out, so no stray device stays linked.
func (u *Upstream) closeSlot(ctx context.Context, s *slot) {
	u.mu.Lock()

	if u.slots[s.id] == s {
		delete(u.slots, s.id)
	}

	// A client with a device id is paired, whether or not the browser came
	// back for it (statePaired, stateChoosing, or stateDone with a failed claim).
	c, paired := s.client, s.client != nil && !s.jid.IsEmpty()
	s.client = nil
	s.state = stateNone
	s.qr, s.qrPNG, s.phoneCode = "", nil, ""

	if s.cancel != nil {
		s.cancel()
	}

	u.mu.Unlock()

	endClient(ctx, c, paired, u.log)
}

// endClient disconnects c, logging its device out first when it was paired.
func endClient(ctx context.Context, c PairingClient, paired bool, log *slog.Logger) {
	if c == nil {
		return
	}

	if paired {
		lctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), closeTimeout)
		defer cancel()

		if err := c.Logout(lctx); err != nil {
			// Only the type: whatsmeow's errors can name the device.
			log.WarnContext(ctx, "waauth: logout of an unclaimed device failed", slog.String("error_type", logerr.Type(err)))
		}
	}

	c.Disconnect()
}

// slotState reports the state of step id, stateNone when it is gone.
func (u *Upstream) slotState(id string) slotState {
	u.mu.Lock()
	defer u.mu.Unlock()

	if s := u.slots[id]; s != nil {
		return s.state
	}

	return stateNone
}

// Run closes expired steps every slotSweepInterval, and every step when ctx
// ends.
func (u *Upstream) Run(ctx context.Context) {
	t := time.NewTicker(slotSweepInterval)
	defer t.Stop()

	for {
		select {
		case <-ctx.Done():
			u.closeAll(ctx)
			return
		case <-t.C:
			u.sweep(ctx)
		}
	}
}

// sweep closes the expired steps and forgets the ended phone cooldowns.
func (u *Upstream) sweep(ctx context.Context) {
	now := u.now()

	u.mu.Lock()

	for k, until := range u.phoneCooldowns {
		if !now.Before(until) {
			delete(u.phoneCooldowns, k)
		}
	}

	var expired []*slot

	for _, s := range u.slots {
		if !now.Before(s.deadline) {
			expired = append(expired, s)
		}
	}

	u.mu.Unlock()

	for _, s := range expired {
		u.closeSlot(ctx, s)
	}
}

func (u *Upstream) closeAll(ctx context.Context) {
	u.mu.Lock()

	all := make([]*slot, 0, len(u.slots))
	for _, s := range u.slots {
		all = append(all, s)
	}

	u.mu.Unlock()

	var wg sync.WaitGroup
	for _, s := range all {
		wg.Go(func() { u.closeSlot(ctx, s) })
	}

	wg.Wait()
}

// headerIP is the rightmost entry of header's last line in r, when it is an
// IP address; false when header is empty, missing or invalid.
func headerIP(r *http.Request, header string) (netip.Addr, bool) {
	if header == "" {
		return netip.Addr{}, false
	}

	vals := r.Header.Values(header)
	if len(vals) == 0 {
		return netip.Addr{}, false
	}

	last := vals[len(vals)-1]
	if i := strings.LastIndexByte(last, ','); i >= 0 {
		last = last[i+1:]
	}

	ip, err := netip.ParseAddr(strings.TrimSpace(last))

	return ip, err == nil
}

// clientIP is the address of r's client. With header set (a reverse proxy
// in front, config.TrustedProxyHeader), it is the rightmost entry of the
// header's last line: each proxy appends the address it received the request
// from, so the rightmost entry is the one our proxy wrote, while entries to
// its left come from the client and can be forged. This trusts exactly one
// proxy hop. A missing or invalid entry falls back to the connection's
// address, as does an empty header setting.
func clientIP(r *http.Request, header string) string {
	if ip, ok := headerIP(r, header); ok {
		return ip.Unmap().String()
	}

	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}

	return host
}

// readForm parses r's form within maxBytes; on failure it writes the page and
// returns false.
func (u *Upstream) readForm(w http.ResponseWriter, r *http.Request, maxBytes int64) bool {
	r.Body = http.MaxBytesReader(w, r.Body, maxBytes)
	if err := r.ParseForm(); err != nil {
		if _, ok := errors.AsType[*http.MaxBytesError](err); ok {
			u.renderInfo(w, r, http.StatusRequestEntityTooLarge, pageTooLarge)
			return false
		}

		u.renderInfo(w, r, http.StatusBadRequest, pageUnknown)

		return false
	}

	return true
}

// InProgress is the number of pairings in progress (open slots), for a gauge.
func (u *Upstream) InProgress() int {
	u.mu.Lock()
	defer u.mu.Unlock()

	return len(u.slots)
}
