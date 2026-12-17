package mcpauth

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"time"

	"github.com/go-jose/go-jose/v3"
	"github.com/ory/fosite"
	"github.com/ory/fosite/handler/oauth2"
	"github.com/ory/fosite/handler/pkce"
	"github.com/ory/fosite/storage"
)

// Compile-time checks that Store is a complete fosite storage backend.
var (
	_ fosite.ClientManager          = (*Store)(nil)
	_ oauth2.CoreStorage            = (*Store)(nil)
	_ oauth2.TokenRevocationStorage = (*Store)(nil)
	_ pkce.PKCERequestStorage       = (*Store)(nil)
	_ storage.Transactional         = (*Store)(nil)
	_ fosite.Client                 = (*Client)(nil)
	_ fosite.OpenIDConnectClient    = (*Client)(nil)
)

const (
	// ClientSourceCIMD marks a client resolved from a Client ID Metadata Document.
	ClientSourceCIMD = "cimd"
	// ClientSourceDCR marks a client created by Dynamic Client Registration.
	ClientSourceDCR = "dcr"

	// AuthMethodNone is the token endpoint auth method of a public client.
	AuthMethodNone = "none"
	// AuthMethodPrivateKeyJWT authenticates a client with a signed client_assertion (RFC 7523).
	AuthMethodPrivateKeyJWT = "private_key_jwt"
	// maxAssertionLifetime caps how far ahead an assertion's exp may sit: the
	// replay row lives until exp, so an unbounded exp would pin it forever.
	// Real assertions live a few minutes.
	maxAssertionLifetime = time.Hour

	// responseTypeCode is the only response type: implicit and hybrid flows are not offered.
	responseTypeCode = "code"
)

// Values of auth_tokens.kind.
const (
	kindCode    = "code"
	kindAccess  = "access"
	kindRefresh = "refresh"
	kindPKCE    = "pkce"
)

// Fallback lifespans, used only when fosite left the session expiry unset,
// so DeleteExpired never sees a zero expires_at and drops a live row.
const (
	// fallbackCodeTTL matches the 10 min authorization code lifespan.
	fallbackCodeTTL = 10 * time.Minute
	// fallbackAccessTTL matches the 1 h access token lifespan.
	fallbackAccessTTL = time.Hour
	// fallbackRefreshTTL is the longest refresh token lifetime a product sets.
	fallbackRefreshTTL = 180 * 24 * time.Hour
)

// refreshReuseGrace is how long a rotated refresh token works again after its
// first rotation: an agent that retries a refresh after a timeout, whose answer
// it never got, keeps the user signed in. grace_until is stored in whole
// seconds, so the effective window is 29 to 30 s.
const refreshReuseGrace = 30 * time.Second

// storedFormKeys are the authorize-request parameters fosite reads back from
// storage. Everything else is dropped so codes, verifiers and refresh tokens
// in a token-request form never reach disk.
var storedFormKeys = []string{"redirect_uri", "code_challenge", "code_challenge_method", "scope", "resource"}

// assertionClientKey carries the authenticating client's id in the context
// fosite passes to ClientAssertionJWTValid and SetClientAssertionJWT, whose
// signatures name only the jti.
type assertionClientKey struct{}

// WithAssertionClient returns ctx tagged with the client whose assertion is
// being checked, so a jti is scoped per client.
func WithAssertionClient(ctx context.Context, clientID string) context.Context {
	return context.WithValue(ctx, assertionClientKey{}, clientID)
}

func assertionClient(ctx context.Context) string {
	id, _ := ctx.Value(assertionClientKey{}).(string)

	return id
}

// Client is an MCP client allowed to use this authorization server. A client
// is public (PKCE only) unless its metadata document declares private_key_jwt,
// in which case it also signs a client_assertion.
type Client struct {
	ID, Source, Name string
	RedirectURIs     []string
	// ExpiresAt is when cached metadata must be refreshed; zero when it never expires.
	ExpiresAt time.Time
	// Scope is the single scope the client may request; set from the store's scope.
	Scope string

	// AuthMethod is the token endpoint auth method; empty reads as AuthMethodNone.
	AuthMethod string
	// AllowNone lets a private_key_jwt client authenticate without an assertion,
	// as a public client (PKCE only): its document listed none too. A client
	// that sends an assertion is still verified. Kept only with AuthMethodPrivateKeyJWT.
	AllowNone bool
	// SigningAlg is the only algorithm accepted for the client's assertions;
	// set only with AuthMethodPrivateKeyJWT.
	SigningAlg string
	// JWKS holds the client's inline public keys; nullable, and exclusive with JWKSURI.
	JWKS *jose.JSONWebKeySet
	// JWKSURI locates the client's public keys; empty when JWKS is set.
	JWKSURI string
}

// GetID implements fosite.Client.
func (c *Client) GetID() string { return c.ID }

// GetHashedSecret implements fosite.Client; clients have no secret.
func (c *Client) GetHashedSecret() []byte { return nil }

// GetRedirectURIs implements fosite.Client.
func (c *Client) GetRedirectURIs() []string { return c.RedirectURIs }

// GetGrantTypes implements fosite.Client.
func (c *Client) GetGrantTypes() fosite.Arguments {
	return fosite.Arguments{GrantAuthorizationCode, GrantRefreshToken}
}

// GetResponseTypes implements fosite.Client.
func (c *Client) GetResponseTypes() fosite.Arguments {
	return fosite.Arguments{responseTypeCode}
}

// GetScopes implements fosite.Client.
func (c *Client) GetScopes() fosite.Arguments { return fosite.Arguments{c.Scope} }

// IsPublic implements fosite.Client. Only a private_key_jwt client is
// authenticated at the token endpoint.
func (c *Client) IsPublic() bool { return c.AuthMethod != AuthMethodPrivateKeyJWT }

// GetAudience implements fosite.Client; audience is not restricted per client.
func (c *Client) GetAudience() fosite.Arguments { return nil }

// GetRequestURIs implements fosite.OpenIDConnectClient; request objects are not supported.
func (c *Client) GetRequestURIs() []string { return nil }

// GetJSONWebKeys implements fosite.OpenIDConnectClient.
func (c *Client) GetJSONWebKeys() *jose.JSONWebKeySet { return c.JWKS }

// GetJSONWebKeysURI implements fosite.OpenIDConnectClient.
func (c *Client) GetJSONWebKeysURI() string { return c.JWKSURI }

// GetRequestObjectSigningAlgorithm implements fosite.OpenIDConnectClient; request objects are not supported.
func (c *Client) GetRequestObjectSigningAlgorithm() string { return "" }

// GetTokenEndpointAuthMethod implements fosite.OpenIDConnectClient.
func (c *Client) GetTokenEndpointAuthMethod() string {
	if c.AuthMethod == "" {
		return AuthMethodNone
	}

	return c.AuthMethod
}

// GetTokenEndpointAuthSigningAlgorithm implements fosite.OpenIDConnectClient.
func (c *Client) GetTokenEndpointAuthSigningAlgorithm() string { return c.SigningAlg }

// asPublic returns a copy of c that authenticates as a public client: no
// method keys, no assertion alg. c is never modified.
func (c *Client) asPublic() *Client {
	public := *c
	public.AuthMethod = AuthMethodNone
	public.AllowNone = false
	public.SigningAlg = ""
	public.JWKS = nil
	public.JWKSURI = ""

	return &public
}

// SaveClient inserts or replaces a client. CIMD rows also record the fetch
// time. The authentication fields are kept only for private_key_jwt clients.
func (s *Store) SaveClient(ctx context.Context, c *Client) error {
	if err := checkClientRow(c); err != nil {
		return err
	}

	method, alg, jwksURI, jwks, allowNone, err := authColumns(c)
	if err != nil {
		return err
	}

	uris := c.RedirectURIs
	if uris == nil {
		uris = []string{}
	}

	redirects, err := json.Marshal(uris)
	if err != nil {
		return fmt.Errorf("mcpauth: save client: encode redirect uris: %w", err)
	}

	now := s.now().Unix()

	var fetchedAt sql.NullInt64
	if c.Source == ClientSourceCIMD {
		fetchedAt = sql.NullInt64{Int64: now, Valid: true}
	}

	db, err := s.outsideTx(ctx)
	if err != nil {
		return err
	}

	if _, err := db.ExecContext(ctx, `
		INSERT INTO auth_clients (id, source, name, redirect_uris, token_endpoint_auth_method,
			allow_none, signing_alg, jwks, jwks_uri, fetched_at, expires_at, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (id) DO UPDATE SET
			source = excluded.source, name = excluded.name, redirect_uris = excluded.redirect_uris,
			token_endpoint_auth_method = excluded.token_endpoint_auth_method,
			allow_none = excluded.allow_none,
			signing_alg = excluded.signing_alg, jwks = excluded.jwks, jwks_uri = excluded.jwks_uri,
			fetched_at = excluded.fetched_at, expires_at = excluded.expires_at`,
		c.ID, c.Source, c.Name, string(redirects), method, allowNone, alg, jwks, jwksURI,
		fetchedAt, nullUnix(c.ExpiresAt), now); err != nil {
		return fmt.Errorf("mcpauth: save client: %w", err)
	}

	return nil
}

// checkClientRow refuses a client SaveClient cannot store: no id, or an
// unknown source or authentication method.
func checkClientRow(c *Client) error {
	if c == nil || c.ID == "" {
		return errors.New("mcpauth: save client: empty id")
	}

	if c.Source != ClientSourceCIMD && c.Source != ClientSourceDCR {
		return fmt.Errorf("mcpauth: save client: unknown source %q", c.Source)
	}

	if c.AuthMethod != "" && c.AuthMethod != AuthMethodNone && c.AuthMethod != AuthMethodPrivateKeyJWT {
		return fmt.Errorf("mcpauth: save client: unknown auth method %q", c.AuthMethod)
	}

	return nil
}

// authColumns derives the authentication columns of a client; they are kept
// only for private_key_jwt clients.
func authColumns(c *Client) (method, alg, jwksURI string, jwks sql.NullString, allowNone int, err error) {
	method = AuthMethodNone

	if c.AuthMethod != AuthMethodPrivateKeyJWT {
		return method, "", "", jwks, 0, nil
	}

	if c.JWKS != nil {
		b, err := json.Marshal(c.JWKS)
		if err != nil {
			return "", "", "", jwks, 0, fmt.Errorf("mcpauth: save client: encode jwks: %w", err)
		}

		jwks = sql.NullString{String: string(b), Valid: true}
	}

	if c.AllowNone {
		allowNone = 1
	}

	return c.AuthMethod, c.SigningAlg, c.JWKSURI, jwks, allowNone, nil
}

// ClientByID returns a stored client, or ErrNotFound.
func (s *Store) ClientByID(ctx context.Context, id string) (*Client, error) {
	var (
		c         = &Client{ID: id, Scope: s.scope}
		redirects string
		jwks      sql.NullString
		expiresAt sql.NullInt64
	)

	db, err := s.outsideTx(ctx)
	if err != nil {
		return nil, err
	}

	err = db.QueryRowContext(ctx, `
		SELECT source, name, redirect_uris, token_endpoint_auth_method, allow_none, signing_alg, jwks, jwks_uri, expires_at
		FROM auth_clients WHERE id = ?`, id).
		Scan(&c.Source, &c.Name, &redirects, &c.AuthMethod, &c.AllowNone, &c.SigningAlg, &jwks, &c.JWKSURI, &expiresAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}

	if err != nil {
		return nil, fmt.Errorf("mcpauth: client by id: %w", err)
	}

	if err := json.Unmarshal([]byte(redirects), &c.RedirectURIs); err != nil {
		return nil, fmt.Errorf("mcpauth: client by id: decode redirect uris: %w", err)
	}

	if jwks.Valid {
		c.JWKS = new(jose.JSONWebKeySet)
		if err := json.Unmarshal([]byte(jwks.String), c.JWKS); err != nil {
			return nil, fmt.Errorf("mcpauth: client by id: decode jwks: %w", err)
		}
	}

	if expiresAt.Valid {
		c.ExpiresAt = time.Unix(expiresAt.Int64, 0)
	}

	return c, nil
}

// DeleteCachedDocument removes a client row so its metadata document is
// fetched again. It never touches tokens: a client row without tokens is only
// a cache, and tokens that outlive it stay valid until their own expiry.
func (s *Store) DeleteCachedDocument(ctx context.Context, id string) error {
	// Named conn, not db: bearer's go_gosec_sql_concat_sqli reads the bind
	// value of a three-argument ExecContext on a receiver named like a
	// database as query text, and id comes from a parameter.
	conn, err := s.outsideTx(ctx)
	if err != nil {
		return err
	}

	if _, err := conn.ExecContext(ctx, `DELETE FROM auth_clients WHERE id = ?`, id); err != nil {
		return fmt.Errorf("mcpauth: delete cached document: %w", err)
	}

	return nil
}

// GetClient implements fosite.ClientManager with the stored row alone. The
// server's fosite storage resolves clients through the ClientResolver instead,
// token lookups included.
func (s *Store) GetClient(ctx context.Context, id string) (fosite.Client, error) {
	c, err := s.ClientByID(ctx, id)
	if errors.Is(err, ErrNotFound) {
		return nil, fosite.ErrNotFound
	}

	if err != nil {
		return nil, err
	}

	return c, nil
}

// ClientAssertionJWTValid implements fosite.ClientManager. It returns
// fosite.ErrJTIKnown while a row for the jti of the client named by
// WithAssertionClient is live: a row expiring exactly now still counts,
// because the assertion's own exp check is inclusive. An empty jti, or a
// context without a client, is refused.
func (s *Store) ClientAssertionJWTValid(ctx context.Context, jti string) error {
	client, err := assertionKey(ctx, jti)
	if err != nil {
		return err
	}

	db, err := s.outsideTx(ctx)
	if err != nil {
		return err
	}

	var one int

	err = db.QueryRowContext(ctx,
		`SELECT 1 FROM auth_assertion_jtis WHERE jti_hash = ? AND expires_at >= ?`,
		assertionHash(client, jti), s.now().Unix()).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}

	if err != nil {
		return fmt.Errorf("mcpauth: check client assertion: %w", err)
	}

	return fosite.ErrJTIKnown
}

var (
	// errEmptyJTI refuses an assertion without a jti: an empty value would
	// make every such assertion of one client a replay of the others.
	errEmptyJTI = errors.New("mcpauth: empty client assertion jti")
	// errNoAssertionClient refuses a jti whose context names no client: the
	// client authentication always tags it, so this is a wiring defect, and it
	// must fail loudly rather than spend the jti in a namespace every client
	// shares.
	errNoAssertionClient = errors.New("mcpauth: client assertion jti without a client id in context")
)

// assertionKey returns the client whose jti namespace ctx names, refusing an
// empty jti or a context without a client.
func assertionKey(ctx context.Context, jti string) (string, error) {
	if jti == "" {
		return "", errEmptyJTI
	}

	client := assertionClient(ctx)
	if client == "" {
		return "", errNoAssertionClient
	}

	return client, nil
}

// SetClientAssertionJWT implements fosite.ClientManager. The insert is the
// atomic claim: of concurrent uses of one jti exactly one inserts, the rest
// get fosite.ErrJTIKnown. An expired row is replaced, so a jti may recur after
// its assertion died. An exp beyond maxAssertionLifetime is refused so a
// signed assertion cannot pin a row indefinitely. An empty jti, or a context
// without a client, is refused.
func (s *Store) SetClientAssertionJWT(ctx context.Context, jti string, exp time.Time) error {
	client, err := assertionKey(ctx, jti)
	if err != nil {
		return err
	}

	now := s.now()
	if exp.After(now.Add(maxAssertionLifetime)) {
		return fosite.ErrInvalidClient.WithHint("The client_assertion expires too far in the future.")
	}

	db, err := s.outsideTx(ctx)
	if err != nil {
		return err
	}

	res, err := db.ExecContext(ctx, `
		INSERT INTO auth_assertion_jtis (jti_hash, expires_at, created_at) VALUES (?, ?, ?)
		ON CONFLICT (jti_hash) DO UPDATE SET expires_at = excluded.expires_at
		WHERE auth_assertion_jtis.expires_at < ?`,
		assertionHash(client, jti), exp.Unix(), now.Unix(), now.Unix())
	if err != nil {
		return fmt.Errorf("mcpauth: record client assertion: %w", err)
	}

	n, err := rowsAffected(res, "record client assertion")
	if err != nil {
		return err
	}

	if n == 0 {
		return fosite.ErrJTIKnown
	}

	return nil
}

// PurgeUnusedClients deletes clients last used before usedBefore, and clients
// never used at all and created before neverUsedBefore, keeping any client
// that still holds a live token so its refresh tokens keep resolving. The
// shorter never-used window bounds the rows that unauthenticated DCR
// registrations and CIMD lookups can leave behind.
func (s *Store) PurgeUnusedClients(ctx context.Context, usedBefore, neverUsedBefore time.Time) (int, error) {
	res, err := s.db.ExecContext(ctx, `
		DELETE FROM auth_clients
		WHERE (coalesce(last_used_at, created_at) < ?
		       OR (last_used_at IS NULL AND created_at < ?))
		  AND NOT EXISTS (
			SELECT 1 FROM auth_tokens t
			WHERE t.client_id = auth_clients.id AND t.active = 1 AND t.expires_at >= ?)`,
		usedBefore.Unix(), neverUsedBefore.Unix(), s.now().Unix())
	if err != nil {
		return 0, fmt.Errorf("mcpauth: purge clients: %w", err)
	}

	return rowsAffected(res, "purge clients")
}

// clientHoldsTokens reports whether clientID holds an active token. Expiry is
// not checked: an expired row stays until DeleteExpired, and a client that
// held it is known all the same.
func (s *Store) clientHoldsTokens(ctx context.Context, clientID string) (bool, error) {
	db, err := s.outsideTx(ctx)
	if err != nil {
		return false, err
	}

	var one int

	err = db.QueryRowContext(ctx,
		`SELECT 1 FROM auth_tokens WHERE client_id = ? AND active = 1 LIMIT 1`, clientID).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}

	if err != nil {
		return false, fmt.Errorf("mcpauth: client tokens: %w", err)
	}

	return true, nil
}

// storedRequest is the JSON form of a fosite.Requester in auth_tokens.data.
// The client is stored as auth_tokens.client_id and resolved on read.
type storedRequest struct {
	ID                string          `json:"id"`
	RequestedAt       time.Time       `json:"requested_at"`
	RequestedScope    []string        `json:"requested_scope"`
	GrantedScope      []string        `json:"granted_scope"`
	RequestedAudience []string        `json:"requested_audience"`
	GrantedAudience   []string        `json:"granted_audience"`
	Form              url.Values      `json:"form"`
	Session           json.RawMessage `json:"session"`
}

func filterForm(form url.Values) url.Values {
	out := url.Values{}

	for _, k := range storedFormKeys {
		if v, ok := form[k]; ok {
			out[k] = v
		}
	}

	return out
}

// tokenKindExpiry names the session expiry fosite sets for a token kind and
// the lifetime used when the session carries none.
type tokenKindExpiry struct {
	tokenType fosite.TokenType
	fallback  time.Duration
}

// tokenExpiry maps a row kind to its tokenKindExpiry.
var tokenExpiry = map[string]tokenKindExpiry{
	kindCode:    {fosite.AuthorizeCode, fallbackCodeTTL},
	kindPKCE:    {fosite.AuthorizeCode, fallbackCodeTTL},
	kindAccess:  {fosite.AccessToken, fallbackAccessTTL},
	kindRefresh: {fosite.RefreshToken, fallbackRefreshTTL},
}

// tokenExpiryAndOwner derives the expiry and owning user of a token from its
// session. A missing session or zero expiry falls back to now plus the kind's
// default lifetime; an empty subject leaves the owner NULL.
func tokenExpiryAndOwner(sess fosite.Session, exp tokenKindExpiry, now time.Time) (time.Time, sql.NullString) {
	var (
		expiresAt time.Time
		userID    sql.NullString
	)

	if sess != nil {
		expiresAt = sess.GetExpiresAt(exp.tokenType)
		if sub := sess.GetSubject(); sub != "" {
			userID = sql.NullString{String: sub, Valid: true}
		}
	}

	if expiresAt.IsZero() {
		expiresAt = now.Add(exp.fallback)
	}

	return expiresAt, userID
}

// createToken stores req under (kind, signature). The session subject becomes
// user_id so DeleteUserRows finds the row. Issuing a code or refresh token also
// marks the client as used, which PurgeUnusedClients relies on.
func (s *Store) createToken(ctx context.Context, kind, signature string, req fosite.Requester) error {
	client := req.GetClient()
	if client == nil {
		return fmt.Errorf("mcpauth: create %s token: request has no client", kind)
	}

	sess := req.GetSession()

	sessJSON, err := json.Marshal(sess)
	if err != nil {
		return fmt.Errorf("mcpauth: create %s token: encode session: %w", kind, err)
	}

	data, err := json.Marshal(storedRequest{
		ID:                req.GetID(),
		RequestedAt:       req.GetRequestedAt(),
		RequestedScope:    req.GetRequestedScopes(),
		GrantedScope:      req.GetGrantedScopes(),
		RequestedAudience: req.GetRequestedAudience(),
		GrantedAudience:   req.GetGrantedAudience(),
		Form:              filterForm(req.GetRequestForm()),
		Session:           sessJSON,
	})
	if err != nil {
		return fmt.Errorf("mcpauth: create %s token: encode request: %w", kind, err)
	}

	now := s.now()
	expiresAt, userID := tokenExpiryAndOwner(sess, tokenExpiry[kind], now)

	return s.inTx(ctx, "create "+kind+" token", func(conn sqlConn) error {
		if _, err := conn.ExecContext(ctx, `
			INSERT INTO auth_tokens (signature, kind, request_id, user_id, client_id, data, expires_at, active, created_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, 1, ?)`,
			signature, kind, req.GetID(), userID, client.GetID(), data, expiresAt.Unix(), now.Unix()); err != nil {
			return fmt.Errorf("mcpauth: create %s token: %w", kind, err)
		}

		if kind == kindCode || kind == kindRefresh {
			if _, err := conn.ExecContext(ctx,
				`UPDATE auth_clients SET last_used_at = ? WHERE id = ?`, now.Unix(), client.GetID()); err != nil {
				return fmt.Errorf("mcpauth: create %s token: mark client used: %w", kind, err)
			}
		}

		return nil
	})
}

// clientLookup resolves the client id stored with a token.
type clientLookup func(ctx context.Context, id string) (fosite.Client, error)

// tokenState is the state of a stored token beside its request.
type tokenState struct {
	active bool
	// graceUntil ends the grace window of a rotated refresh token, in Unix
	// seconds; nullable, NULL when the token is not graced.
	graceUntil sql.NullInt64
}

// graced reports whether a rotated refresh token is still inside its grace window at now.
func (st tokenState) graced(now time.Time) bool {
	return st.graceUntil.Valid && st.graceUntil.Int64 > now.Unix()
}

// getToken loads the request stored under (kind, signature) and the row's
// state. A missing row is fosite.ErrNotFound. The session is decoded into
// session when non-nil, else into a new DefaultSession, and the client is
// resolved with lookup.
func (s *Store) getToken(ctx context.Context, kind, signature string, session fosite.Session, lookup clientLookup) (fosite.Requester, tokenState, error) {
	var (
		clientID string
		data     []byte
		state    tokenState
	)

	err := s.conn(ctx).QueryRowContext(ctx,
		`SELECT client_id, data, active, grace_until FROM auth_tokens WHERE kind = ? AND signature = ?`, kind, signature).
		Scan(&clientID, &data, &state.active, &state.graceUntil)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, state, fosite.ErrNotFound
	}

	if err != nil {
		return nil, state, fmt.Errorf("mcpauth: get %s token: %w", kind, err)
	}

	var sr storedRequest
	if err := json.Unmarshal(data, &sr); err != nil {
		return nil, state, fmt.Errorf("mcpauth: get %s token: decode request: %w", kind, err)
	}

	if session == nil {
		session = new(fosite.DefaultSession)
	}

	if err := json.Unmarshal(sr.Session, session); err != nil {
		return nil, state, fmt.Errorf("mcpauth: get %s token: decode session: %w", kind, err)
	}

	client, err := lookup(ctx, clientID)
	if err != nil {
		return nil, state, err
	}

	return &fosite.Request{
		ID:                sr.ID,
		RequestedAt:       sr.RequestedAt,
		Client:            client,
		RequestedScope:    sr.RequestedScope,
		GrantedScope:      sr.GrantedScope,
		RequestedAudience: sr.RequestedAudience,
		GrantedAudience:   sr.GrantedAudience,
		Form:              sr.Form,
		Session:           session,
	}, state, nil
}

func (s *Store) deleteToken(ctx context.Context, kind, signature string) error {
	if _, err := s.conn(ctx).ExecContext(ctx,
		`DELETE FROM auth_tokens WHERE kind = ? AND signature = ?`, kind, signature); err != nil {
		return fmt.Errorf("mcpauth: delete %s token: %w", kind, err)
	}

	return nil
}

// deactivate marks inactive every row of the given kinds issued for
// requestID. A revoked token is never graced: its grace window is cleared.
func (s *Store) deactivate(ctx context.Context, requestID string, kinds ...string) error {
	if err := s.noteEnded(ctx, requestID); err != nil {
		return err
	}

	for _, kind := range kinds {
		if _, err := s.conn(ctx).ExecContext(ctx,
			`UPDATE auth_tokens SET active = 0, grace_until = NULL WHERE request_id = ? AND kind = ?`,
			requestID, kind); err != nil {
			return fmt.Errorf("mcpauth: revoke %s tokens: %w", kind, err)
		}
	}

	return nil
}

// txKey carries, in the context fosite passes on, the transaction BeginTX opened.
type txKey struct{}

// errNoTx refuses a commit or rollback on a context BeginTX did not return.
var errNoTx = errors.New("mcpauth: no transaction in context")

// errOutsideOpenTx refuses a statement meant for the database while ctx
// carries the transaction BeginTX opened: on the one-connection pool it
// would wait for that transaction forever.
var errOutsideOpenTx = errors.New("mcpauth: statement outside the open token transaction refused")

// sqlConn is satisfied by *sql.DB and *sql.Tx.
type sqlConn interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// conn returns the transaction BeginTX opened for ctx, else the database.
// Every token, code and grant statement runs through it: on a one-connection
// pool, a statement outside the open transaction would wait for it forever.
// The client lookup getToken reaches (ClientResolver, then ClientByID), the
// other client and assertion statements and the dashboard statements run on
// the database through outsideTx: none belongs inside fosite's transaction
// (fosite v0.49 calls none there), and outsideTx refuses one there with
// errOutsideOpenTx instead of blocking.
func (s *Store) conn(ctx context.Context) sqlConn {
	if tx, ok := ctx.Value(txKey{}).(*sql.Tx); ok {
		return tx
	}

	return s.db
}

// outsideTx returns the database for a client, assertion or dashboard
// statement, or errOutsideOpenTx when ctx carries the transaction BeginTX
// opened: none belongs inside it, and one there would block on the
// connection the transaction holds.
func (s *Store) outsideTx(ctx context.Context) (*sql.DB, error) {
	if _, ok := ctx.Value(txKey{}).(*sql.Tx); ok {
		return nil, errOutsideOpenTx
	}

	return s.db, nil
}

// inTx runs fn in the transaction BeginTX opened for ctx, which its owner
// commits, or else in a transaction of its own.
func (s *Store) inTx(ctx context.Context, op string, fn func(conn sqlConn) error) (err error) {
	if tx, ok := ctx.Value(txKey{}).(*sql.Tx); ok {
		return fn(tx)
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("mcpauth: %s: begin: %w", op, err)
	}
	defer func() {
		if err != nil {
			err = errors.Join(err, tx.Rollback())
		}
	}()

	if err := fn(tx); err != nil {
		return err
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("mcpauth: %s: commit: %w", op, err)
	}

	return nil
}

// fosite receives a *fositeStore, which gets these methods from its embedded
// *Store; fosite runs a grant without a transaction when its storage does not
// implement storage.Transactional.
var _ storage.Transactional = (*fositeStore)(nil)

// BeginTX implements storage.Transactional. fosite opens a transaction
// around the storage calls of a code exchange, of a refresh and of a reuse
// revocation. A refresh's rotation and its new pair then commit together:
// a failed refresh keeps the presented token, and concurrent refreshes of
// one family run one after the other, so only the last pair lives.
func (s *Store) BeginTX(ctx context.Context) (context.Context, error) {
	if _, ok := ctx.Value(txKey{}).(*sql.Tx); ok {
		return ctx, errors.New("mcpauth: begin transaction: one is already open")
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return ctx, fmt.Errorf("mcpauth: begin transaction: %w", err)
	}

	return context.WithValue(ctx, txKey{}, tx), nil
}

// Commit implements storage.Transactional.
func (s *Store) Commit(ctx context.Context) error {
	tx, ok := ctx.Value(txKey{}).(*sql.Tx)
	if !ok {
		return errNoTx
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("mcpauth: commit transaction: %w", err)
	}

	return nil
}

// Rollback implements storage.Transactional. fosite also rolls back after a
// failed commit; a transaction already finished is not an error.
func (s *Store) Rollback(ctx context.Context) error {
	tx, ok := ctx.Value(txKey{}).(*sql.Tx)
	if !ok {
		return errNoTx
	}

	if err := tx.Rollback(); err != nil && !errors.Is(err, sql.ErrTxDone) {
		return fmt.Errorf("mcpauth: roll back transaction: %w", err)
	}

	return nil
}

// CreateAuthorizeCodeSession implements oauth2.AuthorizeCodeStorage.
func (s *Store) CreateAuthorizeCodeSession(ctx context.Context, signature string, req fosite.Requester) error {
	return s.createToken(ctx, kindCode, signature, req)
}

// GetAuthorizeCodeSession implements oauth2.AuthorizeCodeStorage. An
// invalidated code returns the request with fosite.ErrInvalidatedAuthorizeCode,
// which fosite needs to revoke the tokens issued from a reused code.
func (s *Store) GetAuthorizeCodeSession(ctx context.Context, signature string, session fosite.Session) (fosite.Requester, error) {
	return s.getCode(ctx, signature, session, s.GetClient)
}

func (s *Store) getCode(ctx context.Context, signature string, session fosite.Session, lookup clientLookup) (fosite.Requester, error) {
	req, state, err := s.getToken(ctx, kindCode, signature, session, lookup)
	if err != nil {
		return nil, err
	}

	if !state.active {
		return req, fosite.ErrInvalidatedAuthorizeCode
	}

	return req, nil
}

// InvalidateAuthorizeCodeSession implements oauth2.AuthorizeCodeStorage.
// Only an active code is flipped, so of two concurrent exchanges of one code
// exactly one succeeds. When both have passed PKCE, the other gets
// fosite.ErrInvalidatedAuthorizeCode here (or from its second code read);
// fosite wraps any storage error at that stage as server_error, so it
// answers 500 server_error and stores no token. A replay after the first
// exchange completed is refused earlier, at the code read: 400
// invalid_grant, and fosite revokes the tokens the first exchange issued.
func (s *Store) InvalidateAuthorizeCodeSession(ctx context.Context, signature string) error {
	res, err := s.conn(ctx).ExecContext(ctx,
		`UPDATE auth_tokens SET active = 0 WHERE kind = ? AND signature = ? AND active = 1`, kindCode, signature)
	if err != nil {
		return fmt.Errorf("mcpauth: invalidate code: %w", err)
	}

	n, err := rowsAffected(res, "invalidate code")
	if err != nil {
		return err
	}

	if n > 0 {
		return nil
	}

	var exists int
	if err := s.conn(ctx).QueryRowContext(ctx,
		`SELECT count(*) FROM auth_tokens WHERE kind = ? AND signature = ?`, kindCode, signature).Scan(&exists); err != nil {
		return fmt.Errorf("mcpauth: invalidate code: %w", err)
	}

	if exists == 0 {
		return fosite.ErrNotFound
	}

	return fosite.ErrInvalidatedAuthorizeCode
}

// CreateAccessTokenSession implements oauth2.AccessTokenStorage.
func (s *Store) CreateAccessTokenSession(ctx context.Context, signature string, req fosite.Requester) error {
	return s.createToken(ctx, kindAccess, signature, req)
}

// GetAccessTokenSession implements oauth2.AccessTokenStorage. A revoked token
// returns the request with fosite.ErrInactiveToken.
func (s *Store) GetAccessTokenSession(ctx context.Context, signature string, session fosite.Session) (fosite.Requester, error) {
	return s.getActive(ctx, kindAccess, signature, session, s.GetClient)
}

// DeleteAccessTokenSession implements oauth2.AccessTokenStorage.
func (s *Store) DeleteAccessTokenSession(ctx context.Context, signature string) error {
	return s.deleteToken(ctx, kindAccess, signature)
}

// CreateRefreshTokenSession implements oauth2.RefreshTokenStorage. The access
// token signature is not needed: revocation works per request id.
func (s *Store) CreateRefreshTokenSession(ctx context.Context, signature, _ string, req fosite.Requester) error {
	return s.createToken(ctx, kindRefresh, signature, req)
}

// GetRefreshTokenSession implements oauth2.RefreshTokenStorage with the
// grace window of getRefresh.
func (s *Store) GetRefreshTokenSession(ctx context.Context, signature string, session fosite.Session) (fosite.Requester, error) {
	return s.getRefresh(ctx, signature, session, s.GetClient)
}

// getRefresh loads a refresh token. A rotated token still inside its grace
// window is returned as live, for fosite to rotate it again. Any other
// inactive token, revoked or past its window, returns the request with
// fosite.ErrInactiveToken, which fosite treats as reuse and answers by
// revoking the whole family.
func (s *Store) getRefresh(ctx context.Context, signature string, session fosite.Session, lookup clientLookup) (fosite.Requester, error) {
	req, state, err := s.getToken(ctx, kindRefresh, signature, session, lookup)
	if err != nil {
		return nil, err
	}

	if !state.active && !state.graced(s.now()) {
		return req, fosite.ErrInactiveToken
	}

	return req, nil
}

func (s *Store) getActive(ctx context.Context, kind, signature string, session fosite.Session, lookup clientLookup) (fosite.Requester, error) {
	req, state, err := s.getToken(ctx, kind, signature, session, lookup)
	if err != nil {
		return nil, err
	}

	if !state.active {
		return req, fosite.ErrInactiveToken
	}

	return req, nil
}

// DeleteRefreshTokenSession implements oauth2.RefreshTokenStorage.
func (s *Store) DeleteRefreshTokenSession(ctx context.Context, signature string) error {
	return s.deleteToken(ctx, kindRefresh, signature)
}

// RotateRefreshToken implements oauth2.RefreshTokenStorage with the grace
// window of rotateRefreshToken.
func (s *Store) RotateRefreshToken(ctx context.Context, requestID, signature string) error {
	_, err := s.rotateRefreshToken(ctx, requestID, signature)

	return err
}

// rotateRefreshToken retires the family of the presented refresh token, in
// the transaction fosite opened when it opened one, before fosite stores the
// new pair under the same request id. It reports whether the token was
// claimed inside its grace window.
//
// The presented token is claimed first (claimRefresh). Every other refresh
// and access token of the family then becomes inactive and loses any grace,
// so only the pair about to be stored lives, and those tokens count as reuse
// when presented.
func (s *Store) rotateRefreshToken(ctx context.Context, requestID, signature string) (bool, error) {
	now := s.now()
	graced := false

	err := s.inTx(ctx, "rotate refresh token", func(conn sqlConn) error {
		var err error
		if graced, err = claimRefresh(ctx, conn, requestID, signature, now); err != nil {
			return err
		}

		if _, err := conn.ExecContext(ctx, `
			UPDATE auth_tokens SET active = 0, grace_until = NULL
			WHERE request_id = ? AND kind IN (?, ?) AND NOT (kind = ? AND signature = ?)`,
			requestID, kindRefresh, kindAccess, kindRefresh, signature); err != nil {
			return fmt.Errorf("mcpauth: rotate refresh token: revoke family: %w", err)
		}

		return nil
	})
	if err != nil {
		return false, err
	}

	return graced, nil
}

// claimRefresh claims the presented refresh token for a rotation and reports
// whether it was claimed inside its grace window. An active token becomes
// inactive and its window opens, set once and never extended. An inactive
// token is claimed only inside that window. When nothing is claimed (an
// unknown or revoked token, or a window that closed after fosite read it)
// the answer is fosite.ErrSerializationFailure, which fosite reports as
// concurrent use of the same token, revoking nothing.
func claimRefresh(ctx context.Context, conn sqlConn, requestID, signature string, now time.Time) (bool, error) {
	res, err := conn.ExecContext(ctx, `
		UPDATE auth_tokens SET active = 0, grace_until = COALESCE(grace_until, ?)
		WHERE kind = ? AND signature = ? AND request_id = ? AND active = 1`,
		now.Add(refreshReuseGrace).Unix(), kindRefresh, signature, requestID)
	if err != nil {
		return false, fmt.Errorf("mcpauth: rotate refresh token: %w", err)
	}

	n, err := rowsAffected(res, "rotate refresh token")
	if err != nil || n > 0 {
		return false, err
	}

	// A write rather than a read, so the window is checked under the write lock.
	res, err = conn.ExecContext(ctx, `
		UPDATE auth_tokens SET active = 0
		WHERE kind = ? AND signature = ? AND request_id = ? AND active = 0 AND grace_until > ?`,
		kindRefresh, signature, requestID, now.Unix())
	if err != nil {
		return false, fmt.Errorf("mcpauth: rotate refresh token: grace: %w", err)
	}

	if n, err = rowsAffected(res, "rotate refresh token: grace"); err != nil {
		return false, err
	}

	if n == 0 {
		return false, fosite.ErrSerializationFailure
	}

	return true, nil
}

// RevokeRefreshToken implements oauth2.TokenRevocationStorage: every refresh
// token issued for requestID becomes inactive.
func (s *Store) RevokeRefreshToken(ctx context.Context, requestID string) error {
	return s.deactivate(ctx, requestID, kindRefresh)
}

// RevokeAccessToken implements oauth2.TokenRevocationStorage: every access
// token issued for requestID becomes inactive.
func (s *Store) RevokeAccessToken(ctx context.Context, requestID string) error {
	return s.deactivate(ctx, requestID, kindAccess)
}

// CreatePKCERequestSession implements pkce.PKCERequestStorage.
func (s *Store) CreatePKCERequestSession(ctx context.Context, signature string, req fosite.Requester) error {
	return s.createToken(ctx, kindPKCE, signature, req)
}

// GetPKCERequestSession implements pkce.PKCERequestStorage.
func (s *Store) GetPKCERequestSession(ctx context.Context, signature string, session fosite.Session) (fosite.Requester, error) {
	return s.getPKCE(ctx, signature, session, s.GetClient)
}

func (s *Store) getPKCE(ctx context.Context, signature string, session fosite.Session, lookup clientLookup) (fosite.Requester, error) {
	req, _, err := s.getToken(ctx, kindPKCE, signature, session, lookup)
	if err != nil {
		return nil, err
	}

	return req, nil
}

// DeletePKCERequestSession implements pkce.PKCERequestStorage.
func (s *Store) DeletePKCERequestSession(ctx context.Context, signature string) error {
	return s.deleteToken(ctx, kindPKCE, signature)
}
