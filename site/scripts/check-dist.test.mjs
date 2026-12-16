// Proves the dist gate can fail. Each test copies the built dist/ to a temporary
// directory, breaks it one way, runs scripts/check-dist.mjs on the copy, and
// expects exit code 1. Run `npm run build` first: the tests need dist/.
import assert from 'node:assert/strict';
import { spawnSync } from 'node:child_process';
import { cpSync, existsSync, mkdtempSync, readFileSync, readdirSync, rmSync, writeFileSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { test } from 'node:test';
import { fileURLToPath } from 'node:url';

const SCRIPT = fileURLToPath(new URL('./check-dist.mjs', import.meta.url));
const DIST = fileURLToPath(new URL('../dist/', import.meta.url));
const GO_TOOLS_DIR = fileURLToPath(new URL('../../internal/tools/', import.meta.url));
const { SITE_URL, TOOLS } = await import('../src/data/site.ts');

assert.ok(existsSync(DIST), 'dist/ is missing: run `npm run build` before these tests');

/**
 * Runs the gate on a copy of dist/. `mutate` rewrites index.html; `pages` maps another built file to a function
 * receiving its text and returning the new text; null deletes the file.
 */
function runGate({ mutate, pages = {}, goToolsDir = GO_TOOLS_DIR, env = {} } = {}) {
  const copy = mkdtempSync(join(tmpdir(), 'dist-gate-'));
  try {
    cpSync(DIST, copy, { recursive: true });
    if (mutate) {
      const file = join(copy, 'index.html');
      writeFileSync(file, mutate(readFileSync(file, 'utf8')));
    }
    for (const [name, build] of Object.entries(pages)) {
      const target = join(copy, name);
      if (build === null) rmSync(target, { force: true });
      else writeFileSync(target, build(readFileSync(target, 'utf8')));
    }
    return spawnSync(process.execPath, [SCRIPT], {
      env: { ...process.env, DIST_DIR: copy, GO_TOOLS_DIR: goToolsDir, ...env },
      encoding: 'utf8',
    });
  } finally {
    rmSync(copy, { recursive: true, force: true });
  }
}

const inject = (markup) => (html) => html.replace('</head>', `${markup}</head>`);

test('the gate passes on an untouched build (positive control)', () => {
  const result = runGate();
  assert.equal(result.status, 0, result.stderr);
});

test('the gate rejects a protocol-relative stylesheet from another host', () => {
  const result = runGate({ mutate: inject('<link rel="stylesheet" href="//fonts.googleapis.com/css2?family=X">') });
  assert.equal(result.status, 1);
  assert.match(result.stderr, /disallowed host/);
});

test('the gate rejects an image whose srcset points to another host', () => {
  const result = runGate({ mutate: inject('<img srcset="https://tracker.example/a.png 1x, /b.png 2x" alt="">') });
  assert.equal(result.status, 1);
  assert.match(result.stderr, /disallowed host/);
});

test('the gate rejects a CSS @import from another host', () => {
  const result = runGate({ mutate: inject('<style>@import url(//cdn.example/x.css);</style>') });
  assert.equal(result.status, 1);
  assert.match(result.stderr, /disallowed host/);
});

test('the gate fails when the Go tools directory is missing instead of skipping the tool check', () => {
  const result = runGate({ goToolsDir: join(tmpdir(), 'no-such-dir-for-gate-test') });
  assert.equal(result.status, 1);
  assert.match(result.stderr, /internal\/tools/);
});

// Search result snippets. Each test breaks one rule in a copy of dist/ and expects the gate to name it.
const titleOf = (file) => readFileSync(`${DIST}${file}`, 'utf8').match(/<title>([^<]*)<\/title>/)[1];
const descriptionTagOf = (file) => readFileSync(`${DIST}${file}`, 'utf8').match(/<meta name="description" content="[^"]*"/)[0];

const SEO_CASES = [
  ['a duplicate title', { 'terms.html': (html) => html.replace(/<title>[^<]*<\/title>/, `<title>${titleOf('privacy.html')}</title>`) }, /terms\.html: title .* duplicates privacy\.html/],
  ['a title over 60 characters', { 'terms.html': (html) => html.replace('<title>', '<title>A much longer prefix that pushes it over: ') }, /terms\.html: title is \d+ characters, limit 60/],
  ['a meta description over 160 characters', { 'privacy.html': (html) => html.replace(/(<meta name="description" content=")/, `$1${'x'.repeat(170)} `) }, /privacy\.html: meta description is \d+ characters, want 70 to 160/],
  ['a meta description under 70 characters', { 'privacy.html': (html) => html.replace(/<meta name="description" content="[^"]*"/, '<meta name="description" content="Too short."') }, /privacy\.html: meta description is \d+ characters, want 70 to 160/],
  ['a duplicate meta description', { 'terms.html': (html) => html.replace(/<meta name="description" content="[^"]*"/, descriptionTagOf('privacy.html')) }, /terms\.html: meta description duplicates privacy\.html/],
];

for (const [name, pages, expected] of SEO_CASES) {
  test(`the gate fails on ${name}`, () => {
    const result = runGate({ pages });
    assert.equal(result.status, 1, `${name}: the gate passed`);
    assert.match(result.stderr, expected);
  });
}

// Social preview: pages reference the optimized copy, and the original stays published.
const OG_CASES = [
  ['a missing og-optimized.png', { 'og-optimized.png': null }, /og-optimized\.png is missing/],
  ['a missing original og.png', { 'og.png': null }, /og\.png is missing/],
  ['a page whose og:image is the original', { 'privacy.html': (html) => html.replace(/(<meta property="og:image" content="[^"]*)og-optimized\.png"/, '$1og.png"') }, /privacy\.html: og:image is .*, want .*og-optimized\.png/],
  ['a page whose twitter:image is the original', { 'terms.html': (html) => html.replace(/(<meta name="twitter:image" content="[^"]*)og-optimized\.png"/, '$1og.png"') }, /terms\.html: twitter:image is .*, want .*og-optimized\.png/],
];

for (const [name, pages, expected] of OG_CASES) {
  test(`the gate fails on ${name}`, () => {
    const result = runGate({ pages });
    assert.equal(result.status, 1, `${name}: the gate passed`);
    assert.match(result.stderr, expected);
  });
}

// Plain-text files for assistants: llms-full.txt exists, holds every tool, and llms.txt and every page link it.
const LLMS_CASES = [
  ['a missing llms-full.txt', { 'llms-full.txt': null }, /llms-full\.txt is missing/],
  ['llms-full.txt without a tool', { 'llms-full.txt': (txt) => txt.replaceAll(`\`${TOOLS[0].name}\``, '') }, new RegExp(`llms-full\\.txt does not mention ${TOOLS[0].name}`)],
  ['llms.txt without its link to llms-full.txt', { 'llms.txt': (txt) => txt.replaceAll(`${SITE_URL}/llms-full.txt`, '') }, /llms\.txt does not link .*\/llms-full\.txt/],
  ['a page without its alternate link to llms-full.txt', { 'terms.html': (html) => html.replace(/<link rel="alternate" type="text\/plain" href="\/llms-full\.txt"[^>]*>/, '') }, /terms\.html: no alternate link to \/llms-full\.txt/],
];

for (const [name, pages, expected] of LLMS_CASES) {
  test(`the gate fails on ${name}`, () => {
    const result = runGate({ pages });
    assert.equal(result.status, 1, `${name}: the gate passed`);
    assert.match(result.stderr, expected);
  });
}

test('the gate rejects a privacy page whose body lacks the not-affiliated sentence, though its footer has it', () => {
  const result = runGate({
    pages: {
      'privacy.html': (html) =>
        html.replace(/<main[\s\S]*<\/main>/, (main) => main.replaceAll('not affiliated with or endorsed by WhatsApp', '')),
    },
  });
  assert.equal(result.status, 1, 'the gate passed');
  assert.match(result.stderr, /privacy\.html: missing the statement "not affiliated with or endorsed by WhatsApp"/);
});

// Disclosure rule: the retention sentence, no per-message age cap, no trace of the project this one came from.
test('the gate rejects a home page whose retention sentence changed', () => {
  const result = runGate({ mutate: (html) => html.replace(/dropped\s+6\s+hours\s+after/g, 'dropped at most 6 hours after') });
  assert.equal(result.status, 1, 'the gate passed');
  assert.match(result.stderr, /index\.html: the retention sentence is missing or changed/);
  assert.match(result.stderr, /index\.html: forbidden text .*at most 6 hours/);
});

// The hosted service launches read-only: pages must say so.
const READ_ONLY_CASES = [
  ['a home page that no longer says sending is not available yet', { 'index.html': (html) => html.replaceAll('not available yet', 'available') }, /index\.html: it must say that sending is "not available yet"/],
  ['llms-full.txt that no longer says sending is not available yet', { 'llms-full.txt': (txt) => txt.replaceAll('not available yet', 'available') }, /llms-full\.txt: it must say that sending is "not available yet"/],
  ['a privacy page that no longer says the service runs read-only', { 'privacy.html': (html) => html.replaceAll('currently runs read-only', 'runs') }, /privacy\.html: it must say that the hosted service "currently runs read-only"/],
  ['a terms page that no longer says the service runs read-only', { 'terms.html': (html) => html.replaceAll('currently runs read-only', 'runs') }, /terms\.html: it must say that the hosted service "currently runs read-only"/],
];

for (const [name, pages, expected] of READ_ONLY_CASES) {
  test(`the gate fails on ${name}`, () => {
    const result = runGate({ pages });
    assert.equal(result.status, 1, `${name}: the gate passed`);
    assert.match(result.stderr, expected);
  });
}

test('the gate rejects a leftover product name in llms-full.txt', () => {
  const result = runGate({ pages: { 'llms-full.txt': (txt) => `${txt}\nWorks with your Trakt account.\n` } });
  assert.equal(result.status, 1, 'the gate passed');
  assert.match(result.stderr, /llms-full\.txt: forbidden text .*Trakt/);
});

// The privacy page says the site runs no analytics: a tracker key in the layout must fail the gate.
const trackerLayout = (key, value) => {
  const dir = mkdtempSync(join(tmpdir(), 'dist-gate-layout-'));
  const source = readFileSync(fileURLToPath(new URL('../src/layouts/Base.astro', import.meta.url)), 'utf8');
  const changed = source.replace(new RegExp(`const ${key} = '[^']*'`), `const ${key} = '${value}'`);
  assert.notEqual(changed, source, `${key} not found in Base.astro`);
  const file = join(dir, 'Base.astro');
  writeFileSync(file, changed);
  return { dir, file };
};

for (const key of ['POSTHOG_KEY', 'AHREFS_KEY', 'GTM_CONTAINER_ID']) {
  test(`the gate fails when ${key} is set while the privacy page says there is no analytics`, () => {
    const { dir, file } = trackerLayout(key, 'GTM-EXAMPLE');
    try {
      const result = runGate({ env: { BASE_LAYOUT: file } });
      assert.equal(result.status, 1, 'the gate passed');
      assert.match(result.stderr, new RegExp(`${key} is set, but privacy\\.html says`));
    } finally {
      rmSync(dir, { recursive: true, force: true });
    }
  });
}

// IndexNow: one key file at the site root, named after the key it holds.
const keyFileOf = () => readdirSync(DIST).find((name) => /^[0-9a-f]{32}\.txt$/.test(name));

test('the gate fails on an IndexNow key file whose content is not its name', () => {
  const result = runGate({ pages: { [keyFileOf()]: () => '00000000000000000000000000000000\n' } });
  assert.equal(result.status, 1, 'the gate passed');
  assert.match(result.stderr, /IndexNow key file .* holds another key/);
});

test('the gate fails on a missing IndexNow key file', () => {
  const result = runGate({ pages: { [keyFileOf()]: null } });
  assert.equal(result.status, 1, 'the gate passed');
  assert.match(result.stderr, /IndexNow key file is missing/);
});
