-- Times are Unix seconds (UTC).
-- Foreign keys have no ON DELETE action: Store.DeleteUser removes child rows
-- explicitly in one transaction, and the keys reject any row it would orphan.

CREATE TABLE users (
    id           TEXT    PRIMARY KEY,
    -- WhatsApp account JID: personal data, never logged.
    wa_jid       TEXT    NOT NULL UNIQUE,
    -- Linked device JID; NULL until a device is linked.
    device_jid   TEXT,
    created_at   INTEGER NOT NULL,
    last_seen_at INTEGER NOT NULL
) STRICT;

CREATE INDEX users_last_seen_at ON users (last_seen_at);
