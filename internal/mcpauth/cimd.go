package mcpauth

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	// cimdIDPrefix marks a client_id that is a metadata document URL.
	cimdIDPrefix = "https://"
	// maxDocumentBytes bounds a metadata document; real ones are under 2 KiB.
	maxDocumentBytes int64 = 64 << 10
	// maxDocumentCache caps Cache-Control so a client's metadata changes are
	// seen within a day.
	maxDocumentCache = 24 * time.Hour
	// maxClientIDBytes, maxRedirectURIs, maxRedirectURIBytes and
	// maxClientNameRunes bound what an unauthenticated party can store per
	// client row. Real clients publish a short URL, one to three short
	// redirect URIs and a short product name.
	maxClientIDBytes    = 2 << 10
	maxRedirectURIs     = 10
	maxRedirectURIBytes = 2 << 10
	maxClientNameRunes  = 100

	// Classes of a refused client document, safe to log and to count.
	docClassInvalidJSON      = "invalid_json"
	docClassClientIDMismatch = "client_id_mismatch"
	docClassInvalidMetadata  = "invalid_metadata"
)

// errInvalidClientID reports a client_id that breaks the CIMD URL rules: it is
// never fetched.
var errInvalidClientID = errors.New("mcpauth: client_id is not a valid metadata document URL")

// cimdFetcher fetches and validates Client ID Metadata Documents.
type cimdFetcher struct {
	guard *guardedClient
	now   func() time.Time
}

// newCIMDFetcher takes guard for its own use and turns its redirects off: a
// document must come from its client_id URL itself, or an open redirector on
// a trusted host would get another host's document shown under its name.
func newCIMDFetcher(guard *guardedClient, now func() time.Time) *cimdFetcher {
	guard.followRedirects = false

	return &cimdFetcher{guard: guard, now: now}
}

// fetch downloads and validates the metadata document at clientID, which
// validateClientIDURL has accepted, and returns the client to cache.
func (f *cimdFetcher) fetch(ctx context.Context, clientID string) (*Client, error) {
	body, header, err := f.guard.get(ctx, clientID, maxDocumentBytes, mediaTypeJSON)
	if err != nil {
		return nil, err
	}

	var doc ClientDocument
	// The decoder's error text quotes the document; it is logged at debug only.
	if err := json.Unmarshal(body, &doc); err != nil {
		return nil, &documentError{class: docClassInvalidJSON, err: fmt.Errorf("mcpauth: decode client metadata: %w", err)}
	}

	auth, err := validateDocument(clientID, &doc, f.guard.checkLiteralHost)
	if err != nil {
		return nil, err
	}

	name := strings.TrimSpace(doc.ClientName)
	if name == "" {
		if u, err := url.Parse(clientID); err == nil {
			name = u.Hostname()
		}
	}

	return &Client{
		ID:           clientID,
		Source:       ClientSourceCIMD,
		Name:         name,
		RedirectURIs: doc.RedirectURIs,
		ExpiresAt:    f.now().Add(cacheTTL(header.Get("Cache-Control"), maxDocumentCache)),
		AuthMethod:   auth.method,
		AllowNone:    auth.allowNone,
		SigningAlg:   auth.signingAlg,
		JWKS:         auth.jwks,
		JWKSURI:      auth.jwksURI,
	}, nil
}

// validateClientIDURL enforces the CIMD client_id URL rules: https, an ASCII
// host, a path other than "/", no dot segments, no fragment, no userinfo and
// at most maxClientIDBytes.
func validateClientIDURL(id string) error {
	if len(id) > maxClientIDBytes {
		return errInvalidClientID
	}

	u, err := url.Parse(id)
	if err != nil {
		return errInvalidClientID
	}

	switch {
	case u.Scheme != schemeHTTPS, u.Hostname() == "", u.User != nil,
		u.Fragment != "" || strings.Contains(id, "#"),
		u.Path == "" || u.Path == "/",
		// A lookalike host reads as the real one on the consent page.
		!isASCII(u.Host):
		return errInvalidClientID
	}

	for seg := range strings.SplitSeq(u.Path, "/") {
		if seg == "." || seg == ".." {
			return errInvalidClientID
		}
	}

	return nil
}

// validateDocument checks doc against the URL it was fetched from and returns
// its authentication. Errors are documentErrors; their texts can quote the
// document.
func validateDocument(clientID string, doc *ClientDocument, literalHost func(*url.URL) error) (clientAuth, error) {
	if doc.ClientID != clientID {
		return clientAuth{}, &documentError{
			class: docClassClientIDMismatch,
			err:   fmt.Errorf("mcpauth: client metadata client_id %q does not match its URL", doc.ClientID),
		}
	}

	if err := validateDocumentFields(doc); err != nil {
		return clientAuth{}, &documentError{class: docClassInvalidMetadata, err: err}
	}

	return resolveClientAuth(doc, literalHost)
}

// validateDocumentFields applies the name and redirect URI bounds.
func validateDocumentFields(doc *ClientDocument) error {
	if utf8.RuneCountInString(strings.TrimSpace(doc.ClientName)) > maxClientNameRunes {
		return fmt.Errorf("mcpauth: client metadata: client_name longer than %d characters", maxClientNameRunes)
	}

	if len(doc.RedirectURIs) == 0 {
		return errors.New("mcpauth: client metadata: redirect_uris is empty")
	}

	if len(doc.RedirectURIs) > maxRedirectURIs {
		return fmt.Errorf("mcpauth: client metadata: more than %d redirect_uris", maxRedirectURIs)
	}

	for _, r := range doc.RedirectURIs {
		if _, err := checkRedirectURI(r); err != nil {
			return fmt.Errorf("mcpauth: client metadata: redirect_uri %q: %w", r, err)
		}
	}

	return nil
}
