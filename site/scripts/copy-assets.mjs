// Copies the static assets that `@astrojs/cloudflare` writes under `.cloudflare/output`
// into `dist/`, where the gates (`check-dist.mjs`) and CI read the built site.
// Run after `astro build`; `dist/` is replaced, never merged, so no stale file survives.
import { cp, rm, stat } from 'node:fs/promises';
import { fileURLToPath } from 'node:url';

const SOURCE = fileURLToPath(new URL('../.cloudflare/output/v1/workers/default/assets/', import.meta.url));
const TARGET = fileURLToPath(new URL('../dist/', import.meta.url));

try {
  await stat(SOURCE);
} catch (err) {
  // The logged value is an error object about a missing build directory, never a secret.
  // bearer:disable javascript_lang_logger_leak
  console.error(`copy-assets: ${SOURCE} is missing; did \`astro build\` succeed?`, err);
  process.exit(1);
}

await rm(TARGET, { recursive: true, force: true });
await cp(SOURCE, TARGET, { recursive: true });
console.log('copy-assets: dist/ refreshed from the Cloudflare output');
