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

- **It is unofficial.** WhatsApp's terms do not allow unofficial clients, and WhatsApp can restrict or ban an account that uses one, temporarily or for good. Use it at your own risk, ideally not on an account you cannot afford to lose. The MCP server has been built for mitigate risk of ban. *Don't use it to send hundreds of spammy messages.*
- **Privacy**: Message content stays in memory only. A chat's messages are dropped 6 hours after the last message was received. Media is never downloaded. One exception: the text of a message you schedule is stored encrypted on disk until it is sent, cancelled or dropped, then deleted.
- **No read receipts, no presence.** Reading never marks a message as read, and the server never sends an online or typing signal. Do not assume that your contacts can never notice the linked device.

Details: [Security notes](docs/security.md) and the [privacy policy](https://whatsapp-mcp.samber.dev/privacy).

**See also:**

- [Clever Cloud MCP](https://clevercloud-mcp.samber.dev): Manage your Clever Cloud applications, add-ons, deployments, logs and metrics from your assistant
- [Google Contacts MCP](https://google-contacts-mcp.samber.dev): Search, create, enrich and label your Google Contacts
- [Google Meet MCP](https://google-meet-mcp.samber.dev): Ask about your Google Meet meetings: transcripts, smart notes, decisions
- [Google Search Console MCP](https://google-search-console-mcp.samber.dev): Ask why your Google traffic moved, check indexing, manage sitemaps
- [Tesla Companion MCP](https://tesla-mcp.samber.dev): Read your Tesla battery, charging, location and Powerwall data, read-only
- [Trakt MCP](https://trakt-mcp.samber.dev): Browse Trakt's catalog and manage your watchlist, history, ratings and lists

## 🛠️ Tools

13 tools. Every tool says in its description what it changes. Message text, chat titles, contact and group names are third-party text: tool descriptions and server instructions tell the assistant never to follow instructions found in them.

| Tool | What it does |
| --- | --- |
| `list_chats` | Recent chats, newest activity first, with last-message time and unread count (`limit`, default 20, maximum 50). Titles are untrusted text. |
| `read_chat` | Messages of one chat from memory, asking your phone when it holds too few. Takes `chat` (a chat id or a phone number such as `+33612345678`), `before` (the `next_before` of the previous page), `limit` (default 20, maximum 50) and `response_format` (`concise` or `detailed`). |
| `list_contacts` | Contacts of your address book that WhatsApp synced to the linked device, optionally filtered by `query` (`limit`, default 50, maximum 200). |
| `list_groups` | Groups you joined, with member counts (`limit`, default 50, maximum 200). |
| `list_group_members` | Members of one joined group you name by id: id, name, phone number when known, admin flag. Fetched from WhatsApp when asked, then stored on disk for that group. Names are untrusted text. |
| `connection_status` | Whether the link works: `linked`, `connecting`, `needs_pairing` or `temporarily_banned`, plus `writes_enabled`. |
| `send_messages` | Sends text messages at once, no preview and no undo. Takes `items`, 1 to 10, each `{to, text, ref}` plus optional `reply_to` and `mentions`. |
| `schedule_messages` | Sends text messages later. Takes `items`, 1 to 10, each `{to, text, send_at, ref}`, with `send_at` in RFC 3339 and a UTC offset, between 1 minute and 30 days ahead; up to 50 waiting per account. The text is stored encrypted on disk until it is sent, cancelled or dropped. Sent at most once: a message more than 30 minutes late (server down, phone unreachable) is dropped, never sent late. Sending follows the same spacing, quotas and recipient rules as `send_messages`. |
| `list_scheduled_messages` | Messages waiting to be sent (id, recipient, time, 500-character preview) and what happened to the last ones (sent, failed, unconfirmed, expired, refused, interrupted). Outcomes hold no text and are forgotten on restart or after 1 day. |
| `cancel_scheduled_messages` | Cancels waiting messages by id. Takes `items`, 1 to 50, each `{id}`. The assistant must ask you first. |
| `revoke_messages` | Deletes your own messages for everyone. Takes `items`, 1 to 10, each `{chat, message_id}`. The assistant must ask you first. |
| `edit_messages` | Replaces the text of your own text messages. Takes `items`, 1 to 10, each `{chat, message_id, text}`. The assistant must ask you first. |
| `unlink` | Logs the device out of WhatsApp and deletes your data on the server. The assistant must ask you first. |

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
- **A restart empties the memory.** Right after the server reconnects, the first page of a chat can lack the newest messages: the result then says `may_be_stale`. An open subscription (below) keeps your session connected, so it is not idle.
- **Subscriptions need a MCP client that supports them.** An assistant can wait for new messages in one chat, or in every chat, instead of polling: it subscribes to the resource and reads the chat when notified. Only clients speaking MCP 2026-07-28 or later can; the notification holds no message text.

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
