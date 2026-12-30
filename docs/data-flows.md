# Data flows between the server and the phone

This page shows how data moves between your phone, WhatsApp's servers, this server and the assistant, and which parts of that data live only in memory. It is written for developers and operators. Read [Single instance only](#single-instance-only-read-this-before-scaling) before you run more than one copy.

The server reaches a WhatsApp account as a **linked device**, like WhatsApp Web, through the **unofficial** whatsmeow client. WhatsApp's terms do not allow unofficial clients: WhatsApp can restrict or ban an account that uses one. See [Security notes](security.md).

## Contents

1. [Actors and trust boundaries](#1-actors-and-trust-boundaries)
2. [Inside the server](#2-inside-the-server)
3. [Pairing a phone](#3-pairing-a-phone)
4. [Life of a session](#4-life-of-a-session)
5. [Inbound messages](#5-inbound-messages)
6. [Reading chats: `list_chats` and `read_chat`](#6-reading-chats-list_chats-and-read_chat)
7. [Sending messages](#7-sending-messages) and [scheduled messages](#71-scheduled-messages)
8. [Rate limits and quotas](#8-rate-limits-and-quotas)
9. [What lives where](#9-what-lives-where)
10. [In-memory state and buffers](#10-in-memory-state-and-buffers)
11. [Ending a session](#11-ending-a-session)
12. [Graceful shutdown](#12-graceful-shutdown)
13. [Single instance only: read this before scaling](#single-instance-only-read-this-before-scaling)

## 1. Actors and trust boundaries

The server never talks to the phone directly. Every message goes through WhatsApp's servers, end-to-end encrypted between devices. The server holds its own device keys, as a second device of the account.

```mermaid
flowchart LR
    subgraph assistant["Assistant side"]
        client["MCP client<br/>Claude, ChatGPT, ..."]
    end

    subgraph server["This server: one process"]
        mcp["MCP endpoint /mcp<br/>OAuth 2.1 bearer"]
        auth["OAuth server<br/>mcpauth + waauth"]
        wa["Session manager<br/>internal/wa"]
        ram[("RAM<br/>messages, quotas,<br/>pairing steps")]
        db[("SQLite file<br/>users, OAuth rows,<br/>device keys, anchors")]
    end

    subgraph whatsapp["WhatsApp"]
        wasrv["WhatsApp servers"]
    end

    subgraph phoneside["User's phone"]
        phone["Primary device<br/>holds the full history"]
    end

    client -- "HTTPS, bearer token" --> mcp
    client -- "sign-in, browser" --> auth
    mcp --> wa
    auth --> wa
    wa <--> ram
    wa <--> db
    wa <== "websocket, Signal protocol<br/>linked device" ==> wasrv
    wasrv <== "end-to-end encrypted" ==> phone
```

Two facts shape the whole design:

- The server is **not** a copy of the chat history. The phone holds it. The server sees a message only when WhatsApp pushes it live, or when the phone answers a history request.
- Message text is kept **in memory only**, for a limited time. Nothing in the data path writes it to disk or to logs, with one exception: the text of a message the user schedules waits on disk, encrypted, until it is sent, cancelled or dropped (see [7.1](#71-scheduled-messages)).

## 2. Inside the server

A tool call crosses the same layers every time. Only the session layer talks to WhatsApp.

```mermaid
flowchart TB
    req["tools/call over HTTP"] --> verify["Bearer verifier<br/>mcpauth"]
    verify --> gate["Scope gate<br/>read or write"]
    gate --> lim["Limiter<br/>user bucket, global bucket"]
    lim --> lock["Per-user write lock<br/>writes only"]
    lock --> tool["Tool handler<br/>internal/tools"]
    tool --> mgr["Manager<br/>one live session per user"]
    mgr --> live["liveSession<br/>one phone request at a time"]

    live -->|"read, write"| buf[("msgbuf.Pool<br/>RAM")]
    live -->|"note anchor"| anc["Anchor batcher<br/>RAM, flushed every 3 min"]
    anc --> sqlite[("SQLite")]
    live -->|"contacts, groups,<br/>session keys"| wm["whatsmeow sqlstore<br/>sealed columns"]
    wm --> sqlite
    live <-->|"events in,<br/>requests out"| cli["whatsmeow client"]
    cli <--> wa["WhatsApp servers"]

    jobs["Background jobs<br/>internal/jobs"] --> sqlite
    sweep["Sweeps<br/>msgbuf, limits, sessions"] --> buf
```

Code map:

| Concern                                      | Package            |
| -------------------------------------------- | ------------------ |
| MCP tools, middleware, send batching         | `internal/tools`   |
| Rate limits, send quotas, write lock         | `internal/limits`  |
| Sessions, events, history requests, anchors  | `internal/wa`      |
| Message retention buffer                     | `internal/msgbuf`  |
| Pairing pages and slots                      | `internal/waauth`  |
| OAuth authorization server                   | `internal/mcpauth` |
| Users, anchors, OAuth rows, whatsmeow tables | `internal/store`   |

## 3. Pairing a phone

Pairing links the server as a device of the account. It runs inside the OAuth sign-in: the WhatsApp pairing is the upstream login of `mcpauth`.

```mermaid
sequenceDiagram
    autonumber
    actor U as User
    participant C as MCP client
    participant S as Server (mcpauth + waauth)
    participant W as WhatsApp servers
    participant P as Phone

    C->>S: GET /oauth/authorize
    S-->>U: warning page (linked device, unofficial, ban risk)
    U->>S: accepts
    S->>S: open a pairing slot in RAM (10 min)
    S->>W: new device, request pairing
    alt QR code
        W-->>S: QR payload, refreshed over time
        S-->>U: QR image
        U->>P: scan in Linked devices
    else Phone-number code
        U->>S: phone number
        S->>W: request linking code
        W-->>S: linking code
        S-->>U: code
        U->>P: type the code
    end
    P->>W: confirm the new device
    W-->>S: pair success, device keys
    S->>S: seal secret columns, store device in SQLite
    S-->>U: permission page (read only, or read and write)
    U->>S: chooses scopes
    S->>S: claim: create user row, save scopes
    S->>S: adopt the connected client as the user's live session
    S-->>C: redirect with authorization code
    C->>S: POST /oauth/token
    S-->>C: access and refresh tokens
```

Notes:

- The pairing slot, the phone-number cooldowns and the per-account claim locks live in RAM (`internal/waauth/upstream.go`). A restart, or a second instance receiving the callback, loses them.
- On pairing, the phone pushes the chat list and some recent history (`INITIAL_BOOTSTRAP`, `RECENT`). The server turns full history sync off, so pairing never asks for the whole history.
- A second pairing of the same account replaces the first: the older device is logged out. When that logout finds the older device already removed on the phone (no live session, so the server had not noticed), the claim also ends every other assistant of the account: tokens revoked, permission choice deleted, before the older device's rows are deleted. The assistant that pairs keeps the scopes it chose.

## 4. Life of a session

A **session** is one connected whatsmeow client of one user. It is created lazily on the first tool call and closed when idle.

```mermaid
stateDiagram-v2
    [*] --> Connecting: first tool call
    Connecting --> Linked: connected
    Connecting --> [*]: connect failed, retry on next call

    Linked --> Linked: tool call touches the session
    Linked --> Idle: no call for 30 min
    Idle --> [*]: disconnect, flush anchors, drop buffer

    Linked --> Banned: temporary ban event
    Banned --> Linked: ban expired, reconnect
    Linked --> Replaced: another client uses the same keys
    Replaced --> [*]: disconnect, keep data

    Linked --> Dead: logged out from the phone or permanent ban
    Dead --> [*]: delete rows and device, revoke OAuth grant

    Linked --> Outdated: WhatsApp refuses this client version
    Outdated --> [*]: swept when idle
```

Limits and timers:

| Value              | Default      | Why                                                                               |
| ------------------ | ------------ | --------------------------------------------------------------------------------- |
| Live sessions      | 1000         | Each holds a socket and up to 2 MiB of buffered text                              |
| In-flight requests | 1000         | MCP requests running at once, `--max-in-flight-requests`; the next gets a 503     |
| Listen streams     | 500          | `subscriptions/listen` streams open at once, `--max-in-flight-streams`            |
| Stream lifetime    | 1 hour       | `--max-stream-lifetime`: the stream and its subscriptions end, the client reopens |
| Idle timeout       | 30 minutes   | Frees sockets; a reconnect costs one handshake                                    |
| Idle sweep         | every minute | A session lives at most one minute past its idle timeout                          |
| Phone request slot | 1 per user   | Requests to the phone go one at a time per user                                   |

An idle disconnect **drops the user's message buffer**. The next call reconnects with an empty buffer and fills it again from the phone.

A user with an open subscription (next section) is never idle: the sweep skips them and the capacity eviction never picks them, so their session stays connected until the last subscription ends. When the session ends for another reason (death, unlink, replacement by another connection, shutdown), the subscriptions end with it and their streams close, so the clients reopen them.

### Subscriptions

An MCP client can wait for new messages instead of polling. It opens a `subscriptions/listen` stream (protocol 2026-07-28) naming one or both resources: `whatsapp://chats` (every chat) and `whatsapp://chats/{chat}` (one chat, `@` written `%40`). The server answers with one `notifications/resources/updated` per resource each time a message **from someone else** arrives in a followed chat; the user's own messages do not notify. The update carries the resource URI only, never message text. On `whatsapp://chats` it also names the chat in `_meta`, and the client then calls `read_chat`.

```mermaid
sequenceDiagram
    participant C as MCP client
    participant S as Server
    participant W as WhatsApp session
    C->>S: subscriptions/listen {resourceSubscriptions: [whatsapp://chats]}
    S->>S: read permission, rate limit, cap of 50 per account
    S->>W: Watch: connect if needed, no idle disconnect
    S-->>C: acknowledged, stream stays open
    W->>S: message from someone else in chat X
    S->>S: gather updates of chat X for 1 s
    S-->>C: resources/updated {uri, _meta: chat X}
    C->>S: tools/call read_chat {chat X}
```

Only the caller's own listeners are notified: the registry is keyed by the user of the bearer token. The legacy `resources/subscribe` method is refused, since a stateless server cannot hold it. The server logs a subscription's resource URI as `[redacted]`: it holds a chat id.

A stream does not stay open for ever. Over `--max-in-flight-streams` a new stream is refused with a JSON-RPC error before any subscription opens, so it connects no session. After `--max-stream-lifetime` (1 hour by default) the server ends the stream with its normal end result: its subscriptions close, their watches release the session (which may then idle-disconnect), and the client subscribes again and calls `read_chat` once, since messages that arrived in between raise no notification.

## 5. Inbound messages

Everything the server learns arrives as an event on the whatsmeow connection. The adapter strips each event to the few fields the server uses, then the session decides what to keep.

```mermaid
flowchart TB
    phone["Phone or contact sends a message"] --> wasrv["WhatsApp servers"]
    wasrv -->|"encrypted payload"| cli["whatsmeow client<br/>decrypts with device keys"]
    cli --> tr["translate<br/>events.go"]

    tr -->|"Message"| conv["convertMessage<br/>kind, text or caption,<br/>ids, time, sender name"]
    tr -->|"HistorySync"| hist["convertHistory"]
    tr -->|"Connected, OfflineSyncCompleted,<br/>LoggedOut, TemporaryBan, ..."| ctl["control events"]
    tr -->|"UndecryptableMessage"| gap["mark chat MayBeStale"]

    conv -->|"revoke or edit"| fix["buf.Revoke / buf.Edit<br/>same author only"]
    conv -->|"new message"| add["buf.Add"]
    hist --> add
    add --> pc["buf.PutChats<br/>chat list entry"]
    add --> note["anchors.Note<br/>newest message per chat"]

    media["Media, links, keys, thumbnails"] -. "never read, never downloaded" .-> tr
```

What is kept from a message:

| Kept in RAM                                                             | Never kept                                                      |
| ----------------------------------------------------------------------- | --------------------------------------------------------------- |
| Message id, chat id, sender id, sender display name, time, from-me flag | Media bytes, links, media keys, thumbnails, file names          |
| Kind: text, image, video, audio, document, sticker, other               | Reactions, poll updates, protocol and key-distribution messages |
| Text or caption, cut at 16 KiB                                          | Anything past the retention window                              |

### Offline queue

While no session is connected, WhatsApp queues messages for the device. At reconnect it delivers them, then sends one end marker.

```mermaid
sequenceDiagram
    autonumber
    participant W as WhatsApp servers
    participant C as whatsmeow client
    participant S as liveSession
    participant B as msgbuf
    participant T as Tool call

    Note over S: connection (re)opened: new offline wait
    W->>C: queued message 1
    C->>S: event
    S->>B: Add
    S-->>C: handler returns
    C->>W: acknowledge (SynchronousAck)
    W->>C: queued message N
    C->>S: event, buffered, then acknowledged
    W->>C: OfflineSyncCompleted
    C->>S: end marker, wait released
    T->>S: list_chats or read_chat
    S->>S: wait for the marker, at most 5 s
    S-->>T: answer from buffer
```

Why the order matters: the client acknowledges a queued message only after the session buffered it (`SynchronousAck`). WhatsApp deletes a message once acknowledged, so a crash between receipt and buffering cannot lose it. Completeness of the queue is still unverified: a loss on WhatsApp's side is not detectable from the client.

If a message reaches the device but cannot be read, the chat is flagged `MayBeStale` for the rest of the session. The server does not ask the phone to send it again, because that adds phone traffic.

## 6. Reading chats: `list_chats` and `read_chat`

Reads prefer memory. The phone is asked only when memory cannot answer, one request at a time per user, and every request spends rate-limit tokens first.

### `list_chats`

```mermaid
flowchart TB
    start(["list_chats"]) --> wait["Wait for offline queue end<br/>at most 5 s"]
    wait --> grp["Refresh joined groups from WhatsApp<br/>at most once per 10 min per session<br/>names and member counts go to SQLite"]
    grp --> answered{"Did the phone already<br/>send a chat list on<br/>this connection?"}

    answered -- "yes" --> retO["Return chats from buffer<br/>titles from stored group names and contacts"]
    answered -- "no" --> stored["Chats from buffer<br/>plus stored anchors"]
    stored --> have{"Any chat known?"}
    have -- "yes" --> retS["Return: Partial and Stored flags<br/>no phone request"]
    have -- "no" --> fill["Send recent-chats request<br/>once per connection"]

    fill --> budget{"Budget has a token?"}
    budget -- "no" --> thr["Mark call throttled"]
    budget -- "yes" --> ask["Wait for the phone<br/>HistoryWait, 20 s"]
    ask --> ok{"Phone sent a chat list?"}
    ok -- "yes" --> retO
    ok -- "no" --> part["Partial list: buffer, anchors,<br/>groups, contacts"]
    thr --> part
    part --> empty{"Empty?"}
    empty -- "yes" --> errP["Error: phone unavailable"]
    empty -- "no" --> retP["Return, Partial flag"]
```

### `read_chat`

A page is built from the buffer. When the buffer holds fewer messages than the page needs, the server asks the phone for older ones, anchored on a known message.

```mermaid
sequenceDiagram
    autonumber
    participant A as Assistant
    participant T as read_chat tool
    participant S as liveSession
    participant B as msgbuf
    participant K as Anchors (RAM, then SQLite)
    participant W as WhatsApp servers
    participant P as Phone

    A->>T: chat id, optional before cursor, limit
    T->>S: ReadChat
    S->>S: wait for offline queue end, take the request slot
    S->>B: messages older than cursor
    alt buffer holds enough
        S-->>T: page, source buffer
    else buffer is short
        S->>W: once per connection: recent-chats request, before the history request
        S->>S: re-read the buffer, it may now hold enough
        S->>S: pick anchor: oldest held message, else cursor, else stored anchor
        S->>K: stored anchor lookup, only if no held message and no cursor
        S->>S: spend one phone-request token
        S->>W: history request: N messages before anchor
        W->>P: peer data request
        P-->>W: history chunk
        W-->>S: HistorySync, kind on-demand
        S->>B: Add, notes new anchor
        S->>S: wake the waiting request
        S->>B: re-read messages older than cursor
        S-->>T: page, source phone
    end
    T-->>A: messages oldest first, next_before cursor
```

Behaviors worth knowing:

- **The phone must answer.** If it is off, offline or slow, the request times out after 20 seconds and the page comes back `Incomplete` with what the buffer holds, or an error when it holds nothing.
- **Late answers.** A timed-out request may still be answered later. The session counts it and ignores that answer for the next request of the same chat.
- **Anchor.** The anchor (chat id, message id, from-me flag, time) is the only per-chat message data stored on disk. History requests ask for messages before it. Group names and member counts are also stored, for chat titles, and so are the members of each group whose members were listed.
- **`MayBeStale`.** The first page rests on a stored anchor with no newer message confirmed on this connection.
- **Cursor.** The `next_before` cursor holds a full anchor, so paging survives message expiry and a restart.
- **Nothing is marked read.** The server sends no read receipt, no online signal and no typing signal. WhatsApp's client library still sends its normal delivery acknowledgements, so senders and contacts can see the linked device in other ways. Do not promise otherwise.

## 7. Sending messages

Three tools write to WhatsApp at once: `send_messages`, `revoke_messages` and `edit_messages`. They share one batch runner, so all three are batched, paced and quota-limited the same way. The diagram shows `send_messages`. Scheduled messages, which the server sends later through the same runner, are described in [7.1](#71-scheduled-messages).

```mermaid
sequenceDiagram
    autonumber
    participant A as Assistant
    participant T as send_messages tool
    participant L as Limiter and quotas
    participant S as liveSession
    participant W as WhatsApp servers
    participant P as Phone and recipient

    A->>T: items, 1 to 10, each with recipient, text, ref
    T->>L: scope gate, write bucket, global bucket
    T->>L: take the user's write lock
    loop each item, in order
        T->>T: ref seen in the last 6 h?
        alt duplicate
            T-->>T: status duplicate, nothing sent
        else new
            T->>T: wait so sends are 2 s apart, and stop if the 40 s budget is spent
            T->>S: ResolveRecipient
            S->>S: known chat, contact or group? (buffer, anchors, contacts, joined groups)
            alt unknown recipient
                T-->>T: status failed, recipient not known
            else known
                T->>L: take 1 send in user quota and server quota
                T->>S: Send
                S->>W: text message
                W->>P: delivered end to end
                W-->>S: confirmation
                S->>S: keep sent message in buffer, note anchor
                T-->>T: status sent
            end
        end
    end
    T-->>A: one result per item, one-line summary
```

Rules in code:

- At most 10 items per call. One call ends within 40 seconds. Items that do not fit return `not_sent` with the remaining list.
- Sends are 2 seconds apart, within a call and across calls of the same user.
- An unconfirmed send is `failed` with an unknown outcome. Never resend it without asking the user.
- Recipients must be a known chat, an address-book contact or a joined group. Messaging unknown numbers is the main ban trigger.
- Text only. No media, no presence, no typing state.
- A sent message enters the buffer like a received one and restarts its chat's retention window.
- `reply_to` must name a message held in the buffer for that chat; its sender and text fill the quote. `mentions` work in groups only: each id must be a current member (one member request per group per call) and appear as `@<number>` in the text.
- `revoke_messages` and `edit_messages` act only on the user's own messages held in the buffer: revoke up to 47 hours after sending, edit up to 18 minutes, text messages only. Each change counts as one send in the quotas and spacing. A revoke drops the message from the buffer; an edit replaces its text and keeps its time. Recipients see "This message was deleted" or an "Edited" label; notification previews and backups on their phones can keep the old text.

### 7.1 Scheduled messages

`schedule_messages` stores a text message to send later, `list_scheduled_messages` shows what waits and what happened to earlier ones, and `cancel_scheduled_messages` removes waiting ones. They are write tools: hidden and refused in read-only mode like `send_messages`.

```mermaid
sequenceDiagram
    autonumber
    participant C as Assistant
    participant T as schedule_messages
    participant D as SQLite
    participant S as Scheduler (every 10 s)
    participant W as WhatsApp

    C->>T: items: to, text, send_at, ref
    T->>T: resolve recipient, check 1 min to 30 days ahead, 50 waiting at most
    T->>D: insert row, text sealed with the keyring
    Note over S: at the due time
    S->>D: claim due rows, mark them sending
    S->>S: check the write permission again, then wait for spacing, buckets and quotas
    S->>W: send text, one message at a time
    S->>D: delete the row, whatever the result
    Note over S: the outcome (sent, failed, unconfirmed, expired, refused, interrupted) is kept in memory for 1 day, without text
```

- Text only: no `reply_to`, no mentions. The recipient is resolved when scheduling and again when sending, with the same guard as `send_messages` (known chat, contact or group).
- At most once. A row claimed for sending and left behind by a stop or a crash is deleted at the next start (outcome `interrupted`), never sent. An unconfirmed or failed send is never repeated.
- A message due while the server was down, the phone unreachable or the account unlinked is sent only if it is less than 30 minutes late. A later one is dropped (outcome `expired`), never sent late. An unlinked account loses its rows with the rest of its data. Temporary failures (phone unavailable, rate limit) release the row until that grace ends.
- Sending uses the same spacing (2 seconds), write bucket, global bucket and hourly and daily quotas as `send_messages`, under the user's write lock. A stop lets a running send finish and leaves unstarted messages waiting.
- The row goes when the MCP client that scheduled it disconnects, when the user unlinks, when the session dies, and after 180 days of inactivity.

## 8. Rate limits and quotas

Limits count requests to WhatsApp, not tool calls. A call that fans out to several phone requests pays for each.

```mermaid
flowchart TB
    call["Tool call"] --> gate{"Scope gate:<br/>read or write granted?"}
    gate -- "no" --> refuse1["Refuse"]
    gate -- "yes" --> ub{"User bucket<br/>read or write"}
    ub -- "empty" --> rl1["Rate limited, retry after N s"]
    ub -- "token" --> gb{"Global bucket"}
    gb -- "empty" --> rl2["Rate limited, retry after N s"]
    gb -- "token" --> wl["Per-user write lock<br/>writes only"]
    wl --> run["Run the tool"]

    run --> ph["Each phone request"]
    ph --> pb{"Phone budget:<br/>1 user read token<br/>and 1 global token"}
    pb -- "empty" --> th["Throttled: partial page or error<br/>with retry_after_seconds"]
    pb -- "tokens" --> go["Request goes out"]

    run --> sq["Each send"]
    sq --> q{"Send quotas:<br/>per account, hour and day<br/>server-wide, hour and day"}
    q -- "full" --> rl3["Item not sent, retry after N s"]
    q -- "room" --> go2["Send"]
```

| Limit                                                     | Where it lives               | Scope         |
| --------------------------------------------------------- | ---------------------------- | ------------- |
| Read and write buckets, burst equals the per-minute count | `limits.Limiter`, RAM        | Per user      |
| Global bucket                                             | `limits.Limiter`, RAM        | Whole process |
| Write lock                                                | `limits.Limiter`, RAM        | Per user      |
| Send quota: 60 per hour, 200 per day                      | `limits.SendQuota`, RAM      | Per account   |
| Send quota: `GLOBAL_SEND_PER_HOUR`, `GLOBAL_SEND_PER_DAY` | `limits.SendQuota`, RAM      | Whole process |
| Send spacing, 2 s                                         | `tools.Server.lastSend`, RAM | Per user      |
| Idempotency refs, 6 h                                     | `tools.refStore`, RAM        | Per user      |
| OAuth endpoint buckets (registration, sign-in start)      | `mcpauth`, RAM               | Whole process |

All of these reset when the process restarts.

## 9. What lives where

```mermaid
flowchart LR
    subgraph ram["RAM only: lost on restart, idle disconnect, unlink or death"]
        r1["Message text, captions,<br/>sender names, chat titles"]
        r2["Chat list entries<br/>unread counts"]
        r3["Revoked ids per chat"]
        r4["Per-session flags:<br/>stale, confirmed, gaps, late answers"]
        r5["Rate buckets, send quotas,<br/>send refs, write locks"]
        r6["Pairing slots,<br/>phone cooldowns"]
        r7["Live sockets, session map"]
        r8["Pending anchors<br/>up to 3 min"]
    end

    subgraph disk["SQLite file: survives restart"]
        d1["users: id, device, scopes,<br/>last seen"]
        d2["chat_anchors: chat id,<br/>last message id, direction, time"]
        d5["group_names: group name<br/>and member count"]
        d6["group_members: member id, name,<br/>phone number, admin flag"]
        d7["scheduled_messages: chat id, time,<br/>text sealed with the keyring,<br/>deleted after sending"]
        d3["OAuth rows: clients,<br/>token signatures"]
        d4["whatsmeow tables:<br/>device keys, sessions,<br/>contacts, message ids"]
    end

    r8 -- "batched write,<br/>at most every 3 min" --> d2
```

| Data                                                                                                                                                                                                          | RAM                 | Disk                         | Cleared                                                                  |
| ------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- | ------------------- | ---------------------------- | ------------------------------------------------------------------------ |
| Message text, captions, sender names                                                                                                                                                                          | yes                 | never                        | Retention window, caps, idle disconnect, unlink, session death           |
| Chat titles from history pushes and messages                                                                                                                                                                  | yes                 | never                        | Same as message text                                                     |
| Joined group name and member count (table `group_names`), refreshed while the user lists chats                                                                                                                | no                  | yes                          | Unlink, session death, or 180 days without use                           |
| Members of each group whose members were listed (table `group_members`): id, name, number, admin flag, written after each non-empty member read: `list_group_members` or the mention check of `send_messages` | no                  | yes, in clear                | With the user, and when the group is missing from the next group refresh |
| Text of a scheduled message (table `scheduled_messages`, sealed with the keyring), its chat id and send time, deleted once sent, cancelled or dropped | no |
| Chat id plus id, direction and time of each chat's last message (anchor)                                                                                                                                      | pending up to 3 min | yes                          | Unlink, session death, or 180 days without use                           |
| Contacts, phone numbers, message ids needed to decrypt                                                                                                                                                        | no                  | yes, in whatsmeow's tables   | Unlink, session death, or 180 days without use                           |
| Session secrets (6 columns)                                                                                                                                                                                   | no                  | yes, sealed with AES-256-GCM | Same                                                                     |
| Device keys, pre-keys                                                                                                                                                                                         | no                  | yes, in clear                | Same                                                                     |
| Rate state, quotas, refs, pairing slots                                                                                                                                                                       | yes                 | never                        | Restart                                                                  |

A chat's messages are dropped 6 hours after the last message received, sent or fetched in that chat (the default of `MESSAGE_RETENTION`, which cannot be set higher). For each chat, its id plus the id, direction and time of its last message stay on disk until unlink, session death or 180 days without use.

Group member lists are read from WhatsApp when asked; for each group whose members were listed, each member's id, name, phone number and admin flag are stored on disk until unlink, session death or 180 days of inactivity; the WhatsApp client library also stores the id-to-number mappings of members with its other contact data.

Some session secrets are encrypted at rest; device keys, pre-keys, contacts and phone numbers are stored in clear. The database file is not encrypted as a whole.

Apart from the sealed text of scheduled messages, the server writes message content nowhere on disk, and to no log. Logs carry the internal user id, a masked form of the account's phone number (first 2 and last 4 digits) and error types only.

## 10. In-memory state and buffers

### The retention buffer (`internal/msgbuf`)

`msgbuf.Pool` is the only home of message text. It holds one buffer per user, each behind its own mutex.

```mermaid
flowchart TB
    add["Add message<br/>live, offline queue, history or sent"] --> floor{"At or before the chat's floor?"}
    floor -- "yes" --> ign["Ignored: not stored,<br/>window not renewed"]
    floor -- "no" --> dup{"Already held,<br/>or revoked earlier?"}
    dup -- "yes" --> ign2["Ignored"]
    dup -- "no" --> store["Store, sorted by WhatsApp time then id<br/>renew the chat's window"]
    store --> caps{"Over a cap?<br/>2000 messages<br/>or 2 MiB per user"}
    caps -- "no" --> done["Done"]
    caps -- "yes" --> ev["Evict the oldest by date<br/>in the user's buffer<br/>raise that chat's floor"]
    ev --> caps
```

Rules:

- **One window per chat.** All messages of a chat expire together `MESSAGE_RETENTION` after the chat's last add (message received, sent or fetched). Reads do not extend it. Default and maximum is 6 hours, minimum 5 minutes.
- **A busy chat stays alive.** While a chat keeps receiving messages its window keeps renewing, so only the count and byte caps bound it.
- **Caps evict by date.** The oldest message goes first, never the oldest received. The buffer never removes a message while an older one of the same chat stays, so what it holds is always the newest messages with no gap.
- **Floor.** Each chat remembers the date of the newest message the caps evicted. Messages at or before the floor are refused until the chat's window ends.
- **Revoked ids.** A chat remembers up to 256 ids deleted for everyone, so a copy returning in a history answer is not stored again.
- **Two purge paths.** A lazy purge of the touched user on each read or add, and a sweep every minute that purges one minute early. A user nobody touches is cleared only by the sweep.
- **Text bounds.** A stored text is cut at 16 KiB, a name or title at 1 KiB.

```mermaid
flowchart LR
    m1["Message received,<br/>sent or fetched"] --> w1["Window opens:<br/>MESSAGE_RETENTION"]
    w1 -->|"another message<br/>before it ends"| m1
    w1 -->|"no message until it ends"| gone["All messages of the chat<br/>drop together"]
    rd["Reads"] -. "do not extend it" .-> w1
```

| Cap                     | Value | Reason                                     |
| ----------------------- | ----- | ------------------------------------------ |
| Messages per user       | 2000  | A busy day of chats                        |
| Bytes per user          | 2 MiB | 1000 sessions at 2 MiB is 2 GiB worst case |
| Chat summaries per user | 500   | Shared with the anchor table               |
| Live sessions           | 1000  | Memory and sockets                         |

### Other in-memory state

| State                                                                 | Package            | Lifetime                                      | What it protects                                             |
| --------------------------------------------------------------------- | ------------------ | --------------------------------------------- | ------------------------------------------------------------ |
| Session map, dead marks                                               | `wa.Manager`       | Process                                       | One client per user; a dead user must pair again             |
| Per-session flags: `stale`, `confirmed`, `gaps`, `late`, offline wait | `wa.liveSession`   | One connection                                | Honest `MayBeStale` and `Incomplete` flags                   |
| Pending anchors                                                       | `wa.anchorBatcher` | Until next flush, 3 minutes                   | Few writes to a SQLite file that may sit on a network volume |
| Pending `last_seen_at`                                                | `store`            | Flushed every minute                          | Same reason                                                  |
| Buckets, send quotas, write lock                                      | `limits`           | 10 minutes idle for buckets; a day for quotas | Abuse and ban risk                                           |
| Send refs and spacing                                                 | `tools`            | 6 hours for refs                              | A repeated `ref` never sends twice                           |
| Pairing slots, phone cooldowns, claim locks                           | `waauth`           | 10 minutes per slot                           | Pairing steps and linking-code abuse                         |
| Client and key-set caches, registration buckets                       | `mcpauth`          | Per entry                                     | Fewer fetches, flood control                                 |

### Anchor batching

An anchor is noted in memory at every message, and written in one batch.

```mermaid
sequenceDiagram
    autonumber
    participant E as Event handlers
    participant B as anchorBatcher (RAM)
    participant D as SQLite

    E->>B: Note(user, chat, newest message)
    Note over B: newest time wins per chat, at most 500 chats per user
    E->>B: Note(...)
    loop poll every 30 s
        B->>B: last write older than 3 min?
    end
    B->>D: one batch upsert, WHERE new time is greater
    D-->>B: ok
    B->>B: drop written anchors, keep newer ones
    Note over B,D: also flushed on idle disconnect (one user) and shutdown (all)
```

A crash loses at most the anchors noted since the last write. An anchor never goes back in time: the store refuses an older one.

## 11. Ending a session

Four events end a session. Only the last two delete data.

```mermaid
flowchart TB
    ev["Session ends"] --> k{"Why?"}

    k -- "Idle 30 min" --> idle["Flush user's anchors<br/>disconnect, no logout<br/>drop buffer"]
    k -- "Stream replaced:<br/>another client, same keys" --> rep["Disconnect, no logout<br/>flush anchors, drop buffer<br/>keep rows"]
    k -- "Logged out from the phone,<br/>or permanent ban" --> dead["Mark dead, drop buffer<br/>delete user rows with retries<br/>forget anchors, delete device<br/>revoke OAuth grant"]
    k -- "unlink tool" --> unl["Delete user rows, log device out<br/>forget anchors, drop buffer"]

    idle --> next["Next tool call reconnects<br/>with an empty buffer"]
    rep --> next
    dead --> pair["Tools answer: pair again"]
    unl --> pair
```

Related background jobs (`internal/jobs`): flush `last_seen_at` every minute, delete expired OAuth rows and orphan whatsmeow devices hourly, and purge users inactive for 180 days daily.

## 12. Graceful shutdown

```mermaid
sequenceDiagram
    autonumber
    participant O as Operator or orchestrator
    participant H as HTTP server
    participant J as Stop routine
    participant M as Session manager
    participant A as Anchor batcher
    participant D as SQLite

    O->>H: SIGTERM
    H->>H: stop accepting, let in-flight calls finish
    Note over H: whole stop bounded by 1 minute, a second signal exits at once
    H->>J: drained, run the stop steps
    J->>J: stop background jobs
    J->>A: flush pending anchors
    A->>D: write
    J->>M: close: disconnect every session, no logout
    M->>M: wait for running event handlers
    M->>A: flush anchors again
    A->>D: write
    J->>D: close the store last
    Note over M: all message text in RAM is gone
```

Every message buffered at that moment is lost. The next start has empty buffers, empty quotas and empty refs.

---

## Single instance only: read this before scaling

> **Warning.** This server is built to run as **exactly one process** on **one SQLite file**. Running more than one copy against the same accounts will break reads, can send a message twice, and can get accounts restricted or banned. Horizontal scaling is not supported.

The design keeps the state that matters in process memory. That is what lets message text stay off disk, and it is also what makes a second instance unsafe.

### What breaks with N instances

```mermaid
flowchart TB
    c["MCP client"] --> lb["Load balancer"]
    lb -->|"call 1"| a["Instance A<br/>live session, buffer A,<br/>quota A"]
    lb -->|"call 2"| b["Instance B<br/>live session, buffer B,<br/>quota B"]
    a <== "websocket, device keys" ==> w["WhatsApp servers"]
    b <== "websocket, same device keys" ==> w
    a --> db[("Shared SQLite file")]
    b --> db
    w -. "StreamReplaced: one side is kicked,<br/>the two sides fight over the device" .-> a
    w -. "same" .-> b
```

| State                                            | Why it is per process                                                     | Failure with several instances                                                                                                                                                                                                           |
| ------------------------------------------------ | ------------------------------------------------------------------------- | ---------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| **Live session** (one whatsmeow client per user) | WhatsApp allows one connection per device keys                            | Instance B connects, WhatsApp replaces A's stream (`StreamReplaced`), A reconnects on the next call, and the two replace each other. Messages land on whichever side is connected, not on both                                           |
| **Message buffer**                               | Text lives in RAM                                                         | A message received by A is not in B's buffer. `read_chat` on B misses recent messages, flags them `MayBeStale`, or asks the phone again. History answers land only on the instance that asked                                            |
| **Offline queue, acknowledged messages**         | `SynchronousAck`: a message is acknowledged once one instance buffered it | WhatsApp deletes it after that acknowledgement. The other instance never sees it                                                                                                                                                         |
| **Send idempotency (`ref`)**                     | `refStore` is in RAM                                                      | A retry routed to the other instance, or after a restart, is not seen as a duplicate: **the message can be sent twice**                                                                                                                  |
| **Send quotas, spacing**                         | RAM                                                                       | Each instance counts alone. With N instances the real per-account and server-wide limits become N times higher, which raises the ban risk the quotas exist to lower                                                                      |
| **Rate buckets, write lock**                     | RAM                                                                       | Same multiplication, and two sends of one user no longer serialize                                                                                                                                                                       |
| **Anchors**                                      | Batched in RAM, flushed every 3 minutes                                   | The store keeps the newest time per chat, so anchors do not regress. A reader still sees stale anchors for up to 3 minutes                                                                                                               |
| **Pairing slot**                                 | RAM, bound to a browser cookie                                            | The QR page on instance A, the callback on instance B: the step is unknown and pairing fails                                                                                                                                             |
| **Session death and unlink**                     | Handled by the instance that holds the session                            | The other instance keeps a live client and a stale buffer for a user whose rows are gone                                                                                                                                                 |
| **Idle and shutdown sweeps**                     | Per process                                                               | One instance can drop a buffer or disconnect a device the other still uses                                                                                                                                                               |
| **SQLite on a network volume**                   | Journal mode DELETE, `flock`                                              | `serve` takes an exclusive `flock` on `<db-path>.lock` and a second `serve` on the same host refuses to start. A lock over a network filesystem may not exclude a process on another host, so two hosts can open the file and corrupt it |

### Separate databases are not a fix

Giving each instance its own database does not work either:

- OAuth tokens, user rows and device keys live in that database. A token issued by A is unknown to B.
- Sticky routing by user hides the problem until a deploy, a failover or a rebalance moves a user. Then that user needs to pair again.
- The same WhatsApp account paired on two instances is two devices of the account, each with its own buffer and quota, each counted by WhatsApp.

### Deploys and restarts

- Stop the old instance **before** you start the new one. A rolling or blue-green deploy that overlaps two instances triggers the stream-replaced fight above.
- Each restart empties every buffer, quota, ref and pairing slot. Right after a restart, `read_chat` must ask the phone again, a retried `ref` may send twice, and the per-account send quota starts from zero.
- The cost of a restart grows with users: every reconnecting session replays its offline queue and asks the phone for the chat list.

### If you need more capacity

Scale the one process **up**, not out. The first limits you meet are the live-session cap (1000), the per-user and total memory of the buffer (up to 2 MiB per user), and the shared SQLite file. Raising those is a code and review job, not a deployment setting.

Making the server multi-instance would need at least: a session lease per user (one owner at a time, with routing to the owner), a shared or per-owner buffer, shared quota and `ref` stores, shared pairing slots, and a database that supports concurrent writers. None of that exists today.

## See also

- [Security notes](security.md): OAuth, secrets, what is encrypted, the ban risk.
- [Self-hosting](self-hosting.md): configuration, metrics, deploy rules.
- `internal/mcpauth/README.md`: the OAuth authorization server.
