# WhatsApp

Read your recent WhatsApp chats from Claude. This plugin connects Claude to the hosted whatsapp-mcp server, which links your account as a linked device, like WhatsApp Web, through the unofficial whatsmeow client. Sending is not available yet on the hosted service: it reads your chats and sends nothing. It is unofficial: WhatsApp can restrict or ban accounts that use it.

Message content stays in memory only: a chat's messages are dropped 6 hours after the last message was received, sent or fetched in that chat. It is never written to disk or to logs. The server's `MESSAGE_RETENTION` setting can only shorten that window. Per chat, the chat id plus the id, direction and time of the last message are stored on disk until unlink, session death or 180 days of inactivity, and so are the name and member count of each joined group. whatsmeow also stores contact data and the message ids it needs for decryption.

The server never marks messages as read and never sends an online or typing signal. Do not assume your contacts can never notice the linked device.

Privacy policy: https://whatsapp-mcp.samber.dev/privacy
