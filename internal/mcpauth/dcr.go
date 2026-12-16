package mcpauth

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/go-jose/go-jose/v3"
)

const (
	// clientIDBytes of randomness make registered client ids unguessable (256 bits).
	clientIDBytes = 32
	// maxRegistrationBody bounds a registration request; real ones are under 1 KiB.
	maxRegistrationBody int64 = 64 << 10
	// schemeHTTP is allowed for redirect URIs on loopback hosts only (RFC 8252 section 7.3).
	schemeHTTP = "http"

	// RFC 7591 section 3.2.2 error codes.
	errInvalidRedirectURI    = "invalid_redirect_uri"
	errInvalidClientMetadata = "invalid_client_metadata"
	// errTemporarilyUnavailable is the RFC 6749 code sent with a 429 when the
	// registration budget is spent.
	errTemporarilyUnavailable = "temporarily_unavailable"

	// RFC 7591 application_type values; "web" is the default when absent.
	applicationTypeWeb    = "web"
	applicationTypeNative = "native"
)

// loopbackHosts are the hostnames treated as loopback for http redirect URIs
// (url.URL.Hostname strips IPv6 brackets).
var loopbackHosts = []string{"127.0.0.1", "localhost", "::1"}

// activeContentSchemes are never accepted as private-use redirect schemes:
// browsers and the OS run or render them instead of handing the response to
// an app (ms-msdt and search-ms start Windows tools). Any other valid scheme
// is allowed, with or without a dot, because real agents register dotless
// ones (cursor://); PKCE S256 still protects the code if another app claims
// the scheme.
var activeContentSchemes = []string{"javascript", "data", "file", "vbscript", "blob", "about", "ms-msdt", "search-ms"}

// Refusals of checkRedirectURI. Their texts are fixed and sent to clients as
// registration error descriptions.
var (
	errRedirectTooLong     = fmt.Errorf("each redirect_uri must be at most %d bytes", maxRedirectURIBytes)
	errRedirectNotAbsolute = errors.New("each redirect_uri must be an absolute URI without fragment")
	errRedirectNotAllowed  = errors.New("each redirect_uri must use https, http on a loopback host, or a " +
		"private-use scheme (RFC 8252 section 7.1) with a host or path, an ASCII host, and no userinfo")
)

// registrationRequest holds the RFC 7591 fields this server reads.
type registrationRequest struct {
	RedirectURIs            []string `json:"redirect_uris"`
	TokenEndpointAuthMethod string   `json:"token_endpoint_auth_method"`
	GrantTypes              []string `json:"grant_types"`
	ResponseTypes           []string `json:"response_types"`
	ClientName              string   `json:"client_name"`
	ApplicationType         string   `json:"application_type"`
	// TokenEndpointAuthSigningAlg, JWKSURI and JWKS describe a
	// private_key_jwt client (RFC 7591 section 2).
	TokenEndpointAuthSigningAlg string          `json:"token_endpoint_auth_signing_alg"`
	JWKSURI                     string          `json:"jwks_uri"`
	JWKS                        json.RawMessage `json:"jwks"`
}

// registrationResponse is the RFC 7591 section 3.2.1 answer.
type registrationResponse struct {
	ClientID                string   `json:"client_id"`
	ClientIDIssuedAt        int64    `json:"client_id_issued_at"`
	RedirectURIs            []string `json:"redirect_uris"`
	TokenEndpointAuthMethod string   `json:"token_endpoint_auth_method"`
	GrantTypes              []string `json:"grant_types"`
	ResponseTypes           []string `json:"response_types"`
	ClientName              string   `json:"client_name"`
	// The key fields echo what was stored; public clients carry none.
	TokenEndpointAuthSigningAlg string              `json:"token_endpoint_auth_signing_alg,omitempty"`
	JWKSURI                     string              `json:"jwks_uri,omitempty"`
	JWKS                        *jose.JSONWebKeySet `json:"jwks,omitempty"`
}

// registrationError is the RFC 7591 section 3.2.2 answer.
type registrationError struct {
	Error       string `json:"error"`
	Description string `json:"error_description"`
}

// serveRegister serves RFC 7591 Dynamic Client Registration for public and
// private_key_jwt clients. The request is unauthenticated: nothing of it is
// logged above debug.
func (s *Server) serveRegister(w http.ResponseWriter, req *http.Request) {
	var in registrationRequest

	dec := json.NewDecoder(http.MaxBytesReader(w, req.Body, maxRegistrationBody))
	if err := dec.Decode(&in); err != nil {
		if _, tooBig := errors.AsType[*http.MaxBytesError](err); tooBig {
			s.writeRegistrationError(w, req, errInvalidClientMetadata, "request body too large")
			return
		}

		s.writeRegistrationError(w, req, errInvalidClientMetadata, "request body is not a JSON object")

		return
	}

	in.ClientName = strings.TrimSpace(in.ClientName)

	auth, code, desc := s.validateRegistration(&in)
	if code != "" {
		s.writeRegistrationError(w, req, code, desc)
		return
	}

	if ok, retry := s.registrations.take(s.cfg.Now()); !ok {
		s.log.WarnContext(req.Context(), "mcpauth: registration budget spent, refusing")
		w.Header().Set(headerRetryAfter, retryAfterValue(retry))
		s.writeRegistrationJSON(w, req, http.StatusTooManyRequests, registrationError{
			Error: errTemporarilyUnavailable, Description: "too many registrations, retry later",
		})

		return
	}

	raw := make([]byte, clientIDBytes)
	if _, err := rand.Read(raw); err != nil {
		s.log.ErrorContext(req.Context(), "mcpauth: generate client id", slog.Any("error", err))
		http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)

		return
	}

	c := &Client{
		ID:           hex.EncodeToString(raw),
		Source:       ClientSourceDCR,
		Name:         registrationName(&in),
		RedirectURIs: in.RedirectURIs,
		AuthMethod:   auth.method,
		SigningAlg:   auth.signingAlg,
		JWKS:         auth.jwks,
		JWKSURI:      auth.jwksURI,
	}
	if err := s.st.SaveClient(req.Context(), c); err != nil {
		s.log.ErrorContext(req.Context(), "mcpauth: save registered client", slog.Any("error", err))
		http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)

		return
	}

	s.log.InfoContext(req.Context(), "mcpauth: registered client",
		slog.String("client_id", c.ID), slog.String("auth_method", c.AuthMethod))

	s.writeRegistrationJSON(w, req, http.StatusCreated, registrationResponse{
		ClientID:                    c.ID,
		ClientIDIssuedAt:            s.cfg.Now().Unix(),
		RedirectURIs:                c.RedirectURIs,
		TokenEndpointAuthMethod:     c.AuthMethod,
		GrantTypes:                  supportedGrantTypes,
		ResponseTypes:               supportedResponseTypes,
		ClientName:                  c.Name,
		TokenEndpointAuthSigningAlg: c.SigningAlg,
		JWKSURI:                     c.JWKSURI,
		JWKS:                        c.JWKS,
	})
}

// registrationName is the client_name, or the place the first redirect URI
// leads when the client gave none, so the consent page always has a name.
func registrationName(in *registrationRequest) string {
	if in.ClientName != "" {
		return in.ClientName
	}

	// validateRedirectURIs accepted the first redirect URI, so it parses.
	u, err := url.Parse(in.RedirectURIs[0])
	if err != nil {
		return ""
	}

	return redirectDisplayHost(u)
}

// validateRegistration returns the client's authentication, or an RFC 7591
// error code and description when in is refused. The descriptions are fixed
// texts or quote only what the caller sent, never stored data.
func (s *Server) validateRegistration(in *registrationRequest) (auth clientAuth, code, desc string) {
	if in.ApplicationType != "" && in.ApplicationType != applicationTypeWeb && in.ApplicationType != applicationTypeNative {
		return clientAuth{}, errInvalidClientMetadata, "application_type must be \"web\" or \"native\""
	}

	for _, g := range in.GrantTypes {
		if !slices.Contains(supportedGrantTypes, g) {
			return clientAuth{}, errInvalidClientMetadata, fmt.Sprintf("unsupported grant_type %q", g)
		}
	}

	for _, rt := range in.ResponseTypes {
		if !slices.Contains(supportedResponseTypes, rt) {
			return clientAuth{}, errInvalidClientMetadata, fmt.Sprintf("unsupported response_type %q", rt)
		}
	}

	if utf8.RuneCountInString(in.ClientName) > maxClientNameRunes {
		return clientAuth{}, errInvalidClientMetadata, fmt.Sprintf("client_name must be at most %d characters", maxClientNameRunes)
	}

	if code, desc = validateRedirectURIs(in.RedirectURIs); code != "" {
		return clientAuth{}, code, desc
	}

	doc := ClientDocument{
		TokenEndpointAuthMethod:     in.TokenEndpointAuthMethod,
		TokenEndpointAuthSigningAlg: in.TokenEndpointAuthSigningAlg,
		JWKSURI:                     in.JWKSURI,
		JWKS:                        in.JWKS,
	}

	auth, err := resolveClientAuth(&doc, s.keys.guard.checkLiteralHost)
	if err != nil {
		// resolveClientAuth errors carry fixed texts that never quote the request.
		return clientAuth{}, errInvalidClientMetadata, err.Error()
	}

	return auth, "", ""
}

// validateRedirectURIs applies the redirect_uris rules of registration.
func validateRedirectURIs(uris []string) (code, desc string) {
	if len(uris) == 0 {
		return errInvalidRedirectURI, "redirect_uris is required"
	}

	if len(uris) > maxRedirectURIs {
		return errInvalidRedirectURI, fmt.Sprintf("at most %d redirect_uris are accepted", maxRedirectURIs)
	}

	for _, ru := range uris {
		if _, err := checkRedirectURI(ru); err != nil {
			return errInvalidRedirectURI, err.Error()
		}
	}

	return "", ""
}

// checkRedirectURI applies the redirect URI rules of registration to raw and
// returns it parsed. Registered (DCR), published (CIMD) and requested
// (authorization) redirect URIs all go through it, so no client can be sent
// to a URI registration refuses.
func checkRedirectURI(raw string) (*url.URL, error) {
	if len(raw) > maxRedirectURIBytes {
		return nil, errRedirectTooLong
	}

	u, err := url.Parse(raw)
	if err != nil || !u.IsAbs() || u.Fragment != "" || strings.Contains(raw, "#") {
		return nil, errRedirectNotAbsolute
	}

	if !isAllowedRedirect(u) {
		return nil, errRedirectNotAllowed
	}

	return u, nil
}

// isAllowedRedirect reports whether u may receive an authorization response:
// https, http on a loopback host (RFC 8252 section 7.3), or a private-use URI
// scheme (RFC 8252 section 7.1). Userinfo, fragments and non-ASCII hosts,
// which read as another host on the consent page, are refused for every kind.
func isAllowedRedirect(u *url.URL) bool {
	if u.User != nil || u.Fragment != "" || !isASCII(u.Host) {
		return false
	}

	switch u.Scheme {
	case schemeHTTPS:
		return u.Hostname() != ""
	case schemeHTTP:
		return u.Hostname() != "" && isLoopbackHost(u.Hostname())
	default:
		return isPrivateUseRedirect(u)
	}
}

func isLoopbackHost(host string) bool {
	return slices.Contains(loopbackHosts, strings.ToLower(host))
}

// isPrivateUseRedirect reports whether u uses a private-use scheme outside
// activeContentSchemes and carries a host or a path, as in
// "com.example.app:/callback". An opaque form ("app:callback") has neither,
// so it is refused. url.Parse has already checked the scheme syntax and
// lowercased it.
func isPrivateUseRedirect(u *url.URL) bool {
	return !slices.Contains(activeContentSchemes, strings.ToLower(u.Scheme)) &&
		u.Opaque == "" && (u.Host != "" || u.Path != "")
}

func (s *Server) writeRegistrationError(w http.ResponseWriter, req *http.Request, code, desc string) {
	s.writeRegistrationJSON(w, req, http.StatusBadRequest, registrationError{Error: code, Description: desc})
}

// writeRegistrationJSON sends v with no-store caching (RFC 7591 section 3.2.1).
// A failed write means the client went away; there is nothing left to send it.
func (s *Server) writeRegistrationJSON(w http.ResponseWriter, req *http.Request, status int, v any) {
	w.Header().Set("Content-Type", mediaTypeJSON)
	w.Header().Set("Cache-Control", cacheControlNoStore)
	w.WriteHeader(status)

	if err := json.NewEncoder(w).Encode(v); err != nil {
		s.log.DebugContext(req.Context(), "mcpauth: write registration answer", slog.Any("error", err))
	}
}
