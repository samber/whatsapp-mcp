-- Client authentication looks up whether a client holds active tokens when its
-- document is refused (unauthenticated requests reach that lookup), and
-- PurgeUnusedClients runs the same per-client check. Both filter on active = 1,
-- so revoked tokens stay out of the index.
CREATE INDEX auth_tokens_client_id ON auth_tokens (client_id) WHERE active = 1;
