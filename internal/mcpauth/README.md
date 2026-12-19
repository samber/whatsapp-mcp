# mcpauth

OAuth 2.1 authorization server for remote MCP servers. Imports only the standard library and third-party modules; no other package of the host module.

## The standard

- Clients: CIMD (`https` client id URL) or DCR (`POST /oauth/register`, opt-in); public (`none`) or `private_key_jwt`.
- PKCE S256 on every code; exact redirect URI match apart from the host's case and the loopback port. A code works once: a second exchange answers `invalid_grant` and revokes the tokens the first one issued.
- Redirect URIs (DCR, CIMD documents, authorization requests): `https`; `http` on a loopback host; private-use schemes with or without a dot, except `javascript`, `data`, `file`, `vbscript`, `blob`, `about`, `ms-msdt` and `search-ms`; no userinfo, fragment or non-ASCII host.
- Errors before the redirect URI is verified show a page and never redirect (RFC 9700 4.11.2); after it, they redirect with `error`, `state` and `iss` (RFC 9207).
- Authorization requests: `state` at most 2 KiB, other parameters at most 4 KiB, no repeats (`resource` up to 4), checked before anything is stored.
- A wrong `resource` answers `invalid_target` at the authorization and the token endpoints; a refused token request spends nothing, so its code or refresh token still works. No `resource` still yields the `/mcp` audience.
- Unknown scopes are ignored, never refused; the product scope is granted and reported in the token response.
- Client keys: RSA 2048-4096, EC P-256, at most 20, `kid` at most 256 bytes; certificate fields (`x5c`, `x5u`, `x5t`, `x5t#S256`) are dropped. An inline set (DCR or CIMD `jwks`) is at most 8 KiB once normalized.
- Stored inline sets are checked again at each authentication, so a client registered with a `kid` over 256 bytes is refused (401 `invalid_client`) and must register again.
- Client assertions: at most 8 KiB, `sub` equal to `client_id`, `iat` and `nbf` not in the future, `exp` at most 1 h ahead, `aud` the token endpoint URL or the issuer (exact), each `jti` once per client; checked before fosite. A public client sending an assertion or a secret is refused. A CIMD document that prefers `private_key_jwt` but also lists `none` in `token_endpoint_auth_methods_supported` declares both: a token request without an assertion authenticates as a public client (PKCE still required), one with an assertion is verified in full. Such a document is refetched once after this rule shipped (migration `003`).
- Fetches (CIMD, `jwks_uri`): SSRF guard, bounded size and time, cached, stale only on outage.
- A definitive refusal of a CIMD document (404, 410, 400, an invalid document, a forbidden address) is remembered in memory for 1 minute, at most 4096 of them: a use within it answers the same refusal without a fetch or a second count. Outages are never remembered.
- Refresh tokens rotate on every use. A refresh token presented again within 30 s of its first rotation gets a new pair, and the rest of its family is revoked; later, or once revoked, a reuse revokes the family.
- Logs carry error classes only above `debug`.
- Metadata lists revocation signing algorithms whenever `private_key_jwt` is listed.

## Upstream sign-in

- `Config.CallbackPath` (under `/oauth/`) is the upstream callback; the sign-in is bound to the browser by a `__Host-` cookie, which no other host of the site can set.
- `Upstream.Start` redirects to the provider with `Pending.ID` as state; `Upstream.Finish` handles the callback and returns the user id, or an app step. Both may set app data; a change they make to `Pending.ID` or `Pending.Kind` is ignored.
- An app step keeps the sign-in, with `Pending.SetAppData`, for 10 minutes in all. `Server.Resume` takes it once, hands its app data to the app's `finish`, and issues the code for the user id `finish` returns; an error from `finish` ends the sign-in.
- The app's step form carries `Pending.ID` and posts to a route under `/oauth/`; the browser sends the binding cookie with it.
- `Server.BeginSignIn` starts a sign-in of the app's own kind; its callback goes to `Finish` and never yields a code.
- The upstream's `error` value is logged as an RFC 6749 code or `other`, never as sent.

## Tokens and the protected resource

- `Config.Issuer` is an origin alone; `Config.Resource` is `Issuer + "/mcp"`, the audience of every token, matched exactly.
- `Config.RefreshTTL` is required: each refresh token's lifetime. A refresh returns a new pair and retires the previous one.
- Tokens are opaque and HMAC-signed with a key derived (HKDF) from `Config.Secret`. `Config.RotatedSecrets` lists earlier secrets, newest first, each at least `MinSecretBytes`: tokens they signed still verify, and a refresh returns a pair signed with `Secret`. Keep an old secret listed until the tokens it signed expire (`RefreshTTL`); removing it signs their users out.
- A refresh token sent again within 30 s of its first rotation (an agent retrying after a timeout) gets a new pair. The window end is stored in whole seconds, so it lasts 29 to 30 s. Only the latest pair of a family lives: the pair the first use returned stops working, and its refresh token, never presented, counts as a reuse. A retry never extends the window.
- A refresh token sent again past that window, or after its family was revoked or moved on, answers `invalid_grant` and revokes the whole family: the user signs in again. A thief replaying a token inside the window revokes the legitimate pair, whose next refresh then revokes the thief's.
- A code or refresh token whose MAC does not verify under `Secret` or a rotated secret (its secret was removed, or it is forged) answers `invalid_grant`: MCP clients start a new sign-in on it. One exception: a refresh token carrying a stored token's signature after a key part that is not base64url answers `invalid_request`, because fosite reports the decoding error itself; only a tampered token takes that shape.
- Each refresh rotates and stores the new pair in one transaction (the store implements fosite's `storage.Transactional`): concurrent refreshes of one family run one after the other and leave one pair, and a failed refresh keeps the presented token. Client, assertion and dashboard statements (`Store.UserClients`, `Store.RevokeUserClient`) run outside that transaction. Reached inside it, each fails at once instead of waiting for the one connection the transaction holds. On fosite's path, the refusal is logged at error.
- `POST /oauth/revoke` (RFC 7009) authenticates the client as the token endpoint does; either token revokes the whole grant; a failing store answers 503, never a false 200.
- `Server.Verifier()` goes into go-sdk's `auth.RequireBearerToken` on `/mcp`; `UserID(ctx)` reads the user in the handler, `ClientID(ctx)` the OAuth client the token was issued to: an app that keeps one setting per client of a user (a permission choice) reads it by `(UserID, ClientID)`.
- RFC 9728: `Mount` serves the protected-resource metadata at `/.well-known/oauth-protected-resource` and `/.well-known/oauth-protected-resource/mcp`, the same document at both. `Server.ResourceMetadataURL()` returns the first; pass it as `auth.RequireBearerToken`'s `ResourceMetadataURL`, so a 401 on `/mcp` points to it.
- Every token use resolves the token's client again. While the document of a CIMD client that holds tokens is refused or unreachable, `/mcp`, refresh and revoke answer 500 (`server_error`), never 401, so the client keeps its tokens; they work again once the document is valid. A client that holds no token is unknown: 401 `invalid_client`.

## Pages

- Consent, error and app pages share one layout drawn from the product's landing page: header (logo, name), one card, footer (website, privacy policy, terms). Phone first; light and dark from the tokens.
- `Config.Branding` brings the site's design files: `TokensCSS` (byte-identical `tokens.css`), `FontWOFF2` (variable, weights 400 to 700 at least), `LogoSVG`, the product name and the website, privacy and terms URLs (absolute http(s)). Every field is optional.
- Served at `/oauth/assets/` with `Cache-Control: immutable` for a year: `pages.css` (the package's stylesheet), `tokens.css`, `font.woff2`, `logo.svg`. Pages reference each with `?v=` and a digest of its content. No third-party URL.
- `pages.css` reads these tokens: `--desk`, `--card`, `--surface`, `--ink`, `--muted`, `--red`, `--mark`, `--on-mark`, `--mint`, `--on-mint`, `--blue`, `--on-blue`, `--link`, `--line`, `--line-strong`, `--g1` to `--g5`, `--font-text`, `--font-mono`, `--step--1` to `--step-2`, `--space-1` to `--space-6`, `--radius`, `--radius-sm`, `--shadow`, `--shadow-lg`, `--page-width`. A missing token falls back to a neutral default.
- `Config.ScopeSentence` and `Config.NextStep` are the app's two consent-page lines: what the client may do, and what happens after Allow ("Next, Google asks you to sign in."; empty omits it). Plain text of at most 200 characters, no control, format or private-use character; rendered escaped.
- Security headers: `Content-Security-Policy: default-src 'none'; style-src 'self'; font-src 'self'; img-src 'self' data:; base-uri 'none'; frame-ancestors 'none'`, `X-Frame-Options: DENY`, `Referrer-Policy: no-referrer`, `nosniff`, `no-store`. No script and no inline style, except one page: `RenderPageWithScript` adds that page's inline script by SHA-256 hash (`script-src 'sha256-…'`) and `connect-src 'self'`, never `unsafe-inline`. No `form-action`: Chrome applies it to the redirects after the consent form, which go to the upstream and to the client.
- An answer an `Upstream` writes (redirect, app step page) gets the same headers, except those it set itself.
- The client name is the client's claim: bidi controls, zero-width and other format characters are dropped, stacked marks capped, length cut to 80 characters. The redirect host, in ASCII (punycode), stands in its own box: it is what tells an impostor apart.
- `Config.PageTemplates` adds the app's own pages (one `*.html` each, defining `title` and `main`); `Server.RenderPage` renders them in the layout with the same headers.

## Metrics

- `Config.Metrics` receives `ClientAuth(result)`, `KeySetFetch(result)`, `DocumentRefused(reason)` and `Grant(kind)`; nil selects a no-op. Every label value comes from a fixed set of the package.
- `Grant(kind)` counts token responses; `kind` is the grant type: `GrantAuthorizationCode` (`authorization_code`) or `GrantRefreshToken` (`refresh_token`).

## App-side contract

- Run the app's unknown-migration check first, before `Migrate`. Its known versions are the app's own names and the `mcpauth/NNN_*.sql` names of `Migrations`, so a database migrated by a newer binary is refused before any `auth_` table or `mcpauth/` version is written.
- Run `Migrate` (or the files of `Migrations`) before the app's own migrations.
- Call `Store.DeleteUserRows` inside the app's user-deletion transaction.
- Run `Store.DeleteExpired` hourly and `Store.PurgeUnusedClients` daily.
- When the sign-in budget is spent, `Server.BeginSignIn` returns a `*TooManySignInsError`, which `errors.Is` matches to `ErrTooManySignIns`. Answer 429 with a `Retry-After` header of its `RetryAfter`: whole seconds, at least 1.
- For a dashboard: `Store.UserClients` lists the clients holding a user's live access or refresh tokens (safe display name, `""` once the client row is gone; first and last token creation); `Store.RevokeUserClient` deletes that user's tokens of one client, idempotently, and keeps the client row.
- `Pending.ClientID()` names the client of an MCP sign-in, so an app step can bind what the user chose there to that client.
- `Pending.AuthorizeURL()` is the URL that replays the client's authorization request, so an app's refusal page can offer "try again" (the user reaches the consent page and the upstream again); empty for the app's own kinds.
- `Config.OnGrantEnded` (`GrantEndedFunc`) is told `(userID, clientID)` once the user holds no live access or refresh token of the client: after `/oauth/revoke`, after a refresh token reused past its window revoked its family, and when the hourly `DeleteExpired` removed the last expired token. It runs before the answer is written, outside any token transaction, on a context that outlives the request, and may be called twice for one end, so it must be idempotent. `HoldsLiveTokenTx` lets the app re-check, inside its own deletion transaction, that no other client signed in meanwhile.
- Never hold an app transaction across a call into the package: both share the one-connection pool, so it deadlocks. `DeleteUserRows` takes the caller's transaction by design.
- `Pending` app data (`Pending.SetAppData`) is stored unencrypted in `auth_pending`. Never park a long-lived secret in it: no upstream token, client secret or key.
- One exception: values made for this one sign-in toward the upstream, such as the PKCE verifier and the OpenID Connect nonce sent to it. The sign-in uses them for 10 minutes at most: the callback, or `Server.Resume` after an app step, deletes the row, and `Store.DeleteExpired` removes an abandoned one. A PKCE verifier is useless without the authorization code, which the upstream sends only to the user's browser.

## Conformance

`conformance.Run(t, factory)` runs the behavioral suite against the app's own wiring. The factory opens the store with `opts.Now` as its clock (`mcpauth.OpenStore(db, opts.Now)`): the refresh cases move it past the grace window.
