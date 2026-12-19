# Session store encryption at rest

Date: 2026-12-04. Status: Owner chose option B (partial wrapper); option A (ncruces/adiantum, whole-file encryption) not taken, kept as a follow-up. The driver stays `modernc.org/sqlite`. Plan: Task 5c.

## Residual in clear (option B, from section 2B)

- Device row: private keys (`noise_key`, `identity_key`, `signed_pre_key`), `adv_key`, `jid`, `lid`, `push_name` (`whatsmeow_device`).
- Pre-key private keys (`whatsmeow_pre_keys`).
- All JIDs, contact and push names (`whatsmeow_contacts`, every table's address columns).
- LID to phone number map: one per account in the app table `account_lid_map` (whatsmeow's database-wide `whatsmeow_lid_map` is emptied at start and unused; see audit finding WA-1).
- Chat settings (`whatsmeow_chat_settings`).
- App tables: `users`, `chat_anchors`, `waitlist`, and the `mcpauth` rows.

Only the six blob columns of section 2B are encrypted.

Limit of the encrypted columns: the associated data is table and column only, not the row and not the account (`our_jid`). Someone with write access to the database file can copy one account's secret into another account's row of the same table, and it decrypts there. Accepted (owner decision, 2026-12-04): the same access already exposes the device private keys and pre-keys in clear.

Constraints: `CGO_ENABLED=0`, one Go binary, one SQLite file, exactly one instance, key material from `ENCRYPTION_KEYS` (`internal/crypto` keyring), the file may sit on a network volume (journal mode DELETE).

Versions read: whatsmeow `v0.0.0-20261202155347-f9f3b1a41006` (schema v16), `modernc.org/sqlite v1.63.0`, `github.com/ncruces/go-sqlite3 v0.38.2` (tagged 2026-11-30, MIT).

## 1. What the file holds

Source: `store/sqlstore/upgrades/00-latest-schema.sql`, `store/sqlstore/container.go`, `store/sqlstore/store.go`.

| Table | Secret key material | Personal data | Neither |
| --- | --- | --- | --- |
| `whatsmeow_device` | `noise_key`, `identity_key`, `signed_pre_key` (private keys), `adv_key` | `jid`, `lid` (phone number, account id), `push_name`, `business_name` | signatures, `platform`, `adv_details` (identifying, not secret) |
| `whatsmeow_identity_keys` | none (contacts' public identity keys) | `their_id` (contact addresses) | `identity` |
| `whatsmeow_pre_keys` | `key` (one-time pre-key private keys) | `jid` | `key_id`, `uploaded` |
| `whatsmeow_sessions` | `session` (Signal ratchet state) | `their_id` | |
| `whatsmeow_sender_keys` | `sender_key` (group chain keys) | `chat_id`, `sender_id` | |
| `whatsmeow_app_state_sync_keys` | `key_data` (decrypts synced contact names and chat settings) | | `fingerprint`, `timestamp` |
| `whatsmeow_app_state_version`, `_mutation_macs` | | | versions, hashes, MACs |
| `whatsmeow_contacts` | | `their_jid`, `first_name`, `full_name`, `push_name`, `business_name`, `redacted_phone` | |
| `whatsmeow_chat_settings` | | `chat_jid`, muted, pinned, archived | |
| `whatsmeow_message_secrets` | `key` (per-message secret: edits, polls, reactions) | `chat_jid`, `sender_jid`, `message_id` | |
| `whatsmeow_privacy_tokens` | `token` (credential toward privacy-gated contacts) | `their_jid` | timestamps |
| `whatsmeow_nct_salt` | `salt` (purpose unverified; treated as secret) | `our_jid` | |
| `account_lid_map` (app table, whatsmeow's `LIDStore` per device) | | `our_jid`, `lid`, `pn` (phone numbers, one map per account) | |
| `whatsmeow_lid_map` | | `lid` to `pn` pairs of every account together: emptied at each start, never written (replaced by `account_lid_map`) | |
| `whatsmeow_event_buffer`, `whatsmeow_retry_buffer` | | `plaintext` holds message content, only when `EnableDecryptedEventBuffer` / `UseRetryMessageStore` are on; the spec keeps both off | hashes, timestamps |

The other tables in the same file:

- `users`: `wa_jid`, `device_jid` (phone numbers).
- `mcpauth`: `auth_tokens` stores token signatures (HMAC), never the tokens; `data` is fosite request JSON (scopes, filtered form, user id). `auth_pending.app_data` is unencrypted by design (README). `auth_assertion_jtis` stores hashes. No secret a database reader can replay, but it links users to clients.
- `chat_anchors` (Task 5b): chat JID, message id, direction, time per user and chat.
- `waitlist`: email addresses.

So every table but the MAC and version tables carries either key material or personal data, and the JIDs that index them are phone numbers.

## 2. Candidate designs

### A. Whole-file encryption: `ncruces/go-sqlite3` with the `adiantum` VFS

- Pure Go: SQLite compiled to Wasm, then translated to Go by wasm2go (no wazero runtime in this version). `database/sql` driver name `sqlite3`. Package `vfs/adiantum` wraps the default VFS; `vfs/xts` offers AES-XTS (FIPS primitives) as an alternative.
- Every file is encrypted in 4 KiB blocks: database, rollback journal, WAL; temporary files get random keys (keep them in memory with `PRAGMA temp_store = memory`). Only super-journals (file names only) stay in clear.
- Verified with a probe (`CGO_ENABLED=0`, darwin/arm64):
  - `sqlstore.NewWithDB(db, "sqlite3", nil).Upgrade` succeeds; DSN pragmas carry over unchanged (`_pragma=foreign_keys(1)`, `journal_mode(DELETE)`, `busy_timeout`, `secure_delete`, `_txlock=immediate`).
  - A second `*sql.DB` on the same file (the planned `WhatsmeowContainer`) reads fine.
  - The file has no `SQLite format 3` header and no plaintext row text.
  - Wrong key: `file is not a database` at open. No key: `unable to open database file`. Neither changes the file.
  - Rotation: the online backup API (`driver.Conn.Raw().BackupInit`) copies the database into a new file under a new key, which then reads back correctly. `adiantum` has no in-place `rekey` pragma.
  - Probe binary with whatsmeow: 20.4 MB on ncruces versus 16.7 MB on modernc (about +3.7 MB once modernc leaves the build). Open plus whatsmeow upgrade: about 5 ms on both.
- Locking: OFD locks on Linux and macOS, so the `disconnect` subcommand beside `serve` stays safe. Behavior of OFD locks on a network filesystem: unverified (the same open question exists today).
- Leaves in clear: nothing in the database file. Data in process memory and in logs is out of scope.
- Weaknesses (documented by the package): deterministic, so whoever holds several snapshots learns which blocks changed; no integrity MAC, so tampering is not detected (it yields garbage or `SQLITE_CORRUPT`, not a chosen value).
- Cost: change the driver of the whole app (store, whatsmeow pool, `cmd` test `TestMain`, spike), key derivation, a `rekey` subcommand. `mcpauth` takes a `*sql.DB` and needs no change except its own tests, which may keep modernc.

### A2. modernc.org/sqlite with an application VFS

- modernc v1.63.0 has no encryption. It does expose `vfs.Register` for a read-write VFS written by the application, so an encrypting VFS could be built on it.
- Rejected: the cipher layer would be ours to write and audit, and `Register` documents that nothing keeps a second process away from the database, which breaks `disconnect` beside `serve`.

### B. Wrapper around the whatsmeow store interfaces

- `store.AllSessionSpecificStores` has 12 interfaces and 60 methods; `LIDStore` adds 5, `DeviceContainer` 2. Every one must be wrapped, since `Device.SetAllStores` replaces all of them at once.
- Feasible without a fork for 6 blob columns: sessions, sender keys, app-state sync keys, message secrets, privacy tokens, NCT salt.
- Not feasible for the rest:
  - The device row: `Container.PutDevice` writes the private keys, columns have `CHECK (length(...) = 32)`, and `initializeDevice` resets `device.Container` and every store to the inner `SQLStore`. Encrypting it means a device table and loader of our own, tracking upstream's schema.
  - Pre-keys: `GetOrGenPreKeys` and `GenOnePreKey` generate and insert the private key inside `SQLStore`, with a 32-byte `CHECK`. The wrapper never sees them, so they stay in clear.
  - `MigratePNToLID` copies session, identity and sender-key blobs between addresses in SQL, so an address cannot be bound as AAD.
- Leaves in clear: pre-keys, all JIDs, contact and push names (unless also wrapped), LID map, chat settings, `users`, `chat_anchors`, `waitlist`.

### C. Column encryption in a `database/sql` driver wrapper

- Would rewrite, by position, the arguments of every statement `sqlstore` sends (dozens of query constants). `CHECK (length(...))` constraints, `replace(...)` and `LIKE` on key columns, and statements that copy blobs in SQL defeat it.
- Not realistic.

### D. Fork or patch `sqlstore`

- About 1,700 lines (`container.go`, `store.go`, `lidmap.go`) plus 16 migrations, versioned in `whatsmeow_version`. Removing the `CHECK` constraints means our own migrations diverging from upstream's numbering.
- whatsmeow is pinned to a pseudo-version and must follow WhatsApp protocol changes quickly; every update becomes a rebase. Same clear-text leftovers as B unless every name column is patched too.

### Comparison

| | A: ncruces + adiantum | A2: modernc VFS | B: store wrapper | C: driver rewrite | D: fork |
| --- | --- | --- | --- | --- | --- |
| Device and pre-key private keys | encrypted | encrypted | device: needs own table; pre-keys: clear | blocked by `CHECK` | encrypted |
| Personal data (JIDs, names, anchors, emails) | encrypted | encrypted | clear | clear | clear unless patched |
| `CGO_ENABLED=0` | yes (verified) | yes | yes | yes | yes |
| Upstream tracking cost | none for whatsmeow | none | high (67 methods) | very high | very high |
| Crypto code we write | key derivation only | full cipher | AES-GCM calls | AES-GCM calls | AES-GCM calls |
| Rotation | backup into new file, offline | ours to build | per-row re-encryption | per-row | per-row |
| Driver change for the whole app | yes | no | no | no | no |
| Integrity | none (no MAC) | ours | GCM per value | GCM per value | GCM per value |

## 3. Recommendation: A, `ncruces/go-sqlite3` with the `adiantum` VFS

Not taken: the owner rejected the driver swap and chose B. This section is kept for the follow-up.

Why: it is the only design that encrypts the private keys whatsmeow generates and writes itself, and it covers every other table (anchors, emails, OAuth rows) for free. It needs no change to whatsmeow and keeps `CGO_ENABLED=0`. The cost is a driver swap the probe showed to be small: the app has no modernc-specific code beyond the import and the driver name.

### Smallest task list

1. `internal/crypto`: add `func (kr *Keyring) FileKeys(label string) []FileKey` (`FileKey{ID string; Key []byte}`), HKDF-SHA256 per key as `HMACSecrets` does, active key first. Label constant `sqliteFileKeyLabel = "sqlite-file"` (why: separates the file key from the HMAC secrets derived from the same key).
2. `internal/store/store.go`:
   - Swap the import to `github.com/ncruces/go-sqlite3/driver` plus `vfs/adiantum`; `driverName = "sqlite3"`; add `vfs=adiantum` and `PRAGMA temp_store = memory`.
   - Pass the key through `driver.Open`'s connection callback (`PRAGMA hexkey`), never in the DSN, so it cannot appear in an error or a stored connector. Verify by test that the key pragma runs before the others.
   - `Open` tries `FileKeys` in order. With a non-active key it opens and logs a warning naming the key id (never the key) and telling the operator to run `rekey`. With no matching key it fails with a clear error and never creates or writes the file.
   - A missing file is created under the active key.
3. `WhatsmeowContainer` (Task 5): open its own `*sql.DB` with the same DSN and the same key callback, then `sqlstore.NewWithDB(db, "sqlite3", log)`. Cap its pool (for example 4 connections) because each connection costs more memory than on modernc.
4. `cmd/whatsapp-mcp`: restore `rekey`. It refuses to run while `serve` holds the file, copies through the backup API into `<db>.rekey` under the active key, runs `PRAGMA integrity_check` on the copy, fsyncs, keeps the old file as `<db>.pre-rekey`, then renames. Startup refuses to run if a stray `<db>.rekey` exists.
5. Tests (`internal/store`):
   - `TestEncryptedFile_NoPlaintext`: write a device row via whatsmeow, an anchor, a waitlist email and a user; read the raw file bytes and the `-journal` during a transaction; assert no `SQLite format 3` header, no JID digits, no email, no name, and no 32-byte private key from `whatsmeow_device` and `whatsmeow_pre_keys`. Include a positive control: the same test on a plain-VFS file finds them.
   - `TestOpen_WrongKeyFailsAndKeepsFile`: file bytes and mtime unchanged.
   - `TestOpen_RotatedKeyOpensWithWarning`.
   - `TestRekey_RoundTrip`: after rekey, the file opens with only the new key, every row survives, the old key fails.
   - `TestRekey_InterruptedLeavesOriginal`.
   - `TestWhatsmeowContainer_UpgradeOnAdiantum` replaces `TestWhatsmeowContainer_UpgradeOnModernc`.
   - Keep `TestWhatsmeowContainer_NoDeadlockWithAppTx` and the anchor race test.
   - Mutation check: drop `vfs=adiantum`; the no-plaintext test must fail.
6. Gates: `CGO_ENABLED=0 go test ./...`, `make lint`, `make build`. Update `CLAUDE.md` (driver, `rekey`), `docs/self-hosting.md` (key loss, backups, `rekey` steps) and the privacy page.

### Effect on the rest of the plan

- `mcpauth`, `chat_anchors`, `waitlist`, `users`: encrypted with the file; no code change. `mcpauth` keeps hashing and signing as it does; its tests may stay on modernc (test-only dependency, not in the binary).
- `CGO_ENABLED=0`: kept, verified.
- Task 5 `WhatsmeowContainer`: same shape (second `*sql.DB` on the same file); only the driver, DSN and key callback change. `TestWhatsmeowContainer_UpgradeOnModernc` is renamed.
- The plan's Step 6 recommendation (ship unencrypted, mode 0600) is replaced; mode 0600 stays as a second layer.

## 4. Risks

- Performance: every page read and write is encrypted (Adiantum is designed to be fast without AES hardware). Not benchmarked here beyond open time; the anchor writes are batched every 3 minutes, so write volume is low. Measure before release.
- Memory: ncruces documents higher memory per connection than alternatives. Two pools on one file; cap the whatsmeow pool. Size per connection: unverified.
- A bug in the encrypted storage, a bad `rekey`, or a corrupt block loses every user's WhatsApp link and OAuth grant at once: users must pair and sign in again. No backup ships with the project. `rekey` therefore keeps the old file, and the owner should copy the file before upgrades.
- Key loss: the file is unreadable, with the same outcome. `ENCRYPTION_KEYS` must be backed up outside the server. Startup must fail loudly and never replace the file with a new empty one.
- `rekey` and live sessions: `rekey` runs with the service stopped, so live WhatsApp connections drop for the duration and reconnect on the next tool call. The session data are copied unchanged, so no user re-pairs. The 6-hour message buffer is lost on that restart, as on any restart.
- Snapshots: deterministic encryption shows which 4 KiB blocks changed between two copies (for example two backups). No tamper detection.
- Dependency: a driver maintained mainly by one person. It replaces a widely used driver for the whole app.
- Network volume: OFD locking on network filesystems is unverified for both drivers.

## 5. Owner decisions

Resolved 2026-12-04: question 1 answered B (no driver swap). Questions 2 and 5 apply to A only and are deferred with it; `rekey` is offline (question 3).

1. Accept the driver swap for the whole app (A), which also encrypts `users`, OAuth rows, anchors and emails, over a partial wrapper (B) that leaves pre-keys and all personal data in clear.
2. Cipher: `adiantum` (faster, wide-block) or `xts` (AES-XTS, NIST primitives only).
3. `rekey` offline only (service stopped), as recommended, or an online variant later.
4. Whether any database already exists in plaintext and needs a one-time migration into the encrypted file (none if nothing is deployed yet).
5. Accept no integrity protection and the snapshot leak, or ask for signed backups as a follow-up.
6. Where `ENCRYPTION_KEYS` is backed up, stated in `docs/self-hosting.md`.
