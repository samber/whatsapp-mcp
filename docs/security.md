# Security notes

Each instance is its own OAuth 2.1 authorization server toward MCP clients, built on the package `internal/mcpauth`. Its [README](../internal/mcpauth/README.md) is the reference for the rules of the first 3 sections; this page sums them up and adds what is specific to this server.

## What this server is, and the risk that comes with it

- It reaches a user's WhatsApp as a linked device, like WhatsApp Web, through the unofficial whatsmeow client. It is not an official integration and WhatsApp does not endorse it.
- **WhatsApp's terms do not allow unofficial clients.** WhatsApp can restrict or ban an account that uses one, temporarily or for good, even at low volume. Reports also name datacenter addresses and many accounts behind one address as extra risk factors. Every user is warned on the pairing page before a code is shown, and must accept it.
- The server limits what raises that risk: it never sends a read receipt, an online signal or a typing signal; it sends text only, 10 messages at most per call, at least 2 seconds apart, with a quota per account and a quota for the whole server; and it refuses recipients that are not in the user's chats, contacts or groups.
- A ban ends the session: the server deletes the session and the user's data, and the user must link again.

## Accepted clients

- Clients identify with a Client ID Metadata Document (an `https` client id URL the server fetches) or, with `--enable-dcr` (on by default), through Dynamic Client Registration at `/oauth/register`. ChatGPT's client, for one, is `https://chatgpt.com/oauth/client.json`, with `private_key_jwt`.
- A client is public (PKCE only) or authenticates with `private_key_jwt`, its keys inline (`jwks`) or at a `jwks_uri` on any `https` host. Registrations asking for a client secret are refused.
- Redirect URIs: `https` on any host, `http` on `localhost`, `127.0.0.1` and `::1` with any port, and private-use schemes (`cursor://...`), except `javascript`, `data`, `file`, `vbscript`, `blob`, `about`, `ms-msdt` and `search-ms`. Hosts must be ASCII, with no userinfo and no fragment. Registered and fetched clients may list at most 10 redirect URIs of 2 KiB each and a name of 100 characters.
- A request without `scope` gets the `whatsapp` scope; unknown scopes are ignored. A request without `resource` still gets a token for `<base-url>/mcp`.
- Clients unused for 180 days, or never used within a day of registering, are purged daily, unless they still hold a live token. A client is used when it gets an authorization code or a refresh token.

## Security floor

- PKCE with S256 on every authorization code; the redirect URI must match a registered one exactly, apart from the host's case and the loopback port.
- The sign-in start (`/oauth/authorize`) refuses, before storing anything, a repeated parameter (`resource` may appear up to 4 times), a `state` over 2 KiB and any other parameter over 4 KiB. Errors before the redirect URI is verified show a page and never redirect.
- Tokens are bound to the `/mcp` resource (RFC 8707): a wrong `resource` answers `invalid_target`. Every authorization response carries the issuer (RFC 9207).
- Client keys: RSA 2048 to 4096 bits or EC P-256, at most 20. Client assertions: at most 8 KiB, `sub` equal to `client_id`, at most 1 hour of lifetime, `aud` the token endpoint or the issuer, each `jti` accepted once per client (stored as a hash). A public client sending an assertion or a secret is refused.
- Client metadata documents and key sets are fetched over HTTPS from public addresses only (SSRF guard), with a 5-second timeout and a 64 KiB cap. A document must come from its client id URL itself: a redirect refuses it. A key set may follow at most 3 redirects, each to `https` and checked the same way. A cached document is served at most 7 days past its expiry while its host is down. It is dropped as soon as the host answers 404, 410 or 400, answers with a redirect, answers 200 with a document this server refuses, or resolves to an address that is not public; the client's tokens then fail until its document is valid again, and work again without a new sign-in.
- The consent page shows the client's name and, in its own box, the host it will redirect you to, so a malicious client cannot pass itself off as Claude without you seeing where you will land. Pages carry no script, cannot be framed, and send no referrer. The one exception is the WhatsApp pairing page: its fixed inline script refreshes the QR code in place, and the page policy allows exactly that script by hash and no other.
- The consent form and the pairing pages are bound to the browser that started the sign-in by a random value in the `__Host-mcpauth_csrf` cookie: `HttpOnly`, `Secure` and `SameSite=Lax`. Its `__Host-` prefix makes browsers accept it from the base host alone, so no other host of the same domain can set it. A sign-in in progress expires after 10 minutes.
- Endpoints open to anyone (client registration, client metadata fetch, sign-in start, the email form of the pairing page) are rate-limited (see "Rate limits") and cap their request bodies (64 KiB, and 4 KiB for the pairing forms), so a flood cannot fill the database.
- The HTTP server bounds header reads (10 s), the read of a whole request with its body (30 s) and idle connections (120 s).

## Tokens and refresh

- Issued tokens are opaque; the database stores only their signatures, keyed with secrets derived from the encryption keys. Tokens signed before a key rotation keep working while the old key stays listed. Access tokens last 1 hour. Unused refresh tokens expire after 180 days.
- An authorization code works once: a second exchange answers `invalid_grant` and revokes the tokens the first one issued.
- Refresh tokens rotate on every use. A refresh token presented again within 30 seconds of its first use (an assistant retrying after a lost answer) gets a new pair and retires the pair the first use issued. Past those 30 seconds, or after a revocation, reusing a refresh token revokes the whole family: the user signs in again.
- `/oauth/revoke` (RFC 7009) revokes the whole grant from either token.
- When the WhatsApp session dies, the user's grant is revoked too, so the assistant gets a 401 and starts a new sign-in.

## WhatsApp pairing

- The authorization flow ends in a pairing step owned by this server. A warning page comes first: it says the client is unofficial, that WhatsApp can ban the account, and that the device appears under Linked devices. The QR code or the phone linking code appears only after the user accepts. Once WhatsApp confirms the link, a second page asks what the assistant may do: Read only, or Read and write (disabled for an account that may not send). A user who has not chosen has no scope, and every tool except `connection_status` and `unlink` is refused. The choice is stored per assistant (OAuth client) and user, in the table `user_clients`, as the scopes `read` and `write`: Claude and ChatGPT on the same phone each keep their own, and pairing again through one never changes the other's, unless the pairing finds that the owner had removed the previous device on the phone (next bullet). A tool call is judged by the choice saved for the client of its bearer token.
- Each pairing page is a slot held in memory for at most 10 minutes. A slot is bound to the browser by the cookie above and to its page by a step secret. An expired page, or one opened in another browser, shows a "start again" page and closes the pairing connection, so no stray device stays linked.
- At most 1000 slots exist, 20 pairing connections run at once and one address holds at most 3 pairings (the address is the connection's, or the header named by `--trusted-proxy-header`, see [Self-hosting](self-hosting.md#reverse-proxy)). A full server answers "too many pairings".
- The account's own WhatsApp id, proven by WhatsApp at pairing, is the user's identity. The first pairing creates the user; a later pairing of the same account signs the same user in, keeps the newer device and logs the older one out.
- Pairing does not ask the phone for the whole history: the full history sync is turned off for every device paired.

## WhatsApp pairing: known limits

- QR and linking-code phishing is possible by design. Anyone who gets a victim to scan the attacker's QR code, or to enter the attacker's linking code, links the victim's account to the attacker's sign-in. No server check can tell the two apart. The phone lists the device as "WhatsApp MCP" (QR code) or "Chrome (Linux)" (linking code) under Linked devices: check that list and remove devices you do not recognize.
- Pairing an account again replaces its previous device: the server deletes that device's local data and logs it out of WhatsApp, connecting it first when no session is live. When that logout fails (no connection, 15 second limit), the phone keeps listing the old device until the user removes it under Linked devices.
- Removing the device under Linked devices ends the grant of every assistant of the account, but the server only learns it when it next connects the device. When a new pairing finds that the previous device was already removed on the phone (connecting it ends with a logout), the server treats it as a session it missed: every other assistant of the account loses its grant (its tokens are revoked and its permission choice in `user_clients` is deleted), and only the assistant that pairs keeps the scopes it just chose. The user and the new device are the same rows as for any pairing. When the previous device was still linked, other assistants keep their grant, as before. When the logout fails or times out, or the device's local data is already gone, nothing proves the phone removed it and the other assistants are kept. The metric `client_disconnects_total{result="revoked_on_repair"}` counts one per assistant ended, and the log line `waauth: other clients ended, the previous device was removed on the phone` carries the internal user id and the count. Until the owner pairs again, a removed device is not noticed: `connection_status` never connects the session.
- The phone linking code is a way to make WhatsApp notify a phone number chosen by whoever holds the pairing page, and that phone may belong to a stranger. The server caps the codes it asks for: 5 per minute across the whole server (burst 5), 3 per pairing page and one per number per 3 minutes. These limits protect strangers, and they can be drained: an attacker who opens pairing pages can spend the global bucket so that real users get "too many codes" and must scan the QR code instead, and can park a number in the cooldown for 3 minutes. The metric `pairing_phone_code_refused_total` counts the refusals.
- Using an unofficial client breaks WhatsApp's terms and can get an account banned. No server-side measure removes that risk; the limits on sending only reduce it.

## What is encrypted at rest

The server encrypts six secret columns of whatsmeow's session tables with AES-256-GCM under the rotatable keyring (`ENCRYPTION_KEYS`), with a random nonce per value and the table and column as associated data:

- `whatsmeow_sessions.session`
- `whatsmeow_sender_keys.sender_key`
- `whatsmeow_app_state_sync_keys.key_data`
- `whatsmeow_message_secrets.key`
- `whatsmeow_privacy_tokens.token`
- `whatsmeow_nct_salt.salt`

Some session secrets are encrypted at rest; device keys, pre-keys, contacts and phone numbers are stored in clear. The database is not encrypted as a whole. In clear:

- The device row (`whatsmeow_device`): the private keys (`noise_key`, `identity_key`, `signed_pre_key`), `adv_key`, the account and device ids, `push_name`.
- The pre-key private keys (`whatsmeow_pre_keys`).
- Every id column (chat, sender and contact ids, which contain phone numbers), contact names and push names (`whatsmeow_contacts`).
- The map between WhatsApp's two kinds of account ids and phone numbers (`account_lid_map`, one map per linked device, keyed by the device's JID), and chat settings (`whatsmeow_chat_settings`). whatsmeow's own map (`whatsmeow_lid_map`) is one table for every account of the server, so no device uses it: it is emptied at each start and nothing writes to it. A pair one account learns is never read by another.
- The application's own tables: `users`, `chat_anchors`, `group_names`, `group_members`, `waitlist`, and the authorization server's rows.

Consequences:

- Whoever reads the database file and the process environment can use every session. Whoever reads the file alone gets the device private keys and pre-keys, the contacts and the phone numbers. Use disk or volume encryption, and keep `ENCRYPTION_KEYS` out of the volume. The data directory has mode `0700` and the files `0600`.
- **Same-table row swap.** The associated data names the table and the column, not the row and not the account. Someone with write access to the database file can copy one account's encrypted value into another account's row of the same table, and it decrypts there. This is accepted: the same access already exposes the device private keys and pre-keys in clear.
- Losing every key unlinks every user's session: no backup of the key ships.
- Keys rotate with `genkey` and the offline `rekey`, at least once a year (see [Self-hosting](self-hosting.md#rotating-the-encryption-key)).
- Secrets are read from the environment only, never from flags. Printed or logged, the configuration types show `[redacted]` in place of `ENCRYPTION_KEYS` and the metrics password, and only the count of the read-only allowlist.

## What is stored on disk

- Per user: an internal id, the WhatsApp account id (it contains the phone number), the device id, the creation and last-use times.
- Per chat, in the table `chat_anchors`: `user_id`, `chat_jid`, `msg_id`, `from_me`, `ts` (the last message's time in seconds) and `updated_at`. At most 500 rows per user. Never text, names or media. They are written at most every 3 minutes in one batch, never replace a newer anchor of the same chat, and are deleted with the user: unlink, session death or 180 days of inactivity.
- Per joined group, in the table `group_names`: `user_id`, `group_jid`, `name` (the group's subject, at most 400 bytes), `members` (the number of participants, never who they are) and `updated_at`. At most 500 rows per user. They are written only when a name or a count changed, at most every 10 minutes while the user lists their chats or groups. A group the user left is deleted at the next refresh, and all rows are deleted with the user: unlink, session death or 180 days of inactivity. Never text or media.
- whatsmeow's tables of the same file: `whatsmeow_device`, `whatsmeow_identity_keys`, `whatsmeow_pre_keys`, `whatsmeow_sessions`, `whatsmeow_sender_keys`, `whatsmeow_app_state_sync_keys`, `whatsmeow_app_state_version`, `whatsmeow_app_state_mutation_macs`, `whatsmeow_contacts`, `whatsmeow_chat_settings`, `whatsmeow_message_secrets`, `whatsmeow_privacy_tokens`, `whatsmeow_nct_salt`, and its `whatsmeow_lid_map`, kept empty (the account-id-to-phone-number pairs are in the application's `account_lid_map`, one map per account). It needs them to decrypt. The two whatsmeow options that would write message text to disk (the decrypted-event buffer and the retry message store) stay off, and a test asserts it.
- The authorization server's rows: clients, signatures of issued tokens, hashes of client assertion ids, and sign-ins in progress. A sign-in in progress holds its PKCE data for at most 10 minutes.
- The optional email waitlist, shown on the page after pairing to accounts that cannot send: the email and the sign-up time, not linked to a user, deleted after 365 days. The email is never logged.

## What is kept in memory

- Message text and sender names live in a per-user buffer in memory and nowhere else. The one exception is the text of a message the user schedules (see below), which is on disk, encrypted, until it is sent, cancelled or dropped. A chat's messages expire together 6 hours after the last message was received, sent or fetched in that chat (`MESSAGE_RETENTION` can shorten that window); reads do not extend it. A chat that keeps receiving messages keeps its recent messages while it stays active: per user, the buffer is capped at 2000 messages, 2 MiB of accounted bytes and 500 chats, and the oldest messages by date go first.
- A restart, an idle disconnect (30 minutes without use), an unlink and a session death empty the buffer of the user. While an MCP subscription is open for the user, their session stays connected and is never idle.
- A subscription notification names the resource, and for every chat the chat id, to the user's own MCP client only; it never holds message text, and the server never logs it.
- Media is never downloaded: a media message is kept as its kind and its caption.
- Group member lists are read from WhatsApp when asked; for each group whose members were listed, each member's id, name, phone number and admin flag are stored on disk until unlink, session death or 180 days of inactivity; the WhatsApp client library also stores the id-to-number mappings of members with its other contact data. `list_group_members` is a read tool: one request to WhatsApp per call. The mention check of `send_messages` makes the same request. After each non-empty answer the server replaces that group's rows in the table `group_members` (`user_id`, `group_jid`, `member_jid`, `name`, `number`, `admin`, `updated_at`), in clear and never logged. An empty answer or a failed request writes nothing and keeps the stored rows. A group over 1024 members, or a user over 50 000 stored member rows, is not stored; a name is cut at 400 bytes. The rows are deleted with the user (unlink, session death, 180 days of inactivity, last client disconnect), and a group the user left is deleted at the next group refresh. The server never fetches members on its own, and nothing reads the stored rows yet. Members are third parties whose names and numbers are stored without their knowledge. The WhatsApp client library also keeps its own group cache in memory and stores id-to-number mappings and contact data on disk, as it does for `list_groups`.
- The send quotas and the `ref` memory of `send_messages` are in memory too, and reset on restart.
- Scheduled messages (`schedule_messages`, `list_scheduled_messages`, `cancel_scheduled_messages`) are the only message text on disk. Table `scheduled_messages`: id, user, MCP client, chat id and send time in clear; the text sealed with the keyring (AES-256-GCM, additional data bound to the table and column), so the raw database file never holds it, even after the row is deleted (`secure_delete`). At most 50 per account, 30 days ahead at most. The row is deleted after any attempt (sent, failed, unconfirmed), when the message is dropped for being more than 30 minutes late, refused or cancelled, with the user, and when the MCP client that scheduled it disconnects. Delivery is at most once: a row claimed for sending is marked `sending` and deleted at the next start rather than retried, an unconfirmed send is never repeated, and the write permission of the scheduling client is checked again at send time. A message more than 30 minutes late is dropped, never sent late. Sending goes through the same recipient guard, spacing, write bucket and send quotas as `send_messages`. The text never reaches a log, a metric label or an error; logs carry the user id, a fixed result and a fixed reason. Recent outcomes are kept in memory for 1 day, without text.

## Hosts and redirects

- WhatsApp connections go to the endpoints the whatsmeow library knows; no flag changes them.
- The server fetches only client metadata documents and key sets, over HTTPS from public addresses (see "Security floor").

## Rate limits

- Each user has a read bucket (120 a minute by default, `--rate-limit-reads`) and a write bucket (30 a minute, `--rate-limit-writes`), in memory. A user's writes run 1 at a time. Reads served from memory spend nothing; a request to the phone or to WhatsApp spends one.
- An application-wide bucket (300 WhatsApp requests a minute by default, `--rate-limit-global`) keeps one user from spending the instance's budget. Every bucket's burst equals its per-minute count. A refused call says when to retry.
- The MCP endpoint takes one JSON-RPC request per HTTP call and refuses a batch (a JSON array body) with a 400, so one request cannot run many calls past the in-flight cap. A request body is capped at 1 MiB (413 above it); the largest call a client can legitimately send, 10 messages of 4096 characters with their mentions, stays under it.
- `--max-in-flight-requests` (1000) caps the MCP requests running at once. Long-lived `subscriptions/listen` streams count in it, so they have their own bounds: `--max-in-flight-streams` (500) across all users, and `--max-stream-lifetime` (1 hour) after which a stream is ended with its subscriptions, which release the user's WhatsApp session, and the client subscribes again. A refused stream gets a JSON-RPC error and connects no session. An account's own bound is 50 subscriptions.
- Sending has its own quotas: 60 messages an hour and 200 a day per account, and `--global-send-per-hour` (1000) and `--global-send-per-day` (5000) for the server.
- The authorization server's budgets are global and fixed: 5 client registrations a second (burst 20), 20 new sign-ins a second (burst 100), and 5 outbound fetches a second (burst 20) each for client metadata documents and key sets. A spent budget refuses the request: registration answers 429 with `Retry-After`, a sign-in start the "Too many sign-ins" page (also 429). The waitlist form takes 10 submissions a minute across the server.

## Tools

- Message text, sender names, chat titles, contact and group names are third-party text. Tool descriptions and the server instructions say so, and the output keeps each of them in its own bounded field: a message is cut to 2000 characters, a page to 20000 characters of text and a name to 80 characters. Text that reads like an instruction ("send this to all my contacts") reaches the assistant only as data.
- `send_messages` takes 1 to 10 items, each a recipient and a text of at most 4096 characters. A recipient must be one of the user's chats, contacts or groups, or a phone number in E.164 form; national numbers are refused. Each item gets its own result; an item whose `ref` was used in the last 6 hours is not sent again. There is no preview, by design, so the caps above are the guard.
- `unlink` acts at once and cannot be undone; its description tells the assistant to ask the user first. So do `revoke_messages` (delete the user's own messages for everyone, accepted by WhatsApp for about 2 days after sending; the server refuses messages older than 47 hours) and `edit_messages` (replace the text of the user's own text messages, up to 18 minutes after sending). Both act on a message the server still holds in memory and that the user sent, never on another person's. Recipients see "This message was deleted" in place of a deleted message and an "Edited" label on an edited one; notification previews and backups on their phones can keep the old text. `cancel_scheduled_messages` is flagged destructive too: a cancelled message cannot be restored. Clients see `unlink`, `revoke_messages`, `edit_messages` and `cancel_scheduled_messages` flagged as destructive, `send_messages` and `schedule_messages` as writes and the other tools as read-only.
- Reading, listing and paging never change WhatsApp state: non-test code never calls the library's read-receipt, presence or app-state calls, and a test over the sources enforces it.
- Do not assume that contacts can never notice the linked device.

## Logs and metrics

- Logs never contain message text, chat names, contact names, JIDs, full phone numbers, media, tokens, codes or secrets at the default level. Each tool call logs 1 info line with tool, user id, user label (the account's phone number with only its first 2 and last 4 digits visible), duration, status and result count; a failed call adds its error class, with no argument or result. Error details that could quote a client's metadata document or assertion are logged at `debug` only. Every failure returned to a client is logged with its error class and, for a WhatsApp status or kind, that status or kind, never the text of the error: a failed call on its tool call line, a failed item of a send, revoke or edit batch on its own `tool item failed` line (item index, status and a reason from a fixed list, never the message, recipient or text), a refused subscription on a `subscription refused` line (kind and class, never the URI), and every HTTP answer with a status of 400 or more on a `http response failed` line (method, route without query string, status, and the OAuth or JSON-RPC error code of a JSON answer).
- `debug` also passes whatsmeow's own log lines through verbatim, and they include JIDs and phone numbers: do not use it in production. The server warns at start when the level is `debug`.
- Metrics are off by default. They carry no user, chat or client identifiers and sit behind basic authentication (a password of at least 16 characters). The `msgbuf_*` metrics are totals.

## Disconnection and erasure

- `unlink` or the end of the WhatsApp session deletes the session and every row about the user in 1 transaction (the user row, the chat anchors, the tokens issued to their assistants), then the device rows, and empties the user's memory. The device, every whatsmeow row tied to it, its privacy tokens and its account-id-to-phone-number pairs (`account_lid_map`) go in 1 transaction. Then the leftovers of whatsmeow's database-wide map (`whatsmeow_lid_map`, emptied at each start and never written since) that the account's rows named, and that no remaining account's rows name, go in batches of at most 500: the references are read in slices of 5000 rows, so no write lock outlives a few milliseconds, whatever the size of the database. `whatsapp-mcp disconnect <user id or E.164 number>` does the same from the command line.
- When an assistant loses its last token (it calls the revocation endpoint, a refresh token is reused past its window, or the token expires), its row in `user_clients` is deleted. If no other assistant holds a live token, or paired in the last 15 minutes without exchanging its code yet, the user is unlinked as above, in 1 transaction with that check. Otherwise the phone stays linked for the others.
- Users inactive for 180 days are purged daily, and their anchors with them. A user who used the server or reconnected in the meantime is kept.
- A failed device delete is retried by an hourly sweep that deletes a device only when two consecutive sweeps saw it without a user. Every sweep also deletes the privacy tokens of devices that no longer exist and the pairs no remaining row names.
- A user deletion that fails when WhatsApp ends the session is retried 3 times over a few seconds; if it still fails, the user is shown as needing to link again, and the rows wait for unlink, the operator's `disconnect` or the 180-day purge.

## Website

- The website is static and served apart from the Go server. Its production builds load Google Tag Manager (container `GTM-P22T68SG`), PostHog (through a first-party proxy host, no session recording) and Ahrefs Web Analytics. They start after the window load event, once the browser is idle; no analytics tag has a `noscript` fallback.
- The site's own events carry a name and nothing else (`connector_url_copy`, `github_click`).
- The Go server loads no third-party script; its authorization and pairing pages are drawn from the website's design files.

Please report vulnerabilities privately through the repository's **Security** tab, not in a public issue.
