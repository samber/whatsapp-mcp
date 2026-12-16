-- A private_key_jwt client whose document also lists none may authenticate
-- without an assertion, as a public client. 1 only with private_key_jwt.
ALTER TABLE auth_clients ADD COLUMN allow_none INTEGER NOT NULL DEFAULT 0 CHECK (allow_none IN (0, 1));

-- Rows cached before this column existed cannot say whether their document
-- listed none: expire them so the next use fetches the document again.
UPDATE auth_clients SET expires_at = 0 WHERE source = 'cimd' AND token_endpoint_auth_method = 'private_key_jwt';
