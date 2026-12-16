package mcpauth

import (
	"encoding/json"
	"errors"
	"net/url"
	"strconv"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v3"
)

const (
	// secretBasic is a client secret method, which the server never supports.
	secretBasic = "client_secret_basic"
	// algES256 is an allowed assertion algorithm.
	algES256 = "ES256"
)

// strictLiteralHost is the production address rule for an IP-literal host.
func strictLiteralHost(u *url.URL) error {
	return newGuardedClient(guardOptions{}, time.Now).checkLiteralHost(u)
}

func TestChooseAuthMethod(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		singular string
		listed   []string
		want     string
		wantErr  bool
	}{
		{name: "nothing declared", want: AuthMethodNone},
		{name: "singular none", singular: AuthMethodNone, want: AuthMethodNone},
		{name: "singular private_key_jwt", singular: AuthMethodPrivateKeyJWT, want: AuthMethodPrivateKeyJWT},
		{name: "singular secret refused", singular: secretBasic, wantErr: true},
		{name: "AuthMethodFromSupportedList", listed: []string{AuthMethodNone, AuthMethodPrivateKeyJWT}, want: AuthMethodNone},
		{name: "list order does not matter", listed: []string{AuthMethodPrivateKeyJWT, AuthMethodNone}, want: AuthMethodNone},
		{name: "list private_key_jwt only", listed: []string{AuthMethodPrivateKeyJWT}, want: AuthMethodPrivateKeyJWT},
		{
			name: "singular wins when listed", singular: AuthMethodPrivateKeyJWT,
			listed: []string{AuthMethodNone, AuthMethodPrivateKeyJWT}, want: AuthMethodPrivateKeyJWT,
		},
		{name: "singular not listed, list decides", singular: AuthMethodPrivateKeyJWT, listed: []string{AuthMethodNone}, want: AuthMethodNone},
		{name: "singular none not listed, list decides", singular: AuthMethodNone, listed: []string{AuthMethodPrivateKeyJWT}, want: AuthMethodPrivateKeyJWT},
		{name: "unsupported singular, list decides", singular: secretBasic, listed: []string{secretBasic, AuthMethodNone}, want: AuthMethodNone},
		{name: "list without supported method", listed: []string{secretBasic, "client_secret_post"}, wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			got, err := ChooseAuthMethod(ClientDocument{TokenEndpointAuthMethod: tt.singular, TokenEndpointAuthMethods: tt.listed})
			if tt.wantErr {
				if err == nil {
					t.Fatalf("ChooseAuthMethod = %q, want an error", got)
				}

				return
			}

			if err != nil || got != tt.want {
				t.Fatalf("ChooseAuthMethod = %q, %v; want %q", got, err, tt.want)
			}
		})
	}
}

func TestResolveClientAuth_NoneWithKeysAcceptedKeysDropped(t *testing.T) {
	t.Parallel()

	doc := ClientDocument{
		TokenEndpointAuthMethod:     AuthMethodNone,
		TokenEndpointAuthSigningAlg: "RS256",
		JWKSURI:                     "https://keys.example.com/jwks.json",
		JWKS:                        mustKeySetJSON(t, ecJWK(t)),
	}

	auth, err := resolveClientAuth(&doc, strictLiteralHost)
	if err != nil {
		t.Fatalf("resolveClientAuth: %v", err)
	}

	if auth != (clientAuth{method: AuthMethodNone}) {
		t.Fatalf("auth = %+v, want a bare none client", auth)
	}
}

func TestResolveClientAuth_AllowNone(t *testing.T) {
	t.Parallel()

	both := []string{AuthMethodNone, AuthMethodPrivateKeyJWT}
	keys := mustKeySetJSON(t, ecJWK(t))

	tests := []struct {
		name       string
		doc        ClientDocument
		wantMethod string
		wantNone   bool
	}{
		{
			name:       "singular private_key_jwt, none listed",
			doc:        ClientDocument{TokenEndpointAuthMethod: AuthMethodPrivateKeyJWT, TokenEndpointAuthMethods: both, JWKS: keys},
			wantMethod: AuthMethodPrivateKeyJWT, wantNone: true,
		},
		{
			name:       "singular private_key_jwt, no list",
			doc:        ClientDocument{TokenEndpointAuthMethod: AuthMethodPrivateKeyJWT, JWKS: keys},
			wantMethod: AuthMethodPrivateKeyJWT,
		},
		{
			name: "singular private_key_jwt, list without none",
			doc: ClientDocument{
				TokenEndpointAuthMethod: AuthMethodPrivateKeyJWT, TokenEndpointAuthMethods: []string{AuthMethodPrivateKeyJWT}, JWKS: keys,
			},
			wantMethod: AuthMethodPrivateKeyJWT,
		},
		{
			name:       "list of both without singular stays public",
			doc:        ClientDocument{TokenEndpointAuthMethods: both, JWKS: keys},
			wantMethod: AuthMethodNone,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			auth, err := resolveClientAuth(&tt.doc, strictLiteralHost)
			if err != nil {
				t.Fatalf("resolveClientAuth: %v", err)
			}

			if auth.method != tt.wantMethod || auth.allowNone != tt.wantNone {
				t.Fatalf("auth = method %q allowNone %v, want %q %v", auth.method, auth.allowNone, tt.wantMethod, tt.wantNone)
			}
		})
	}
}

func TestResolveClientAuth_SigningAlgOptional(t *testing.T) {
	t.Parallel()

	doc := ClientDocument{TokenEndpointAuthMethod: AuthMethodPrivateKeyJWT, JWKS: mustKeySetJSON(t, ecJWK(t))}

	auth, err := resolveClientAuth(&doc, strictLiteralHost)
	if err != nil {
		t.Fatalf("resolveClientAuth: %v", err)
	}

	if auth.method != AuthMethodPrivateKeyJWT || auth.signingAlg != "" || auth.jwks == nil || len(auth.jwks.Keys) != 1 {
		t.Fatalf("auth = %+v, want private_key_jwt with one inline key and no alg", auth)
	}

	doc.TokenEndpointAuthSigningAlg = algES256

	auth, err = resolveClientAuth(&doc, strictLiteralHost)
	if err != nil || auth.signingAlg != algES256 {
		t.Fatalf("declared alg: auth = %+v, err = %v; want ES256 kept", auth, err)
	}
}

func TestResolveClientAuth_JWKSURIOtherHostAccepted(t *testing.T) {
	t.Parallel()

	doc := ClientDocument{
		ClientID:                "https://client.example.com/client.json",
		TokenEndpointAuthMethod: AuthMethodPrivateKeyJWT,
		JWKSURI:                 "https://keys.other-host.example.net/jwks.json",
	}

	auth, err := resolveClientAuth(&doc, strictLiteralHost)
	if err != nil {
		t.Fatalf("resolveClientAuth: %v", err)
	}

	if auth.jwksURI != doc.JWKSURI || auth.jwks != nil {
		t.Fatalf("auth = %+v, want the jwks_uri kept", auth)
	}
}

func TestResolveClientAuth_JWKSURIPreferredOverInline(t *testing.T) {
	t.Parallel()

	// The inline set is unusable: it is ignored, not validated, when a jwks_uri is present.
	doc := ClientDocument{
		TokenEndpointAuthMethod: AuthMethodPrivateKeyJWT,
		JWKSURI:                 "https://keys.example.com/jwks.json",
		JWKS:                    json.RawMessage(`{"keys":[{"kty":"oct","k":"c2VjcmV0"}]}`),
	}

	auth, err := resolveClientAuth(&doc, strictLiteralHost)
	if err != nil || auth.jwksURI != doc.JWKSURI || auth.jwks != nil {
		t.Fatalf("auth = %+v, err = %v; want the jwks_uri only", auth, err)
	}
}

func TestResolveClientAuth_Refused(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name  string
		doc   ClientDocument
		class string
	}{
		{"secret method", ClientDocument{TokenEndpointAuthMethod: "client_secret_post"}, docClassAuthMethod},
		{"HS256 alg", ClientDocument{
			TokenEndpointAuthMethod: AuthMethodPrivateKeyJWT, TokenEndpointAuthSigningAlg: "HS256",
			JWKSURI: "https://keys.example.com/jwks.json",
		}, docClassAuthMethod},
		{"no keys", ClientDocument{TokenEndpointAuthMethod: AuthMethodPrivateKeyJWT}, docClassInvalidKeys},
		{"null jwks", ClientDocument{TokenEndpointAuthMethod: AuthMethodPrivateKeyJWT, JWKS: json.RawMessage(" null ")}, docClassInvalidKeys},
		{"http jwks_uri", ClientDocument{TokenEndpointAuthMethod: AuthMethodPrivateKeyJWT, JWKSURI: "http://keys.example.com/jwks.json"}, docClassInvalidKeys},
		{"userinfo jwks_uri", ClientDocument{TokenEndpointAuthMethod: AuthMethodPrivateKeyJWT, JWKSURI: "https://user@keys.example.com/jwks.json"}, docClassInvalidKeys},
		{"fragment jwks_uri", ClientDocument{TokenEndpointAuthMethod: AuthMethodPrivateKeyJWT, JWKSURI: "https://keys.example.com/jwks.json#"}, docClassInvalidKeys},
		{"non-ASCII jwks_uri host", ClientDocument{TokenEndpointAuthMethod: AuthMethodPrivateKeyJWT, JWKSURI: "https://kеys.example.com/jwks.json"}, docClassInvalidKeys},
		{"private literal jwks_uri", ClientDocument{TokenEndpointAuthMethod: AuthMethodPrivateKeyJWT, JWKSURI: "https://10.0.0.1/jwks.json"}, docClassInvalidKeys},
		{"weak inline key", ClientDocument{TokenEndpointAuthMethod: AuthMethodPrivateKeyJWT, JWKS: mustKeySetJSON(t, syntheticRSAJWK(1024))}, docClassInvalidKeys},
		{"inline set not a key set", ClientDocument{TokenEndpointAuthMethod: AuthMethodPrivateKeyJWT, JWKS: json.RawMessage(`{"keys":"x"}`)}, docClassInvalidKeys},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			_, err := resolveClientAuth(&tt.doc, strictLiteralHost)

			de, ok := errors.AsType[*documentError](err)
			if !ok || de.class != tt.class {
				t.Fatalf("err = %v, want a documentError of class %q", err, tt.class)
			}
		})
	}
}

// oversizeKeySet returns signature keys whose set, already normalized, is
// the smallest one larger than maxInlineKeySetBytes once serialized.
func oversizeKeySet(t *testing.T) []jose.JSONWebKey {
	t.Helper()

	var keys []jose.JSONWebKey

	for len(mustKeySetJSON(t, keys...)) <= maxInlineKeySetBytes {
		k := syntheticRSAJWK(maxRSAKeyBits)
		k.KeyID = "rsa-" + strconv.Itoa(len(keys))
		k.Use = useSig
		keys = append(keys, k)
	}

	if len(keys) > maxJWKSKeys {
		t.Fatalf("oversize set needs %d keys, more than the %d a set may hold", len(keys), maxJWKSKeys)
	}

	return keys
}

// TestResolveClientAuth_InlineKeySetSizeBound pins the inline set cap: it
// applies to the normalized set, so dropped keys do not count.
func TestResolveClientAuth_InlineKeySetSizeBound(t *testing.T) {
	t.Parallel()

	keys := oversizeKeySet(t)
	inline := func(keys ...jose.JSONWebKey) *ClientDocument {
		return &ClientDocument{TokenEndpointAuthMethod: AuthMethodPrivateKeyJWT, JWKS: mustKeySetJSON(t, keys...)}
	}

	_, err := resolveClientAuth(inline(keys...), strictLiteralHost)
	if de, ok := errors.AsType[*documentError](err); !ok || de.class != docClassInvalidKeys {
		t.Fatalf("oversize set: err = %v, want a documentError of class %q", err, docClassInvalidKeys)
	}

	under := keys[:len(keys)-1]
	if _, err := resolveClientAuth(inline(under...), strictLiteralHost); err != nil {
		t.Fatalf("set at the cap refused: %v", err)
	}

	// An encryption key makes the raw set as large as the oversize one; it
	// is dropped before the size is measured.
	enc := syntheticRSAJWK(maxRSAKeyBits)
	enc.Use = useEnc

	auth, err := resolveClientAuth(inline(append(under, enc)...), strictLiteralHost)
	if err != nil || len(auth.jwks.Keys) != len(under) {
		t.Fatalf("set with a dropped key: auth = %+v, err = %v; want the %d signature keys", auth, err, len(under))
	}
}

// TestResolveClientAuth_InlineKeysNormalized pins that an inline set loses
// its certificate fields before the client stores it.
func TestResolveClientAuth_InlineKeysNormalized(t *testing.T) {
	t.Parallel()

	doc := ClientDocument{TokenEndpointAuthMethod: AuthMethodPrivateKeyJWT, JWKS: mustKeySetJSON(t, certifiedJWK(t))}

	auth, err := resolveClientAuth(&doc, strictLiteralHost)
	if err != nil {
		t.Fatalf("resolveClientAuth: %v", err)
	}

	if k := auth.jwks.Keys[0]; k.Certificates != nil || k.CertificatesURL != nil || k.CertificateThumbprintSHA1 != nil || k.CertificateThumbprintSHA256 != nil {
		t.Fatalf("stored key keeps certificate fields: %+v", k)
	}
}
