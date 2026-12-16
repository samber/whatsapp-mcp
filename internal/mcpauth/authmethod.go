package mcpauth

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/url"
	"slices"

	"github.com/go-jose/go-jose/v3"
)

const (
	// jsonNull is what a decoded `"jwks": null` leaves in a json.RawMessage.
	jsonNull = "null"

	// Classes of a refused client document, safe to log and to count.
	docClassAuthMethod  = "auth_method"
	docClassInvalidKeys = "invalid_keys"
)

var (
	// errUnsupportedAuthMethod is the only text a refused auth method produces,
	// so it is safe to send back to a registering client.
	errUnsupportedAuthMethod = errors.New("mcpauth: token_endpoint_auth_method must be none or private_key_jwt")
	// errUnsupportedSigningAlg refuses an algorithm outside allowedSigningAlgs.
	errUnsupportedSigningAlg = errors.New("mcpauth: token_endpoint_auth_signing_alg must be RS256, PS256 or ES256")
	// errNoClientKeys refuses a private_key_jwt client without keys.
	errNoClientKeys = errors.New("mcpauth: private_key_jwt needs jwks or jwks_uri")
	// errInvalidJWKSURI is the only text a refused jwks_uri produces: the
	// cause would quote the URI or its IP literal.
	errInvalidJWKSURI = errors.New("mcpauth: invalid jwks_uri")
)

// ClientDocument holds the client metadata fields this server reads, from a
// Client ID Metadata Document or a registration request.
type ClientDocument struct {
	ClientID     string   `json:"client_id"`
	ClientName   string   `json:"client_name"`
	RedirectURIs []string `json:"redirect_uris"`
	// TokenEndpointAuthMethod is the singular preference;
	// TokenEndpointAuthMethods lists every method the client can use.
	TokenEndpointAuthMethod  string   `json:"token_endpoint_auth_method"`
	TokenEndpointAuthMethods []string `json:"token_endpoint_auth_methods_supported"`
	// TokenEndpointAuthSigningAlg is optional: without it the assertion's own
	// alg is used when allowed.
	TokenEndpointAuthSigningAlg string `json:"token_endpoint_auth_signing_alg"`
	JWKSURI                     string `json:"jwks_uri"`
	// JWKS is the inline key set; nil or `null` when absent.
	JWKS json.RawMessage `json:"jwks"`
}

// ChooseAuthMethod picks how the client authenticates at the token endpoint.
// The singular token_endpoint_auth_method wins when it is supported and, if
// the document has a token_endpoint_auth_methods_supported list, listed in
// it; otherwise the list decides, none before private_key_jwt, so a client
// that can do both is never forced to hold a key. Nothing declared means
// none. The error text is fixed and safe to send back.
func ChooseAuthMethod(doc ClientDocument) (string, error) {
	singular, listed := doc.TokenEndpointAuthMethod, doc.TokenEndpointAuthMethods

	if len(listed) == 0 {
		switch {
		case singular == "":
			return AuthMethodNone, nil
		case isSupportedAuthMethod(singular):
			return singular, nil
		default:
			return "", errUnsupportedAuthMethod
		}
	}

	if isSupportedAuthMethod(singular) && slices.Contains(listed, singular) {
		return singular, nil
	}

	for _, m := range []string{AuthMethodNone, AuthMethodPrivateKeyJWT} {
		if slices.Contains(listed, m) {
			return m, nil
		}
	}

	return "", errUnsupportedAuthMethod
}

func isSupportedAuthMethod(m string) bool {
	return m == AuthMethodNone || m == AuthMethodPrivateKeyJWT
}

// clientAuth is a document's validated token endpoint authentication.
type clientAuth struct {
	// method is AuthMethodNone or AuthMethodPrivateKeyJWT, never empty.
	method string
	// signingAlg is empty unless the document declared an allowed one.
	signingAlg string
	// jwksURI and jwks hold the key source of a private_key_jwt client:
	// exactly one is set. A none client keeps neither.
	jwksURI string
	jwks    *jose.JSONWebKeySet
	// allowNone is set when a private_key_jwt document also lists none: the
	// client may then skip the assertion and authenticate as a public client.
	allowNone bool
}

// resolveClientAuth validates the authentication part of doc. A none client
// keeps no key fields, even when its document lists some. A private_key_jwt
// client takes its keys from jwks_uri when present (the host can rotate
// them), else from the inline jwks, which must pass ValidateKeySet and stay
// within maxInlineKeySetBytes once normalized. jwks_uri may sit on any https
// host; literalHost applies the SSRF guard to an IP literal. Errors are
// documentErrors with fixed texts.
func resolveClientAuth(doc *ClientDocument, literalHost func(*url.URL) error) (clientAuth, error) {
	method, err := ChooseAuthMethod(*doc)
	if err != nil {
		return clientAuth{}, &documentError{class: docClassAuthMethod, err: err}
	}

	if method == AuthMethodNone {
		return clientAuth{method: AuthMethodNone}, nil
	}

	alg := doc.TokenEndpointAuthSigningAlg
	if alg != "" && !slices.Contains(allowedSigningAlgs, alg) {
		return clientAuth{}, &documentError{class: docClassAuthMethod, err: errUnsupportedSigningAlg}
	}

	// A document that prefers private_key_jwt yet lists none declares it can do
	// both. Some clients (ChatGPT) list both and send no assertion.
	auth := clientAuth{
		method: AuthMethodPrivateKeyJWT, signingAlg: alg,
		allowNone: slices.Contains(doc.TokenEndpointAuthMethods, AuthMethodNone),
	}

	switch {
	case doc.JWKSURI != "":
		if err := validateJWKSURI(doc.JWKSURI, literalHost); err != nil {
			return clientAuth{}, &documentError{class: docClassInvalidKeys, err: errInvalidJWKSURI}
		}

		auth.jwksURI = doc.JWKSURI
	case hasInlineJWKS(doc.JWKS):
		set, err := parseKeySet(doc.JWKS)
		if err != nil {
			return clientAuth{}, &documentError{class: docClassInvalidKeys, err: err}
		}

		if err := checkInlineKeySetSize(set); err != nil {
			return clientAuth{}, &documentError{class: docClassInvalidKeys, err: err}
		}

		auth.jwks = set
	default:
		return clientAuth{}, &documentError{class: docClassInvalidKeys, err: errNoClientKeys}
	}

	return auth, nil
}

// hasInlineJWKS reports whether raw carries a key set rather than nothing or null.
func hasInlineJWKS(raw json.RawMessage) bool {
	trimmed := bytes.TrimSpace(raw)

	return len(trimmed) > 0 && string(trimmed) != jsonNull
}
