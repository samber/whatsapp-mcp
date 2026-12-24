package waauth

import (
	"log/slog"
	"net/http"
)

const (
	msgScopeInvalid = "Choose Read only or Read and write."
	msgWriteBlocked = "Read and write is not available for your account yet. Choose Read only, or join the waitlist below."
)

// canWriteAccount reports whether the account of s may choose "Read and
// write". The account JID is the one WhatsApp proved at pairing.
func (u *Upstream) canWriteAccount(s *slot) bool {
	if u.canWrite == nil {
		return true
	}

	u.mu.Lock()
	jid := s.jid
	u.mu.Unlock()

	return u.canWrite(jid.ToNonAD().String())
}

// renderPermission shows the page where the user chooses what the assistant
// may do. It holds the waitlist form of an account that cannot write.
func (u *Upstream) renderPermission(w http.ResponseWriter, r *http.Request, status int, s *slot, notes permissionNotes) {
	u.mu.Lock()
	p := u.pages
	u.mu.Unlock()

	if p == nil {
		u.log.ErrorContext(r.Context(), "waauth: no pages wired")
		http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)

		return
	}

	p.RenderPageWithScript(w, r, status, tmplPermission, permissionView{
		ID: s.id, CSRF: s.csrf, CanWrite: u.canWriteAccount(s), permissionNotes: notes,
	}, permissionScript)
}

// servePermission saves the user's choice and hands the sign-in back to the
// authorization server. The choice is claimed once: a second request finds
// stateDone.
func (u *Upstream) servePermission(w http.ResponseWriter, r *http.Request) {
	if !u.readForm(w, r, maxFormBytes) {
		return
	}

	s, pg := u.lookup(r, r.PostForm.Get(fieldID), r.PostForm.Get(fieldCSRF), true)
	if pg != nil {
		u.renderInfo(w, r, pg.status, pg)
		return
	}

	u.mu.Lock()
	state := s.state
	u.mu.Unlock()

	if state == stateDone {
		u.renderInfo(w, r, http.StatusOK, pageDone)
		return
	}

	if state != stateChoosing {
		// No account is paired yet: the form cannot be this step's.
		u.renderInfo(w, r, http.StatusNotFound, pageUnknown)
		return
	}

	var scopes []string

	switch r.PostForm.Get(fieldScope) {
	case valueRead:
		scopes = []string{valueRead}
	case valueWrite:
		if !u.canWriteAccount(s) {
			u.log.InfoContext(r.Context(), "waauth: write choice refused for an account that may not send")
			u.renderPermission(w, r, http.StatusForbidden, s, permissionNotes{ScopeError: msgWriteBlocked})

			return
		}

		scopes = []string{valueRead, valueWrite}
	default:
		u.renderPermission(w, r, http.StatusBadRequest, s, permissionNotes{ScopeError: msgScopeInvalid})
		return
	}

	u.mu.Lock()
	// Claimed once, whatever the number of concurrent submissions.
	if s.state != stateChoosing {
		u.mu.Unlock()
		u.renderInfo(w, r, http.StatusOK, pageDone)

		return
	}

	s.state, s.scopes = stateDone, scopes
	pages := u.pages
	u.mu.Unlock()

	u.log.InfoContext(r.Context(), "waauth: permission chosen", slog.Int("scopes", len(scopes)))
	u.resume(w, r, s, pages)
}
