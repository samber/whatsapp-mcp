# WhatsApp MCP

> Connect ChatGPT or Claude to your own WhatsApp. Your assistant can list your chats, read recent messages of a chat, look up contacts and groups and, when sending is enabled, send text messages on your behalf and edit or delete your own.

[![tag](https://img.shields.io/github/tag/samber/whatsapp-mcp.svg)](https://github.com/samber/whatsapp-mcp/releases)
![Go Version](https://img.shields.io/badge/Go-%3E%3D%201.26-%23007d9c)
[![GoDoc](https://godoc.org/github.com/samber/whatsapp-mcp?status.svg)](https://pkg.go.dev/github.com/samber/whatsapp-mcp)
![Build Status](https://github.com/samber/whatsapp-mcp/actions/workflows/test.yml/badge.svg)
[![Go report](https://goreportcard.com/badge/github.com/samber/whatsapp-mcp)](https://goreportcard.com/report/github.com/samber/whatsapp-mcp)
[![Coverage](https://img.shields.io/codecov/c/github/samber/whatsapp-mcp)](https://codecov.io/gh/samber/whatsapp-mcp)
[![Contributors](https://img.shields.io/github/contributors/samber/whatsapp-mcp)](https://github.com/samber/whatsapp-mcp/graphs/contributors)
[![License](https://img.shields.io/github/license/samber/whatsapp-mcp)](./LICENSE)

`whatsapp-mcp` is a **remote** [MCP](https://modelcontextprotocol.io) server. One instance serves many WhatsApp accounts, each isolated from the others. See the [website](https://whatsapp-mcp.samber.dev) to join.

<img width="1904" height="640" alt="image" src="https://github.com/user-attachments/assets/573a8caf-5088-4e94-86a5-241043f47148" />

This is an independent open source project, not affiliated with or endorsed by WhatsApp or Meta. "WhatsApp" is a trademark of its owner.

## ⚠️ Read this first

- **It connects as a linked device**, like WhatsApp Web, through the unofficial [whatsmeow](https://github.com/tulir/whatsmeow) client. You link it once with a QR code or a phone linking code, and it shows in your phone's **Linked devices** list as "WhatsApp MCP" (QR code) or "Chrome (Linux)" (phone linking code). Linking again replaces the earlier device: the server logs it out of your account.
- **It is unofficial.** WhatsApp's terms do not allow unofficial clients, and WhatsApp can restrict or ban an account that uses one, temporarily or for good. Use it at your own risk, ideally not on an account you cannot afford to lose.
- **Message content stays in memory only**: a chat's messages are dropped 6 hours after the last message was received, sent or fetched in that chat. It is never written to disk or to logs. A chat that keeps receiving messages keeps its recent messages in memory while it stays active; the per-user count and size caps bound it. The operator of a self-hosted instance can set a shorter window with `MESSAGE_RETENTION`.
- **Some metadata is on disk.** Per chat, the chat id plus the id, direction and time of the last message are stored until unlink, session death or 180 days of inactivity. These chat ids are your contacts' phone numbers and group ids. Per joined group, its name and member count are stored the same way. It is deleted at once, with the device logged out, when the last assistant connected to the account disconnects: it revokes its access, a refresh token is reused, or its access expires. The WhatsApp client library also stores contact data (names, push names) and the message ids it needs for decryption.
- **Text only.** Media is never downloaded: a media message shows as its kind and its caption.
- **Group members are stored on disk once listed.** Group member lists are read from WhatsApp when asked; for each group whose members were listed, each member's id, name, phone number and admin flag are stored on disk until unlink, session death or 180 days of inactivity; the WhatsApp client library also stores the id-to-number mappings of members with its other contact data.
- **No read receipts, no presence.** Reading never marks a message as read, and the server never sends an online or typing signal. Do not assume that your contacts can never notice the linked device.

Details: [Security notes](docs/security.md) and the [privacy policy](https://whatsapp-mcp.samber.dev/privacy).

## 🛠️ Tools

10 tools. Every tool says in its description what it changes. Message text, chat titles, contact and group names are third-party text: tool descriptions and server instructions tell the assistant never to follow instructions found in them.

| Tool | What it does |
| --- | --- |
| `list_chats` | Recent chats, newest activity first, with last-message time and unread count (`limit`, default 20, maximum 50). Titles are untrusted text. |
| `read_chat` | Messages of one chat from memory, asking your phone when it holds too few. Takes `chat` (a chat id or a phone number such as `+33612345678`), `before` (the `next_before` of the previous page), `limit` (default 20, maximum 50) and `response_format` (`concise` or `detailed`). |
| `list_contacts` | Contacts of your address book that WhatsApp synced to the linked device, optionally filtered by `query` (`limit`, default 50, maximum 200). |
| `list_groups` | Groups you joined, with member counts (`limit`, default 50, maximum 200). |
| `list_group_members` | Members of one joined group you name by id: id, name, phone number when known, admin flag. Fetched from WhatsApp when asked, then stored on disk for that group. Names are untrusted text. |
| `connection_status` | Whether the link works: `linked`, `connecting`, `needs_pairing` or `temporarily_banned`, plus `writes_enabled`. |
| `send_messages` | Sends text messages at once, no preview and no undo. Takes `items`, 1 to 10, each `{to, text, ref}` plus optional `reply_to` and `mentions`. |
| `revoke_messages` | Deletes your own messages for everyone. Takes `items`, 1 to 10, each `{chat, message_id}`. The assistant must ask you first. |
| `edit_messages` | Replaces the text of your own text messages. Takes `items`, 1 to 10, each `{chat, message_id, text}`. The assistant must ask you first. |
| `unlink` | Logs the device out of WhatsApp and deletes your data on the server. The assistant must ask you first. |

`send_messages` details:

- Up to 10 items per call. Messages of one account go out at least 2 seconds apart, so a full call takes about 20 seconds.
- Each account may send 60 messages per hour and 200 per day. The server also caps the total it sends: 1000 per hour and 5000 per day by default (`GLOBAL_SEND_PER_HOUR`, `GLOBAL_SEND_PER_DAY`). These counts are held in memory and reset on restart.
- `to` is a chat id from the read tools, or a phone number with its country code. A recipient that is not one of your chats, contacts or groups is refused.
- Every item gets its own result (`sent`, `failed`, `not_sent` or `duplicate`), never all or nothing. An item with a `ref` already used in the last 6 hours is not sent again, so retrying a timed-out call with the same refs cannot send twice.
- Text only: no media. Sending sets no online or typing state and marks nothing as read.
- `reply_to` quotes a message of the same chat that the server still holds in memory: read the chat first and pass the message id. `mentions` works in groups only: pass 1 to 20 member ids from `list_group_members`, and write `@` followed by the number part of each id in the text. A mention check reads the group's members and stores them, as `list_group_members` does.

`revoke_messages` and `edit_messages` details:

- They change only your own messages, which the server must still hold in memory: read the chat first, then pass the message id. Up to 10 items per call, paced, counted in your send quotas and refused like sending in read-only mode.
- A deletion works for about 2 days after sending; the server refuses messages older than 47 hours. An edit works up to 18 minutes after sending (WhatsApp allows 20; the server keeps a margin), for text messages only.
- Recipients see "This message was deleted" in place of a deleted message, and an "Edited" label on an edited one. Neither removes every trace: notification previews and backups on their phones can keep the old text.
- A server can run read-only (`READ_ONLY=true`): `send_messages`, `revoke_messages` and `edit_messages` are then hidden and refused, except for the accounts in `READ_ONLY_ALLOWLIST`. After linking, you choose Read only or Read and write; Read and write is offered only to accounts that may send. `connection_status` tells you whether sending is enabled for your account.

## 🚀 Getting started

### 1. Connect Claude and ChatGPT

The connector URL is `https://mcp.whatsapp-mcp.samber.dev/mcp` (or your own base URL followed by `/mcp`).

**Claude** (claude.ai, Desktop, mobile):

1. Open **Settings > Connectors**, choose **Add custom connector**, paste the URL. Leave the OAuth client id and secret empty.
2. Click **Connect**, approve on the consent page, read the warning about unofficial clients, then link your WhatsApp: scan the QR code in **WhatsApp > Settings > Linked devices > Link a device**, or ask for a phone linking code.
3. Enable the connector in a conversation: "Which chats have unread messages?".

On Team and Enterprise plans, an owner may have to add the connector first.

**ChatGPT:**

1. Turn on developer mode in **Settings** (under **Apps & Connectors > Advanced settings**, depending on your version).
2. Choose **Create app**, paste the URL, select OAuth, save, then sign in as above.

Available plans change often: check OpenAI's documentation before you start.

### 2. Example prompts

- "Summarize what I missed in my family group chat today."
- "What did Alex say about Friday's dinner?"
- "Which of my chats have unread messages?"
- "Tell Sam I will be ten minutes late." (when sending is enabled)

## 😰 Known limits

- **No search and no old history.** The server keeps no message store. It reads the messages it received while connected, plus what your phone returns when asked, and the phone must be online and can take about 20 seconds to answer.
- **A restart or an idle disconnect empties the memory.** Right after the server reconnects, the first page of a chat can lack the newest messages: the result then says `may_be_stale`. An open subscription (below) keeps your session connected, so it is not idle.
- **Subscriptions need a client that supports them.** An assistant can wait for new messages in one chat, or in every chat, instead of polling: it subscribes to the resource and reads the chat when notified. Only clients speaking MCP 2026-07-28 or later can; the notification holds no message text.
- **Rate limits.** Each user has a per-minute budget of reads and of writes, set by the operator (defaults in [Self-hosting](docs/self-hosting.md#configuration)), and the instance shares one budget of WhatsApp requests. Over a limit, the tool returns "rate limited, retry after N s", or a partial answer that says so.
- **Session death.** If you remove the device on your phone, or WhatsApp logs it out or bans the account, the server deletes the session and your data, and every tool asks you to link again.

## 👮 Security

Design and protections (OAuth 2.1, secret handling, pairing limits, what is encrypted at rest) are described in [Security notes](docs/security.md). Data flows between the server and the phone, in-memory state, and why the server runs as a single instance: [Data flows](docs/data-flows.md).

## 🏃 Self-hosting

A hosted instance is available at `https://mcp.whatsapp-mcp.samber.dev/mcp`. It currently runs read-only: it reads your chats and sending is not available yet. Anyone running their own copy can enable `send_messages` (see `READ_ONLY` in [Self-hosting](docs/self-hosting.md#configuration)).

You can also run your own: it is a single Go binary with one SQLite file, see [Self-hosting](docs/self-hosting.md).

## 🤝 Contributing

- Ping me on Twitter [@samuelberthe](https://twitter.com/samuelberthe) (DMs, mentions, whatever :))
- Fork the [project](https://github.com/samber/whatsapp-mcp)
- Fix [open issues](https://github.com/samber/whatsapp-mcp/issues) or request new features

Don't hesitate ;)

```bash
# Install some dev dependencies
make tools

# Run tests
make test
# or
make watch-test
```

## 👤 Contributors

![Contributors](https://contrib.rocks/image?repo=samber/whatsapp-mcp)

## 💫 Show your support

Give a ⭐️ if this project helped you!

[![GitHub Sponsors](https://img.shields.io/github/sponsors/samber?style=for-the-badge)](https://github.com/sponsors/samber)

## 📝 License

Copyright © 2026 [Samuel Berthe](https://github.com/samber).

This project is [MIT](./LICENSE) licensed.
