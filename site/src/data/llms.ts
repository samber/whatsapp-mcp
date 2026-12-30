import {
  FAQ,
  INACTIVITY_DAYS,
  MAX_SEND_ITEMS,
  MCP_URL,
  NEVER_STORED,
  NOT_AFFILIATED,
  OPERATOR_NAME,
  READS_PER_MINUTE,
  RETENTION_HOURS,
  REPO_URL,
  SECURITY_URL,
  SELF_HOSTING_URL,
  SEND_SPACING_SECONDS,
  SITE_NAME,
  SITE_SUMMARY,
  SITE_URL,
  STORED,
  TOOLS,
  TOOL_GROUPS,
  SENDS_PER_DAY,
  SENDS_PER_HOUR,
  WRITES_PER_MINUTE,
} from './site.ts';

/**
 * Text of /llms.txt (summary) and /llms-full.txt (every fact of the public pages in one file), built from the
 * constants the pages use, so neither can drift from the site or from the tool list the gate compares with
 * internal/tools.
 */

const intro = (): string[] => [
  `# ${SITE_NAME}`,
  '',
  `> ${SITE_SUMMARY} Message content stays in memory only, never on disk or in logs, apart from the text of scheduled messages, stored encrypted until sent or cancelled. Open source, written in Go. ${NOT_AFFILIATED}`,
  '',
  `${SITE_NAME} is a hosted remote MCP server for WhatsApp: paste one URL into Claude or ChatGPT, with no stdio, npx or local install. It connects as a linked device, like WhatsApp Web, through the unofficial whatsmeow client. It is free, MIT licensed, and operated by ${OPERATOR_NAME}.`,
  '',
];

/** Short, quotable facts: what it is, who it is for, price, privacy, limits. */
const keyFacts = (): string[] => [
  '## Key facts',
  '',
  `- What: a hosted remote MCP server for WhatsApp, with ${TOOLS.length} tools to read your chats. The hosted service runs read-only: sending is not available yet, though the software has send and schedule tools that a self-hosted copy can enable.`,
  '- For: WhatsApp users who use Claude or ChatGPT. Nothing to install: paste one connector URL.',
  "- Risk: the client is unofficial. WhatsApp's terms do not allow unofficial clients, and WhatsApp can restrict or ban an account that uses one.",
  '- Price: free, with no promise of availability. The server is open source under the MIT license, and you can run your own copy.',
  `- Privacy: message content stays in memory only: a chat's messages are dropped ${RETENTION_HOURS} hours after the last message was received, sent or fetched in that chat, and never written to disk or to logs. One exception: the text of a message you schedule is stored encrypted on disk until it is sent, cancelled or dropped, then deleted. Per chat, the chat id plus the id, direction and time of the last message are stored on disk until unlink, session death or ${INACTIVITY_DAYS} days of inactivity, and so are the name and member count of each joined group and, per group whose members were listed, each member's id, name, phone number and admin flag.`,
  `- Limits: ${READS_PER_MINUTE} reading calls and ${WRITES_PER_MINUTE} writing calls per user per minute. Sending: ${MAX_SEND_ITEMS} messages per call, ${SEND_SPACING_SECONDS} seconds apart, ${SENDS_PER_HOUR} per hour and ${SENDS_PER_DAY} per day per account.`,
  `- Operator: ${OPERATOR_NAME}. ${NOT_AFFILIATED}`,
  '',
];

const connectSection = (): string[] => [
  '## How to connect',
  '',
  `Connector URL to add in an assistant: ${MCP_URL}`,
  '',
  '1. Claude: Settings, Connectors, Add custom connector. ChatGPT: turn on developer mode, then Create app.',
  '2. Paste the connector URL.',
  '3. Read the warning about unofficial clients, then link your WhatsApp with a QR code or a phone linking code. Unlink at any time with the unlink tool, or remove the device under Linked devices in WhatsApp.',
  '',
];

/** Tools by group; the full text also says what each group is for. */
const toolSection = (withGroupDescriptions: boolean): string[] => [
  '## Tools',
  '',
  ...TOOL_GROUPS.flatMap(({ group, title, description }) => [
    `### ${title}`,
    '',
    ...(withGroupDescriptions ? [description, ''] : []),
    ...TOOLS.filter((tool) => tool.group === group).map((tool) => `- \`${tool.name}\`: ${tool.summary}`),
    '',
  ]),
];

const storedSection = (): string[] => [
  '## What the server stores',
  '',
  ...STORED.map((item) => `- ${item}`),
  '',
  '## What the server never stores',
  '',
  ...NEVER_STORED.map((item) => `- ${item}`),
  '',
];

const faqSection = (): string[] => ['## FAQ', '', ...FAQ.flatMap(({ question, answer }) => [`### ${question}`, '', answer, ''])];

const pagesSection = (): string[] => [
  '## Pages',
  '',
  `- [Home](${SITE_URL}/): what the service does and how to connect it.`,
  `- [Privacy policy](${SITE_URL}/privacy): what is stored, what is never written to disk, and how to erase it.`,
  `- [Terms of service](${SITE_URL}/terms): the conditions for using the hosted service.`,
  `- [Full text for AI assistants](${SITE_URL}/llms-full.txt): every fact above plus the FAQ and what each group of tools is for.`,
  '',
];

const sourceSection = (): string[] => [
  '## Source',
  '',
  `- [Source code and documentation](${REPO_URL}): the Go server and the list of tools.`,
  `- [Self-hosting guide](${SELF_HOSTING_URL}): run your own copy.`,
  `- [Security notes](${SECURITY_URL}): how OAuth, pairing and the session secrets are handled.`,
  '',
];

export const llmsText = (): string =>
  [...intro(), ...keyFacts(), ...connectSection(), ...toolSection(false), ...storedSection(), ...pagesSection(), ...sourceSection()].join('\n');

export const llmsFullText = (): string =>
  [
    ...intro(),
    ...keyFacts(),
    ...connectSection(),
    ...toolSection(true),
    ...storedSection(),
    ...faqSection(),
    ...pagesSection(),
    ...sourceSection(),
  ].join('\n');
