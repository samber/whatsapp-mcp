# `read_chat` and reconnect-fill contract

Status: owner decisions folded in 2026-12-04 (Task 3). Inputs: the design spec, `spike/whatsapp/RESULTS.md` (live run 2026-12-04), whatsmeow `v0.0.0-20261202155347-f9f3b1a41006`. "Unverified" means neither the source nor the live run settles it.

## The problem

- After a restart or idle disconnect the buffer is empty, and the live run shows a reconnect pushes no chat list and no history (RESULTS Q6).
- `BuildHistorySyncRequest` needs an anchor: chat JID, message id, from-me flag, timestamp in seconds (`send.go:588-604`). It returns messages strictly before that anchor.
- The spike's `history` after `restart` worked only because the spike process still held its anchor in memory. A fresh process has none, unless it was stored (section 1).

## 1. Fill after a (re)connect

Anchor sources, in this order:

1. **Stored anchors (primary after a restart).** Table `chat_anchors` keeps, per user and chat, the newest message's chat JID, message id, from-me flag and time in seconds. Never text, names or media. Read from SQLite when needed; this sends nothing to WhatsApp. Each stored anchor serves that chat's first `read_chat`.
   - Written from every message the session sees (live, offline queue, history answers, own sends). Kept dirty in RAM, written at most once every 3 minutes (`anchorFlushInterval`) in one batched transaction for all dirty users. A graceful stop flushes at once, before the store closes; an idle disconnect flushes that user's anchors (my call). A crash loses up to 3 minutes of updates.
   - A write never replaces a newer stored anchor: atomic `ON CONFLICT ... DO UPDATE ... WHERE excluded.ts > chat_anchors.ts`. On equal time the stored row stays (my call). Skipped anchors are reported, and the RAM batcher adopts the stored newer anchor on its next read (my call).
   - Kept until `unlink`, session death or the 180-day inactive purge; at most `MaxChatsPerUser` rows per user, oldest evicted.
2. **Offline queue.** Live messages received after connect, including the offline queue the server delivers at reconnect, enter the buffer and give newer anchors. The source shows the mechanism (`offline_preview` counts messages, `connectionevents.go:79-90`). **Unverified**: whether every message missed while disconnected arrives, and how long the server keeps them.
3. **Recent-chats request, opportunistic.** The protocol has an anchor-less peer request (`PeerDataOperationRequestType` 15, `RecentConversationsOnDemandRequest{ConversationCount, MessagesPerConversation}`), and the enums name a matching history sync type `RECENT_CONVERSATIONS_ON_DEMAND` (9). whatsmeow has no builder for it, so we build the proto ourselves and send it with `SendPeerMessage`. If the answer comes as a history sync push, it reaches us as an `events.HistorySync` through the normal download path (`message.go:716-760`), which applies no type filter. It may instead come as a `PeerDataOperationRequestResponseMessage`. **Unverified**: whether a companion may send it, whether the phone answers, and in which form the answer arrives (a history sync push, or a peer-data response message). The Task 6 handler accepts either form. An answer in any other form counts as no answer, and the fallback below applies. (my call)
   - Sent once, on the first `list_chats` or `read_chat` after a (re)connect. Request `MaxChatsLimit` (50) conversations with 1 message each, the shape the phone itself pushes at pairing (`INITIAL_BOOTSTRAP`: 7 chats, 1 message each). Each returned message is an anchor. Cost: 1 upstream token.
   - Failure or timeout is not an error: the fill falls back to a partial chat list from stored anchors, the buffer, contacts and groups (owner decision A).

Limit, stated honestly: an anchor returns only messages before itself. Messages between a stored anchor and now come only from the offline queue (2) or the type-15 answer (3), both unverified. If both fail, the first page of `read_chat` can be stale: it ends at the stored anchor's predecessor, and the anchor message itself is not returned.

- App state fallback: `FetchAppState(regular_low, fullSync)` with `EmitAppStateEventsOnFullSync` is server-side and needs no phone. Its `Archive` and `MarkChatAsRead` actions carry a `SyncActionMessageRange` with message keys and timestamps (`appstate.go:296,370`), but only for chats the user archived or marked. Partial at best; not built in v1.
- **Anchor-less or synthetic history requests**: sending `HistorySyncOnDemandRequest` with an empty id and the current time is **unverified**. The `Mode` field (`INITIAL_REVERSE_HISTORY`) is undocumented. Neither is used until a spike run proves it.

## 2. Cursor and limits

- `before`: base64url (no padding) of JSON `{"v":1,"c":chatJID,"id":msgID,"fm":fromMe,"ts":unixSeconds}` for the oldest message of the returned page. It carries a full anchor, so paging survives eviction of that message and a server restart. A cursor whose `c` differs from `chat_jid` is refused. Clients treat it as opaque.
- `limit`: default 20, maximum 50 (`DefaultReadLimit`, `MaxReadLimit`). `list_chats` limit: default 20, maximum 50 (`DefaultChatsLimit`, `MaxChatsLimit`, my numbers).
- Page order: oldest to newest. `NextBefore` empty means no older messages exist.
  - `msgbuf.Pool.Messages` returns newest first, so the limit keeps the newest messages older than `before`; `wa` reverses that slice before building the page.
- `Incomplete` is true only on the timeout-with-held path (section 3, step 5): the phone did not answer in time, so older messages may be missing from the page. "Held" means at least one message older than `before` (any held message for a first page). `NextBefore` is then the cursor of the oldest returned message, so a retry resumes from it. (my call)
- `MayBeStale` means no newer message for the chat has been confirmed this session, so the latest messages may be missing. It is true on a first page (no `before`) while the chat's staleness state is raised. The state is raised when a first page of the chat rests on a stored anchor and this session has seen neither a live message nor a type-15 answer for that chat. (my call)
  - It is per-chat, per-session state. It clears for that chat as soon as either arrives, and resets on reconnect.
  - A quiet chat stays `MayBeStale` on purpose. The tool text tells the assistant that the page may miss the latest messages.
  - Such a page holds the messages before the stored anchor, from the `ON_DEMAND` answer or the buffer. Any live or type-15 message for that chat clears the flag. The anchor message itself is not returned (see the limit under section 1). (my call)
  - The two flags are independent, and both can be true. Example: a first page from the stored anchor fills the buffer and raises the staleness state. A later first page in the same session then anchors on the oldest held message, and the phone times out: `Incomplete` and `MayBeStale` are both true. (my call)
- Never an empty page when the phone did not answer. (my call)

## 3. Reading one chat

1. Serve from the buffer: messages of the chat older than `before` (or the newest when `before` is empty).
2. If fewer than `limit`, and the session has not filled since connect, run the fill of section 1 first. "Has filled" is a per-session flag, set once the fill was attempted. A failed or timed-out fill also counts, so type 15 is sent at most once per connect. The flag resets on reconnect. (my call)
3. If still fewer than `limit`, pick the anchor, first match wins:
   1. the oldest held message of the chat in the buffer (older than `before` when given);
   2. else the cursor `before`;
   3. else the stored anchor for the chat;
   4. else return `ErrChatNotLoaded` (no message held, no cursor, no stored anchor).
4. Send one `BuildHistorySyncRequest(anchor, limit - held)`. Wait at most `HistoryWaitTimeout` for an `ON_DEMAND` answer for that chat.
5. On timeout, if at least one message older than `before` is held (any held message for a first page with no `before`), return those messages with `Incomplete` true, `NextBefore` set to the cursor of the oldest returned message, and no error. If none older than `before` is held, return `ErrPhoneUnavailable`. Never an empty page when the phone did not answer. (my call)
6. A late answer still enters the buffer. It is an add to the chat and restarts that chat's retention window.

- **Empty-page rule**: an `ON_DEMAND` answer with 0 messages is a normal answer, meaning "no older messages": return the held messages and an empty `NextBefore`. With 0 messages held too, the page is empty, with an empty `NextBefore`, `Incomplete` false and `MayBeStale` false for that call. `MayBeStale` is reported false in this single case because the page answers a question about older messages. The chat's staleness state stays unchanged for later calls. This is a valid answer, not an error. (my call) "Phone did not answer" is only the timeout. `Conversation.EndOfHistoryTransferType` may confirm the end; whether the phone fills it is unverified.
- Cost: 0 tokens from the buffer, 1 for a history request, up to 2 on the first call of a cold session (fill plus history request).
- **Concurrency** (my call):
  - Each user has at most one outstanding phone request (history or type 15).
  - Concurrent `read_chat` and `list_chats` calls of the same user serialize on a per-user lock. Each call waits up to its own context deadline, and after taking the lock re-reads the buffer from step 1. An answer that landed in the meantime is therefore used without a new request.
  - Answers are matched by chat JID, because matching `PeerDataRequestSessionID` to the request is unverified.
  - An answer that arrives after a timeout only enters the buffer. Its token is already spent.

`HistoryWaitTimeout` is 20 s. Online answers took 0.8 to 1.3 s (RESULTS Q4), but the offline phone case is unknown (Q5). 20 s leaves room for a phone waking up and still fits an MCP client timeout.

## 4. `list_chats`

- The first call after a (re)connect runs the fill and answers from it. Later calls answer from RAM, updated by live messages.
- Fill timeout or refusal returns the partial list (stored anchors, buffer, contacts, groups), with `ChatList.Partial` true (no last-message times). When even that list is empty, it returns `ErrPhoneUnavailable`, never an empty list presented as complete (my call). An answer with 0 conversations returns an empty list, because the phone answered.
- `Unread` is the phone's count at the fill plus incoming messages since. Whether the type-9 answer carries `unreadCount` and `name` is unverified. Chats known only from stored anchors have no title and no unread count.
- The chat list stays in RAM only and is dropped at disconnect. Only anchors persist (section 1).

## 5. Pairing-time history

Recommendation: keep it in the buffer under the per-chat retention window, and count it as the first fill. It is free (no request), already arrives within 4 s, and supplies anchors. Bounded by the per-user buffer caps.

## Changes to the provisional types (`internal/wa/session.go`)

- `ChatSummary` and `Message`: fields kept as proposed. `Kind` is one of text, image, video, audio, document, sticker or other.
- `Page`: the proposed fields, plus `Incomplete bool` and `MayBeStale bool` (section 2). `Messages` are oldest first. `Source` is `SourcePhone` when this call sent a request.
- `Chats` returns `ChatList{Chats []ChatSummary; Partial bool}` instead of `[]ChatSummary`. `Partial` is true when the list came from the fallback sources, without last-message times. (my call)
- Added the constants `DefaultReadLimit`, `MaxReadLimit`, `DefaultChatsLimit`, `MaxChatsLimit` and `HistoryWaitTimeout`. They are exported because the tool schemas need the limits. `HistoryWaitTimeout` replaces the brief's unexported `historyWaitTimeout`, which no code uses yet and lint would reject as unused.
- Added `ErrChatNotLoaded`: no message of the chat is held in the buffer, no cursor was given, and no anchor is stored for that chat.

## Owner decisions (resolved 2026-12-04)

- **A.** Build with plan B, no spike extension first: the type-15 request is an opportunistic path, its failure falls back to a partial chat list, and it stays marked unverified.
- **B.** Persist per user and chat: chat JID, last message id, from-me flag, last message time in seconds. Never text, names or media. The in-memory promise for content (6-hour window per chat after its last message) stays the headline.
- **B, write rule.** Dirty anchors are flushed at most every 3 minutes in one transaction, at once on graceful stop; a write never replaces a newer stored anchor (atomic SQL guard). Exactly one instance stays the rule.
- **1.** Anchors live until `unlink`, session death or the 180-day inactive purge, hard delete, capped at `MaxChatsPerUser` per user, no env var in v1. (my call)
- **2.** Writes batched in RAM, never one per message; idle disconnect flushes that user. A crash loses up to 3 minutes. (my call, throttle set by the owner)
- **3.** Retention clock (owner decided, replaces "counts from reception per message"): a chat's buffered messages expire together `MESSAGE_RETENTION` after the last add to that chat (live or fetched); reads do not extend it. No per-message age cap; count and byte caps bound an active chat. Removal always starts at the old end, so the retained set is the chat's newest contiguous suffix.
- **4.** whatsmeow's own metadata persistence (`whatsmeow_message_secrets`, `whatsmeow_contacts`, `whatsmeow_lid_map`, `whatsmeow_chat_settings`, `whatsmeow_privacy_tokens`) is accepted and disclosed; `EnableDecryptedEventBuffer` and `UseRetryMessageStore` stay off, asserted by a test, since both write message text to disk (`client.go:88,172`). (my call)
- **5.** Anchor order: stored anchors first, offline queue for newer ones, type-15 opportunistic. A gap between the stored anchor and now is covered only by the offline queue and type 15. (my call)

## Spec narrowing (flag)

- Spec "Sessions" says chat list and recent messages: the fill fetches 1 message per chat. A chat's recent messages come on its first `read_chat`.
- Spec `read_chat` says one history request: a cold session can spend 2 tokens on one call.
- New error `ErrChatNotLoaded`, beside `ErrPhoneUnavailable`.

## To verify in a follow-up spike run (optional, non-blocking)

The build does not wait for these. Plan Task 13 lists them for the owner.

1. New `recent-chats <n>` command after `restart`, then from a fresh process on the stored `-db`. Record the answer type, counts, delay, and whether `name` and `unreadCount` are present (booleans only).
2. `history` on a chat with more than 50 messages, printing `EndOfHistoryTransferType` and whether the anchor moved. This settles RESULTS Q4's empty answers.
3. Airplane mode for `history` and `recent-chats`. Record timeout or late answer once the phone is back.
4. New `-synthetic-anchor` flag on `history`: empty id, current time.
5. Print whether `PeerDataRequestSessionID` equals the request's message id.
6. Send messages to the spare account while the spike is stopped, restart, and compare `stats` messages with the number sent.
