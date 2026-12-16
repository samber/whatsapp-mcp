import { defineConfig } from 'cf/config';

// Worker deployed by `wrangler deploy` in Cloudflare Workers Builds.
// The site is fully prerendered: no bindings are declared.
export default defineConfig({
  worker: {
    name: 'whatsapp-mcp',
    // Pins Workers runtime behaviour to the date this config was written.
    compatibilityDate: '2026-12-16',
  },
});
