package mcpauth

import (
	"context"
	"errors"
	"log/slog"
	"mime"
	"net/http"

	"github.com/ory/fosite"
)

const (
	// mediaTypeForm is the only body type the token endpoint accepts (RFC 6749 section 4.1.3).
	mediaTypeForm = "application/x-www-form-urlencoded"
	// maxFormBody bounds a token request; real ones, an 8 KiB assertion
	// included, are under 10 KiB.
	maxFormBody int64 = 64 << 10
	// paramGrantType names the grant in a token request.
	paramGrantType = "grant_type"
	// grantOther is the log label of a grant type this server does not offer,
	// so a caller cannot write arbitrary text into the logs.
	grantOther = "other"
)

var (
	// errNotForm refuses a token or revocation request body that is not form-encoded.
	errNotForm = fosite.ErrInvalidRequest.WithHint("The request body must be application/x-www-form-urlencoded.")
	// errBadForm refuses a token request body that does not parse as a form,
	// or is larger than maxFormBody.
	errBadForm = fosite.ErrInvalidRequest.WithHint("The request body is not a valid form.")
	// errUnverifiableGrant answers a code or refresh token whose MAC does not
	// verify (see unverifiableGrant).
	errUnverifiableGrant = fosite.ErrInvalidGrant.WithHint("The authorization code or refresh token cannot be verified.")
)

// serveToken serves POST /oauth/token. The resource check runs first, before
// fosite: a request naming another resource spends no code and rotates no
// refresh token. Client authentication (authenticateClient) then runs before
// any grant check, so a refused client never learns whether its code or
// refresh token is valid.
func (s *Server) serveToken(w http.ResponseWriter, r *http.Request) {
	// A refresh token reused past its window revokes its whole family: the
	// pair that loses its last live token is reported by refuseToken, before
	// the refusal is written.
	ctx, _ := withEndedGrants(r.Context())
	// fosite sets no-store on its own answers; this covers every path.
	w.Header().Set("Cache-Control", cacheControlNoStore)

	fallback := fosite.NewAccessRequest(new(fosite.DefaultSession))
	if !isForm(r) {
		s.provider.WriteAccessError(ctx, w, fallback, errNotForm)
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, maxFormBody)

	// fosite reads the form this parse fills; parsing is idempotent.
	if err := r.ParseForm(); err != nil {
		s.refuseToken(ctx, w, r, fallback, errBadForm.WithWrap(err))
		return
	}

	if err := s.checkResource(r.PostForm); err != nil {
		s.refuseToken(ctx, w, r, fallback, err)
		return
	}

	ar, err := s.provider.NewAccessRequest(ctx, r, new(fosite.DefaultSession))
	if err != nil {
		var req fosite.AccessRequester = fallback
		if ar != nil {
			req = ar
		}

		s.refuseToken(ctx, w, r, req, err)

		return
	}

	resp, err := s.provider.NewAccessResponse(ctx, ar)
	if err != nil {
		s.refuseToken(ctx, w, r, ar, err)
		return
	}

	// fosite issues the two grants it was composed with only, so the label is
	// one of them.
	grant := grantLabel(r.PostForm.Get(paramGrantType))
	s.log.InfoContext(ctx, "mcpauth: token issued",
		slog.String("grant_type", grant), slog.String("client_id", ar.GetClient().GetID()))
	s.cfg.Metrics.Grant(grant)

	s.provider.WriteAccessResponse(ctx, w, ar, resp)
}

// refuseToken logs and answers a refused token request.
func (s *Server) refuseToken(ctx context.Context, w http.ResponseWriter, r *http.Request, ar fosite.AccessRequester, err error) {
	err = unverifiableGrant(r.PostForm.Get(paramGrantType), err)

	s.st.fireEnded(ctx, endedGrantsOf(ctx))
	s.logTokenError(ctx, r, ar, err)
	s.provider.WriteAccessError(ctx, w, ar, err)
}

// unverifiableGrant turns fosite's refusal of a code or refresh token whose
// MAC does not verify, under any listed secret, from invalid_request into
// invalid_grant (RFC 6749 section 5.2). The MCP TypeScript SDK starts a new
// sign-in on invalid_grant but throws invalid_request to the app, which
// would leave the user stuck until they reconnect by hand. fosite reports
// such a token as ErrTokenSignatureMismatch or ErrInvalidTokenFormat wrapped
// in invalid_request; every other error, other invalid_request causes
// included, is returned as is.
func unverifiableGrant(grant string, err error) error {
	if grant != GrantAuthorizationCode && grant != GrantRefreshToken {
		return err
	}

	if fosite.ErrorToRFC6749Error(err).ErrorField != fosite.ErrInvalidRequest.ErrorField {
		return err
	}

	if !errors.Is(err, fosite.ErrTokenSignatureMismatch) && !errors.Is(err, fosite.ErrInvalidTokenFormat) {
		return err
	}

	return errUnverifiableGrant.WithWrap(err)
}

// logTokenError logs a refused token request by its error class only: the
// body carries codes, verifiers, refresh tokens and assertions, and fosite's
// hints can quote it, so the hint goes to debug. A refresh token sent again
// past its grace window, or after its family was revoked or moved on, gets
// its own warning: fosite has just revoked the whole grant, so the user must
// sign in again, and a reuse can be a stolen token. A refresh whose token
// could not be claimed (another use claimed it, or its window closed after
// it was read) is noted as such: nothing was revoked. A client whose
// document is unusable was logged by authenticateClient already.
func (s *Server) logTokenError(ctx context.Context, r *http.Request, ar fosite.AccessRequester, err error) {
	if errors.Is(err, errHeldDocumentUnusable) {
		return
	}

	grant := grantLabel(r.PostForm.Get(paramGrantType))

	if grant == GrantRefreshToken {
		switch {
		case errors.Is(err, fosite.ErrInactiveToken):
			s.log.WarnContext(ctx, "mcpauth: refresh token reused past its grace window or after revocation, token family revoked",
				slog.String("client_id", requesterClientID(ar)))

			return
		case errors.Is(err, fosite.ErrSerializationFailure):
			s.log.InfoContext(ctx, "mcpauth: concurrent refresh with one token refused",
				slog.String("client_id", requesterClientID(ar)))

			return
		}
	}

	rfc := fosite.ErrorToRFC6749Error(err)

	level := slog.LevelInfo
	if rfc.CodeField >= http.StatusInternalServerError {
		level = slog.LevelError
	}

	s.log.Log(ctx, level, "mcpauth: token request refused",
		slog.String("grant_type", grant), slog.String("error", rfc.ErrorField))
	s.log.DebugContext(ctx, "mcpauth: token request refused detail", slog.String("hint", rfc.HintField))
}

// requesterClientID is the id of the authenticated client of ar, empty when
// client authentication did not pass.
func requesterClientID(ar fosite.AccessRequester) string {
	if ar == nil || ar.GetClient() == nil {
		return ""
	}

	return ar.GetClient().GetID()
}

// grantLabel bounds a grant type for logs to the grants this server offers.
func grantLabel(grant string) string {
	if grant == GrantAuthorizationCode || grant == GrantRefreshToken {
		return grant
	}

	return grantOther
}

func isForm(r *http.Request) bool {
	mt, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))

	return err == nil && mt == mediaTypeForm
}

// serveRevoke serves POST /oauth/revoke (RFC 7009). The client authenticates
// through authenticateClient, as at the token endpoint, before any token is
// looked up. Revoking either token of a grant revokes the access and the
// refresh tokens of the grant; a token of another client is left alone.
func (s *Server) serveRevoke(w http.ResponseWriter, r *http.Request) {
	// The pair whose tokens the revocation deactivates is reported before the
	// answer is written.
	ctx, ended := withEndedGrants(r.Context())

	w.Header().Set("Cache-Control", cacheControlNoStore)

	if !isForm(r) {
		s.writeRevocation(ctx, w, errNotForm)
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, maxFormBody)

	err := s.provider.NewRevocationRequest(ctx, r)
	if err != nil {
		s.logRevocationError(ctx, err)
	} else {
		s.log.InfoContext(ctx, "mcpauth: revocation request served")
	}

	s.st.fireEnded(ctx, ended)
	s.writeRevocation(ctx, w, err)
}

// writeRevocation answers a revocation request. fosite's own writer answers
// 200 to any failure but invalid_request and invalid_client, a failed store
// included, and drops the hints; this one answers every failure of the
// server as such (503 for temporarily_unavailable, RFC 7009 section 2.2.1)
// with the RFC 6749 error body. Any other refusal, such as a token issued to
// another client, gets the 200 an unknown token gets: the client learns
// nothing about tokens that are not its own.
func (s *Server) writeRevocation(ctx context.Context, w http.ResponseWriter, err error) {
	if err == nil || !isRevocationFailure(err) {
		w.WriteHeader(http.StatusOK)
		return
	}

	s.provider.WriteAccessError(ctx, w, fosite.NewAccessRequest(new(fosite.DefaultSession)), err)
}

// isRevocationFailure reports whether err is answered as an error: a
// malformed request, a refused client, or a failure of the server.
func isRevocationFailure(err error) bool {
	if fosite.ErrorToRFC6749Error(err).CodeField >= http.StatusInternalServerError {
		return true
	}

	return errors.Is(err, fosite.ErrInvalidRequest) || errors.Is(err, fosite.ErrInvalidClient)
}

// logRevocationError logs a refused revocation by its error class; the hint
// goes to debug, as for a token request. A client whose document is unusable
// was logged by authenticateClient already.
func (s *Server) logRevocationError(ctx context.Context, err error) {
	if errors.Is(err, errHeldDocumentUnusable) {
		return
	}

	rfc := fosite.ErrorToRFC6749Error(err)

	level := slog.LevelInfo
	if rfc.CodeField >= http.StatusInternalServerError {
		level = slog.LevelError
	}

	s.log.Log(ctx, level, "mcpauth: revocation request refused", slog.String("error", rfc.ErrorField))
	s.log.DebugContext(ctx, "mcpauth: revocation request refused detail", slog.String("hint", rfc.HintField))
}

// tokenClientError marks a stored token whose client does not resolve now:
// its client document is refused, or cannot be fetched and no usable copy is
// cached. The token is kept and works again once the client resolves.
type tokenClientError struct {
	clientID string
	err      error
}

func (e *tokenClientError) Error() string { return e.err.Error() }

func (e *tokenClientError) Unwrap() error { return e.err }

// tokenClient resolves the client a stored token names through the
// ClientResolver, as every other client lookup does, so a CIMD client whose
// document is refused fails each use of its tokens until the document is
// valid again. A client that is gone, or whose id no longer passes the
// client_id rules, reads as fosite.ErrNotFound: its tokens are unknown. A
// failure of the client store stays a clientStoreError, which fosite answers
// as a server error; any other failure is a tokenClientError.
func (f *fositeStore) tokenClient(ctx context.Context, id string) (fosite.Client, error) {
	resolved, err := f.clients.GetClient(ctx, id)

	switch {
	case err == nil:
		return f.wrap(resolved)
	case isClientStoreFailure(err):
		f.noteOpenTxRefusal(ctx, err)

		return nil, err
	case errors.Is(err, fosite.ErrNotFound), errors.Is(err, errInvalidClientID):
		return nil, fosite.ErrNotFound
	default:
		return nil, &tokenClientError{clientID: id, err: err}
	}
}

// GetAuthorizeCodeSession implements oauth2.AuthorizeCodeStorage with the
// code's client resolved by tokenClient.
func (f *fositeStore) GetAuthorizeCodeSession(ctx context.Context, signature string, session fosite.Session) (fosite.Requester, error) {
	return f.getCode(ctx, signature, session, f.tokenClient)
}

// GetPKCERequestSession implements pkce.PKCERequestStorage with the client
// resolved by tokenClient.
func (f *fositeStore) GetPKCERequestSession(ctx context.Context, signature string, session fosite.Session) (fosite.Requester, error) {
	return f.getPKCE(ctx, signature, session, f.tokenClient)
}

// GetAccessTokenSession implements oauth2.AccessTokenStorage with the
// token's client resolved by tokenClient.
func (f *fositeStore) GetAccessTokenSession(ctx context.Context, signature string, session fosite.Session) (fosite.Requester, error) {
	return f.getActive(ctx, kindAccess, signature, session, f.tokenClient)
}

// GetRefreshTokenSession implements oauth2.RefreshTokenStorage with the
// token's client resolved by tokenClient.
func (f *fositeStore) GetRefreshTokenSession(ctx context.Context, signature string, session fosite.Session) (fosite.Requester, error) {
	return f.getRefresh(ctx, signature, session, f.tokenClient)
}

// RotateRefreshToken implements oauth2.RefreshTokenStorage. A refresh token
// presented again inside its grace window is noted at info, so retries that
// would otherwise have signed users out stay visible. The note comes before
// fosite commits the rotation, so it does not mean the new pair was issued.
func (f *fositeStore) RotateRefreshToken(ctx context.Context, requestID, signature string) error {
	graced, err := f.rotateRefreshToken(ctx, requestID, signature)
	if err != nil {
		return err
	}

	if graced {
		f.log.InfoContext(ctx, "mcpauth: refresh token presented again inside its grace window")
	}

	return nil
}
