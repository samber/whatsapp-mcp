package mcpauth

import (
	"fmt"
	"testing"

	"github.com/ory/fosite"
)

// RFC 6749 error codes the mapping yields or keeps.
const (
	codeInvalidGrant   = "invalid_grant"
	codeInvalidRequest = "invalid_request"
)

// TestUnverifiableGrant pins the reach of the invalid_grant mapping: only a
// token fosite cannot verify, refused as invalid_request in a code or
// refresh grant, changes; every other refusal keeps its error.
func TestUnverifiableGrant(t *testing.T) {
	t.Parallel()

	// stacked wraps err the way fosite's errorsx.WithStack does: one more
	// error in the chain around it.
	stacked := func(err error) error { return fmt.Errorf("stack: %w", err) }
	malformed := func(cause error) error {
		return stacked(fosite.ErrInvalidRequest.WithWrap(stacked(cause)).WithDebug(cause.Error()))
	}

	for _, tc := range []struct {
		name, grant string
		err         error
		want        string
	}{
		{"refresh, signature mismatch", GrantRefreshToken, malformed(fosite.ErrTokenSignatureMismatch), codeInvalidGrant},
		{"refresh, token format", GrantRefreshToken, malformed(fosite.ErrInvalidTokenFormat), codeInvalidGrant},
		{"code, signature mismatch", GrantAuthorizationCode, malformed(fosite.ErrTokenSignatureMismatch), codeInvalidGrant},
		{"code, token format", GrantAuthorizationCode, malformed(fosite.ErrInvalidTokenFormat), codeInvalidGrant},
		{"other grant", "client_credentials", malformed(fosite.ErrTokenSignatureMismatch), codeInvalidRequest},
		{"concurrent refresh", GrantRefreshToken, malformed(fosite.ErrSerializationFailure), codeInvalidRequest},
		{"token gone during refresh", GrantRefreshToken, malformed(fosite.ErrNotFound), codeInvalidRequest},
		{"expired token", GrantRefreshToken, malformed(fosite.ErrTokenExpired), codeInvalidRequest},
		{"client refused", GrantRefreshToken, fosite.ErrInvalidClient.WithWrap(fosite.ErrTokenSignatureMismatch), "invalid_client"},
		{"server error", GrantRefreshToken, fosite.ErrServerError.WithWrap(fosite.ErrInvalidTokenFormat), "server_error"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			got := fosite.ErrorToRFC6749Error(unverifiableGrant(tc.grant, tc.err))
			if got.ErrorField != tc.want {
				t.Fatalf("error = %s, want %s", got.ErrorField, tc.want)
			}

			if tc.want == codeInvalidGrant && got.CodeField != fosite.ErrInvalidGrant.CodeField {
				t.Fatalf("status = %d, want %d", got.CodeField, fosite.ErrInvalidGrant.CodeField)
			}
		})
	}
}
