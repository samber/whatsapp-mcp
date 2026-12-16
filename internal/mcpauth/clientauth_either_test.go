package mcpauth_test

import (
	"net/http"
	"testing"

	"github.com/go-jose/go-jose/v3"

	"github.com/samber/whatsapp-mcp/internal/mcpauth"
)

const (
	// eitherClientID is a private_key_jwt client whose document also lists none.
	eitherClientID = "registered-either-client"
)

// saveEitherClient stores a client that may authenticate with an assertion or
// as a public client, as a document listing both methods leaves it.
func (env *authEnv) saveEitherClient(t *testing.T) {
	t.Helper()

	if err := env.store.SaveClient(t.Context(), &mcpauth.Client{
		ID: eitherClientID, Source: mcpauth.ClientSourceDCR, Name: "Either App",
		RedirectURIs: []string{authRedirect},
		AuthMethod:   mcpauth.AuthMethodPrivateKeyJWT, AllowNone: true,
		JWKS: &jose.JSONWebKeySet{Keys: []jose.JSONWebKey{{Key: &env.key.PublicKey, KeyID: authKeyID, Use: keyUseSig}}},
	}); err != nil {
		t.Fatalf("SaveClient: %v", err)
	}
}

func TestClientAuth_EitherClientWithoutAssertionIsPublic(t *testing.T) {
	t.Parallel()

	env := newAuthEnv(t)
	env.saveEitherClient(t)

	env.token(t, eitherClientID, "").wantError(t, http.StatusBadRequest, errCodeInvalidGrant)
}

func TestClientAuth_EitherClientWithAssertionAuthenticates(t *testing.T) {
	t.Parallel()

	env := newAuthEnv(t)
	env.saveEitherClient(t)

	assertion := env.sign(t, jose.ES256, env.key, env.claimsFor(t, eitherClientID))

	env.token(t, eitherClientID, assertion).wantError(t, http.StatusBadRequest, errCodeInvalidGrant)
}

func TestClientAuth_EitherClientBadAssertionRefused(t *testing.T) {
	t.Parallel()

	env := newAuthEnv(t)
	env.saveEitherClient(t)

	assertion := env.sign(t, jose.ES256, ecKey(t), env.claimsFor(t, eitherClientID))

	env.token(t, eitherClientID, assertion).wantError(t, http.StatusUnauthorized, errCodeInvalidClient)
}

func TestClientAuth_KeyOnlyClientStillNeedsAssertion(t *testing.T) {
	t.Parallel()

	env := newAuthEnv(t)

	env.token(t, keyClientID, "").wantError(t, http.StatusUnauthorized, errCodeInvalidClient)
}

func TestStore_ClientAllowNoneRoundTrip(t *testing.T) {
	t.Parallel()

	env := newAuthEnv(t)
	env.saveEitherClient(t)

	got, err := env.store.ClientByID(t.Context(), eitherClientID)
	if err != nil {
		t.Fatalf("ClientByID: %v", err)
	}

	if !got.AllowNone || got.AuthMethod != mcpauth.AuthMethodPrivateKeyJWT {
		t.Fatalf("client = method %q allowNone %v, want private_key_jwt with allowNone", got.AuthMethod, got.AllowNone)
	}

	key, err := env.store.ClientByID(t.Context(), keyClientID)
	if err != nil {
		t.Fatalf("ClientByID key client: %v", err)
	}

	if key.AllowNone {
		t.Fatal("key-only client reads back with allowNone")
	}
}

func TestStore_PublicClientNeverKeepsAllowNone(t *testing.T) {
	t.Parallel()

	env := newAuthEnv(t)

	if err := env.store.SaveClient(t.Context(), &mcpauth.Client{
		ID: "public-app", Source: mcpauth.ClientSourceDCR, Name: "Public",
		RedirectURIs: []string{authRedirect}, AuthMethod: mcpauth.AuthMethodNone, AllowNone: true,
	}); err != nil {
		t.Fatalf("SaveClient: %v", err)
	}

	got, err := env.store.ClientByID(t.Context(), "public-app")
	if err != nil {
		t.Fatalf("ClientByID: %v", err)
	}

	if got.AllowNone {
		t.Fatal("none client reads back with allowNone")
	}
}
