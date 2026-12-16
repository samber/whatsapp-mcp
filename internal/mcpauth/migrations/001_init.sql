-- Times are Unix seconds (UTC). Tables are prefixed auth_ and hold no
-- reference to the app's tables: user_id is an opaque owner id. There is no
-- ON DELETE action anywhere; DeleteUserRows removes a user's rows explicitly.

CREATE TABLE auth_clients (
    id                         TEXT    PRIMARY KEY,
    source                     TEXT    NOT NULL CHECK (source IN ('cimd', 'dcr')),
    name                       TEXT    NOT NULL,
    -- JSON array of strings.
    redirect_uris              TEXT    NOT NULL CHECK (json_valid(redirect_uris)),
    token_endpoint_auth_method TEXT    NOT NULL CHECK (token_endpoint_auth_method IN ('none', 'private_key_jwt')),
    -- Only with private_key_jwt.
    signing_alg                TEXT    NOT NULL,
    -- JSON key set; NULL when the client has none inline.
    jwks                       TEXT    CHECK (jwks IS NULL OR json_valid(jwks)),
    jwks_uri                   TEXT    NOT NULL,
    fetched_at                 INTEGER,
    -- NULL when the row never needs a refresh.
    expires_at                 INTEGER,
    last_used_at               INTEGER,
    created_at                 INTEGER NOT NULL
) STRICT;

CREATE INDEX auth_clients_last_used_at ON auth_clients (last_used_at);

-- fosite keys PKCE sessions by the authorization code signature, so one
-- signature can appear under two kinds: the key is (kind, signature).
CREATE TABLE auth_tokens (
    signature   TEXT    NOT NULL,
    kind        TEXT    NOT NULL CHECK (kind IN ('code', 'access', 'refresh', 'pkce')),
    request_id  TEXT    NOT NULL,
    -- NULL until the session is bound to a user.
    user_id     TEXT,
    client_id   TEXT    NOT NULL,
    data        BLOB    NOT NULL,
    expires_at  INTEGER NOT NULL,
    active      INTEGER NOT NULL DEFAULT 1,
    -- Refresh rows only: an inactive token presented before this time is
    -- claimed again (the grace window, set at its first rotation and never
    -- extended). NULL when the token is not graced; revocation clears it.
    grace_until INTEGER,
    created_at  INTEGER NOT NULL,
    PRIMARY KEY (kind, signature)
) STRICT;

CREATE INDEX auth_tokens_request_id ON auth_tokens (request_id);
CREATE INDEX auth_tokens_user_id ON auth_tokens (user_id);
CREATE INDEX auth_tokens_expires_at ON auth_tokens (expires_at);

-- An in-flight authorization between the package's /authorize and the
-- upstream callback. kind names the step; data is the package's state and
-- app_data is the app's own blob, dropped with the row.
CREATE TABLE auth_pending (
    id         TEXT    PRIMARY KEY,
    kind       TEXT    NOT NULL,
    data       BLOB    NOT NULL,
    app_data   BLOB,
    expires_at INTEGER NOT NULL,
    created_at INTEGER NOT NULL
) STRICT;

CREATE INDEX auth_pending_expires_at ON auth_pending (expires_at);

-- Seen client_assertion ids (RFC 7523 jti), so a signed assertion works once.
-- jti_hash is sha256(client_id || 0x00 || jti): fixed size, scoped per client,
-- and the raw value never rests on disk. expires_at is the assertion's own exp.
CREATE TABLE auth_assertion_jtis (
    jti_hash   BLOB    PRIMARY KEY,
    expires_at INTEGER NOT NULL,
    created_at INTEGER NOT NULL
) STRICT;

CREATE INDEX auth_assertion_jtis_expires_at ON auth_assertion_jtis (expires_at);
