package mcpauth

import (
	"encoding/json"
	"net/http"

	"github.com/modelcontextprotocol/go-sdk/auth"
	"github.com/modelcontextprotocol/go-sdk/oauthex"
)

const (
	pathAuthorize        = "/oauth/authorize"
	pathConsent          = "/oauth/consent"
	pathToken            = "/oauth/token" //nolint:gosec // endpoint path, not a credential
	pathRevoke           = "/oauth/revoke"
	pathRegister         = "/oauth/register"
	pathASMetadata       = "/.well-known/oauth-authorization-server"
	pathResourceMetadata = "/.well-known/oauth-protected-resource"
	pathMCP              = "/mcp"

	// pkceMethodS256 is the only PKCE method accepted.
	pkceMethodS256 = "S256"
	// authMethodNone and authMethodPrivateKeyJWT are the client authentication methods offered.
	authMethodNone          = "none"
	authMethodPrivateKeyJWT = "private_key_jwt"
	// bearerMethodHeader is the only way a client presents the access token (RFC 6750 section 2.1).
	bearerMethodHeader = "header"
	// corsAnyOrigin lets browser-based MCP clients read public metadata.
	corsAnyOrigin       = "*"
	mediaTypeJSON       = "application/json"
	cacheControlNoStore = "no-store"
)

var (
	supportedResponseTypes = []string{"code"}
	supportedGrantTypes    = []string{"authorization_code", "refresh_token"}
	// allowedSigningAlgs are the assertion algorithms accepted for private_key_jwt.
	allowedSigningAlgs = []string{"RS256", "PS256", "ES256"}
)

// asMetadata is the RFC 8414 document.
type asMetadata struct {
	Issuer                                     string   `json:"issuer"`
	AuthorizationEndpoint                      string   `json:"authorization_endpoint"`
	TokenEndpoint                              string   `json:"token_endpoint"`
	RevocationEndpoint                         string   `json:"revocation_endpoint"`
	RegistrationEndpoint                       string   `json:"registration_endpoint,omitempty"`
	ResponseTypesSupported                     []string `json:"response_types_supported"`
	GrantTypesSupported                        []string `json:"grant_types_supported"`
	CodeChallengeMethodsSupported              []string `json:"code_challenge_methods_supported"`
	TokenEndpointAuthMethodsSupported          []string `json:"token_endpoint_auth_methods_supported"`
	TokenEndpointAuthSigningAlgValues          []string `json:"token_endpoint_auth_signing_alg_values_supported"`
	RevocationEndpointAuthMethodsSupported     []string `json:"revocation_endpoint_auth_methods_supported"`
	RevocationEndpointAuthSigningAlgValues     []string `json:"revocation_endpoint_auth_signing_alg_values_supported"`
	ClientIDMetadataDocumentSupported          bool     `json:"client_id_metadata_document_supported"`
	AuthorizationResponseIssParameterSupported bool     `json:"authorization_response_iss_parameter_supported"`
	ScopesSupported                            []string `json:"scopes_supported"`
}

func (s *Server) asMetadata() asMetadata {
	m := asMetadata{
		Issuer:                            s.cfg.Issuer,
		AuthorizationEndpoint:             s.cfg.Issuer + pathAuthorize,
		TokenEndpoint:                     s.cfg.Issuer + pathToken,
		RevocationEndpoint:                s.cfg.Issuer + pathRevoke,
		ResponseTypesSupported:            supportedResponseTypes,
		GrantTypesSupported:               supportedGrantTypes,
		CodeChallengeMethodsSupported:     []string{pkceMethodS256},
		TokenEndpointAuthMethodsSupported: []string{authMethodNone, authMethodPrivateKeyJWT},
		TokenEndpointAuthSigningAlgValues: allowedSigningAlgs,
		// RFC 8414 defaults the revocation methods to client_secret_basic, which public clients lack.
		RevocationEndpointAuthMethodsSupported:     []string{authMethodNone, authMethodPrivateKeyJWT},
		RevocationEndpointAuthSigningAlgValues:     allowedSigningAlgs,
		ClientIDMetadataDocumentSupported:          true,
		AuthorizationResponseIssParameterSupported: true,
		ScopesSupported: []string{s.cfg.Scope},
	}
	if s.cfg.EnableDCR {
		m.RegistrationEndpoint = s.cfg.Issuer + pathRegister
	}

	return m
}

func (s *Server) serveASMetadata(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", mediaTypeJSON)
	w.Header().Set("Cache-Control", cacheControlNoStore)
	w.Header().Set("Access-Control-Allow-Origin", corsAnyOrigin)

	if err := json.NewEncoder(w).Encode(s.asMetadata()); err != nil {
		s.log.DebugContext(r.Context(), "mcpauth: write metadata", "error", err)
	}
}

// resourceMetadataHandler serves RFC 9728 metadata for the protected resource.
func (s *Server) resourceMetadataHandler() http.Handler {
	h := auth.ProtectedResourceMetadataHandler(&oauthex.ProtectedResourceMetadata{
		Resource:               s.cfg.Resource,
		AuthorizationServers:   []string{s.cfg.Issuer},
		ScopesSupported:        []string{s.cfg.Scope},
		BearerMethodsSupported: []string{bearerMethodHeader},
	})

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", cacheControlNoStore)
		h.ServeHTTP(w, r)
	})
}
