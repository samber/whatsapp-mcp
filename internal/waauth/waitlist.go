package waauth

import (
	"errors"
	"log/slog"
	"net/http"
	"net/mail"
	"strings"

	"github.com/samber/whatsapp-mcp/internal/logerr"
	"github.com/samber/whatsapp-mcp/internal/store"
)

const (
	// maxWaitlistBodyBytes bounds the waitlist form: one email fits many
	// times over.
	maxWaitlistBodyBytes = 4 << 10
	// waitlistPerMinute is the global bucket of waitlist submissions: an
	// unauthenticated write to SQLite.
	waitlistPerMinute = 10
	// maxWaitlistPerSlot bounds the submissions of one pairing page.
	maxWaitlistPerSlot = 3
	// maxEmailBytes is the longest email address SMTP can deliver (RFC 5321
	// path limit less its angle brackets).
	maxEmailBytes = 254
	// asciiMax is the last ASCII byte: domains must be ASCII (punycode).
	asciiMax = 0x7f

	msgEmailInvalid = "Enter a valid email address, for example name@example.com."
	msgConsent      = "Tick the box to agree to be contacted."
	msgTooMany      = "Too many attempts. Try again in a minute."
	msgFull         = "The waitlist is full for now."
)

// serveWaitlist stores the email of the waitlist form on the permission page. The email
// is personal data: it is never logged, never echoed, never sent anywhere.
func (u *Upstream) serveWaitlist(w http.ResponseWriter, r *http.Request) {
	if !u.readForm(w, r, maxWaitlistBodyBytes) {
		return
	}

	s, pg := u.lookup(r, r.PostForm.Get(fieldID), r.PostForm.Get(fieldCSRF), true)
	if pg != nil {
		u.renderInfo(w, r, pg.status, pg)
		return
	}

	u.mu.Lock()
	choosing := s.state == stateChoosing
	u.mu.Unlock()

	// The form lives on the permission page of an account that cannot write.
	if !choosing || u.canWriteAccount(s) {
		http.NotFound(w, r)
		return
	}

	u.mu.Lock()
	over := s.waitlisted >= maxWaitlistPerSlot

	if !over {
		s.waitlisted++
	}

	u.mu.Unlock()

	if over {
		u.renderPermission(w, r, http.StatusTooManyRequests, s, permissionNotes{WaitlistError: msgTooMany})
		return
	}

	if r.PostForm.Get(fieldConsent) != valueYes {
		u.renderPermission(w, r, http.StatusBadRequest, s, permissionNotes{WaitlistError: msgConsent})
		return
	}

	email, ok := normalizeEmail(r.PostForm.Get(fieldEmail))
	if !ok {
		u.renderPermission(w, r, http.StatusBadRequest, s, permissionNotes{WaitlistError: msgEmailInvalid})
		return
	}

	if !u.signups.AllowN(u.now(), 1) {
		u.log.WarnContext(r.Context(), "waauth: waitlist submission refused", slog.String("reason", "rate"))
		u.renderPermission(w, r, http.StatusTooManyRequests, s, permissionNotes{WaitlistError: msgTooMany})

		return
	}

	if err := u.waitlist.AddWaitlist(r.Context(), email, u.now()); err != nil {
		if errors.Is(err, store.ErrWaitlistFull) {
			u.log.WarnContext(r.Context(), "waauth: waitlist submission refused", slog.String("reason", "full"))
			u.renderPermission(w, r, http.StatusServiceUnavailable, s, permissionNotes{WaitlistError: msgFull})

			return
		}

		// Only the type: a database error can quote the statement's values.
		u.log.ErrorContext(r.Context(), "waauth: store waitlist email", slog.String("error_type", logerr.Type(err)))
		u.renderInfo(w, r, http.StatusInternalServerError, pageInternal)

		return
	}

	if u.onSignup != nil {
		u.onSignup()
	}

	u.renderPermission(w, r, http.StatusOK, s, permissionNotes{WaitlistDone: true})
}

// normalizeEmail trims and lowercases raw, then accepts it only as a bare
// address: no display name, no comment, at most maxEmailBytes, ASCII domain.
func normalizeEmail(raw string) (string, bool) {
	e := strings.ToLower(strings.TrimSpace(raw))
	if e == "" || len(e) > maxEmailBytes {
		return "", false
	}

	a, err := mail.ParseAddress(e)
	if err != nil || a.Name != "" || a.Address != e {
		return "", false
	}

	at := strings.LastIndexByte(e, '@')
	for i := at + 1; i < len(e); i++ {
		if e[i] > asciiMax {
			return "", false
		}
	}

	return e, true
}
