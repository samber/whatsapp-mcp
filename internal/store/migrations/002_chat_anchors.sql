-- Per user and chat, the newest message's coordinates: what a history request
-- needs as its anchor. Never text, names or media. Times are Unix seconds (UTC).
-- Rows are hard-deleted with the user (Store.DeleteUser, deleteUserChildren).

CREATE TABLE chat_anchors (
    user_id    TEXT    NOT NULL,
    chat_jid   TEXT    NOT NULL,
    msg_id     TEXT    NOT NULL,
    from_me    INTEGER NOT NULL CHECK (from_me IN (0, 1)),
    ts         INTEGER NOT NULL,  -- last message time, unix seconds
    updated_at INTEGER NOT NULL,  -- row write time, unix seconds
    PRIMARY KEY (user_id, chat_jid)
) STRICT;

-- Leads with user_id, then ts: cap eviction and newest-first listing.
CREATE INDEX chat_anchors_user_ts ON chat_anchors (user_id, ts);
