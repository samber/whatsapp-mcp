package waauth

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"go.mau.fi/whatsmeow/types"
	"rsc.io/qr"

	"github.com/samber/whatsapp-mcp/internal/logerr"
	"github.com/samber/whatsapp-mcp/internal/store"
	"github.com/samber/whatsapp-mcp/internal/wa"
)

const (
	// maxPhoneCodesPerSlot bounds the linking codes one page asks for:
	// WhatsApp rate-limits pairing codes per number.
	maxPhoneCodesPerSlot = 3
	// endAttempts bounds the tries to end the other clients of an account
	// whose previous device the phone had removed: the pairing already
	// succeeded, so a transient store error is worth a retry before it fails.
	endAttempts = 3
	// endRetryWait is the wait before the first retry, doubled for the next:
	// long enough for a locked database to clear, short enough for a page load.
	endRetryWait = 200 * time.Millisecond
	// endTimeout bounds the whole end of the other clients, retries included:
	// a handful of local database statements.
	endTimeout = 10 * time.Second
	// maxPhoneInputBytes bounds the phone field before it is cleaned: an
	// E.164 number with separators fits well within it.
	maxPhoneInputBytes = 32
	// phoneCodeTimeout bounds the wait for WhatsApp's linking code.
	phoneCodeTimeout = 20 * time.Second
	// qrRefreshSeconds is how often the pair page reloads: WhatsApp rotates
	// the QR code every 20 s, and a completed pairing shows within this delay.
	qrRefreshSeconds = 5
	// qrPNGScale is pixels per QR module: large enough for a phone camera,
	// small enough for a phone screen (about 330 px).
	qrPNGScale = 8
	// exampleNumber is the well-formed number the phone errors show.
	exampleNumber = "+33612345678"

	// phoneCodesPerMinute and phoneCodeBurst bound the linking codes asked
	// across the server: each one makes WhatsApp notify a phone that may
	// belong to a stranger, and a real user needs one.
	phoneCodesPerMinute = 5
	phoneCodeBurst      = 5
	// phoneCodeCooldown spaces the codes one number gets: a pairing
	// connection shows codes for about 160 s, so a number has at most one
	// live code at a time.
	phoneCodeCooldown = 3 * time.Minute
	// maxPhoneCooldowns bounds the cooldown map; the global bucket admits
	// about 20 numbers per cooldown (burst plus refill), far below it.
	maxPhoneCooldowns = 10000
	// phoneKeyBytes is the HMAC-SHA256 key size of phoneSecret.
	phoneKeyBytes = 32
	// secondsPerMinute splits the cooldown wait between seconds and minutes.
	secondsPerMinute = 60

	// PhoneRefusedRate is the reason of a linking-code request refused by a
	// rate limit; the three reasons go to Deps.PhoneCodeRefused for the metric.
	PhoneRefusedRate = "rate"
	// PhoneRefusedCooldown is the reason when a code was sent to this number a few minutes ago.
	PhoneRefusedCooldown = "cooldown"
	// PhoneRefusedFull is the reason when the cooldown table is full.
	PhoneRefusedFull = "full"

	msgPhoneNotReady  = "The connection is not ready yet. Wait a few seconds, then try again."
	msgPhoneSlotSpent = "No more codes for this page. Scan the QR code, or start again from your assistant."
	// msgPhoneCooldownFormat takes the wait from cooldownWait. It says
	// "requested", not "sent": the cooldown also holds after a request that
	// got no code.
	msgPhoneCooldownFormat = "A code was already requested for this number. Use it, scan the QR code, or ask again in %s."
	msgPhoneRate           = "Too many codes were asked for in the last minute. Try again in a minute, or scan the QR code."
)

// phonePattern is an E.164 number once spaces and dashes are removed: a
// plus, then 7 to 15 digits, the first not zero.
var phonePattern = regexp.MustCompile(`^\+[1-9][0-9]{6,14}$`)

// EventKind is the kind of a PairEvent.
type EventKind int

// Pairing events.
const (
	// EventCode carries a new QR code.
	EventCode EventKind = iota + 1
	// EventSuccess: WhatsApp linked the device; DeviceJID now answers.
	EventSuccess
	// EventFailed: the pairing ended without a link (codes ran out, refused).
	EventFailed
)

// PairEvent is one step of a pairing connection.
type PairEvent struct {
	Kind EventKind
	// Code is the QR payload of an EventCode: a secret, never logged.
	Code string
	// Reason classes an EventFailed with a fixed word, safe to log.
	Reason string
}

// PairingClient is one pairing connection to WhatsApp, for one new device.
type PairingClient interface {
	// Start connects and returns the stream of pairing events; the stream
	// closes after EventSuccess or EventFailed. Canceling ctx before success
	// ends the pairing; after success the connection outlives ctx.
	Start(ctx context.Context) (<-chan PairEvent, error)
	// PairPhone asks WhatsApp for a linking code for an E.164 number.
	PairPhone(ctx context.Context, phone string) (code string, err error)
	// DeviceJID is the paired device, once EventSuccess arrived.
	DeviceJID() (types.JID, bool)
	// Adopt hands the connected device over to the session manager as
	// userID's session. prevDevice is the device the user had before, "" for
	// none: it is logged out of the account when no live session held it. The
	// result says whether that logout found the device already removed on the
	// phone.
	Adopt(ctx context.Context, userID, prevDevice string) (wa.AdoptResult, error)
	Logout(ctx context.Context) error
	Disconnect()
}

// serveLink accepts the warning and starts a pairing connection.
func (u *Upstream) serveLink(w http.ResponseWriter, r *http.Request) {
	if !u.readForm(w, r, maxFormBytes) {
		return
	}

	s, pg := u.lookup(r, r.PostForm.Get(fieldID), r.PostForm.Get(fieldCSRF), true)
	if pg != nil {
		u.renderInfo(w, r, pg.status, pg)
		return
	}

	if r.PostForm.Get(fieldAccept) != valueYes {
		u.renderWarning(w, r, http.StatusBadRequest, s, warningNotes{AcceptError: true})
		return
	}

	refused := u.reserve(s, clientIP(r, u.proxyHeader))
	switch refused {
	case reserveRunning:
		u.redirectPair(w, r, s)
		return
	case reserveCap:
		u.log.WarnContext(r.Context(), "waauth: pairing refused", slog.String("reason", "cap"))
		w.Header().Set("Retry-After", retryAfterSeconds(capRetryAfter))
		u.renderInfo(w, r, http.StatusTooManyRequests, withRetry(pageBusy, s.retryURL))

		return
	case reserveStarts:
		u.renderInfo(w, r, http.StatusTooManyRequests, withRetry(pageTooManyStarts, s.retryURL))
		return
	case reserveOK:
	}

	if err := u.startPairing(r.Context(), s); err != nil {
		u.log.WarnContext(r.Context(), "waauth: pairing did not start", slog.String("error_type", logerr.Type(err)))
		u.renderInfo(w, r, http.StatusBadGateway, withRetry(pageStartFailed, s.retryURL))

		return
	}

	u.redirectPair(w, r, s)
}

// reserveResult is what reserve decided.
type reserveResult int

const (
	reserveOK reserveResult = iota
	// reserveRunning: a pairing already runs for the step.
	reserveRunning
	// reserveCap: too many pairings in progress, globally or from ip.
	reserveCap
	// reserveStarts: the step opened its maximum of connections.
	reserveStarts
)

// reserve counts a new pairing for s from ip, within the caps.
func (u *Upstream) reserve(s *slot, ip string) reserveResult {
	u.mu.Lock()
	defer u.mu.Unlock()

	if s.state.holdsSocket() || s.state == stateDone {
		return reserveRunning
	}

	if s.starts >= maxPairingStartsPerSlot {
		return reserveStarts
	}

	live, fromIP := 0, 0

	for _, o := range u.slots {
		if !o.state.holdsSocket() {
			continue
		}

		live++

		if o.ip == ip {
			fromIP++
		}
	}

	if live >= maxConcurrentPairings || fromIP >= maxPairingsPerIP {
		return reserveCap
	}

	s.starts++
	s.state = stateStarting
	s.ip = ip
	s.qr, s.qrPNG, s.phoneCode = "", nil, ""

	return reserveOK
}

// startPairing opens the pairing connection of s, already reserved.
func (u *Upstream) startPairing(ctx context.Context, s *slot) error {
	fail := func(err error) error {
		u.mu.Lock()
		if s.state == stateStarting {
			s.state = stateFailed
		}
		u.mu.Unlock()

		return err
	}

	c, err := u.newClient()
	if err != nil {
		return fail(fmt.Errorf("waauth: new pairing client: %w", err))
	}

	// The QR stream lives as long as the step, not the request.
	pctx, cancel := context.WithCancel(context.WithoutCancel(ctx))

	events, err := c.Start(pctx)
	if err != nil {
		cancel()
		c.Disconnect()

		return fail(fmt.Errorf("waauth: start pairing: %w", err))
	}

	u.mu.Lock()
	if s.state != stateStarting {
		// The step closed while connecting.
		u.mu.Unlock()
		cancel()
		c.Disconnect()

		return errors.New("waauth: step closed while connecting")
	}

	s.client, s.cancel, s.state = c, cancel, statePairing
	u.mu.Unlock()

	go u.watch(s, c, events)

	return nil
}

// watch applies c's pairing events to s until the stream closes.
func (u *Upstream) watch(s *slot, c PairingClient, events <-chan PairEvent) {
	outcome := false

	for ev := range events {
		switch ev.Kind {
		case EventCode:
			u.mu.Lock()
			if s.client == c && s.state == statePairing {
				s.qr, s.qrPNG = ev.Code, nil
			}
			u.mu.Unlock()
		case EventSuccess:
			outcome = true

			u.paired(s, c)
		case EventFailed:
			outcome = true

			u.log.Info("waauth: pairing ended without a link", slog.String("reason", ev.Reason))
			u.failed(s, c)
		}
	}

	if !outcome {
		u.failed(s, c)
	}
}

// paired records the device c linked.
func (u *Upstream) paired(s *slot, c PairingClient) {
	jid, ok := c.DeviceJID()

	u.mu.Lock()
	defer u.mu.Unlock()

	if s.client != c || s.state != statePairing {
		return
	}

	if !ok {
		s.state = stateFailed

		u.log.Error("waauth: pairing succeeded without a device id")

		return
	}

	s.state, s.jid = statePaired, jid
	s.qr, s.qrPNG, s.phoneCode = "", nil, ""
}

// failed ends c's pairing without a link; the step may start again.
func (u *Upstream) failed(s *slot, c PairingClient) {
	u.mu.Lock()

	if s.client != c || s.state != statePairing {
		u.mu.Unlock()
		return
	}

	s.state, s.client = stateFailed, nil
	s.qr, s.qrPNG, s.phoneCode = "", nil, ""

	if s.cancel != nil {
		s.cancel()
	}

	u.mu.Unlock()

	c.Disconnect()
}

func (u *Upstream) redirectPair(w http.ResponseWriter, r *http.Request, s *slot) {
	http.Redirect(w, r, pathPair+"?"+url.Values{fieldID: {s.id}}.Encode(), http.StatusSeeOther)
}

// servePair shows the step's pairing page; once WhatsApp linked the device it
// shows the permission page, whose answer hands the sign-in back to the
// authorization server.
func (u *Upstream) servePair(w http.ResponseWriter, r *http.Request) {
	s, pg := u.lookup(r, r.URL.Query().Get(fieldID), "", false)
	if pg != nil {
		u.renderInfo(w, r, pg.status, pg)
		return
	}

	if r.URL.Query().Has(paramPoll) {
		u.servePairPoll(w, r, s)
		return
	}

	u.mu.Lock()
	state := s.state

	if state == statePaired {
		// The claim waits for the user's choice on the permission page.
		s.state, state = stateChoosing, stateChoosing
	}

	u.mu.Unlock()

	switch state {
	case stateWarning:
		u.renderWarning(w, r, http.StatusOK, s, warningNotes{})
	case statePaired, stateChoosing:
		u.renderPermission(w, r, http.StatusOK, s, permissionNotes{})
	case stateDone:
		u.renderInfo(w, r, http.StatusOK, pageDone)
	case stateStarting, statePairing, stateFailed, stateNone:
		u.renderPair(w, r, http.StatusOK, s, "")
	}
}

// servePairPoll answers pairScript: the pairing page while a code is shown or
// pending, else 204 so the script reloads the page, whose navigation takes the
// next step. It never claims a finished pairing.
func (u *Upstream) servePairPoll(w http.ResponseWriter, r *http.Request, s *slot) {
	u.mu.Lock()
	state := s.state
	u.mu.Unlock()

	switch state {
	case stateStarting, statePairing, stateFailed, stateNone:
		u.renderPair(w, r, http.StatusOK, s, "")
	case stateWarning, statePaired, stateChoosing, stateDone:
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(http.StatusNoContent)
	}
}

// resume ends the sign-in with the paired device of s. A device the sign-in
// could not claim is logged out at once.
func (u *Upstream) resume(w http.ResponseWriter, r *http.Request, s *slot, pages Pages) {
	if pages == nil {
		u.log.ErrorContext(r.Context(), "waauth: no pages wired")
		u.closeSlot(r.Context(), s)
		u.renderInfo(w, r, http.StatusInternalServerError, pageInternal)

		return
	}

	claimed := false

	pages.Resume(w, r, s.id, func(ctx context.Context, _ []byte) (string, error) {
		userID, err := u.claim(ctx, s)
		claimed = err == nil

		return userID, err
	})

	if !claimed {
		u.closeSlot(r.Context(), s)
	}
}

// claim stores the user of the paired account and hands the device to the
// session manager. The user is keyed by the account JID WhatsApp proved. It
// takes the client out of the slot first: from then on the expiry sweep and
// closeSlot leave it alone, and claim alone logs it out if it fails.
func (u *Upstream) claim(ctx context.Context, s *slot) (string, error) {
	u.mu.Lock()
	c, jid, clientID, scopes := s.client, s.jid, s.clientID, s.scopes
	s.client = nil
	u.mu.Unlock()

	if c == nil {
		return "", errNotPaired
	}

	userID, err := u.claimDevice(ctx, c, jid, clientID, scopes)
	if err != nil {
		// No stray device: the account keeps the device it had.
		endClient(ctx, c, true, u.log)
		return "", err
	}

	return userID, nil
}

// claimDevice runs the claim of device jid by c under the account's lock:
// two pairings of one account never interleave, so the stored device, the
// adopted session and the deleted device always agree.
func (u *Upstream) claimDevice(ctx context.Context, c PairingClient, jid types.JID, clientID string, scopes []string) (string, error) {
	if u.users == nil {
		return "", errNotPaired
	}

	account, device := jid.ToNonAD().String(), jid.String()

	unlock := u.lockAccount(account)
	defer unlock()

	user, err := u.users.UpsertUser(ctx, account)
	if err != nil {
		return "", fmt.Errorf("waauth: store user: %w", err)
	}

	// The chosen scopes replace this client's earlier ones for good only once
	// the claim succeeds: a failed claim puts them back. Other clients of the
	// account keep their own choice.
	prevScopes, err := u.users.Scopes(ctx, user.ID, clientID)
	if err != nil {
		return "", fmt.Errorf("waauth: read scopes: %w", err)
	}

	if err := u.users.SetScopes(ctx, user.ID, clientID, scopes); err != nil {
		return "", fmt.Errorf("waauth: store scopes: %w", err)
	}

	restoreScopes := func() {
		// A client with no earlier choice had no row: a failed claim leaves none.
		var rerr error
		if len(prevScopes) == 0 {
			rerr = u.users.DeleteClientScopes(ctx, user.ID, clientID)
		} else {
			rerr = u.users.SetScopes(ctx, user.ID, clientID, prevScopes)
		}

		if rerr != nil {
			u.log.ErrorContext(ctx, "waauth: restore previous scopes failed",
				slog.String("user_id", user.ID), slog.String("error_type", logerr.Type(rerr)))
		}
	}

	prev, err := u.users.SetDevice(ctx, user.ID, device)
	if err != nil {
		restoreScopes()

		return "", fmt.Errorf("waauth: store device: %w", err)
	}

	// Point the user back at the device it had, unless another path stored a
	// newer device meanwhile.
	restoreDevice := func() {
		if _, rerr := u.users.CompareAndSetDevice(ctx, user.ID, device, prev); rerr != nil {
			u.log.ErrorContext(ctx, "waauth: restore previous device failed",
				slog.String("user_id", user.ID), slog.String("error_type", logerr.Type(rerr)))
		}
	}

	adopted, err := c.Adopt(ctx, user.ID, prev)
	if err != nil {
		restoreScopes()
		restoreDevice()

		return "", fmt.Errorf("waauth: adopt: %w", err)
	}

	// The phone removed the previous device while the server held no session
	// of it: a session death the server missed. The other clients of the
	// account reached the old device; nobody told the owner they would reach
	// the new one. The previous device's rows stay until this succeeds, so a
	// failed pairing met again finds the same signal.
	if err := u.endOthersIfRemoved(ctx, user.ID, clientID, adopted); err != nil {
		restoreScopes()
		restoreDevice()

		return "", err
	}

	u.dropReplacedDevice(ctx, user.ID, prev, device)

	u.log.InfoContext(ctx, "waauth: whatsapp paired", slog.String("user_id", user.ID))

	return user.ID, nil
}

// dropReplacedDevice deletes the local rows of the device prev that device
// replaced; Adopt logged it out of the account, live or idle, as far as
// WhatsApp answered in time.
func (u *Upstream) dropReplacedDevice(ctx context.Context, userID, prev, device string) {
	if prev == "" || prev == device {
		return
	}

	if err := u.users.DeleteDevice(ctx, prev); err != nil {
		u.log.WarnContext(ctx, "waauth: delete of the replaced device failed, left to the orphan sweep",
			slog.String("user_id", userID), slog.String("error_type", logerr.Type(err)))
	}
}

// endOthersIfRemoved ends the other clients of userID when adopted says the
// phone had removed the previous device, and does nothing otherwise. Only a
// failure that leaves a client with its scopes is returned: tokens left behind
// by a failed revoke do not fail a pairing that has succeeded, since the
// registry refuses a client with no scope row.
func (u *Upstream) endOthersIfRemoved(ctx context.Context, userID, clientID string, adopted wa.AdoptResult) error {
	if !adopted.PreviousDeviceRemoved {
		return nil
	}

	if err := u.endOtherClients(ctx, userID, clientID); err != nil && !errors.Is(err, store.ErrTokensNotRevoked) {
		return fmt.Errorf("waauth: end other clients: %w", err)
	}

	return nil
}

// endOtherClients ends every MCP client of userID but clientID, up to
// endAttempts times, within endTimeout and detached from the request: the
// owner closing the page must not leave a half-ended account. It tells the
// metric hook and logs a fixed line (internal user id, count), never an id of
// a client. The error wraps store.ErrTokensNotRevoked when only a token revoke
// failed: the clients have no scope row then, so every scoped tool refuses
// them.
func (u *Upstream) endOtherClients(ctx context.Context, userID, clientID string) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), endTimeout)
	defer cancel()

	var (
		n    int
		err  error
		wait = u.endRetryWait
	)

	for attempt := 1; attempt <= endAttempts; attempt++ {
		if n, err = u.users.EndOtherClients(ctx, userID, clientID); err == nil {
			break
		}

		if attempt == endAttempts {
			break
		}

		select {
		case <-time.After(wait):
		case <-ctx.Done():
		}

		wait *= 2
	}

	if u.onOthersEnded != nil {
		u.onOthersEnded(n, err)
	}

	if err != nil {
		u.log.ErrorContext(ctx, "waauth: ending the other clients failed",
			slog.String("user_id", userID), slog.Int("clients", n), slog.String("error_type", logerr.Type(err)))

		return err
	}

	u.log.InfoContext(ctx, "waauth: other clients ended, the previous device was removed on the phone",
		slog.String("user_id", userID), slog.Int("clients", n))

	return nil
}

// lockAccount takes the claim lock of account and returns its release; the
// map entry goes once no claim holds or waits for it. The account JID stays
// in memory only.
func (u *Upstream) lockAccount(account string) (unlock func()) {
	u.mu.Lock()

	l := u.claimLocks[account]
	if l == nil {
		l = &claimLock{}
		u.claimLocks[account] = l
	}

	l.refs++
	u.mu.Unlock()

	l.mu.Lock()

	return func() {
		l.mu.Unlock()

		u.mu.Lock()
		defer u.mu.Unlock()

		l.refs--
		if l.refs == 0 {
			delete(u.claimLocks, account)
		}
	}
}

// servePhone asks WhatsApp for a linking code for the number typed.
func (u *Upstream) servePhone(w http.ResponseWriter, r *http.Request) {
	if !u.readForm(w, r, maxFormBytes) {
		return
	}

	s, pg := u.lookup(r, r.PostForm.Get(fieldID), r.PostForm.Get(fieldCSRF), true)
	if pg != nil {
		u.renderInfo(w, r, pg.status, pg)
		return
	}

	phone, ok := normalizePhone(r.PostForm.Get(fieldPhone))
	if !ok {
		u.renderPair(w, r, http.StatusBadRequest, s, "Enter the number in international format, for example "+exampleNumber+".")
		return
	}

	u.mu.Lock()
	c := s.client
	// Same number, code still held by the slot: show it again. No request to
	// WhatsApp, so no quota or cooldown is spent.
	if s.state == statePairing && s.phoneCode != "" && s.phoneCodeKey == u.phoneKey(phone) {
		u.mu.Unlock()
		u.redirectPair(w, r, s)

		return
	}

	status, msg, reason := u.phoneGateLocked(s, phone)
	u.mu.Unlock()

	if status != 0 {
		if reason != "" {
			u.log.WarnContext(r.Context(), "waauth: linking code refused before WhatsApp", slog.String("reason", reason))

			if u.phoneRefused != nil {
				u.phoneRefused(reason)
			}
		}

		u.renderPair(w, r, status, s, msg)

		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), phoneCodeTimeout)
	defer cancel()

	code, err := c.PairPhone(ctx, phone)
	if err != nil {
		// Only the type: the error can quote the number.
		u.log.WarnContext(r.Context(), "waauth: linking code refused", slog.String("error_type", logerr.Type(err)))
		u.renderPair(w, r, http.StatusBadGateway, s, "WhatsApp did not return a code. Check the number, or scan the QR code.")

		return
	}

	u.mu.Lock()
	if s.client == c {
		s.phoneCode = code
		s.phoneCodeKey = u.phoneKey(phone)
	}
	u.mu.Unlock()

	u.redirectPair(w, r, s)
}

// phoneGateLocked decides whether s may ask a linking code for phone, and
// counts it when it may (status 0). A refusal carries its status, the page
// message and, for the global limits, a fixed reason for the metric. Caller
// holds u.mu.
func (u *Upstream) phoneGateLocked(s *slot, phone string) (status int, msg, reason string) {
	now := u.now()
	key := u.phoneKey(phone)

	switch {
	case s.state != statePairing || s.qr == "":
		return http.StatusConflict, msgPhoneNotReady, ""
	case s.phoneCodes >= maxPhoneCodesPerSlot:
		return http.StatusTooManyRequests, msgPhoneSlotSpent, ""
	case u.cooledLocked(key, now):
		return http.StatusTooManyRequests, fmt.Sprintf(msgPhoneCooldownFormat, cooldownWait(u.phoneCooldowns[key].Sub(now))), PhoneRefusedCooldown
	case !u.phoneCodes.AllowN(now, 1):
		return http.StatusTooManyRequests, msgPhoneRate, PhoneRefusedRate
	case !u.recordCooldownLocked(key, now):
		return http.StatusTooManyRequests, msgPhoneRate, PhoneRefusedFull
	}

	s.phoneCodes++

	return 0, "", ""
}

// phoneKey names number in phoneCooldowns: an HMAC under the per-process
// secret, so the map never holds the number and the key means nothing
// after a restart.
func (u *Upstream) phoneKey(number string) [sha256.Size]byte {
	m := hmac.New(sha256.New, u.phoneSecret)
	m.Write([]byte(number)) // a hash.Hash never returns an error

	var k [sha256.Size]byte
	copy(k[:], m.Sum(nil))

	return k
}

// cooledLocked reports whether key is in its cooldown at now. Caller holds u.mu.
func (u *Upstream) cooledLocked(key [sha256.Size]byte, now time.Time) bool {
	until, ok := u.phoneCooldowns[key]
	return ok && now.Before(until)
}

// cooldownWait words the time left in a cooldown: whole seconds up to a
// minute, whole minutes rounded up above, so the page never promises a
// shorter wait than the real one.
func cooldownWait(left time.Duration) string {
	secs := int(math.Ceil(left.Seconds()))
	if secs > secondsPerMinute {
		return plural((secs+secondsPerMinute-1)/secondsPerMinute, "minute")
	}

	return plural(max(secs, 1), "second")
}

// recordCooldownLocked starts key's cooldown at now; false when the map is
// full of live cooldowns. Caller holds u.mu.
func (u *Upstream) recordCooldownLocked(key [sha256.Size]byte, now time.Time) bool {
	if _, ok := u.phoneCooldowns[key]; !ok && len(u.phoneCooldowns) >= maxPhoneCooldowns {
		return false
	}

	u.phoneCooldowns[key] = now.Add(phoneCodeCooldown)

	return true
}

// takePhoneCooldown starts number's cooldown unless it is in one or the map
// is full.
func (u *Upstream) takePhoneCooldown(number string, now time.Time) bool {
	u.mu.Lock()
	defer u.mu.Unlock()

	key := u.phoneKey(number)

	return !u.cooledLocked(key, now) && u.recordCooldownLocked(key, now)
}

// normalizePhone removes spaces and dashes from raw and checks the result is
// an E.164 number. The number is personal data: never log it.
func normalizePhone(raw string) (string, bool) {
	if len(raw) > maxPhoneInputBytes {
		return "", false
	}

	p := strings.NewReplacer(" ", "", "-", "").Replace(strings.TrimSpace(raw))

	return p, phonePattern.MatchString(p)
}

// qrPNG renders the current QR code of s as a PNG, once per code. Caller
// holds u.mu.
func (u *Upstream) qrPNGLocked(s *slot) []byte {
	if s.qr == "" {
		return nil
	}

	if s.qrPNG == nil {
		c, err := qr.Encode(s.qr, qr.L)
		if err != nil {
			u.log.Error("waauth: render QR code", slog.String("error_type", logerr.Type(err)))
			return nil
		}

		c.Scale = qrPNGScale
		s.qrPNG = c.PNG()
	}

	return s.qrPNG
}
