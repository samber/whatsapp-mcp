-- What a user allowed each MCP client to do, chosen on the page after pairing:
-- space-separated scopes, "read" and "write". One row per user and client, so
-- Claude and ChatGPT can hold different choices on the same linked phone.
-- Empty scopes mean nothing allowed. Times are Unix seconds (UTC).
-- updated_at is the last pairing that saved the row: a client that has not
-- exchanged its code yet counts as connected for a short while
-- (Store.HoldsOtherClient).
-- Rows are hard-deleted, never soft-deleted: the privacy text promises the
-- data is gone at unlink. They go with the user (Store.DeleteUser,
-- deleteUserChildren) and when the client's last token is gone
-- (Store.DeleteClientScopes).

CREATE TABLE user_clients (
    user_id    TEXT    NOT NULL,
    client_id  TEXT    NOT NULL,  -- OAuth client id: a CIMD document URL or a DCR id
    scopes     TEXT    NOT NULL DEFAULT '',
    created_at INTEGER NOT NULL,
    updated_at INTEGER NOT NULL,
    PRIMARY KEY (user_id, client_id)
) STRICT;

-- Every client that holds a token keeps what its user allowed before this
-- table: the user-wide choice becomes that client's choice.
INSERT INTO user_clients (user_id, client_id, scopes, created_at, updated_at)
SELECT DISTINCT t.user_id, t.client_id, u.scopes, u.created_at, u.last_seen_at
FROM auth_tokens t JOIN users u ON u.id = t.user_id
WHERE t.client_id <> '';

-- The user-wide column is replaced by user_clients.
ALTER TABLE users DROP COLUMN scopes;
