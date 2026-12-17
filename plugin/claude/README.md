# WhatsApp

Read your recent WhatsApp chats and the members of your groups from Claude. This plugin connects Claude to the hosted whatsapp-mcp server, which links your account as a linked device, like WhatsApp Web, through the unofficial whatsmeow client. Sending, editing and deleting messages are not available yet on the hosted service: it reads your chats and sends nothing. It is unofficial: WhatsApp can restrict or ban accounts that use it.

Message content stays in memory only: a chat's messages are dropped 6 hours after the last message was received, sent or fetched in that chat. It is never written to disk or to logs. The server's `MESSAGE_RETENTION` setting can only shorten that window. Per chat, the chat id plus the id, direction and time of the last message are stored on disk until unlink, session death or 180 days of inactivity, and so are the name and member count of each joined group. It is deleted at once, with the device logged out, when the last assistant connected to the account disconnects: it revokes its access, a refresh token is reused, or its access expires. Group member lists are read from WhatsApp when asked; for each group whose members were listed, each member's id, name, phone number and admin flag are stored on disk until unlink, session death or 180 days of inactivity; the WhatsApp client library also stores the id-to-number mappings of members with its other contact data. whatsmeow also stores contact data and the message ids it needs for decryption.

The server never marks messages as read and never sends an online or typing signal. Do not assume your contacts can never notice the linked device.

Privacy policy: https://whatsapp-mcp.samber.dev/privacy
