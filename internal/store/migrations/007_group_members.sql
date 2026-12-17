-- Per user and joined group, the members of the group: id, name, phone number
-- and admin flag. Personal data of third parties, never message text.
-- Rows are hard-deleted with the user (Store.DeleteUser, deleteUserChildren)
-- and when a refresh finds the user left the group (ReplaceGroupNames).

CREATE TABLE group_members (
    user_id    TEXT    NOT NULL,
    group_jid  TEXT    NOT NULL,
    member_jid TEXT    NOT NULL,
    name       TEXT    NOT NULL,  -- contact or push name, untrusted third-party text, may be empty
    number     TEXT    NOT NULL,  -- E.164 with a leading +, empty when unknown
    admin      INTEGER NOT NULL CHECK (admin IN (0, 1)),
    updated_at INTEGER NOT NULL,  -- row write time, unix seconds
    PRIMARY KEY (user_id, group_jid, member_jid)
) STRICT;
