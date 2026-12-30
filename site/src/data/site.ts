/** Public origin of the website; canonical URLs and the sitemap derive from it. */
export const SITE_URL = 'https://whatsapp-mcp.samber.dev';

/** Product name, shown in titles, structured data and llms.txt. */
export const SITE_NAME = 'WhatsApp MCP';

/** One-sentence description of the service, reused by structured data and llms.txt. */
export const SITE_SUMMARY =
  'A remote MCP server that lets Claude and ChatGPT read your recent WhatsApp chats through a linked device. Sending messages is not available yet on the hosted service. Unofficial: WhatsApp can restrict or ban accounts that use it.';

/** Connector URL users paste into Claude or ChatGPT: the MCP server's endpoint. */
export const MCP_URL = 'https://mcp.whatsapp-mcp.samber.dev/mcp';

/** Source repository of the open-source server. */
export const REPO_URL = 'https://github.com/samber/whatsapp-mcp';

/** Person who operates the hosted instance, named in the policy and the terms. */
export const OPERATOR_NAME = 'Samuel Berthe';

/** The operator's LinkedIn profile, linked from the operator's name in the footer. */
export const OPERATOR_LINKEDIN = 'https://www.linkedin.com/in/samuelberthe';

/** The operator's GitHub profile, the owner of the repository above. */
export const OPERATOR_GITHUB = 'https://github.com/samber';

/** Ko-fi page where visitors can chip in for hosting costs; linked from the header and the footer. */
export const DONATE_URL = 'https://ko-fi.com/samuelberthe';

/** Documentation in the repository, linked from llms.txt and structured data. */
export const SELF_HOSTING_URL = `${REPO_URL}/blob/main/docs/self-hosting.md`;
export const SECURITY_URL = `${REPO_URL}/blob/main/docs/security.md`;

/** Days of inactivity after which the server purges an account. Matches `inactivityWindow` in internal/jobs. */
export const INACTIVITY_DAYS = 180;

/** Days after which the optional email waitlist entries are purged. Matches `waitlistRetention` in internal/jobs. */
export const WAITLIST_DAYS = 365;

/** Hours a chat's messages stay in memory after its last message. Matches `MaxRetention` in internal/msgbuf, the default of MESSAGE_RETENTION. */
export const RETENTION_HOURS = 6;

/**
 * Per-user limits of the hosted instance, shown on /terms and in llms-full.txt. They must equal
 * RATE_LIMIT_READS and RATE_LIMIT_WRITES on the deployed server; these are the server defaults.
 */
export const READS_PER_MINUTE = 120;
export const WRITES_PER_MINUTE = 30;

/** Sending limits, fixed in internal/tools/send.go (`maxSendItems`, `sendSpacing`, `sendsPerHour`, `sendsPerDay`). */
export const MAX_SEND_ITEMS = 10;
export const SEND_SPACING_SECONDS = 2;
export const SENDS_PER_HOUR = 60;
export const SENDS_PER_DAY = 200;

/** Public contact address for privacy and terms questions. */
export const OPERATOR_EMAIL = 'hello@samuel-berthe.fr';

/** Branding rule: "WhatsApp" is used descriptively only. This sentence appears on the home page, the footer and the legal pages. */
export const NOT_AFFILIATED =
  'WhatsApp MCP is an independent open source project, not affiliated with or endorsed by WhatsApp or Meta.';

export type ToolGroup = 'chats' | 'directory' | 'send' | 'account';

export type Tool = {
  /** MCP tool name, exactly as registered in internal/tools; scripts/check-dist.mjs compares them. */
  name: string;
  /** What it does, in the user's words. */
  summary: string;
  group: ToolGroup;
};

export const TOOLS: readonly Tool[] = [
  { name: 'list_chats', summary: 'List your recent chats, newest first, with the time of the last message and the unread count.', group: 'chats' },
  { name: 'read_chat', summary: 'Read the messages of one chat, and page back to older ones. Reading does not mark anything as read.', group: 'chats' },
  { name: 'list_contacts', summary: 'Find a contact by name or phone number in the address book WhatsApp synced to the linked device.', group: 'directory' },
  { name: 'list_groups', summary: 'List the groups you joined, with their member counts.', group: 'directory' },
  { name: 'list_group_members', summary: 'List the members of one group: name, phone number when known, admin or not. Read from WhatsApp when asked, then stored for that group.', group: 'directory' },
  { name: 'send_messages', summary: 'Send text messages, up to 10 per call, to your chats, contacts and groups, optionally as a reply or with @mentions in a group. No preview, no undo. Not available yet on the hosted service.', group: 'send' },
  { name: 'schedule_messages', summary: 'Send text messages later, up to 10 per call, at a time you choose between 1 minute and 30 days ahead. The text waits on the server, encrypted, until it is sent. Sent at most once, never more than 30 minutes late. Not available yet on the hosted service.', group: 'send' },
  { name: 'list_scheduled_messages', summary: 'List the messages waiting to be sent, and what happened to the last ones: sent, failed, dropped for being late. Not available yet on the hosted service.', group: 'send' },
  { name: 'cancel_scheduled_messages', summary: 'Cancel messages waiting to be sent. The text is deleted from the server. Not available yet on the hosted service.', group: 'send' },
  { name: 'revoke_messages', summary: 'Delete your own messages for everyone, up to 10 per call. Recipients see "This message was deleted". Not available yet on the hosted service.', group: 'send' },
  { name: 'edit_messages', summary: 'Replace the text of your own messages up to 18 minutes after sending. Recipients see an "Edited" label. Not available yet on the hosted service.', group: 'send' },
  { name: 'connection_status', summary: 'Check that the link to your WhatsApp works, and whether sending is enabled for your account.', group: 'account' },
  { name: 'unlink', summary: 'Log the device out of WhatsApp and delete your data on the server.', group: 'account' },
];

export const TOOL_GROUPS: readonly { group: ToolGroup; title: string; description: string }[] = [
  {
    group: 'chats',
    title: 'Chats and messages',
    description: 'See which chats are active, then read recent messages of one chat. Text only: media is never downloaded.',
  },
  {
    group: 'directory',
    title: 'Contacts and groups',
    description: 'Find the person or the group behind a name, to read or to write to.',
  },
  {
    group: 'send',
    title: 'Send',
    description: 'Send, schedule, delete or edit text messages one recipient at a time, paced and capped. Writing is not available yet on the hosted service, which runs read-only.',
  },
  {
    group: 'account',
    title: 'Your link',
    description: 'Check the connection, or unlink and delete your data at any time.',
  },
];

/**
 * What the server keeps, in plain words for non-technical visitors. Same facts as README
 * the privacy policy, which give the technical detail.
 */
export const STORED: readonly string[] = [
  'Your WhatsApp account id and your device id',
  'Your WhatsApp session: some secrets encrypted, device keys, contacts and phone numbers in clear',
  'Per chat: its id, plus the id, direction and time of its last message',
  'Per joined group: its name and member count',
  'Per group whose members were listed: the id, name, phone number and admin flag of each member.',
  'Only if you schedule a message: its text, encrypted, until it is sent, cancelled or dropped',
  'Which assistant apps connected, such as Claude or ChatGPT',
];

/** What the server never writes to disk or to logs (scheduled message text is the one listed exception, in STORED). Mirrors the privacy policy and docs/self-hosting.md "What the server stores". */
export const NEVER_STORED: readonly string[] = [
  'Message text and sender names: in memory only, dropped 6 hours after the last message of a chat, apart from scheduled messages',
  'Media: it is never downloaded',
  'The tool inputs and outputs exchanged with your assistant',
];

export type FaqEntry = {
  question: string;
  /** Plain text: the same string feeds the page, the FAQPage structured data and llms.txt. */
  answer: string;
};

/** Questions people ask before connecting. Every answer restates a fact from the README, the privacy policy or the code. */
export const FAQ: readonly FaqEntry[] = [
  {
    question: 'Can Claude read my WhatsApp?',
    answer:
      'Yes. Add the connector URL to Claude as a custom connector, read the warning, then link your WhatsApp by scanning a QR code or entering a linking code, the way you link WhatsApp Web. Claude can then list your chats, find contacts and groups and read recent messages. The hosted service sends nothing: sending is not available yet.',
  },
  {
    question: 'Does it work with ChatGPT?',
    answer:
      'Yes. Turn on developer mode in ChatGPT, create an app with the same connector URL and link your WhatsApp. It works the same way as in Claude.',
  },
  {
    question: 'Can I lose my WhatsApp account by using it?',
    answer:
      'It is a risk. The server connects as a linked device through an unofficial client, and WhatsApp\u2019s terms do not allow unofficial clients: WhatsApp can restrict or ban an account that uses one, temporarily or for good. The server never sends read receipts, online or typing signals, and it caps and spaces what it sends, but no measure removes the risk. Do not link an account you cannot afford to lose.',
  },
  {
    question: 'Does it store my messages?',
    answer: `Message content stays in memory only: a chat's messages are dropped ${RETENTION_HOURS} hours after the last message was received, sent or fetched in that chat. It is never written to disk or to logs. One exception: the text of a message you schedule is stored encrypted on disk until it is sent, cancelled or dropped, then deleted. A chat that keeps receiving messages keeps its recent messages in memory while it stays active; the per-user count and size caps bound it. On disk, the server keeps per chat the chat id plus the id, direction and time of the last message, until unlink, session death or ${INACTIVITY_DAYS} days of inactivity, and so are the name and member count of each joined group and, for groups whose members were listed, each member\u2019s id, name, phone number and admin flag. WhatsApp\u2019s client library stores contact data and the message ids it needs for decryption.`,
  },
  {
    question: 'Can it see who is in my groups?',
    answer:
      `Group member lists are read from WhatsApp when asked; for each group whose members were listed, each member's id, name, phone number and admin flag are stored on disk until unlink, session death or 180 days of inactivity; the WhatsApp client library also stores the id-to-number mappings of members with its other contact data.`,
  },
  {
    question: 'Can it send messages for me?',
    answer: `Not yet on the hosted service: it runs read-only, so sending is not available yet. The page after pairing offers an optional email waitlist, used for one contact when sending opens. The software itself has send and schedule tools, which anyone running their own copy can enable. Scheduling stores the text of the message on the server, encrypted, until it is sent at the time you chose, at most once and never more than 30 minutes late, or cancelled. The send tool sends text only, at most ${MAX_SEND_ITEMS} messages per call, ${SEND_SPACING_SECONDS} seconds apart, to your own chats, contacts and groups, with no preview and no undo, and each account may send ${SENDS_PER_HOUR} messages per hour and ${SENDS_PER_DAY} per day.`,
  },
  {
    question: 'Do my contacts see that it reads their messages?',
    answer:
      'This server never marks a message as read and never sends an online or typing signal, so reading does not change what your contacts see in the chat. The device also appears in your phone\u2019s Linked devices list as WhatsApp MCP (QR code) or Chrome (Linux) (phone linking code). Do not assume that your contacts can never notice the linked device.',
  },
  {
    question: 'Is it free?',
    answer:
      'Yes. The hosted service is free, with no promise of availability, and the server is open source under the MIT license. You can also run your own copy.',
  },
  {
    question: 'How do I disconnect and erase my data?',
    answer: `Ask your assistant to unlink. Unlink logs the device out and deletes your data at once. The data is also deleted when the last assistant connected to your account disconnects, and when the WhatsApp session ends, and removing the device under Linked devices in WhatsApp on your phone ends it at the next connection. Accounts unused for ${INACTIVITY_DAYS} days are purged. To have everything deleted at once, e-mail the operator at ${OPERATOR_EMAIL}.`,
  },
  {
    question: 'Is it affiliated with WhatsApp?',
    answer:
      'No. WhatsApp MCP is an independent open source project, not affiliated with or endorsed by WhatsApp or Meta. The name WhatsApp is used only to say which service it connects to.',
  },
];

/** Date (YYYY-MM-DD) of the last change to the privacy policy or the terms. Update it with every edit of either page. */
export const LEGAL_UPDATED = '2026-12-17';
