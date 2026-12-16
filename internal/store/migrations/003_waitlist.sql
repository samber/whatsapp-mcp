-- Emails left on the pairing page while sending is disabled, to be contacted
-- once when it is available. Not linked to a user or a WhatsApp id. Times are
-- Unix seconds (UTC). Rows older than 365 days are purged daily.

CREATE TABLE waitlist (
    email      TEXT    PRIMARY KEY,
    created_at INTEGER NOT NULL
) STRICT;
