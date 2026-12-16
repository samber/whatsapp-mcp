-- What the user allowed the assistant to do, chosen on the page after pairing:
-- space-separated scopes, "read" and "write". Empty means nothing allowed: a
-- user row exists from the pairing until the choice is saved.
-- Users that existed before this column keep full access.

ALTER TABLE users ADD COLUMN scopes TEXT NOT NULL DEFAULT '';

UPDATE users SET scopes = 'read write';
