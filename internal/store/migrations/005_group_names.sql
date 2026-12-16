-- Per user and joined group, the group's subject and member count: what lets a
-- chat list name a group while the phone is unreachable. Never message text.
-- Rows are hard-deleted with the user (Store.DeleteUser, deleteUserChildren)
-- and when a refresh finds the user left the group.

CREATE TABLE group_names (
    user_id    TEXT    NOT NULL,
    group_jid  TEXT    NOT NULL,
    name       TEXT    NOT NULL,  -- group subject, untrusted third-party text
    members    INTEGER NOT NULL CHECK (members >= 0),
    updated_at INTEGER NOT NULL,  -- row write time, unix seconds
    PRIMARY KEY (user_id, group_jid)
) STRICT;
