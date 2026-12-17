# Self-hosting

Run your own `whatsapp-mcp` instance: one Go binary, one SQLite file, exactly one process. For what the server does and how to use it, see the [README](../README.md).

## Before you open an instance to others

- The server connects each user's WhatsApp as a linked device, like WhatsApp Web, through the unofficial whatsmeow client. WhatsApp's terms do not allow unofficial clients: it can restrict or ban the accounts that use one. Every user must be told so before pairing (the pairing page does), and you carry that risk with them.
- Message content stays in memory only: a chat's messages are dropped 6 hours after the last message was received, sent or fetched in that chat (`MESSAGE_RETENTION` sets a shorter window). Per chat, the chat id plus the id, direction and time of the last message are stored on disk until unlink, session death or 180 days of inactivity. Per joined group, its name and member count are stored the same way. The whatsmeow tables also hold contact data and the message ids needed for decryption. Group member lists (names and phone numbers) are read from WhatsApp when asked; the server keeps no member list, but the WhatsApp client library stores the id-to-number mappings of members with its other contact data.
- Publish your own privacy policy and terms: they must match what the server stores (see [What the server stores](#what-the-server-stores)). The `site/` directory holds the ones of the hosted instance.

## Quick start (local)

You need Go 1.26 or newer, on Linux, macOS or another Unix (see [Platform](#platform)).

```sh
go install github.com/samber/whatsapp-mcp/cmd/whatsapp-mcp@latest

# Generate an encryption key for the secrets stored in the database.
# Back it up: see "ENCRYPTION_KEYS and its backup" below.
export ENCRYPTION_KEYS="$(whatsapp-mcp genkey)"

whatsapp-mcp serve \
  --base-url http://localhost:8080 \
  --site-url http://localhost:4321
```

The server listens on `127.0.0.1:8080`, stores its database in `./data/whatsapp-mcp.db`, and serves the MCP endpoint at `http://localhost:8080/mcp`. The server renders no web page of its own beyond the authorization and pairing pages: `GET /` redirects to `--site-url`. To check it is running, open `http://localhost:8080/.well-known/oauth-authorization-server`, which returns JSON.

Plain `http` is accepted only for `localhost` and `127.0.0.1`. Claude and ChatGPT connect from their own cloud, so they cannot reach a server on your laptop: to try them, expose the server through an HTTPS tunnel and use the tunnel URL as `--base-url`, or deploy it on a server with a public HTTPS address. The hosted instance uses `https://mcp.whatsapp-mcp.samber.dev` as base URL and `https://whatsapp-mcp.samber.dev` as site URL.

No prebuilt binary or Docker image is published today: build with `go install`, `go build ./cmd/whatsapp-mcp` or `make build` (`CGO_ENABLED=0` works).

The build sets the version that `whatsapp-mcp version` prints and that the server reports in its MCP server info:

- `make build` compiles every package, then writes `dist/whatsapp-mcp` stamped with the output of `git describe --tags --always --dirty`. Run `make build VERSION=v1.2.3` to stamp another value.
- Without make, stamp it yourself: `go build -ldflags "-X main.version=v1.2.3" ./cmd/whatsapp-mcp`.
- An unstamped binary reports the module version Go recorded: `go install ...@v1.2.3` gives `v1.2.3`, and a plain `go build` in a git checkout gives the pseudo-version Go records. Only when Go recorded no module version does it report the commit (12 characters, plus `-dirty`), else `dev`.

## Platform

- The binary is Unix only. `serve` and `rekey` take an exclusive `flock` on `<db-path>.lock` for their whole run, which is how a second `serve` or a `rekey` beside a running server is refused. On a system without `flock` (Windows), both commands stop with an error.
- The lock is a local advisory lock. Keep exactly one instance: two live clients on one WhatsApp device replace each other, and the lock does not make two instances supported.
- **Network volume.** The SQLite file may sit on a mounted network filesystem: the journal mode is DELETE, not WAL. Anchor writes are batched (at most one transaction every 3 minutes) to spare such a volume. A crash can lose up to 3 minutes of anchor updates. A `flock` taken over a network filesystem may not exclude a process on another host: run one instance only.
- The data directory is created with mode `0700` and the files with mode `0600`.

## Commands

| Command | Purpose |
| --- | --- |
| `serve` (default) | Runs the server. |
| `genkey` | Prints a new encryption key entry (`keyid:base64`) for `ENCRYPTION_KEYS`. |
| `rekey` | Re-encrypts the encrypted session secrets under the active (first) key. Offline: it refuses to run while `serve` holds the database. |
| `disconnect <user id or E.164 number>` | Deletes every row about the user, logs their device out of WhatsApp and deletes the device rows. |
| `version` | Prints the version. |

Flags come before positional arguments, for example `whatsapp-mcp disconnect --db-path /data/whatsapp-mcp.db +33612345678`. The output names the internal user id only, never the number. `disconnect` runs beside the server: when its logout connects, WhatsApp replaces the server's stream and the server drops that session and its buffer. If the logout fails, the rows are deleted all the same and the command says the phone may still list the device under Linked devices.

## Deploys and shutdown

- Stop the old instance before you start the new one. Most PaaS hosts overlap old and new instances during a deploy by default; switch that off (stop-then-start, or a single-instance deploy strategy). A second `serve` on the same database refuses to start.
- Give the process a kill grace period of more than 1 minute after `SIGTERM`: on `SIGINT` or `SIGTERM` the server stops within 1 minute. It stops accepting connections, its background jobs stop taking new work, and it ends the open MCP notification streams (`subscriptions/listen`; clients reopen them on the next instance) at once. Requests in flight run to their end, a send batch stops at its next item. After 55 s the server cancels the requests still running and waits up to 5 s for them to return. It then flushes the dirty chat anchors, disconnects the WhatsApp sessions and closes the database last. The process exits with status 0 after a clean stop, and 1 when it had to cancel requests. A second `SIGTERM` or `SIGINT` during the stop ends the process at once, without the steps left. A shorter grace (Fly.io defaults to 5 s, Cloud Run to 10 s) can cut the stop short.
- A restart drops every live WhatsApp connection and empties the message memory. Users reconnect from their stored session on their next tool call.
- `serve`, `rekey` and `disconnect` refuse to open a database that records a migration the binary does not embed, with an error naming the file: an older binary does not run on a database a newer one migrated. Run the newer build again or restore a backup made with the older one; never delete the file.

## Configuration

Every flag can also be set with an environment variable of the same name, uppercased, with dashes replaced by underscores (`--db-path` becomes `DB_PATH`). There is no prefix. When both are set, the flag wins. The secret `ENCRYPTION_KEYS` can only be set in the environment, so it never appears in process listings.

| Flag | Environment variable | Default | Purpose |
| --- | --- | --- | --- |
| `--base-url` | `BASE_URL` | required for `serve` | Public HTTPS URL of the server, an origin without a path. Also the OAuth issuer. `http` is accepted only for `localhost` and `127.0.0.1`. |
| `--site-url` | `SITE_URL` | required for `serve` | Website URL. `GET /` redirects to it. Must be `https`, or `http` on `localhost`. |
| `--listen` | `LISTEN` | `127.0.0.1:8080`, or `0.0.0.0:$PORT` when `PORT` is set | Listen address. |
| `--db-path` | `DB_PATH` | `./data/whatsapp-mcp.db` | SQLite file. One server instance only. Rollback journal: a network volume works. |
| (environment only) | `ENCRYPTION_KEYS` | required for `serve`, `rekey` and `disconnect` | Comma-separated `keyid:base64` keys from `genkey`. The first one encrypts new data; the others still decrypt. |
| `--message-retention` | `MESSAGE_RETENTION` | `6h` | Per-chat window after the chat's last message was received, sent or fetched, as a Go duration (`2h`, `90m`). A chat's buffered messages expire together once it has passed; reads do not extend it. Minimum `5m`, maximum `6h`: a value outside is refused at startup. |
| `--read-only` | `READ_ONLY` | `false` | Exactly `true` or `false` (empty means `false`). `true` hides `send_messages`, `revoke_messages` and `edit_messages` and refuses them if called anyway; the read tools and `unlink` stay. Accounts that cannot send then see "Read and write" disabled on the page after pairing, with an optional email waitlist. A restart applies a change. |
| `--read-only-allowlist` | `READ_ONLY_ALLOWLIST` | empty | Comma-separated E.164 numbers that keep `send_messages`, `revoke_messages` and `edit_messages` when `READ_ONLY=true`, for example `+33612345678,+4915112345678`. At most 100. Ignored (with one warning that carries the count) when `READ_ONLY` is `false`. Matched against the account number WhatsApp proved at pairing, never against typed input; an allowlisted account may choose "Read and write" on the page after pairing. Numbers never appear in logs, metrics or errors: the configuration prints only their count. |
| `--rate-limit-reads` | `RATE_LIMIT_READS` | `120` | Read requests per user per minute. A read served from memory spends nothing. |
| `--rate-limit-writes` | `RATE_LIMIT_WRITES` | `30` | Write requests per user per minute: each message `send_messages` sends, each deletion `revoke_messages` makes and each edit `edit_messages` makes takes one. |
| `--rate-limit-global` | `RATE_LIMIT_GLOBAL` | `300` | WhatsApp requests per minute across all users, so one instance stays at the pace of human-driven linked devices. Every bucket's burst equals its per-minute count. |
| `--global-send-per-hour` | `GLOBAL_SEND_PER_HOUR` | `1000` | Messages sent per sliding hour across all users. Must not exceed the daily value. Each account also has its own quota of 60 per hour and 200 per day, which no flag changes. |
| `--global-send-per-day` | `GLOBAL_SEND_PER_DAY` | `5000` | Messages sent per sliding day across all users. Send counts are held in memory and reset on restart. |
| `--trusted-proxy-header` | `TRUSTED_PROXY_HEADER` | empty (trust no header) | Header in which your reverse proxy writes the client address, for example `X-Forwarded-For`. See [Reverse proxy](#reverse-proxy). |
| `--enable-dcr` | `ENABLE_DCR` | `true` | Keep OAuth Dynamic Client Registration for clients that do not support Client ID Metadata Documents. |
| `--log-level` | `LOG_LEVEL` | `info` | `debug`, `info`, `warn` or `error`. See [Logs](#logs) before using `debug`. |
| `--metrics` | `METRICS` | `false` | Enable the Prometheus endpoint. |
| `--metrics-path` | `METRICS_PATH` | `/metrics` | Metrics endpoint path. |
| `--metrics-listen` | `METRICS_LISTEN` | main listener | Optional separate address for metrics, for example `127.0.0.1:9090`. |
| `--metrics-user` | `METRICS_USER` | none | Basic-auth user, required with `--metrics`. |
| `--metrics-password` | `METRICS_PASSWORD` | none | Basic-auth password, 16 characters or more. Required with `--metrics` unless `--metrics-password-file` is set. |
| `--metrics-password-file` | `METRICS_PASSWORD_FILE` | none | File holding the basic-auth password. Safer than passing it on the command line. Cannot be combined with `--metrics-password`. |
| `--openai-apps-challenge` | `OPENAI_APPS_CHALLENGE` | none | Domain-verification token, served as plain text at `/.well-known/openai-apps-challenge`. Without it, that path answers 404. No whitespace allowed. |

Required values per command:

- `serve`: `--base-url`, `--site-url`, `--db-path`, `ENCRYPTION_KEYS`.
- `disconnect` and `rekey`: `--db-path`, `ENCRYPTION_KEYS`.

**Name collisions.** The unprefixed names can clash with variables your host or shell already sets. Check these before you deploy: `BASE_URL`, `SITE_URL`, `LISTEN`, `DB_PATH`, `ENCRYPTION_KEYS`, `MESSAGE_RETENTION`, `READ_ONLY`, `READ_ONLY_ALLOWLIST`, `RATE_LIMIT_READS`, `RATE_LIMIT_WRITES`, `RATE_LIMIT_GLOBAL`, `GLOBAL_SEND_PER_HOUR`, `GLOBAL_SEND_PER_DAY`, `TRUSTED_PROXY_HEADER`, `ENABLE_DCR`, `LOG_LEVEL`, `METRICS`, `METRICS_PATH`, `METRICS_LISTEN`, `METRICS_USER`, `METRICS_PASSWORD`, `METRICS_PASSWORD_FILE`, `OPENAI_APPS_CHALLENGE`, plus `PORT`.

### Reverse proxy

- By default the server trusts no header: the client address is the one of the connection. It is used for the pairing page's limits (at most 3 pairings in progress per address, 20 at once).
- Behind a reverse proxy, every client then looks like the proxy. Set `TRUSTED_PROXY_HEADER` to the header your proxy writes, only when it always writes it. Never set it on a server reachable without that proxy: any client could then pick its own address.
- The server reads the rightmost entry of the header's last line: each proxy appends the address it received the request from, so the rightmost entry is the one your proxy wrote, and the entries to its left come from the client and can be forged. This trusts exactly one proxy hop. A missing or invalid entry falls back to the connection's address.
- Never trust `X-Forwarded-For` as it arrives from the internet.

### Phone linking code abuse limits

A pairing page can ask WhatsApp for a linking code for a phone number, and WhatsApp then notifies that phone, which may belong to a stranger. The server therefore limits the codes it asks for: 5 per minute across the whole server (burst 5), 3 per pairing page, and one per number per 3 minutes. The number is held only as a keyed hash, in memory. A refused request answers 429; the metric `pairing_phone_code_refused_total` counts them by reason. These limits can be drained on purpose by an attacker who opens pairing pages (see [Security notes](security.md#whatsapp-pairing-known-limits)): watch that metric.

### ENCRYPTION_KEYS and its backup

- `ENCRYPTION_KEYS` is required. It encrypts six secret columns of the whatsmeow session tables and derives the signing secrets of the tokens the server issues to assistants.
- **Back it up outside the database backups, in a secrets manager.** No backup of the key ships with the server. If every key is lost, every user's stored session becomes unreadable: all users must link their WhatsApp again, and no tool works for them until they do.
- Disk or volume encryption is recommended: only the six columns above are encrypted by the application. Device keys, pre-keys, contacts and phone numbers are stored in clear (see [Security notes](security.md#what-is-encrypted-at-rest)).

### Rotating the encryption key

1. Run `whatsapp-mcp genkey` and put the new entry first in `ENCRYPTION_KEYS`, keeping the old one after it: `ENCRYPTION_KEYS="<new>,<old>"`.
2. Stop the server. `rekey` refuses to run while `serve` holds the database.
3. Run `whatsapp-mcp rekey --db-path <path>` with the new `ENCRYPTION_KEYS`. It re-encrypts every value not sealed by the new key, in one transaction: any failure leaves the file as it was.
4. Start the server.
5. Keep the old key listed for 180 days. The tokens the server issues to assistants are signed with a secret derived from the keys, so removing the old key early forces users who have not used their assistant since the rotation to connect again.

**Rotate at least once a year.** The application encrypts with AES-256-GCM and a random 96-bit nonce per value. With random nonces, the chance that two values share a nonce under one key grows with the number of encryptions, and a repeated nonce breaks GCM. Active accounts rewrite their session secrets all the time, so a yearly rotation keeps the count far from that limit.

### Logs

- Logs are JSON on standard output. At the default level, each tool call writes one line: tool, internal user id, duration, status and result count. Message text, chat names, contact names, phone numbers, JIDs and media never reach the logs, and neither do tool arguments or results.
- **`debug` passes whatsmeow's own log lines through verbatim, and they include JIDs and phone numbers.** The server warns at startup when the level is `debug`. Do not use it in production.

### Metrics

With `--metrics`, the endpoint serves these metrics, all prefixed `whatsapp_mcp_`, beside the standard Go runtime (`go_`) and process (`process_`) metrics. No metric carries message content, a user id, a chat id, a JID or a phone number; label values come from the fixed sets listed here, and any other value is counted as `other`.

| Metric | Labels and values |
| --- | --- |
| `tool_calls_total` | `tool`; `status`: `ok`, `error`, `rate_limited`, `canceled`, `invalid_input` (arguments the tool's input schema refused). |
| `tool_call_duration_seconds` | `tool` (histogram). |
| `rate_limited_total` | `kind`: `read`, `write` (a user's per-minute budget), `global` (the instance's WhatsApp request budget). |
| `upstream_requests_total` | `op`: `connect`, `send`, `revoke`, `edit`, `history`, `recent_chats`, `groups`, `logout`, `pair`; `result`: `ok`, `error`. Counts each request made to WhatsApp (one `send` per message, one `revoke` per deletion, one `edit` per edit, one `connect` per session dial). Contact reads are not counted. |
| `live_sessions` | Gauge. WhatsApp sessions held by the server, connecting ones included. |
| `pairings_in_progress` | Gauge. Pairing pages open and not yet claimed or expired. |
| `session_deaths_total` | `reason`: `logged_out`, `banned`, `other`. Sessions WhatsApp ended. Watch `banned`. |
| `undecryptable_messages_total` | `kind`: `undecryptable`, `unavailable`. Messages that reached a session unreadable and are lost to it. A steady rate means missing messages in group chats. |
| `client_disconnects_total` | `result`: `kept`, `unlinked`, `error`. MCP clients that lost their last token (revoked, a refresh token reused, or expired). `kept`: another client still holds the phone. `unlinked`: it was the last one, so the device was logged out and the user's data deleted. |
| `pairing_phone_code_refused_total` | `reason`: `rate`, `cooldown`, `full`. Linking-code requests refused before WhatsApp. |
| `subscriptions_active` | Gauge. MCP subscriptions open (see `subscriptions/listen` in [Data flows](data-flows.md#subscriptions)). Each keeps its user's WhatsApp session connected, so it counts against `live_sessions` and the 30-minute idle disconnect does not apply to that user. |
| `subscriptions_opened_total` | `kind`: `all` (every chat), `chat` (one chat), `other` (a resource URI that names neither); `result`: `ok`, `refused` (bad URI, no read permission, rate limit, 50 subscriptions already open for the account, WhatsApp not linked, server at capacity). |
| `subscription_notifications_total` | `result`: `sent` (one notification written to one listener), `failed` (the write failed or timed out), `coalesced` (a message that rode on the notification already scheduled for its chat). |
| `anchors_stored` | Gauge. Chat anchors on disk, all users; refreshed at start and after each anchor write. |
| `anchors_dropped_total` | Invalid chat anchors refused since start. |
| `waitlist_signups_total` | Accepted sign-ups of the optional email list on the page after pairing (shown to accounts that cannot send). |
| `msgbuf_bytes` | Gauge. Accounted bytes of message content held in memory, all users: the strings plus 128 bytes of overhead per message. |
| `msgbuf_messages` | Gauge. Messages held in memory, all users. |
| `msgbuf_chats` | Gauge. Chats holding at least one message, all users. |
| `msgbuf_users` | Gauge. Users holding at least one message. |
| `msgbuf_bytes_max` | Gauge. Highest `msgbuf_bytes` since the process started. It can exceed the per-user cap by one message per user, since a message is stored and then evicted. |
| `msgbuf_messages_added_total` | Messages stored. Duplicates, revoked ids and messages older than what the caps already evicted from their chat are not counted. |
| `msgbuf_messages_dropped_total` | Messages removed for any reason: window, caps, revoke, unlink. `added - dropped` equals `msgbuf_messages` at rest; a scrape racing a write can read it off by one. |
| `msgbuf_evictions_total` | `reason`: `window` (a chat idle past `MESSAGE_RETENTION`), `count`, `bytes` (a per-user cap, oldest message by date first). |
| `oauth_grants_total` | `kind`: `authorization_code` (code exchange), `refresh_token` (refresh). One per token response to an assistant. |
| `oauth_client_auth_total` | `result`: `ok`; `invalid` (unknown client, malformed or unverifiable assertion, a client secret sent); `downgrade` (a `private_key_jwt` client without an assertion, or a public client with one); `bad_alg`; `lifetime` (assertion expired, too long or not yet valid); `jti_reused`; `keys_unavailable` (the client's key set cannot be fetched); `document_unusable` (a client document held while it is refused or unreachable: the request answers 500 so the client keeps its tokens); `error` (store failure). |
| `oauth_key_set_fetches_total` | `result`: `ok`, `error`, `stale` (served from cache after a failed fetch), `refetch_throttled` (a refetch for an unknown key id within a minute of the last one). |
| `oauth_documents_refused_total` | `reason`: `status_400`, `status_404`, `status_410`, `invalid_json`, `invalid_metadata`, `client_id_mismatch`, `auth_method`, `invalid_keys`, `content_type`, `too_large`, `redirect`, `forbidden_address`. |

The `msgbuf_*` gauges answer "how much memory does the buffer use and how fast does it grow". They read the buffer's counters one by one, so a scrape that races a write can show figures one message apart; they are exact at rest. Expiry shows at the next purge: the buffer sweeps every minute, one minute early, and purges lazily on access. There is no per-user histogram: that would need a snapshot of every user at each scrape.

## What the server stores

- Per user: an internal user id, the WhatsApp account id (JID, which contains the phone number), the linked device id, the date the user connected and the date of their last use.
- The WhatsApp session, in whatsmeow's tables of the same SQLite file: the device row with its private keys and pre-keys (in clear), contact names and push names, the mapping between WhatsApp's two kinds of ids and phone numbers, chat settings, and the message ids with their secrets that whatsmeow needs for decryption. Six secret columns are encrypted with `ENCRYPTION_KEYS`; everything else is in clear.
- Per chat, the chat anchor: the chat id plus the id, direction and time of its last message, kept until unlink, session death or 180 days of inactivity, at most 500 per user. Never message text, names or media.
- Per joined group, the group's name and its member count (table `group_names`), kept until unlink, session death or 180 days of inactivity, at most 500 per user. They are refreshed while the user lists their chats, at most every 10 minutes, and a group the user left is deleted at the next refresh. Never message text or media.
- Group member lists (names and phone numbers) are read from WhatsApp when asked; the server keeps no member list, but the WhatsApp client library stores the id-to-number mappings of members with its other contact data. `list_group_members` asks WhatsApp for one group at a time; the server keeps no member list, while the WhatsApp client library stores the id-to-number mappings it learns (`whatsmeow_lid_map`) and member contact data.
- `revoke_messages` and `edit_messages` store nothing either. Recipients see "This message was deleted" in place of a deleted message and an "Edited" label on an edited one; notification previews and backups on their phones can keep the old text.
- The authorization server's rows: client registrations, hashes of the tokens issued to assistants, hashes of client assertion ids, and sign-ins in progress (they expire after 10 minutes).

Message text and sender names live in memory only. Per user, the buffer is capped at 2000 messages, 2 MiB of accounted bytes and 500 chats, and one stored text at 16 KiB. These caps evict the oldest messages by date.

**Erasing a user.** A user runs `unlink` (their assistant calls it after asking them): the server deletes the session and every row about them. The same happens when the last assistant connected to the account disconnects (it revokes its access, a refresh token is reused, or its access expires): another assistant on the same phone keeps the link, and only its own permission choice is deleted. The same happens when the WhatsApp session ends; removing the device under Linked devices on the phone ends it at the next connection. Run `whatsapp-mcp disconnect` to delete at once. Users unused for 180 days are purged daily, and so are clients unused for 180 days or never used within a day of registering. The database lives on your volume, so your backups hold this data until they expire.

## Website

`GET /` redirects to `--site-url`. The `site/` directory holds the Astro site of the hosted instance (landing page, privacy policy, terms), which you can adapt.

Once the server runs, connect your assistant as described in [Connect Claude and ChatGPT](../README.md#1-connect-claude-and-chatgpt).
