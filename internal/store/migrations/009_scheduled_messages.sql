-- Messages a user scheduled with schedule_messages, until they are sent,
-- cancelled, expired or the user is gone. This is the one table that holds
-- message text on disk: the text is sealed with the keyring (AES-256-GCM, bound
-- to this table and column), the chat id is stored in clear like the anchors'.
-- Rows are hard-deleted, never soft-deleted: once a message is sent, cancelled
-- or given up, its text is gone. They go with the user (Store.DeleteUser,
-- deleteUserChildren), when the client that scheduled them ends
-- (Store.DeleteClientScopes, EndOtherClients) and when the sender deletes them.
-- Times are Unix seconds (UTC).
--
-- state is 'pending' until the sender claims the row, then 'sending': a row
-- still 'sending' at start was interrupted, its outcome is unknown, and it is
-- deleted without a resend (at most once).

CREATE TABLE scheduled_messages (
    id         TEXT    NOT NULL PRIMARY KEY,  -- random, handed to the assistant
    user_id    TEXT    NOT NULL,
    client_id  TEXT    NOT NULL,              -- OAuth client that scheduled it: its write scope is checked at send time
    chat_jid   TEXT    NOT NULL,              -- recipient, resolved when scheduled
    text       BLOB    NOT NULL,              -- sealed with the keyring
    ref        TEXT    NOT NULL DEFAULT '',   -- caller's idempotency key, empty when none
    send_at    INTEGER NOT NULL,
    created_at INTEGER NOT NULL,
    state      TEXT    NOT NULL DEFAULT 'pending' CHECK (state IN ('pending', 'sending'))
) STRICT;

CREATE INDEX scheduled_messages_user ON scheduled_messages (user_id, send_at);
CREATE INDEX scheduled_messages_due ON scheduled_messages (state, send_at);
CREATE UNIQUE INDEX scheduled_messages_ref ON scheduled_messages (user_id, ref) WHERE ref <> '';
