# Group members storage: short design

Status: approved by the owner on 2026-12-17.

## Intent

- Store the members of a group on disk (id, name, phone number, admin flag), like chat ids and group names.
- Reason: coming features will read them. No reader ships in this change.

## Goals

- Persist the members each time `list_group_members` succeeds.
- Delete them with the user and with the group.
- Rewrite every public text that says "the server keeps no member list".

## Non-goals

- No fallback read when the phone is unreachable.
- No sender lookup in `read_chat`.
- No background fetch of members for every joined group (more phone traffic, higher ban risk).
- No sealing of the new columns: stored in clear, like chat ids and `group_names`.

## Anti-goals

- A public sentence the code does not enforce.
- Member name or number in a log line or metric label.
- A glitch (empty or failed answer) that wipes a stored group.

## Approaches

One sensible way: a SQLite table written after each successful live answer, mirroring `group_names`.

- RAM only (`msgbuf`): rejected, contradicts "store on disk like any chat".
- Sealed columns: rejected, owner asked for the same treatment as any chat.
- Refresh with the `group_names` refresh: rejected, one `GetGroupInfo` per group every 10 minutes.

## Design

1. Table `group_members`, new migration after 006, `STRICT`: `user_id`, `group_jid`, `member_jid`, `name`, `number`, `admin`, `updated_at`. Primary key `(user_id, group_jid, member_jid)`.
2. `Store.ReplaceGroupMembers(ctx, userID, groupJID, members)`: one transaction replacing the group's rows. Mirrors `ReplaceGroupNames`: writes only changed rows, no write for a deleted user, an invalid member refuses the whole call.
3. Write path: after a successful `list_group_members`, next to where `group_names` is written. A failed call touches nothing. An empty answer is not written (builder's call, owner approved).
4. Deletion: `deleteChildRows` and `deleteUserChildren` (user deletion); rows of a group that leaves `group_names` at the next refresh.
5. Caps (owner approved): 1024 members per group; 50 000 rows per user (WhatsApp allows 500 groups of 1024 in theory).
6. Never logged: types print `[redacted]` for `%v`, `%+v`, `%#v` and slog.
7. Disclosure: for each group whose members were listed, each member's id, name, phone number and admin flag are stored on disk until unlink, session death or 180 days of inactivity. Update `groupMembersPhrase`, `TestPublicTextsDisclosure`, the tool description, README, plugin README (raise `plugin.json` version, run `claude plugin validate`), privacy page, `site/src/data/site.ts`, `docs/security.md`, `docs/data-flows.md`, `docs/self-hosting.md`, `docs/directory-submission.md`, `CLAUDE.md`.

## Constraints

- Store transaction never spans a call into `mcpauth` or whatsmeow (one app connection).
- Third-party personal data: privacy page names members' names and numbers.
- Gates: `gofmt -l .`, `go vet ./...`, `make lint`, `make test` (twice), `make build`; site gates when `site/` changes.
- Never edit `.golangci.yml` without asking.

## Left to the builder

- Migration number, column types, exact row-cap error.
- Exact wording of the new sentence, within the rule above.
