# whatsapp-mcp design

Status: Approved by owner 2026-12-04.

## Intent

Give Claude and ChatGPT access to a person's own WhatsApp, through a hosted, multi-tenant MCP server open to anyone. A user links their WhatsApp account once, the way they link WhatsApp Web, and then asks an assistant to read recent conversations and send messages.

The code starts as a copy of `trakt-mcp`. Everything Trakt-specific goes. The OAuth 2.1 authorization server (`internal/mcpauth`), the keyring, limits, jobs, metrics and store skeleton stay.

## Goals

- Linked-device access through the whatsmeow Go library (`go.mau.fi/whatsmeow`). Official Cloud API is out of scope: it cannot read personal chats.
- Anyone can sign in, through the same OAuth flow Trakt used (CIMD, optional DCR, `private_key_jwt`).
- Privacy first: message content is never written to disk. A chat's messages leave memory 6 hours after the last message was received or fetched in that chat.
- Owner decided (2026-12-04): one exception to "nothing about chats on disk". Per chat, the id and time of its last message (the anchor) are stored, so `read_chat` works after a restart. Anchors are metadata, not content, but they are personal data under GDPR: chat ids are contacts' phone numbers and group ids.
- Stay one Go binary, one SQLite file, exactly one instance.

## Non-goals

- Searching across all chats, or any search over old history. Without a message store it cannot exist.
- Media download and upload, voice, calls, status updates, channels, communities administration, payments.
- Backups or replication of live WhatsApp sessions.
- The official WhatsApp Business Platform.

## Anti-goals (a failure even if it works)

- Any message text, media or chat title persisted to SQLite, logs, metrics labels or crash dumps. Stored anchors (chat id, message id, direction, time) are persisted metadata, allowed by the owner; they never carry text, names or media.
- A ban wave: many strangers' accounts flagged because of how this server behaves.
- An assistant tricked by text inside a chat into messaging contacts (prompt injection).
- A user paired without being told that unofficial clients violate WhatsApp's terms.
- The server marks a received message as read, shows the user as online or typing, or changes read state on the phone.
- An allowlisted number appears in a log, a metric, an error or a public text.

## Constraints

- Unofficial client. WhatsApp's help center states that linking to an unofficial client violates its terms and can lead to a temporary or permanent ban. Reports on whatsmeow (`tulir/whatsmeow#810`) show "account at risk" warnings and bans even at low volume. Datacenter IPs and many accounts per IP are reported as extra risk factors; those reports come mostly from vendors and are weak evidence.
- One live connection per user, held by the single instance.
- whatsmeow has no function to fetch or search messages. It has the history WhatsApp pushes after pairing, and `BuildHistorySyncRequest(lastKnownMessageInfo, count)` to ask the phone for older messages of one chat, counted back from a message already held. Unverified, to check against the source: whether the phone must be online, and how much history the phone pushes at pairing.
- GDPR applies to anyone in the EU. Contacts' names and numbers are third-party personal data.

## Approaches considered

1. **In-process session manager.** One binary holds one whatsmeow client per user, plugged into `mcpauth` as the upstream. Matches the codebase, deployment and single-instance rule. A restart drops every live connection; clients reconnect from the stored session.
2. **Separate gateway process.** Sessions live in their own service. Restarts become painless, but it adds a second deployable and an internal API to secure.
3. **One container per user.** Strongest isolation and a per-user IP. Heavy operations and cost; fits only a paid service.

**Chosen: 1.** The owner stated: credentials in SQLite, messages in memory, losing some messages sometimes is fine. This is approach 1; the choice was inferred from that statement, not picked from the list.

## Decisions

### Storage

- SQLite holds, per user: the WhatsApp session (device keys and whatsmeow's own tables), the OAuth data `mcpauth` already stores, the `users` row, and the chat anchors below. No message content.
- Chat anchors (owner decided 2026-12-04; this reverses the earlier "no chat list copy" rule for this one table):
  - Table `chat_anchors`, one row per user and chat: chat JID, last message id, from-me flag, last message time in seconds. This is exactly what `BuildHistorySyncRequest` needs.
  - Never stored there: message text, chat or contact names, media.
  - Kept until `unlink`, session death, or the existing 180-day inactive-user purge. Hard delete, in the same transaction as the user's other rows. (my call)
  - At most `MaxChatsPerUser` rows per user; the oldest by message time is evicted. No separate env var in v1. (my call)
  - Writes: anchors stay dirty in RAM and are written at most once every 3 minutes (`anchorFlushInterval`), one batched transaction for all dirty users, never one write per message. Why: limits writes to a SQLite file that may sit on a network volume. Owner decided.
  - A graceful stop flushes every dirty anchor at once, before the store closes. An idle disconnect flushes that user's dirty anchors. (my call) A crash can lose up to 3 minutes of anchor updates.
  - A write never replaces a more recent stored anchor for the same user and chat. The check is atomic in SQL (`ON CONFLICT ... DO UPDATE ... WHERE excluded.ts > chat_anchors.ts`), never read-then-write. Owner decided. Strictly newer wins; on equal time the stored row stays. (my call)
  - The exactly-one-instance rule stays: two live clients on one WhatsApp device replace each other. This guard only prevents anchor regression if two processes ever write the same file; it does not make two instances supported.
- whatsmeow's SQL store also keeps metadata in clear: contact names and push names (`whatsmeow_contacts`), chat and sender JIDs with message ids for messages carrying a message secret (`whatsmeow_message_secrets`), LID to phone number pairs (`whatsmeow_lid_map`), chat settings and privacy tokens (`whatsmeow_chat_settings`, `whatsmeow_privacy_tokens`). It needs them for decryption. Accepted and disclosed on the privacy page. (my call)
- whatsmeow's `EnableDecryptedEventBuffer` and `UseRetryMessageStore` stay off: both write message text to disk. A test asserts it. (my call)
- Session store encryption (owner decided 2026-12-04: option B of `2026-12-04-session-encryption.md`; the driver stays `modernc.org/sqlite`):
  - The secret blob columns of six whatsmeow tables are encrypted with the app keyring (AES-256-GCM, `keyid:` prefixed like the other ciphertexts): `whatsmeow_sessions.session`, `whatsmeow_sender_keys.sender_key`, `whatsmeow_app_state_sync_keys.key_data`, `whatsmeow_message_secrets.key`, `whatsmeow_privacy_tokens.token`, `whatsmeow_nct_salt.salt`.
  - Everything else in the file stays in clear, including the device private keys and pre-keys (`whatsmeow_device`, `whatsmeow_pre_keys`), all JIDs, contact and push names, the LID map, chat settings, `users`, `chat_anchors` and `waitlist`. They cannot be wrapped without forking whatsmeow (decision doc section 2B).
  - File mode 0600, directory 0700. `docs/self-hosting.md` recommends disk or volume encryption.
  - `ENCRYPTION_KEYS` is required. Losing it unlinks every user's sessions; no backup ships.
  - Whole-file encryption (option A: `ncruces/go-sqlite3` with `adiantum`) is a follow-up.
- Message content lives only in a per-user in-memory buffer:
  - Per-chat window, set by env var `MESSAGE_RETENTION`: all buffered messages of a chat expire together that long after the last time a message was added to the chat (live message or fetched history). Default 6h, maximum 6h, minimum 5 min; startup refuses values outside. Reads do not extend the window. Owner decided 2026-12-04.
  - A chat that keeps receiving messages keeps its recent messages in memory while it stays active; the per-user count and size caps bound it. (owner decided 2026-12-04: no per-message age cap)
  - Thread completeness (owner decided): removal always goes from the old end (message date, then id) to the new end, so a chat's retained messages are always its newest contiguous suffix. Example: an older message fetched 4 h ago keeps recent messages received 10 h ago alive.
  - Enforced lazily on access and by a periodic sweep, which purges one sweep interval early. The default, maximum and minimum are named constants with a "why" comment.
  - Also bounded per user (message count and bytes) so one user cannot exhaust the process. The builder picks the numbers. These caps evict by message date, oldest first, never by reception order; across chats, from the chat whose oldest retained message is oldest.
  - Lost on restart and on disconnect. Losing messages is accepted.
  - Messages fetched on demand by paging back also enter the buffer; a fetched page is an add to the chat and restarts its window.
  - This replaces the earlier per-message clock counted from reception.

### Sign-in and pairing

- `internal/traktauth` is replaced by a WhatsApp upstream. The authorization page shows the ban warning, then a QR code with a phone-number pairing code as the alternative. The user must accept the warning before the code appears.
- The pairing page uses the `AppStep` mechanism in `mcpauth` (`FinishResult.AppStep`, `Server.Resume`): the app writes its own page and resumes the sign-in once WhatsApp confirms the link.
- Pairing must not request full history sync, and any history WhatsApp pushes is dropped or put in the retention buffer. Whether pairing can suppress history is unverified.
- User identity: the WhatsApp account's own JID. The first pairing creates the user. A later pairing of the same account signs the same user in.
- One linked device per user. A new pairing of a known JID replaces the old session. (my call)

### Sessions

- `Manager` holds one live client per user.
- A cap on concurrent live sessions (value left to the builder). Idle sessions disconnect and reconnect on the next tool call.
- Logout from the phone, a ban, or a revoked link ends the session: delete the stored session row and report a clear "pair again" error from every tool.
- When the WhatsApp session dies, also revoke the user's OAuth grant, so the client gets 401 and signs in again. (my call)
- After a restart or an idle disconnect, the RAM buffer starts empty. Never send a request to WhatsApp automatically at connect.
- Anchor sources after a (re)connect, in order (my call; details in the `read_chat` contract):
  1. Stored anchors from SQLite: the primary source after a restart. Reading them costs no WhatsApp request.
  2. The offline queue WhatsApp delivers at reconnect: its messages enter the buffer and give newer anchors. Completeness unverified.
  3. The anchor-less recent-chats request (peer request type 15), sent on the user's first `list_chats` or `read_chat` after a (re)connect. Opportunistic and unverified: on failure, the server falls back to a partial chat list built from the sources above. Owner decided (plan B: build without extending the spike).
- Limit, stated honestly: an anchor returns only messages before itself. Messages between a stored anchor and now come only from the offline queue or the type-15 answer. If both fail, `read_chat` can show a stale latest page.
- Fetched messages stay in RAM only, under the retention cap. These requests cost WhatsApp requests and may need the phone online (unverified).
- Shutdown follows the existing pattern: stop new work, drain requests, flush dirty anchors, disconnect sessions, then close the store.
- No egress proxy in v1.

### Tools (proposed; the builder refines)

Reads, all `readOnlyHint: true`:

- `list_chats`: recent chats with last message time and unread count. Titles are untrusted text. The first call after a (re)connect asks the phone for the chat list (see Sessions); if the phone does not answer, it returns a partial list, marked as partial.
- `read_chat`: messages of one chat from the buffer, and when it holds too few, one history request to the phone, anchored on a held message, the cursor or the stored anchor. Paging by `before`. The first call after a (re)connect fills the empty buffer from the phone (see Sessions).
- `list_contacts` and `list_groups`: from the session store.
- `connection_status`: linked, connecting or needs pairing.

Writes:

- `send_messages`: see below.
- `unlink`: no arguments, acts at once: log out of WhatsApp, delete the session and all user rows (anchors included), clear the buffer. No `dry_run`. Its description tells the assistant to confirm with the user before calling it. (my call)

Every tool needs a `title` and explicit `readOnlyHint`, `destructiveHint`, `openWorldHint`. Message text and chat names returned by reads are untrusted input, as comment text was for Trakt: bound their length and say so in tool descriptions and server instructions.

### Sending (decided by the owner, last message wins)

- `send_messages` takes `items` with `minItems: 1` and `maxItems: 10`. Each item is a recipient and a text.
- Owner decided: send at once, no preview. Injection risk is handled by the batch cap, rate caps and untrusted-text rules only. No `dry_run`.
- The server sends the items one after another with a 2-second sleep between consecutive sends. Worst case about 18 seconds; the builder verifies it fits the MCP client timeout.
- One result per item: `index`, `status`, then message id or an actionable error, plus a one-line summary. No atomicity claim.
- Mine: items carry an optional client-chosen `ref`, and a repeated `ref` within 6 hours returns the first result instead of sending again. A WhatsApp send has no natural key, so a retry after a timeout would send twice.
- Mine: a per-user sends-per-hour and sends-per-day cap beside the batch cap, since ten messages per call can still be called repeatedly. Numbers left to the builder.
- Mine: recipients must be an existing chat or contact JID, or a phone number. Messaging unknown numbers is the main reported ban trigger, so the builder decides whether numbers outside the user's contacts are refused in v1.
- This replaces two earlier statements in this conversation (one recipient per call, and an exemption from the batching rule). The batching rule in `CLAUDE.md` therefore applies to sending and needs no exemption.

### No read receipts, no presence (owner decided 2026-12-04)

- The server never sends a read or played receipt and never changes the user's read state on WhatsApp. Reading, listing or paging never changes WhatsApp state.
- Forbidden whatsmeow calls (v0.0.0-20261202155347-f9f3b1a41006): `Client.MarkRead` (`receipt.go:202`, the only sender of read and played receipts); `SendPresence` and `SendChatPresence` (`presence.go:64,130`, online and typing state); `SubscribePresence` (`presence.go:89`, sends a presence subscription request); `SetPassive` (`connectionevents.go:216`; our code never toggles active or passive); `SetForceActiveDeliveryReceipts(true)` (`receipt.go:260`); any `SendAppState` patch that marks a chat read (`appstate.go:557`). A plan gate enforces this.
- No presence signal (owner decided 2026-12-04): the server never sends an online, offline or typing signal and never subscribes to contacts' presence.
- Library facts, same version: whatsmeow never sends a presence update by itself. Its only automatic connection-state signal is `SetPassive(ctx, false)` after every connect (`connectionevents.go:200`), which tells the server this device receives events; the library needs it and we do not control it.
- Unverified live: whether contacts can ever see the account as "online" while the server is connected. The spike never sent presence and the owner saw nothing, but no contact was asked. Plan Task 13 checks it.
- The library still acknowledges delivery automatically. A client never marked online sends delivery receipts of type "inactive", which official apps do not render as ticks (`receipt.go:285-302`). Senders may still get that acknowledgement. Per the library source, unverified live.

### Read-only mode and email waitlist (owner decided 2026-12-04)

- Flag `--read-only`, env `READ_ONLY`, config field `ReadOnly`, boolean, default false. `READ_ONLY=true` disables writes. Only "true" or "false"; empty means false; anything else is refused at startup with the example `READ_ONLY=true`. Read at startup; a restart changes it. (my call)
- "Read-only" means the read tools plus `unlink`. `unlink` is the user's data-deletion path; on WhatsApp's side it only logs the device out. (my call, flagged for the owner)
- When `READ_ONLY=true`, `send_messages` is not registered and is absent from `tools/list`. A call from a cached list is refused with `ErrWritesDisabled`: "Sending is disabled on this server for now." Server instructions say sending is disabled, so assistants do not promise to send.
- Allowlist (owner asked for it 2026-12-04): accounts that keep `send_messages` when `READ_ONLY=true`.
  - Env `READ_ONLY_ALLOWLIST`, flag `--read-only-allowlist` (name is my call; the owner may rename): comma-separated E.164 numbers, e.g. `READ_ONLY_ALLOWLIST=+33612345678,+4915112345678`. Spaces trimmed; empty means no exemption; a trailing comma is accepted, empty entries are skipped. (my call)
  - Strict parse at startup: each entry matches `^\+[1-9][0-9]{6,14}$`, duplicates collapsed, at most `maxAllowlistEntries = 100` (bounds the config and the match set). An invalid entry refuses startup with the example above and names the entry by index only, never its value. (my call)
  - Ignored when `READ_ONLY=false`; startup then logs one warning with the count, not the numbers. (my call)
  - The config type prints only the count in `String`, `GoString` and `LogValue`. Numbers never appear in logs, metrics or errors. (my call)
  - Matching uses the account's own phone-number JID proven by WhatsApp at pairing (`users.wa_jid` user part, device suffix and server stripped, `+` prefixed), never a value the user or client typed. (my call)
  - Re-evaluated at every `tools/list` and every `send_messages` call from the startup set, with no per-user cache; changing the list needs a restart. (my call)
  - An allowlisted account sees and calls `send_messages` as if `READ_ONLY=false`; others behave as above. Tool visibility becomes per user. The handler-side refusal is the real gate; hiding is a convenience. (my call)
  - With a non-empty allowlist, `send_messages` is always registered and `tools/list` is filtered per authenticated user. With an empty allowlist, it is not registered. (my call)
  - Server instructions are global, so in read-only mode with an allowlist they say sending may be disabled for this account and point to `connection_status`. (my call)
  - `connection_status` returns `writes_enabled: true|false` for the calling account. (my call)
- When `READ_ONLY=true`, the pairing warning page shows a notice ("Sending is disabled for now on most accounts. Leave your email and we will contact you when sending is active.") and a form: one email input, a consent checkbox ("I agree to be contacted once, by email, when sending is available"), a submit button. It posts to `POST /oauth/whatsapp/waitlist`, which needs the same pairing slot, cookie and step secret as `/link`, and confirms on the same page. No script. When `READ_ONLY` is false, neither the notice nor the form appears. The page comes before pairing, when the account is unknown, so allowlisted accounts see it too: a known compromise; a post-pairing variant is possible later. (my call)
- The email is optional: the user can pair and use the read tools without it. (my call)
- Storage: table `waitlist(email TEXT PRIMARY KEY, created_at INTEGER NOT NULL) STRICT`. The email is trimmed, lowercased, parsed with `net/mail.ParseAddress` and refused with a display name or over 254 bytes. One row per email; a duplicate answers success, revealing nothing.
- Not linked to the user id or the WhatsApp JID (data minimization). (my call)
- Abuse bounds on this unauthenticated write: request body at most 4 KiB, a global bucket of 10 submissions per minute, at most 100000 rows, at most 3 submissions per pairing slot.
- Rows older than 365 days are purged by the daily job. (my call)
- Never log an email address. Metric `waitlist_signups_total`, no labels. The server never sends the email anywhere; the owner reads it from SQLite directly (no export command in v1).
- The privacy page states what is collected (the email), why (one contact when sending is available), where (the server's SQLite file), for how long (up to 365 days) and how to ask for deletion.
- FLAG for the owner: the owner's global rule keeps marketing and user-tracking details out of the public repo. The privacy page must still disclose the collection (GDPR). So the waitlist appears only on the privacy page and in the page copy, never in README, `docs/self-hosting.md` or `CLAUDE.md`, beyond the `READ_ONLY` config row.

### Limits

- Per-user read and write token buckets stay. A global budget bucket toward WhatsApp replaces the Trakt one; its numbers are left to the builder.
- Rate limits count upstream requests, not tool calls: a history request and each send each spend a token.

### Privacy and logging

- Never log message text, chat names, phone numbers or media. Secret-bearing types show `[redacted]`, as `config.Config` does.
- Never log chat JIDs or message ids from stored anchors either.
- Metrics carry no per-user or per-chat labels. The `anchors_stored` gauge is one total.
- The retention story must match the code and stays the headline. Allowed public sentence: "Message content stays in memory only: a chat's messages are dropped 6 hours after the last message was received or fetched in that chat. It is never written to disk or to logs." Forbidden: any sentence promising a flat "at most 6 hours" per message, or any per-message age cap. The privacy page adds: "A chat that keeps receiving messages keeps its recent messages in memory while it stays active; the per-user count and size caps bound it." The anchor sentence below follows it. Every public privacy sentence is checked against the code in review.

### Disclosure

- Every public text (README, docs, site, privacy page, terms, server instructions, tool descriptions, plugin descriptions and directory listings: the Claude plugin bundle `plugin/claude/` and the Claude connector and plugin listings only) states: linked-device connection, unofficial with ban risk, and the retention sentence above (6-hour window per chat after its last message). Rule: `CLAUDE.md` section "Disclosure rule (every public text)".
- It also states: chat ids and the id and time of the last message per chat are stored on disk until unlink, session death or 180 days of inactivity.
- The privacy page also states that whatsmeow stores contact data and message ids it needs for decryption.
- Encryption sentence for the privacy page and `docs/security.md`: "Some session secrets are encrypted at rest; device keys, pre-keys, contacts and phone numbers are stored in clear." No public text claims the session or the database is encrypted.
- The privacy page may say: "Reading messages through this server does not mark them as read." The gate in "No read receipts, no presence" enforces it. No public text promises that senders never see any acknowledgement.
- The privacy page may say: "This server never sends an online or typing signal on your behalf." The same gate enforces it. No public text claims contacts never see any activity of the linked device.

## What goes, what stays

Remove:

- `internal/trakt` (including the 97k-line generated client and `gen/filterspec`), `internal/traktauth`, and the tool files that call Trakt.
- `plugin/openai/` and `plugin/assets/` (no OpenAI or ChatGPT plugin ships), `site/` Trakt copy, `docs/superpowers` Trakt specs and plans, the Trakt parts of `README.md`, `docs/*.md` and `CLAUDE.md`.
- Trakt flags (`TRAKT_CLIENT_SECRET`, API key, and similar), the `Makefile` generate and spec-fetch targets, `spec-drift.yml`.
- Module path `github.com/samber/trakt-mcp`, binary name `trakt-mcp`.

Keep: `internal/mcpauth`, `crypto`, `limits`, `jobs`, `obs`, `brand`, `config`, `store` skeleton, `web`, shutdown wiring, CI workflows, the tool-registry pattern.

New module path `github.com/samber/whatsapp-mcp`, binary `whatsapp-mcp`.

`site/` stays and is rewritten for WhatsApp in a late plan step. The privacy page is required. (my call)

Add (owner asked 2026-12-04): a Claude directory plugin bundle `plugin/claude/` (`plugin.json`, `.mcp.json`, `README.md`), copied from `samber/google-contacts-mcp`. It points at the hosted MCP server with scope `whatsapp`; its description and README follow the Disclosure rule. Final hostnames are open, to be given by the owner.

## Working copy

- This directory has no `.git`. The owner accepted deletion without undo.
- My suggestion: until the new code builds green, the plan moves removed trees to a scratch trash directory with `mv` instead of deleting them.

## Left to the builder

- First plan step: a live verification spike on the owner's spare WhatsApp account, before `read_chat` is designed. Check the history pushed at pairing and whether it can be suppressed, whether `BuildHistorySyncRequest` needs the phone online, and what the phone returns for a chat-list request. Adjust `read_chat` and the reconnect fetch if the results differ from Constraints. Done 2026-12-04; the owner chose not to extend it before building. The remaining checks are an optional, non-blocking follow-up.
- Buffer limits, session cap, rate numbers, idle timeout.
- The exact tool schemas and the `read_chat` paging contract.
- Decided: the whatsmeow session store is partly encrypted through a store wrapper (see Storage). Whole-file encryption stays a follow-up.
- The pairing page layout, within the brand tokens.
- Order of work:
  1. Move Trakt code to a scratch trash directory with `mv`.
  2. Get the build green.
  3. Run the live spike on the spare account.
  4. Design `read_chat` from the spike results.
  5. Add the WhatsApp upstream and the tools.
