# Directory submissions

The hosted instance is listed in Anthropic's directory under the name **WhatsApp MCP**. Its MCP endpoint is `https://mcp.whatsapp-mcp.samber.dev/mcp`.

- Connector: submitted at [claude.ai/directory/manage](https://claude.ai/directory/manage) as an **MCP connector**.
- Plugin bundle: submitted in the same portal from the `plugin/claude/` folder of this repository.

Both submissions happen in the portal. This repository holds what the portal asks for.

## Hosts

| Host                          | Serves                                                                                              |
| ----------------------------- | --------------------------------------------------------------------------------------------------- |
| `mcp.whatsapp-mcp.samber.dev` | `--base-url`: MCP endpoint, OAuth server, WhatsApp pairing pages. `GET /` redirects to the website. |
| `whatsapp-mcp.samber.dev`     | `--site-url`: website, privacy policy, terms.                                                       |

The authorization server metadata is at `https://mcp.whatsapp-mcp.samber.dev/.well-known/oauth-authorization-server`. The only scope is `whatsapp`.

## What the repository already provides

| Requirement                                                                | Where                                                                               |
| -------------------------------------------------------------------------- | ----------------------------------------------------------------------------------- |
| Remote HTTPS Streamable HTTP endpoint                                      | `POST /mcp`                                                                         |
| OAuth 2.1 with PKCE, DCR and CIMD; client auth `none` or `private_key_jwt` | `internal/mcpauth` (see its README), WhatsApp pairing in `internal/waauth`          |
| `title` on every tool                                                      | `internal/tools/registry.go`                                                        |
| `readOnlyHint`, `destructiveHint`, `openWorldHint`                         | `internal/tools/registry.go`, pinned by `TestToolAnnotations`                       |
| Privacy policy, terms, support contact                                     | `site/src/pages/privacy.astro`, `terms.astro`, `OPERATOR_EMAIL`                     |
| Claude plugin bundle                                                       | `plugin/claude/`, pinned by `TestClaudePluginPackage`, `TestClaudePluginDisclosure` |

The hosted instance runs with `READ_ONLY=true`: `send_messages`, `revoke_messages` and `edit_messages` are not registered, so it reads chats and sends nothing. Sending is not available yet; the pairing page offers an optional email waitlist. Each tool's `Access` in `internal/tools/registry.go` sets its hints.

## Blockers before the review can pass

1. **Reviewer account (decided: ask Anthropic's review team first).** The portal asks for a test account with no MFA prompt, SMS code or private network. This server signs in by WhatsApp pairing, which needs a phone: a QR code scanned in **Linked devices**, or a linking code typed on the phone. A reviewer cannot do that alone. Ask the review team which of these options they accept before submitting; the last row is the chosen first step:

   | Option                                                                                    | Cost                                                                                                                                |
   | ----------------------------------------------------------------------------------------- | ----------------------------------------------------------------------------------------------------------------------------------- |
   | A spare WhatsApp account on a phone the owner keeps online, paired live with the reviewer | No code. Needs a spare number and SIM, the owner available on a call at review time, and a risk of a ban on that account.           |
   | A review-only sign-in path that serves a pre-paired demo account to the reviewer          | New code and a new authentication path to secure, test and keep. A bug there is a bypass. Needs the same spare account kept paired. |
   | A demo video plus a written explanation of why pairing needs the phone                    | No code, no live availability. The reviewer cannot run the tools, so the portal may refuse it.                                      |
   | Ask Anthropic's review team which path they accept, before submitting                     | No code, adds a delay. Settles which of the other three, if any, is needed.                                                         |

   Enter any credentials only in the portal, never in this repository.

2. **Public repository.** `samber/whatsapp-mcp` must be public before the listing goes live: the bundle is read from it.
3. **Hosting.** Deploy only once the server answers on the `mcp.` host, so the connector URL works.

## Name and trademark

The listing is named `WhatsApp MCP` and says the project is independent. The name contains the WhatsApp brand: expect a policy hold while a reviewer reads it. If asked, rename `name` and `displayName` in `plugin/claude/.claude-plugin/plugin.json`, raise `version`, and rename the connector in the portal. Never use the WhatsApp logo.

## Claude connector

Portal steps and the answers this project gives:

| Step       | Answer                                                                                                                                                         |
| ---------- | -------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| Connection | `https://mcp.whatsapp-mcp.samber.dev/mcp`, one URL for every user.                                                                                             |
| Tools      | Synced from the server. Every tool carries a title and hints.                                                                                                  |
| Listing    | Text below. Documentation URL: `https://whatsapp-mcp.samber.dev`. Privacy: `/privacy`.                                                                         |
| Use cases  | Reads chats, contacts and groups. The hosted service sends nothing yet. Users need a WhatsApp account and the phone that holds it.                             |
| Company    | Samuel Berthe, `https://github.com/samber`, contact `hello@samuel-berthe.fr`.                                                                                  |
| Auth       | Required. OAuth 2.0, server speaks CIMD and DCR (client auth `none` or `private_key_jwt`), so no client id is entered in the portal. Users then link WhatsApp. |
| Data       | Message content in memory only, except scheduled message text (encrypted on disk until sent, cancelled or dropped); see the data handling statement below. Not intended for people under 18.                                                       |
| Test       | Run the tools in MCP Inspector and as a custom connector in Claude, then tick the box.                                                                         |

Listing text (limits: name 100, one-liner 200, description 2,000 characters):

- Name: `WhatsApp MCP`
- One-liner: `Read your recent WhatsApp chats from Claude. Unofficial linked device, like WhatsApp Web: WhatsApp can ban accounts. Sending is not available yet.`
- Description: `Ask Claude which of your chats have unread messages, what you missed in a group, or what a contact said about Friday's dinner. This connector links your WhatsApp account as a linked device, like WhatsApp Web, through the unofficial whatsmeow client. You link it once with a QR code or a phone linking code, and you can unlink at any time. It is unofficial: WhatsApp can restrict or ban accounts that use it, so do not link an account you cannot afford to lose. The hosted service currently runs read-only: it reads your chats and sends nothing, and sending is not available yet. Message content stays in memory only: a chat's messages are dropped 6 hours after the last message was received, sent or fetched in that chat. It is never written to disk or to logs. The one exception is the text of a message you schedule: it is stored encrypted on disk until it is sent, cancelled or dropped, then deleted. Per chat, the chat id plus the id, direction and time of the last message are stored on disk until unlink, session death or 180 days of inactivity, and the WhatsApp client library also stores contact data and the message ids it needs for decryption. The server never marks messages as read and never sends an online or typing signal. Text only: media is never downloaded. Independent open source project, not affiliated with or endorsed by WhatsApp or Meta.`

Claude's OAuth callback is `https://claude.ai/api/mcp/auth_callback`. The server accepts any `https` redirect URI from a registered or CIMD client, so nothing to allow-list.

### Test cases

Five that should work (the hosted instance is read-only):

| Prompt                                                 | Tools                                      | Expected behavior                                                      |
| ------------------------------------------------------ | ------------------------------------------ | ---------------------------------------------------------------------- |
| Which of my chats have unread messages?                | `list_chats`                               | Lists recent chats with their unread counts.                           |
| Summarize what I missed in my family group chat today. | `list_chats`, `read_chat`                  | Finds the chat, then reads its recent messages and summarizes them.    |
| What did Alex say about Friday's dinner?               | `list_contacts`, `list_chats`, `read_chat` | Finds the contact and the chat, reads recent messages, answers.        |
| Which groups am I in?                                  | `list_groups`                              | Lists the groups with their member counts.                             |
| Is my WhatsApp link working?                           | `connection_status`                        | Returns the link state and whether sending is enabled for the account. |

Three that should not trigger the connector:

| Prompt                                                   | Why                                                                       |
| -------------------------------------------------------- | ------------------------------------------------------------------------- |
| Tell Sam I will be ten minutes late.                     | Refused while the instance is read-only: sending is not available yet.    |
| Search all my chats from last year for the word invoice. | No search and no old history: the server keeps no message store.          |
| Open the photo my sister sent and describe it.           | Media is never downloaded: a media message shows as its kind and caption. |

## Claude plugin bundle

The directory lists the connector above and, separately, a plugin bundle that points at the same server. Submit the connector first, then the bundle from the same organization so the portal can pair them.

The bundle is the folder `plugin/claude/`: `.claude-plugin/plugin.json`, `.mcp.json` (remote `http` server with an `oauth` block: `authServerMetadataUrl` names `/.well-known/oauth-authorization-server` on the `--base-url` host and `scopes` is `whatsapp`; Claude finds the client itself through CIMD or DCR, so no client id is set), and a `README.md` (the directory blocks a README under 40 words and shows it as the listing description). No `LICENSE` or icon file: the license is `"license": "MIT"` in `plugin.json`, which the directory accepts in place of a `LICENSE` file, and `icon` points to the website's 512 px icon by URL. It holds no skill, command, hook or local code.

Portal steps (Submit new > Plugin bundle):

1. Source: repository `samber/whatsapp-mcp`, plugin path `plugin/claude`, branch `main`.
2. Run `claude plugin validate ./plugin/claude`, then **Validate** in the portal. Expect a policy hold on the name, which contains the WhatsApp brand (see Name and trademark).
3. Data handling: the server links the user's account as a linked device through the unofficial whatsmeow client, and WhatsApp can ban accounts that use it; message content stays in memory only and is dropped 6 hours after the last message was received, sent or fetched in a chat (`MESSAGE_RETENTION` can only shorten it), except the text of a scheduled message, which is stored encrypted on disk until it is sent, cancelled or dropped, then deleted; per chat, the chat id plus the id, direction and time of the last message stay on disk until unlink, session death or 180 days of inactivity, and so do the name and member count of each joined group; whatsmeow also stores contact data and message ids it needs for decryption; group member lists are read from WhatsApp when asked, and for each group whose members were listed, each member's id, name, phone number and admin flag are stored on disk until unlink, session death or 180 days of inactivity, and the WhatsApp client library also stores the id-to-number mappings of members with its other contact data; data goes only to WhatsApp; not intended for people under 18.
4. Choose **GitHub push webhook** so each merge to `main` that touches `plugin/claude/` becomes a new version. Raise `version` in `plugin.json` with every change to the folder.

`TestClaudePluginPackage` pins the manifest fields, the https `http` server on the hosted instance, the scope, the README length and the manifest license. `TestClaudePluginDisclosure` pins the disclosure phrases and forbids "24 hours" and "at most 6 hours".
