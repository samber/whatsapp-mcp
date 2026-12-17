package mcpauth

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"

	"github.com/modelcontextprotocol/go-sdk/auth"
	"github.com/ory/fosite"
)

// extraUserID is the auth.TokenInfo.Extra key the verifier stores the user
// id under, so UserID reads only what this package's verifier wrote.
const extraUserID = "mcpauth.user_id"

// extraClientID is the auth.TokenInfo.Extra key the verifier stores the id of
// the client the token was issued to under.
const extraClientID = "mcpauth.client_id"

// Reasons a bearer token is refused, logged at debug.
const (
	refusalInvalid        = "invalid"
	refusalNotAccessToken = "not_access_token"
	refusalAudience       = "audience"
	refusalScope          = "scope"
	refusalNoUser         = "no_user"
	// verifyClassTokenStore names a failure of the token store, safe to log.
	verifyClassTokenStore = "token_store"
)

// errVerifierUnavailable answers a token the server cannot check now. go-sdk
// writes the error text into a 500 body, so it names nothing internal, and a
// 500, unlike a 401, never makes the client drop its tokens.
var errVerifierUnavailable = errors.New("mcpauth: token verification is temporarily unavailable")

// invalidTokenCauses are the fosite errors that say the token itself is bad:
// unknown, revoked or rotated, expired, or malformed.
var invalidTokenCauses = []error{
	fosite.ErrNotFound,
	fosite.ErrInactiveToken,
	fosite.ErrTokenExpired,
	fosite.ErrTokenSignatureMismatch,
	fosite.ErrInvalidTokenFormat,
}

// Verifier returns the bearer token verifier of the protected resource, for
// go-sdk's auth.RequireBearerToken. A token passes when it is a live access
// token of this server, granted Config.Resource as audience and the product
// scope, for a user, and its client resolves; the user id then reaches the
// handler through UserID.
//
// A bad token answers 401 (auth.ErrInvalidToken). A token the server cannot
// check now, because a store fails or the token's client document is refused
// or unreachable, answers 500: the client keeps its tokens, which work again
// once the server or the document recovers.
func (s *Server) Verifier() auth.TokenVerifier {
	return func(ctx context.Context, token string, _ *http.Request) (*auth.TokenInfo, error) {
		use, ar, err := s.provider.IntrospectToken(ctx, token, fosite.AccessToken, new(fosite.DefaultSession))
		if err != nil {
			return nil, s.verifyFailed(ctx, err)
		}

		if reason := s.refusal(use, ar); reason != "" {
			s.log.DebugContext(ctx, "mcpauth: bearer token refused", slog.String("reason", reason))

			return nil, fmt.Errorf("%w: %s", auth.ErrInvalidToken, reason)
		}

		sess := ar.GetSession()
		uid := sess.GetSubject()

		return &auth.TokenInfo{
			Scopes:     ar.GetGrantedScopes(),
			Expiration: sess.GetExpiresAt(fosite.AccessToken),
			UserID:     uid,
			Extra:      map[string]any{extraUserID: uid, extraClientID: requesterClientID(ar)},
		}, nil
	}
}

// refusal names why an introspected token may not reach the resource, empty
// when it may.
func (s *Server) refusal(use fosite.TokenUse, ar fosite.AccessRequester) string {
	switch {
	case use != fosite.AccessToken:
		return refusalNotAccessToken
	case !slices.Contains(ar.GetGrantedAudience(), s.cfg.Resource):
		return refusalAudience
	case !slices.Contains(ar.GetGrantedScopes(), s.cfg.Scope):
		return refusalScope
	case ar.GetSession() == nil || ar.GetSession().GetSubject() == "":
		return refusalNoUser
	}

	return ""
}

// verifyFailed shapes a failed introspection. fosite wraps every storage
// failure in request_unauthorized; only the cause tells a bad token from a
// failing server. Logs carry classes only above debug: a client lookup error
// can quote a refused client document.
func (s *Server) verifyFailed(ctx context.Context, err error) error {
	if isInvalidToken(err) {
		s.log.DebugContext(ctx, "mcpauth: bearer token refused", slog.String("reason", refusalInvalid))

		return fmt.Errorf("%w: unknown, expired or revoked", auth.ErrInvalidToken)
	}

	if se, ok := errors.AsType[*clientStoreError](err); ok {
		s.log.ErrorContext(ctx, "mcpauth: bearer token check failed",
			slog.String("reason", lookupClassStore), slog.String("op", se.op))
	} else if te, ok := errors.AsType[*tokenClientError](err); ok {
		s.log.InfoContext(ctx, "mcpauth: bearer token of a client that does not resolve",
			slog.String("client_id", te.clientID), slog.String("reason", lookupClass(te.err)))
	} else {
		s.log.ErrorContext(ctx, "mcpauth: bearer token check failed", slog.String("reason", verifyClassTokenStore))
	}

	s.log.DebugContext(ctx, "mcpauth: bearer token check failed detail", slog.Any("error", err))

	return errVerifierUnavailable
}

func isInvalidToken(err error) bool {
	return slices.ContainsFunc(invalidTokenCauses, func(cause error) bool { return errors.Is(err, cause) })
}

// UserID returns the user id the verifier stored in ctx for the request's
// bearer token; ok is false without one.
func UserID(ctx context.Context) (string, bool) {
	ti := auth.TokenInfoFromContext(ctx)
	if ti == nil {
		return "", false
	}

	uid, ok := ti.Extra[extraUserID].(string)

	return uid, ok && uid != ""
}

// ClientID returns the id of the client the request's bearer token was issued
// to, as the verifier stored it in ctx; ok is false without a token.
func ClientID(ctx context.Context) (string, bool) {
	ti := auth.TokenInfoFromContext(ctx)
	if ti == nil {
		return "", false
	}

	id, ok := ti.Extra[extraClientID].(string)

	return id, ok && id != ""
}
