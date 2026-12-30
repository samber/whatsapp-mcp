# whatsapp-mcp

## Purpose

- Remote multi-tenant MCP server. Gives Claude access to user's own WhatsApp: recent chats, contacts, groups, send text messages.
- Links account as linked device, like WhatsApp Web, via unofficial whatsmeow client (`go.mau.fi/whatsmeow`). Official Cloud API cannot read personal chats.
- OAuth 2.1 authorization server toward MCP clients (`internal/mcpauth`, ory/fosite). Upstream sign-in = WhatsApp pairing (`internal/waauth`), not identity provider.
- Message content lives in RAM only (`internal/msgbuf`). SQLite holds users, OAuth rows, whatsmeow session tables, per-chat anchors, never message text.
- One Go binary, one SQLite file, exactly one instance. Module `github.com/samber/whatsapp-mcp`, binary `whatsapp-mcp`, `go 1.26.0` in `go.mod`, `CGO_ENABLED=0`.

## Package map

- `cmd/whatsapp-mcp`: subcommands `serve` (default), `genkey`, `rekey`, `disconnect <user id, account JID or E.164 number>`, `version`, listed once in `allCommands`.
  - `serve.go`: wiring (`authConfig`, scope `whatsapp`, consent sentence per read-only state). `sessions.go`: buffer, session manager, pairing upstream. `metrics.go`: session and pairing hooks.
  - `rekey.go`: re-encrypts six sealed whatsmeow columns under active key, offline, one transaction. `lockDatabase` takes exclusive `flock` beside database; `serve` and `rekey` refuse while other holds it. `lock_other.go` refuses both where `flock` missing.
  - `disconnect`: deletes user's rows, logs device out, deletes device rows. Prints internal user id only, never number or JID typed.
  - `grantended.go`: `OnGrantEnded` hook: deletes the ended client's scopes, then `UnlinkIfAbandoned`; counts `client_disconnects_total`.
  - `shutdown.go`: stop within `shutdownTimeout` (1 minute): drain requests, stop jobs, flush chat anchors, disconnect sessions (no logout), flush again, close store last. Second signal exits at once.
  - `version.go`: `main.version` stamped by `make build` (`git describe`); empty falls back to build info, then `dev`.
  - `TestConformanceWA` runs shared `mcpauth` suite against this wiring. `TestMain` (`sqlite_test.go`) turns SQLite sync off on test connections.
- `internal/brand`: site `tokens.css`, `favicon.svg`, Schibsted Grotesk font, embedded for authorization pages; `TestBrand_*` keeps them byte-identical to `site/`.
- `internal/config`: flags plus unprefixed env (flag name uppercased, dashes to underscores), per-command required values, `Usage`. `Config` prints secrets as `[redacted]`, allowlist and positional arguments as counts.
- `internal/crypto`: rotatable AES-256-GCM keyring (`keyid:base64`), plus blob helpers bound to table and column.
- `internal/jobs`: per-minute `last_seen_at` flush followed by the census (`Store.Census`, aggregate counts only, handed to `WithObserver`); hourly expired `mcpauth` rows and orphan whatsmeow devices; daily purge of users inactive 180 days (rows first, then device logout) and unused clients.
- `internal/limits`: per-user read and write token buckets (burst = per-minute count), global bucket, per-user write lock. `sendquota.go`: sliding hour and day send quotas (`SendQuota`, `TakeAll`).
- `internal/logerr`: `Type(err)` names error's innermost type for logs, never its text.
- `internal/mcpauth`: OAuth authorization server: metadata, CIMD, DCR, `private_key_jwt`, consent, `AppStep` resume, token, revoke, bearer verifier (`UserID`, `ClientID`). `Pending.AuthorizeURL()` replays the authorize request. `internal/mcpauth` is one package kept identical in the 5 MCP repos (clevercloud-mcp, google-contacts-mcp, trakt-mcp, whatsapp-mcp, car-mcp `tesla/`), except `assets/pages.css` (the styles of each app's own pages): change all five copies or none, and keep go-sdk on one version. Shared surface: `Config.OnGrantEnded` (`GrantEndedFunc`: told once a user holds no live token of a client, after revoke, refresh reuse or expiry sweep; nil does nothing), `HoldsLiveTokenTx`, `Pending.ClientID()`, `mcpauth.ClientID(ctx)`, `Pending.AuthorizeURL()`, `RenderPageWithScript` (one fixed inline script allowed by its SHA-256 hash plus `connect-src 'self'`; never build the script from request data). Reference: `internal/mcpauth/README.md`. `conformance/`: shared behavioral suite.
- `internal/msgbuf`: in-memory retention buffer, only home of message text and sender names; it also holds chat titles. Per-chat window, per-user caps (`MaxMessagesPerUser` 2000, `MaxBytesPerUser` 2 MiB, `MaxChatsPerUser` 500), sweep every minute.
- `internal/obs`: Prometheus metrics, namespace `whatsapp_mcp`; `stats.go`: census gauges (`connected_users`, `connections`, `connections_with_scope{scope}`, `mcp_clients{source}`, `active_users{window}`, `groups_stored`, `waitlist_entries`; chats are `anchors_stored`) and `RegisterConfig`, one `config_<setting>` gauge per numeric or on/off setting, wired by `configSettings` in `cmd/whatsapp-mcp/configmetrics.go` (`TestConfigSettingsDocumented` pins the table rows); `msgbuf.go` registers `msgbuf_*` gauges and counters; `userlabel.go` is the `UserLabeler` slog wrapper adding the `user` label (Conventions, Logging).
- `internal/store`: SQLite store, embedded migrations (`users`, `chat_anchors`, `group_names`, `group_members`, `user_clients`, `account_lid_map`, plus `mcpauth` set recorded as `mcpauth/NNN_*.sql`).
  - `account_lids.go`: `AccountLIDs(deviceJID)`, whatsmeow's `LIDStore` of one linked device on the whatsmeow pool: table `account_lid_map (our_jid, lid, pn)`, `our_jid` = `types.JID.String` of the device, no cache, same put rules as `CachedLIDMap` within one account. whatsmeow's own `whatsmeow_lid_map` is one table for every account (audit WA-1): `WhatsmeowContainer` empties it at each start and nothing writes to it. `DeleteDevice` and the hourly sweep remove a device's `account_lid_map` rows. The old purge of shared pairs (`whatsmeow_lid.go`) runs on that empty table: clean-up pending.
  - `whatsmeow.go`: whatsmeow `sqlstore` container on second `*sql.DB` over same file.
  - `anchors.go`: atomic, never-regressing anchor upsert. `user_clients.scopes` (per user and OAuth client): space-separated `read` `write`, empty until the permission page; migration 006 moved the old user-wide `users.scopes` onto each client holding a token. `DeleteUserIfAbandoned` deletes a user whose last client ended, in one transaction with the check that no other client holds a live token or paired in the last 15 minutes (`pairingGrace`).
  - `Open` refuses database recording migration this binary does not embed (`ErrUnknownMigration`); never delete such file.
- `internal/wa`: seam between tools and whatsmeow. Tools see `Session`, `Provider`, sentinel errors only.
  - `manager.go`: one live client per user, lazy connect, idle disconnect (30 min, skipped for a user with a `Watch`), cap 1000 live sessions, session death handling, unlink. `UnlinkIfAbandoned` unlinks only when no other MCP client keeps the user.
  - `watch.go`: `Manager.Watch` opens one subscription of a user (connects the session, blocks its idle disconnect and capacity eviction). `OnActivity` gets each incoming message (not `from_me`) of a watched user, on the event goroutine: it must not block. A watch ends (`Done`) on death, unlink, replacement, shutdown.
  - `client.go`: builds every client through encrypting wrapper; keeps `EnableDecryptedEventBuffer` and `UseRetryMessageStore` off.
  - `anchors.go`: dirty anchors in RAM, one batched write at most every 3 minutes (`anchorFlushInterval`).
  - `recipient.go`: phone number and JID parsing. `groupmembers.go`: `GroupMembers` (one `GetGroupInfo` request, numbers from participant or LID map; a non-empty answer, from `list_group_members` or the `send_messages` mention check, is written through `store.ReplaceGroupMembers`, table `group_members`, in clear; `GroupMember` prints `[redacted]`). `logadapter.go`: whatsmeow logs to slog, text hidden above debug.
  - `securestore/`: wrapper sealing six whatsmeow blob columns. It also overrides `GetOrGenPreKeys` (`prekeys.go`: the missing keys go in one multi-row INSERT on the whatsmeow pool, so the 812-key first-pairing batch commits once instead of 812 times, and a failure stores none) and `GenOnePreKey` (both under `preKeyMu`, so two generators never pick the same key id); pre-keys stay in clear. It also hands every paired device its account's `LIDStore` (`WrapContainer(inner, kr, st.AccountLIDs, st.WhatsmeowPool())`, `Apply` reuses the container's factory and refuses a device on a bare whatsmeow container), never `Container.LIDMap`, and redoes whatsmeow's alternate-id SQL fallbacks of `GetMessageSecret` and `GetPrivacyToken` through that store. A device not yet paired has `LIDs` nil, as in whatsmeow. `watest/`: fake client for tests.
  - `noreceipts_test.go`: AST gate (Conventions).
- `internal/waauth`: pairing upstream behind `mcpauth`: warning page, then QR or phone-number code, permission page (`permission.go`: Read only, or Read and write when `CanWrite` allows, plus the waitlist form); its one fixed script (`permissionscript.go`, allowed by hash) shows a spinner on the Continue button and locks the form while the submit finishes the pairing, never disabling the radios, sign-in keyed by paired account JID. The claim saves the chosen scopes for the pairing client only; a second client pairing the same phone replaces the device (one user, keyed by account JID) and keeps the first client's scopes, unless the previous device had no live session and its logout found it already removed on the phone (`wa.AdoptResult.PreviousDeviceRemoved`, from `logoutIdleDevice`: `ErrDeviceAlreadyUnlinked` only; rows gone, a failed dial, a timeout or a live session prove nothing): `claimDevice` then calls `store.EndOtherClients` (scope rows first, then `mcpauth` `RevokeUserClient` per client, no transaction across it), up to 3 tries, before it deletes the previous device's rows. A failure of the scope delete fails the pairing like a failed adoption; one of a token revoke keeps it (the registry refuses a client with no scope row). Counted in `client_disconnects_total{result}` as `revoked_on_repair` or `repair_failed`. Pairing slot lives 10 minutes (`slotTTL`). Routes under `/oauth/whatsapp/`.
  - Refusals tied to a known slot (expired, busy, too many starts, start failed) show a button to `Pending.AuthorizeURL()`, which replays the client's authorize request. Pages for an unknown browser or step offer no button (`withRetry`).
- `internal/tools`: MCP server, 13 tools and the subscription resources (`subscribe.go`).
  - `limitInFlight` (`inflight.go`) wraps the `/mcp` handler outermost: over `--max-in-flight-requests` (1000) running requests, 503 with `Retry-After`; listen streams count. Metrics `requests_in_flight`, `requests_in_flight_max`, `requests_refused_total`. It counts HTTP requests; the 1000 live WhatsApp sessions cap of `wa.Manager` is a separate limit.
  - `refuseBatches` (`refuse_batches.go`) sits inside the bearer check and outside go-sdk: a POST whose first non-whitespace byte is `[` gets 400 (go-sdk refuses batches only when `MCP-Protocol-Version` is sent); metric `batch_requests_refused_total`. `maxRequestBodyBytes` (1 MiB) is go-sdk's `MaxRequestBodyBytes`; the largest legitimate call (10 `send_messages` items, 4096-rune texts, 20 mentions each, every character `\u`-escaped) stays near 0.8 MiB.
  - `limitStreams` (`streams.go`), a receiving middleware on `subscriptions/listen`, runs before any subscription of the stream opens: `--max-in-flight-streams` (500, below the request cap; a refused stream opens no `Watch`, so connects no session; `stream refused` line with `reason` `server_cap` and the user id; `streams_refused_total{reason}` has that one value, and the refusal also counts in `subscriptions_opened_total{kind="other",result="refused"}`) and `--max-stream-lifetime` (1h, ended by canceling the call context, which closes the stream's `Watch`es like a client leaving). The per-user bound stays `maxSubscriptionsPerUser` (50 subscriptions, enforced and logged in `subscribe.go`); there is no per-user stream cap. Metrics `streams_in_flight`, `streams_refused_total{reason}`, `streams_expired_total`.
  - `subscribe.go`: resources `whatsapp://chats` and `whatsapp://chats/{chat}` (signal only, never message text). Served through `subscriptions/listen`; `resources/subscribe` refused (stateless server). Per-user registry (cap 50), notifications through `ServerSession.NotifyResourceUpdated` so no other user's session is reached (never `Server.ResourceUpdated`, it broadcasts by URI). One update per chat per second (`defaultNotifyDelay`). A watch ending cancels its stream. SDK logger redacts the `uri` attribute (chat id). Every tool needs the calling client's `read` scope, or `write` when it writes, read by `(user, client of the bearer token)`; only `connection_status` and `unlink` are `Unscoped`. A client with no scope is refused (`scopeGate`). Middleware and `Access` in `registry.go`; `chats.go`, `contacts.go`, `groupmembers.go` (`list_group_members`), `status.go` (`connection_status`, `unlink`), `send.go` (`send_messages`, plus `sendBatch`, the runner every write tool shares), `revoke.go` (`revoke_messages`, `edit_messages`), `schedule.go` and `scheduler.go` (scheduled messages); `writeaccess.go` decides per account whether the write tools (`writeTools`) are listed and allowed.
- `internal/web`: HTTP mux: `/mcp` on every method (bearer challenge), OAuth routes, `GET /` redirect to `--site-url`, `GET /.well-known/openai-apps-challenge` only with `--openai-apps-challenge`, metrics basic auth. Renders no page.
- `plugin/claude/`: Claude directory plugin bundle: `.claude-plugin/plugin.json`, `.mcp.json`, `README.md`.
  - MCP server only; no `LICENSE` or icon file of its own (`"license": "MIT"` in `plugin.json`).
  - `README.md` has 40+ words: directory requires it, shows it as listing description.
  - Raise `version` in `plugin.json` on every change to folder: directory publishes each new version from `main`.
  - `TestClaudePluginPackage` and `TestClaudePluginDisclosure` pin its rules. Submission steps: `docs/directory-submission.md`.
- `site/`: Astro website (landing page, privacy policy, terms); own gates and rules in `site/CLAUDE.md`.
- `spike/`: local-only live-verification scratch (gitignored, build tag `spike`, never shipped). Absent from clones.

## Gates

Run all before every commit. `Makefile` has no `gofmt` or `vet` target; run those directly.

```sh
gofmt -l .        # must print nothing
go vet ./...
make lint         # golangci-lint run, 60 s timeout
make test         # go test -race -v ./...
make build        # every package, then CGO_ENABLED=0 dist/whatsapp-mcp
```

- Touching `site/`: run its gates from `site/` (`npm ci`, `npm run check`, `npm run build`, `npm test`, `npm run verify`).
- Touching `plugin/claude/`: also run `claude plugin validate ./plugin/claude`.
- Change tool count in one test only (`TestRegistryHas13Tools`, renamed with count; `TestRegistryHas7ToolsReadOnly` for read-only mode, count without the six write tools). Keep README, plugin, site lists in sync: `site/scripts/check-dist.mjs` compares site list with `tool...` constants.
- Never edit `.golangci.yml` without asking. `goconst` counts literals across files (`min-occurrences: 4`); `gocyclo` fails at 13.

### Testing lessons

- Mutation-test every guard on critical path: apply mutant, check applied (`grep -c`), expect named test to fail, restore by copy and `diff`.
- Guard hidden by another layer (input schema, dial guard) needs own test with that layer off.
- Run full suite twice before reporting green, never only `-run` filter: timing races show under full load.
- Test that waits for one step's effect, then cancels, races next step: wait for last step's effect.
- `dial tcp 127.0.0.1:…: can't assign requested address` after repeated runs = local port exhaustion, not bug: rerun with `-p 1`.

## CI and automation

- `test.yml`: push to `main` and PRs; matrix Go `go.mod` + `stable`; `make build`, `make test`, `make coverage`, Codecov upload.
- `deploy.yml`: push to `main` or manual dispatch, original repository only (never forks); deploys to Clever Cloud with `clever-tools@latest` through `npx` (secrets `CLEVER_TOKEN` and `CLEVER_SECRET`, variable `CLEVER_APP_ID`).
- `lint.yml`: push to `main`, PRs, weekly cron, manual; `golangci-lint-action` with `.golangci.yml` on Go `stable`, 120 s timeout.
- `security.yml`: push to `main`, PRs, weekly cron, manual; Bearer, CodeQL, Trivy. `govulncheck` job commented out.
- `site.yml`: push to `main` and PRs touching `site/**`, workflow, or `internal/tools/*.go` (dist gate reads tool constants); Node from `site/package.json` engines; `npm ci`, `check`, `build`, `test`, `verify` (`build` first: tests read `dist/`).
- `release.yml`: manual dispatch with `semver` input, `samber` only; runs `make test`, strips test files, `docs/`, `site/` from tagged commit, tags, creates GitHub release. No binary, no image.
- `dependabot-automerge.yaml`: auto-merge (squash) of Dependabot `github_actions` PRs only.
- `dependabot.yml`: monthly GitHub Actions, Go modules, npm (`site/`). npm patch and TypeScript major updates ignored (`astro check` refuses TypeScript 7); `astro` and `@astrojs/*` move together.

## Domain jargon

- **Linked device**: companion session of WhatsApp account, like WhatsApp Web. Phone lists it under Linked devices, can remove it.
- **whatsmeow**: unofficial Go client of WhatsApp web protocol, pinned at `v0.0.0-20261202155347-f9f3b1a41006`.
- **JID**: WhatsApp id. Users `user@s.whatsapp.net`, groups `…@g.us`; device JIDs carry `:N`. **LID**: hidden per-user id, mapped to phone numbers per account in `account_lid_map` (whatsmeow's own `whatsmeow_lid_map` is one map for every account: emptied at each start, never written, never referenced: `Container.LIDMap` is banned by the `.LIDMap` AST gate).
- **E.164**: `+` then country code and number, 7 to 15 digits. National formats (`06…`) refused; `00` reads as `+`.
- **Pairing**: QR code or phone-number code that links device. **Pairing slot**: one pairing attempt, 10 minutes, resumed into OAuth via `mcpauth`'s `AppStep`.
- **History sync**: messages phone pushes at pairing and on request. `BuildHistorySyncRequest` asks for messages before known one.
- **Anchor**: chat JID, message id, from-me flag, time in seconds of chat's newest known message. History requests return messages before it.
  - Stored in `chat_anchors`, flushed every 3 minutes in one batch, never regresses (`WHERE excluded.ts > chat_anchors.ts`).
  - At most `MaxChatsPerUser` rows per user; deleted with user.
- **Offline queue**: messages WhatsApp delivers at reconnect; completeness unverified, WhatsApp loss is undetectable from the client.
  - `SynchronousAck` is on (`wa.NewClient`): a queued message is acknowledged after the session buffered it.
  - `list_chats` and `read_chat` wait up to `OfflineSyncTimeout` (5 s) for the end marker (`OfflineSyncCompleted`) of the connection.
  - An unreadable message (`UndecryptableMessage`) flags its chat `MayBeStale` for the session and counts in `undecryptable_messages_total`. Never request a re-send from the phone: it adds phone traffic.
- **Recent-chats request**: anchor-less peer request type 15, sent once after (re)connect; opportunistic, partial chat list on failure.
- **`MayBeStale` / `Incomplete`**: `read_chat` page flags. Stale: no newer message confirmed this session. Incomplete: phone did not answer in time.
- **Retention buffer**: `internal/msgbuf`. Chat's messages expire together `MESSAGE_RETENTION` after chat's last add (received, sent or fetched). Reads do not extend it.
- **Session death**: logout from phone or permanent ban. Deletes user's rows and device, revokes OAuth grant; tools answer "pair again". **Temporary ban** keeps session. A removal on the phone that the server missed (idle session) is found at the next pairing of the account, and then handled for the other clients as a death: their grants end, the user and the pairing client stay.
- **Unlink**: `unlink` tool. Logs device out, deletes user's rows, anchors, buffer. Also runs when the last MCP client of a user disconnects.
- **Subscription**: MCP `subscriptions/listen` stream naming `whatsapp://chats` (every chat) or `whatsapp://chats/{chat}`. Server notifies when a message from someone else arrives; client then calls `read_chat`. Keeps the user's session connected (no idle disconnect) while open; max 50 per user.
- **MCP client**: one OAuth client (Claude, ChatGPT...) of a user. Many clients share one user and one linked device; each has its own scopes (`user_clients`). A pairing that finds the previous device removed on the phone ends every other client's grant.
- **Client disconnect**: client's last live token gone (revoke, refresh reuse, expiry). Deletes its scopes. Unlinks the user only if no other client holds a live token or paired in the last 15 minutes.
- **Read-only mode**: `READ_ONLY=true`. Write tools (`send_messages`, `schedule_messages`, `list_scheduled_messages`, `cancel_scheduled_messages`, `revoke_messages`, `edit_messages`) unregistered, or listed per account when **`READ_ONLY_ALLOWLIST`** names its number. `connection_status` returns `writes_enabled`.
- **`ref`**: client-chosen idempotency key of send item; repeat within 6 hours returns `duplicate`, never sends twice.
- **Upstream**: app's sign-in behind `mcpauth` (`Start`, `Finish`); here `internal/waauth`.
- **OAuth jargon** (CIMD, DCR, `private_key_jwt`, PKCE, RFC 9207 `iss`, RFC 8707 `resource`, RFC 9728): described in `internal/mcpauth/README.md`. Scope `whatsapp`, refresh tokens 180 days.
- **Network volume**: SQLite file may sit on network filesystem, so journal mode DELETE, not WAL. No backup or replication ships.

## Disclosure rule (every public text)

- Apply to every public text: `README.md`, `docs/`, site pages, privacy page, terms, server instructions, tool descriptions.
  - The home page carries the list across `index.astro`, `StoredCards.astro`, `Closing.astro`, `Faq.astro` and `src/data/site.ts`. The group-members sentence sits in the FAQ.
- Apply to Claude plugin too: `plugin/claude/.claude-plugin/plugin.json` description, `plugin/claude/README.md`, Claude connector and plugin directory listings. No OpenAI or ChatGPT plugin text exists.
- State it is linked device, like WhatsApp Web, via unofficial whatsmeow client.
- State it is unofficial: WhatsApp terms do not allow unofficial clients, WhatsApp can restrict or ban accounts.
- State message content stays in memory only, never written to disk or logs, with one exception: the text of a scheduled message is stored encrypted on disk (keyring, table `scheduled_messages`) until it is sent, cancelled or dropped, then deleted; never in logs. Say "1 day", never "24 hours", for how long outcomes are remembered.
- State chat's messages dropped 6 hours after last message received, sent or fetched in that chat.
  - Window set by `MESSAGE_RETENTION`: default and maximum `6h`, minimum `5m`, refused at startup outside.
  - Active chat keeps recent messages while active, bounded by per-user count and size caps.
  - Never write per-message age cap: no "at most 6 hours", no "24 hours".
- State per chat, chat id plus id, direction, time of last message stored on disk until unlink, session death, or 180 days inactivity.
- State data is also deleted when the last MCP client of the account disconnects.
- State per joined group, name plus member count stored on disk the same way (table `group_names`, refreshed while the user lists chats). Never claim chat rows hold no names without that exception.
- State per group whose members were listed, member id, name, phone number and admin flag stored on disk (table `group_members`, replaced after each non-empty member read, which is `list_group_members` or the mention check of `send_messages`, deleted with the user and when the group leaves `group_names`). Never claim group rows hold no names or numbers.
- State whatsmeow also stores contact data and message ids it needs for decryption.
- State members are third parties on the privacy page: names and numbers stored without their involvement. Never claim the server stores no members (`forbiddenPhrases`).
- State "Group member lists are read from WhatsApp when asked; for each group whose members were listed, each member's id, name, phone number and admin flag are stored on disk until unlink, session death or 180 days of inactivity; the WhatsApp client library also stores the id-to-number mappings of members with its other contact data." in every full-list text (`groupMembersPhrase`; plugin README too, not its description).
- State recipients see "This message was deleted" or an "Edited" label after revoke or edit; never promise a message disappears without trace (previews, backups).
- Encryption: "Some session secrets are encrypted at rest; device keys, pre-keys, contacts and phone numbers are stored in clear." Never claim session, database, or file is encrypted.
- State server never marks messages as read, never sends online or typing signal. Never promise senders see nothing or contacts never notice the linked device.
- Pairing warning page (`internal/waauth/templates/whatsapp_warning.html`) is a short summary: it needs only linked device, unofficial, ban risk, "We never store your conversations." and "Metadata are removed at the end of the WhatsApp session, or 180 days without use." (`warningDisclosurePhrases`). Every other public text keeps the full list.
- Check each new public sentence against code in review. Claim code does not enforce = bug: fix code or sentence.
- Add every new flag to configuration table of `docs/self-hosting.md` (`TestPublicTextsSelfHostingCoversEveryFlag`).

## Conventions

### No read receipts, no presence

- Never call or reference `MarkRead`, `SendPresence`, `SendChatPresence`, `SubscribePresence`, `SetPassive`, `SetForceActiveDeliveryReceipts`, `SendAppState` or `DangerousInternals`.
- Never reference `ReceiptTypeRead`, `ReceiptTypeReadSelf` or `ReceiptTypePlayed`. Never use `MethodByName` or `reflect.Method`.
- Build whatsmeow containers, devices, clients only in files `containerRules` allows, through `securestore`.
- `TestNoReadReceiptCalls` (`internal/wa/noreceipts_test.go`) enforces these on every non-test file by AST. Fixtures in `internal/wa/testdata/` are positive controls: must trip every rule.
- Keep `EnableDecryptedEventBuffer` and `UseRetryMessageStore` off: both write message text to disk.

### Secrets and storage

- `ENCRYPTION_KEYS` env only, required. Losing it unlinks every session; no backup ships.
- Six whatsmeow columns sealed with keyring: `whatsmeow_sessions.session`, `whatsmeow_sender_keys.sender_key`, `whatsmeow_app_state_sync_keys.key_data`, `whatsmeow_message_secrets.key`, `whatsmeow_privacy_tokens.token`, `whatsmeow_nct_salt.salt`. Everything else stays clear.
- Sealed value that does not decrypt refused (`ErrUnreadable`), never returned as is.
- Rotate keys with `rekey`, offline: refuses while `serve` holds `flock`.
- Database file mode 0600, directory 0700, `secure_delete` on.
- User deletion runs `deleteChildRows` (`internal/store/users.go`): `deleteUserChildren`, then `mcpauth` `DeleteUserRows`, one transaction. Add every new per-user table to list.
- Never hold store transaction across call into `mcpauth` or whatsmeow pool: app pool has one connection.

### Logging

- go-sdk logs each subscribed resource URI (it holds a chat id): the SDK logger redacts it (`sdkLogger`, `TestSubscribe_LogsNeverHoldTheChatID`). Never log a subscription URI.
- Never log message text, chat or contact names, JIDs (user's own included), phone numbers, message ids, tool arguments or results, QR payloads, pairing codes, allowlist entries, email addresses.
- Log internal user id only, plus the one label below. Log errors with `logerr.Type(err)`: whatsmeow error text can carry JIDs.
- A log line that carries `user_id` also carries `user`, the account's phone number masked to its first 2 and last 4 digits (`+33*****5678`; `maskAccount`, `internal/store/labels.go`; empty when the JID is not a phone-number one), added by `obs.UserLabeler` (`internal/obs/userlabel.go`) from an in-memory map the store keeps (`Store.UserLabel`); the lookup never touches the database, because a log line may be written while a transaction holds its single connection. It is the only form of a phone number any log may carry: never log the JID or the full number. Change what the label shows in `userLabel` only. Never put the label in a metric label or a tool result.
- whatsmeow lines above debug keep only module and level. Debug passes them verbatim: local troubleshooting only, `serve` warns.
- Type holding secret or personal data shows `[redacted]` or count in `String`, `GoString`, `LogValue`; test with `%v`, `%+v`, `%#v` and slog.

### Tools and content

- Media never downloaded: media message keeps only kind and caption.
- Message text, names, titles = untrusted third-party text: bound with `boundText`, call untrusted in tool descriptions and server instructions.
- Tool errors never quote arguments, message text, WhatsApp ids. Map WhatsApp failures by sentinel, never by message.
- Every tool needs `title` and explicit `readOnlyHint`, `destructiveHint`, `openWorldHint` (`TestToolAnnotations`); `Access` sets them.

### Read-only mode

- `READ_ONLY` (`--read-only`): only `true` or `false`, empty is false, read at startup.
- `READ_ONLY=true` with empty allowlist: the six write tools not registered. Server instructions say sending disabled. `unlink` stays.
- `READ_ONLY_ALLOWLIST`: comma-separated E.164 numbers, at most 100, ignored when `READ_ONLY=false`.
  - Matched on paired account's JID, never typed input; `tools/list` filtered per account.
  - Handler refusal (`msgWritesDisabled`) is real gate; hiding is convenience.

### Metrics

- Labels carry fixed values only: never user, chat, client id, JID (`TestMetrics_NoUserLabels`, `TestMetrics_MsgbufNoLabels`).
- Subscriptions: `subscriptions_active` gauge, `subscriptions_opened_total{kind,result}`, `subscription_notifications_total{result}`.
- `msgbuf_*` gauges report buffer size in bytes, messages, chats, users, all users together.
- Keep every metric and label value in sync with metrics table in `docs/self-hosting.md`.
- Every new numeric or on/off flag gets a `config_*` gauge in `configSettings` (never a secret, URL, number or name). Database gauges are aggregate counts: never a per-user or per-chat label.

### General

- Env vars unprefixed (`--db-path` → `DB_PATH`); flags in sync with configuration table in `docs/self-hosting.md`.
- No magic numbers or strings inline: named constants, each with one-line "why" comment.
- Never ignore error. Structured `slog`.
- Every failure returned to a client is logged, with fixed labels only, never error text: a failed call on its `tool call` line (`error_class`; info for an expected outcome, warn for an unreachable upstream, error otherwise); a failed item of a send, revoke or edit batch on a `tool item failed` line (`sendBatch.logItemFailures`: index, status, a reason from a fixed list, never the message text, since some carry an example id); a refused subscription on `subscription refused`; every HTTP answer with a status of 400 or more on `http response failed` (`web.LogFailures`, `internal/web/failures.go`, kept identical in the 5 MCP repos, wrapped around every handler in `newHTTPServer`). Set the `class` where a `toolError` is built; one without a class is logged as `client_error`.
- A new MCP server also means a new entry in `MCP_SITES` (`site/src/data/mcps.ts`) of every other MCP repo: each site's footer links to all the others (rule in `site/CLAUDE.md`), and each README lists the others in its "See also" list above "Tools". Never ship a new server without those PRs.
- Conventional Commits.

## MCP tool design

### Batching

- Design tools around agent tasks, not API calls. Never mirror whatsmeow 1:1.
- Mutating tools take `items` with `minItems: 1`; single-item use is N=1. Never ship unit tool next to plural twin.
- Batch on server. Never rely on agent's parallel tool calls for throughput.
- Return one result per item (`index`, `status`, then id or actionable error) plus one-line summary. Never claim atomicity.
- Destructive tools set `destructiveHint: true`, tell assistant to confirm with user first. No `dry_run`, no preview.
- Make retries safe: natural key or client `ref` deduplicates.
- Reads: keep listing and reading single-query, bounded `limit`, opaque cursor.
- Errors specific and actionable, with correctly formatted example input.
- Never expose generic `batch_operations` tool mixing operation types.

### The 13 tools

- Reads (`readOnlyHint: true`): `list_chats`, `read_chat`, `list_contacts`, `list_groups`, `list_group_members`, `connection_status`. `list_scheduled_messages` is a read tool too but hidden and refused with the write tools (`writeTools`).
- `send_messages` (Write): text only, optional `reply_to` and `mentions`.
- `revoke_messages` (Destroy): delete own messages for everyone. `edit_messages` (Destroy hints): replace text of own text messages.
  - Items `{chat, message_id[, text]}`; message must be held in buffer (`HeldMessage`), `from_me`, young enough.
  - Age limits: `revokeWindow` (47 h, unverified, check in `spike/`), `editMaxAge` (`wa.EditWindow` minus margin).
  - Revoke never names a sender (`buildRevoke` passes the empty one): a foreign sender is an admin delete. `TestBuildRevoke_*` pins it.
  - On success the buffer drops (revoke) or rewrites (edit) the message, window unchanged.
- `unlink` (Destroy): no arguments, acts at once, skips write lock to stop running send batch.

### Scheduled messages

- Tools: `schedule_messages` (Write; items 1 to 10 `{to, text, send_at, ref}`, RFC 3339 with offset), `list_scheduled_messages` (Read access, `NoSession`), `cancel_scheduled_messages` (Destroy; items 1 to 50 `{id}`, id `sm_` + 32 hex). All three are in `writeTools`. Text only, no `reply_to`, no mentions. Files: `internal/tools/schedule.go` (tools, `scheduleOutcomes`), `scheduler.go` (`Scheduler.Run`, started in `runServe` through `bg`), `internal/store/scheduled.go` (table `scheduled_messages`, migration 009).
- Only exception to "message content never on disk": the text is sealed with the keyring (table `scheduled_messages`, column `text`), chat JID in clear, deleted after any attempt, cancel, user deletion or client end (`DeleteClientScopes`, `EndOtherClients`). Never log the text, chat or id: `scheduler.go` logs user id, result and reason only.
- Limits (named constants in `schedule.go`): lead 1 minute, horizon 30 days, 50 waiting per account, `scheduleLateGrace` 30 minutes, tick 10 s. `ref` is unique per user (idempotent scheduling).
- Delivery is at most once. A claim marks the row `sending`; `DiscardInterruptedScheduled` deletes leftover `sending` rows at start (outcome `interrupted`). Unconfirmed or failed sends are final. Transient failures release the row until the grace ends, then `expired`: a late message is dropped, never sent late. Write permission is re-checked at send time for the owning client. Sends reuse `sendBatch.paced` (spacing, write bucket, global bucket, hourly and daily quotas) under the user's write lock, on a context that a stop does not cancel.
- Metrics: `scheduled_messages_total{result}`, `scheduled_messages_pending`.

### Sending

- At most 10 items per call (`maxSendItems`), sent one by one, 2 s apart (`sendSpacing`) within and across calls.
- One call ends within `sendBatchBudget` (40 s), under 60 s client timeout; items that do not fit return `not_sent` in `remaining`.
- Revoke and edit follow the same rules (shared `sendBatch`): spacing and quotas count them with sends; statuses `revoked` and `edited` replace `sent`; no `ref`.
- Statuses: `sent`, `failed`, `not_sent`, `duplicate`. Unconfirmed send = `failed` with unknown outcome: never resend without user.
- Recipients must be known chat, contact or group, or E.164 number among them: unknown numbers are main ban trigger.
- Per account: 60 sends per hour, 200 per day. Server-wide: `GLOBAL_SEND_PER_HOUR` (default 1000) and `GLOBAL_SEND_PER_DAY` (default 5000).
- Quotas, refs, buckets live in memory, reset on restart.

### Latency and rate limits

- Rate limits count WhatsApp requests, not tool calls: each history request and each sent message spends token.
- Keep call's worst case under client timeout; otherwise return partial results plus remaining items.
- On rate limit, fail fast with `retry_after_seconds` and remaining items, so agent retries only what is left.

## References

- Design spec: `docs/superpowers/specs/2026-12-04-whatsapp-mcp-design.md`
- `read_chat` contract: `docs/superpowers/specs/2026-12-04-read-chat-contract.md`
- Session encryption decision: `docs/superpowers/specs/2026-12-04-session-encryption.md`
- Plan: `docs/superpowers/plans/2026-12-04-whatsapp-mcp.md`
- Auth package reference: `internal/mcpauth/README.md`
- Operator docs: `docs/self-hosting.md`, `docs/security.md`, `docs/data-flows.md` (mermaid flows, RAM state, single-instance warning; keep in sync with `internal/wa` and `internal/msgbuf`), `docs/directory-submission.md`

### Parked decisions and open items

- Reviewer account for Claude directory portal: pairing needs phone. Chosen path: ask Anthropic's review team which option they accept, before submitting. Options in `docs/directory-submission.md`.
- Trusted-proxy header: set `TRUSTED_PROXY_HEADER` on hosted instance once proxy known.
- Hostnames decided: website `https://whatsapp-mcp.samber.dev`, MCP server and issuer `https://mcp.whatsapp-mcp.samber.dev`.
- `mcpauth` uses one sign-in cookie name for every MCP sign-in: a second sign-in tab in the same browser breaks the first (its paired device is logged out, nothing stays linked). Fix later with a per-sign-in cookie name; needs a full review of the shared security package.
- Follow-up spike (last plan step) optional: offline queue completeness, type-15 answer, presence seen by contacts.
