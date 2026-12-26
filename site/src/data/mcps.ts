/** One website of the MCP server family: display name and public origin. */
export interface McpSite {
  readonly name: string;
  readonly url: string;
}

/**
 * Every MCP server website of the family, in the order the footer shows them.
 * ADD A NEW MCP SERVER HERE, in every other site's copy of this file (same list in each repo), and in
 * its own: each site links to all the others from its footer. `otherMcpSites` drops the current one.
 */
export const MCP_SITES: readonly McpSite[] = [
  { name: 'Clever Cloud MCP', url: 'https://clevercloud-mcp.samber.dev' },
  { name: 'Google Contacts MCP', url: 'https://google-contacts-mcp.samber.dev' },
  { name: 'Google Meet MCP', url: 'https://google-meet-mcp.samber.dev' },
  { name: 'Google Search Console MCP', url: 'https://google-search-console-mcp.samber.dev' },
  { name: 'Tesla Companion MCP', url: 'https://tesla-mcp.samber.dev' },
  { name: 'Trakt MCP', url: 'https://trakt-mcp.samber.dev' },
  { name: 'WhatsApp MCP', url: 'https://whatsapp-mcp.samber.dev' },
];

/** The family's other sites: every entry whose origin differs from this site's own. */
export function otherMcpSites(current: string): McpSite[] {
  const own = new URL(current).origin;
  return MCP_SITES.filter((site) => new URL(site.url).origin !== own);
}
