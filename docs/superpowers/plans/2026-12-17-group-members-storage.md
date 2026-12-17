# Group Members Storage Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Persist the members (id, name, phone number, admin flag) of each group whose members were listed, in a new SQLite table, and rewrite every public text that says the server keeps no member list.

**Architecture:** A new `group_members` table, written by `Store.ReplaceGroupMembers` after each successful `liveSession.GroupMembers`. It mirrors `group_names` (`internal/store/group_names.go`). Rows are deleted with the user and with a group that leaves `group_names`. No reader ships.

**Tech Stack:** Go 1.26, SQLite (`database/sql`), embedded migrations, `log/slog`; Astro site for the privacy text.

**Spec:** `docs/superpowers/specs/2026-12-17-group-members-storage-design.md`

**Do not commit.** The owner commits. Commit messages, when asked, are Conventional Commits with no Claude attribution.

## Global Constraints

- Never log a member name, number or id. `GroupMember` types print `[redacted]` for `%v`, `%+v`, `%#v` and slog. Log `logerr.Type(err)` only.
- Store transaction never spans a whatsmeow call or an `mcpauth` call (one app connection).
- Never edit `.golangci.yml` without asking. `goconst` counts literals across files (`min-occurrences: 4`); `gocyclo` fails at 13.
- Named constants for every number, each with a one-line "why" comment.
- Add every new per-user table to `deleteUserChildren` (`internal/store/users.go`).
- New disclosure sentence: "Per joined group whose members were listed, each member's id, name, phone number and admin flag are stored on disk until unlink, session death or 180 days of inactivity." Keep "the WhatsApp client library stores the id-to-number mappings of members with its other contact data."
- Never claim chat rows or group rows hold no names or numbers.
- Gates before done: `gofmt -l .` prints nothing, `go vet ./...`, `make lint`, `make test` run twice, `make build`. Touching `site/`: from `site/` run `npm ci`, `npm run check`, `npm run build`, `npm test`, `npm run verify`. Touching `plugin/claude/`: `claude plugin validate ./plugin/claude`.

## Review Focus

- Duplicate participant ids in one answer: last wins, no primary-key error (Task 1 test).
- Per-user row cap reached: nothing written for the group, existing rows of other groups untouched (Task 1 test).
- Empty answer from WhatsApp: stored rows of the group survive (Tasks 1 and 2 tests, one per layer).
- A store failure never fails or changes the `list_group_members` answer (Task 2 test).
- Group left between two refreshes: its member rows go with its `group_names` row (Task 1 test).

## File Structure

- Create `internal/store/migrations/007_group_members.sql`: table.
- Create `internal/store/group_members.go`: type, constants, `ReplaceGroupMembers`, `GroupMembers`.
- Create `internal/store/group_members_test.go`: store tests.
- Modify `internal/store/group_names.go`: `ReplaceGroupNames` also deletes members of left groups.
- Modify `internal/store/users.go`: `deleteUserChildren`.
- Modify `internal/wa/groupmembers.go`: persist after a successful answer. Modify `internal/wa/session.go`: doc comment.
- Modify `internal/wa/groupmembers_test.go`: persistence tests.
- Modify disclosure texts (Task 3).

---

### Task 1: Store layer

**Files:**
- Create: `internal/store/migrations/007_group_members.sql`, `internal/store/group_members.go`, `internal/store/group_members_test.go`
- Modify: `internal/store/group_names.go`, `internal/store/users.go`

**Interfaces:**
- Produces:
  - `type GroupMember struct { MemberJID, Name, Number string; Admin bool }` with `String`, `GoString`, `LogValue` printing `GroupMember{[redacted]}`.
  - `const MaxGroupMembersPerGroup = 1024`, `MaxGroupMemberRowsPerUser = 50000`, `MaxGroupMemberNameBytes = 400`.
  - `var ErrGroupMembersLimit`, `ErrNoGroupMembers` (exported sentinels).
  - `func (s *Store) ReplaceGroupMembers(ctx context.Context, userID, groupJID string, members []GroupMember) error`
  - `func (s *Store) GroupMembers(ctx context.Context, userID, groupJID string) ([]GroupMember, error)`: ordered by `member_jid`, used by tests and later features.

- [ ] **Step 1: Write failing tests** in `group_members_test.go`, reusing the helpers of `group_names_store_test.go`:
  - `TestReplaceGroupMembers_ReplacesTheWholeGroup`: second call with fewer members leaves only those; another group's rows stay.
  - `TestReplaceGroupMembers_UnchangedRowIsNotRewritten`: `updated_at` of an identical row does not move when the clock advances.
  - `TestReplaceGroupMembers_DuplicateMemberJIDLastWins`.
  - `TestReplaceGroupMembers_EmptyListRefused`: `errors.Is(err, ErrNoGroupMembers)`, stored rows intact.
  - `TestReplaceGroupMembers_InvalidInputRefusesTheWholeCall`: non-group `groupJID`, blank `MemberJID`, `Number` neither `""` nor `+` and digits; nothing written.
  - `TestReplaceGroupMembers_MoreThanMaxPerGroupRefused` (`MaxGroupMembersPerGroup+1`; `MaxGroupMembersPerGroup` accepted).
  - `TestReplaceGroupMembers_UserRowCapRefusesAndKeepsOthers`: `ErrGroupMembersLimit`; use a small cap through an unexported variable `groupMemberRowCap` that defaults to `MaxGroupMemberRowsPerUser`. Replacing a group already stored counts its new size, not old plus new.
  - `TestReplaceGroupMembers_UnknownUserWritesNothing`.
  - `TestReplaceGroupMembers_LongNameCutOnARuneBoundary`.
  - `TestReplaceGroupNames_DropsMembersOfLeftGroups` (in the same file or `group_names_store_test.go`).
  - `TestDeleteUser_DeletesGroupMembers`.
  - `TestGroupMember_PrintsNothing`: `%v`, `%+v`, `%#v`, slog text handler.
- [ ] **Step 2: Run** `go test -count=1 ./internal/store/ -run 'GroupMember|DeleteUser'`. Expected: FAIL, undefined symbols.
- [ ] **Step 3: Add migration `007_group_members.sql`**: `STRICT` table `group_members(user_id TEXT NOT NULL, group_jid TEXT NOT NULL, member_jid TEXT NOT NULL, name TEXT NOT NULL, number TEXT NOT NULL, admin INTEGER NOT NULL CHECK (admin IN (0, 1)), updated_at INTEGER NOT NULL, PRIMARY KEY (user_id, group_jid, member_jid))`. Header comment like `005`: personal data of third parties, never message text, hard-deleted with the user and when the group is left.
- [ ] **Step 4: Implement `ReplaceGroupMembers`** in `group_members.go`, copying the transaction shape of `ReplaceGroupNames` (existence check under the immediate write lock, upsert only on change, then delete rows of the group whose `member_jid` is not in the kept JSON array, as `deleteLeftGroupsSQL` does). Dedupe by `MemberJID` before writing. Row cap: count the user's rows of other groups inside the transaction, add `len(members)`, refuse above the cap before any write. Validate with `isGroupID`.
- [ ] **Step 5: Modify `ReplaceGroupNames`**: in the same transaction, delete `group_members` rows of the user whose `group_jid` is not in `kept`. Add `DELETE FROM group_members WHERE user_id = ?` to `deleteUserChildren`.
- [ ] **Step 6: Run** the command of Step 2 plus `go test -count=1 ./internal/store/`. Expected: PASS.
- [ ] **Step 7: Mutation checks**: remove the dedupe, the row cap, the empty-list refusal, the `deleteUserChildren` line, and the left-group delete, one at a time (`grep -c` to confirm each mutant applied). Expected: the named test fails each time. Restore by copy and `diff`.

### Task 2: Persist after a successful member list

**Files:**
- Modify: `internal/wa/groupmembers.go`, `internal/wa/session.go` (comment on `GroupMembers`: it stores the answer on disk), `internal/wa/groupmembers_test.go`

**Interfaces:**
- Consumes: `store.GroupMember`, `(*store.Store).ReplaceGroupMembers`, `(*Manager).st`.
- Produces: `func (s *liveSession) storeMembers(ctx context.Context, jid types.JID, members []GroupMember)`: unexported, logs a warning with `logerr.Type(err)` on failure, never returns an error.

- [ ] **Step 1: Write failing tests** with the fake of `internal/wa/watest` and a real store, as `chatlist_test.go` does:
  - `TestGroupMembers_StoresTheAnswer`: after the call, `st.GroupMembers` holds the same ids, names, numbers and admin flags.
  - `TestGroupMembers_SecondCallReplacesTheRows`.
  - `TestGroupMembers_EmptyAnswerKeepsStoredRows`: fake group with no participants; rows from an earlier call survive.
  - `TestGroupMembers_FailedRequestTouchesNothing`: `ErrPhoneUnavailable` path leaves rows intact.
  - `TestGroupMembers_StoreFailureDoesNotChangeTheAnswer`: close the store, assert the members are still returned and the log holds no name or number (capture slog output, assert `logerr.Type` text only).
- [ ] **Step 2: Run** `go test -count=1 ./internal/wa/ -run GroupMembers`. Expected: FAIL.
- [ ] **Step 3: Implement** in `GroupMembers` (`groupmembers.go`): after the loop builds `out`, call `s.storeMembers` before returning, skipping it when `len(out) == 0`. Convert `GroupMember{JID, Name, Number, Admin}` to `store.GroupMember{MemberJID, ...}`. Truncation and caps stay in the store. The call happens after every whatsmeow call of the method, so no store transaction spans whatsmeow.
- [ ] **Step 4: Run** `go test -count=1 -race ./internal/wa/`. Expected: PASS.
- [ ] **Step 5: Mutation checks**: drop the `len(out) == 0` skip (the store guard still refuses, so the answer is unchanged: the test for the wa layer must still pass because of the store guard, hence also test `storeMembers` is not called, via a store wrapper or by asserting the warning log is absent); drop the `storeMembers` call. Expected: the named tests fail. Restore by copy and `diff`.

### Task 3: Disclosure rewrite and docs

**Files:**
- Modify: `internal/tools/disclosure_test.go` (`groupMembersPhrase`), `internal/tools/groupmembers.go` (tool description), `README.md`, `plugin/claude/README.md`, `plugin/claude/.claude-plugin/plugin.json` (raise `version`), `site/src/pages/privacy.astro`, `site/src/pages/terms.astro` if it carries the phrase, `site/src/data/site.ts`, `docs/security.md`, `docs/data-flows.md` (diagram node `d5`, table row, sentence at line 481), `docs/self-hosting.md` (lines 8, 176, 177), `docs/directory-submission.md`, `CLAUDE.md` (Disclosure rule bullet, package map lines for `internal/store` and `internal/wa`, `deleteUserChildren` note).

**Interfaces:**
- Produces: `groupMembersPhrase` in `disclosure_test.go`, the single source every public text must contain (lower case, whitespace collapsed).

- [ ] **Step 1: Write the new `groupMembersPhrase` first** (test constant): one sentence stating that group member lists are read from WhatsApp when asked and that, per group whose members were listed, each member's id, name, phone number and admin flag are stored on disk until unlink, session death or 180 days of inactivity, plus the whatsmeow mappings clause. Add a forbidden phrase `"keeps no member list"` to `forbiddenPhrases`.
- [ ] **Step 2: Run** `go test -count=1 ./internal/tools/ -run 'Disclosure|Plugin'`. Expected: FAIL on every text that carries the old sentence.
- [ ] **Step 3: Replace the sentence** in each file listed above, matching its tone. Rewrite whole paragraphs where "No member list on disk" is a heading (README line 27: rename to the new fact). Tool description in `groupmembers.go:37`: drop "the server keeps no member list", say the answer is stored. `site/src/pages/privacy.astro`: add a short line that members are third parties whose names and numbers are stored.
- [ ] **Step 4: Run** `go test -count=1 ./internal/tools/` and, from `site/`, `npm ci && npm run check && npm run build && npm test && npm run verify`; then `claude plugin validate ./plugin/claude`. Expected: all PASS.
- [ ] **Step 5: Search for leftovers**: `grep -rIn "no member list\|No member list" --exclude-dir=node_modules --exclude-dir=.git --exclude-dir=dist .` Expected: only the design doc and the forbidden-phrase constant.

### Task 4: Full gates

- [ ] **Step 1: Run** `gofmt -l .` (prints nothing), `go vet ./...`, `make lint`, `make test`, `make test` again, `make build`. Expected: all green, both test runs.
- [ ] **Step 2: Check** `docs/data-flows.md` and `docs/security.md` list the new table, its caps and its deletion rule; `TestPublicTextsSelfHostingCoversEveryFlag` still passes (no new flag added).
- [ ] **Step 3: Report** to the owner with test output, the three mutation results per task, and any gate that was skipped.
