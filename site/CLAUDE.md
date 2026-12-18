# site

## Purpose

- Static Astro website of the hosted whatsapp-mcp: landing page, privacy policy, terms of service.
- Plain CSS, no Tailwind, no UI framework. Page scripts: the copy button (`src/scripts/copy.ts`) and a `github_click` event (`src/scripts/analytics.ts`).
- `src/layouts/Base.astro` loads Google Tag Manager, PostHog (through the owner's first-party proxy) and Ahrefs Web Analytics, in production builds only, after the window load event. The owner added them; change them only on request.
- Design: Stripe-inspired (owner's chosen reference). White page, navy ink, a cobalt-to-mint accent gradient (`--g1`..`--g5`): an animated diagonal ribbon in the hero, corner washes on tiles, one navy closing section. Headlines pair a statement with a grey `.soft` second half. Schibsted Grotesk plus the system monospace, 16px/8px radii, light and dark from `prefers-color-scheme`. The earlier landing-site spec (`docs/superpowers/specs/2026-11-20-landing-site-design.md`) describes a retired site and is history only: this file, the disclosure sections of `docs/superpowers/specs/2026-12-04-whatsapp-mcp-design.md` and `scripts/check-dist.mjs` are binding.
- CSS is minified with esbuild (`vite.build.cssMinify` in `astro.config.mjs`, `esbuild` dev dependency). The default minifier folds `animation` + `animation-timeline: view()` into a shorthand Chrome rejects, silently dropping every scroll-linked animation. Never name keyframes `marker`.
- Motion is CSS only, each with a purpose: hero load-in, the chat demo playing once, the ribbon drifting, tile demos (typing, field filling, labels) driven by scroll-driven animations (`animation-timeline: view()`) behind `@supports`. Reduced motion and unsupported browsers show the final state.
- Token names in `src/styles/tokens.css` are fixed by `scripts/check-contrast.mjs`: `--red` is the "never kept" red, `--mark` the pale mint for fields the assistant wrote; `--mint` is the solid secondary colour (buttons, badges). The logo (`public/favicon.svg`: white chat bubble holding a chain link, on a rounded tile) uses green `#25d366` and dark green `#075e54`, the owner's choice to echo WhatsApp's colours; it is a generic bubble, never WhatsApp's own logo. The page palette keeps its tokens.
- `/llms.txt` (summary) and `/llms-full.txt` (every fact of the public pages, FAQ included) are built by `src/data/llms.ts` from the constants the pages use.
- The connector URL box (`ConnectorUrl.astro`) appears twice (hero, closing step 1): give each instance a unique `id`; the copy script binds every `[data-copy-root]`.
  - Under the URL, six install buttons (ChatGPT, Claude, Mistral Vibe, Codex, Claude Code, Cursor; three per line, two on narrow screens) each open a native `<dialog>` with numbered steps. `CLIENTS` in the component holds them; a step is plain text with `code` and `[label](https://url)` pieces (external link with icon). Codex, Claude Code and Cursor dialogs copy a CLI command or JSON entry; the others copy the URL. `SERVER_NAME`, `DISPLAY_NAME`, `MISTRAL_NAME` and `SIGN_IN_STEP` at the top are the only per-product values.
  - Icons come from `simple-icons` (Claude, Claude Code, Mistral, Cursor) or are generic drawings (ChatGPT, Codex: OpenAI's logo is not in `simple-icons`, never draw it). The icon takes the brand colour, the border follows it on hover; no solid brand fill (white text fails AA).
  - Assistants' menus change often: re-check the steps against their docs before launch. Links go only to `claude.ai`, `chatgpt.com`, `chat.mistral.ai` (in the dist gate's host list). The component is kept identical across the 5 MCP sites except those four values.
- The header's GitHub star count is fetched once at build time (`src/data/github.ts`); visitors' browsers never call GitHub. It is hidden while the repository is private, the API is unreachable, or the count is 100 or lower (`MIN_STARS_SHOWN` in `Header.astro`). The badge uses GitHub's star yellow. The "Support this free service" button is solid coral (`#d92d56`, `--g3` darkened for white text); both header buttons share the `.button` class (8px radius, lift-on-hover motion).
- `public/manifest.json` and the 96/192/512 px PNG icons come from `node scripts/icons.mjs` (reads `public/favicon.svg`). `public/<key>.txt` is the IndexNow key file: its name and content are the same key, this site's own (never another site's), and it must stay served at the site root; the dist gate checks both.
- The GitHub logo comes from the `simple-icons` dev dependency, inlined at build time. Never use the WhatsApp logo; the footer and legal pages say the project is not affiliated with or endorsed by WhatsApp or Meta (`NOT_AFFILIATED` in `src/data/site.ts`).
- Check every visual change in a real browser before reporting it: `astro preview`, then screenshots. Gates do not catch white text on white cards or missing spaces before inline spans (`{' '}`).
- Demo data is fictional and generic: invented chat names and messages, never a real conversation or person. The tool list (`TOOLS` in `src/data/site.ts`; the count shown on the page is its length) must equal the registrations in `internal/tools` (`check-dist.mjs` compares them). Tool arguments shown in demos must match the JSON names in `internal/tools`.

## Domains

| Role                     | URL                                                      |
| ------------------------ | -------------------------------------------------------- |
| Website                  | `https://whatsapp-mcp.samber.dev` (`SITE_URL`)           |
| MCP server, OAuth issuer | `https://mcp.whatsapp-mcp.samber.dev` (`/mcp`, `MCP_URL`) |

## Commands

Run from `site/`. Set `ASTRO_TELEMETRY_DISABLED=1` (no tracking; the sandbox also blocks the telemetry directory).

```sh
npm run check    # astro check (types)
npm test         # unit tests of the page scripts
npm run build    # static build into dist/
npm run verify   # contrast of the tokens + the dist gate (run after build)
node scripts/og.mjs  # regenerate public/og.png by hand when the design changes
node scripts/optimize-images.mjs  # then write public/og-optimized.png from it; commit both PNGs
```

## Gates

Run `check`, `test`, `build`, `verify` before every commit that touches `site/`. CI runs them too (`.github/workflows/site.yml`, on push to `main` and PRs touching `site/**` or `internal/tools/*.go`, which the gate reads), building before `test` since the gate's tests read `dist/`.

- `scripts/check-contrast.mjs`: WCAG contrast of the palette tokens, light and dark.
- `scripts/check-dist.mjs`: built pages, canonical URLs, one `h1`, footer links, external hosts only from `ALLOWED_HOSTS` (site, GitHub, the operator's LinkedIn and Ko-fi (`DONATE_URL`, header pill and footer link), MCP docs, CNIL, the three analytics hosts and the assistants' sites `claude.ai`, `chatgpt.com`, `chat.mistral.ai`, linked from the install dialogs), JSON-LD, sitemap, `robots.txt`, `llms.txt` linking `llms-full.txt`, `llms-full.txt` with every tool and FAQ question, a `rel="alternate"` link to it on every page, `og.png` kept as the original with every page's `og:image` and `twitter:image` on `og-optimized.png`, scripts under 1.5 KB gzipped, tool list equal to the `tool...` name constants of `internal/tools`, privacy and terms requirements (including the `NOT_AFFILIATED` sentence in the privacy page's body, its `main`, so the footer copy cannot stand in, and the disclosure statements), the retention sentence word for word on `/` and `/privacy`, no "at most 6 hours", "24 hours", "Trakt" or "Google Contacts" in any page or llms file, the tracker keys empty while the privacy page says there is no analytics, WhatsApp in every title, and on the indexable pages titles of at most 60 characters and descriptions of 70 to 160, each unique.
- Lighthouse on `/` and `/privacy` is a manual pre-launch check: target above 90 on all four scores.

## Rules

- Footer family links: every site links, on a second footer row, to all the other MCP server sites of the family (not to itself). The list is `MCP_SITES` in `src/data/mcps.ts`, identical in the 6 MCP repos (clevercloud-mcp, google-contacts-mcp, google-meet-mcp, trakt-mcp, whatsapp-mcp, car-mcp `tesla/site`). When a new MCP server gets a website, add it to `MCP_SITES` in every repo's copy in the same change, one PR per repo; `scripts/check-dist.mjs` fails a build whose footer misses a listed site, and adds the hosts to its allowed list by itself.
- Brand surfaces move together, without waiting to be asked. When the logo (`public/favicon.svg`), the site name (`SITE_NAME`), the hero headline or its grey line, `SITE_SUMMARY` or any tagline changes, update all of these in the same commit:
  - `public/og.png` and `public/og-optimized.png`: edit the text and demo of `scripts/og.mjs` to match the hero (headline, subline, first demo of `ChatDemo.astro`), run `node scripts/og.mjs && node scripts/optimize-images.mjs`, then look at the PNG and commit both. The PNG is not built, so a stale one stays live on every social preview. The sandbox renders with Liberation Sans (metric-compatible with Helvetica): regenerate an image only when its text or logo changed, since otherwise the diff is font noise.
  - Page metadata: `OG_IMAGE_ALT` in `src/layouts/Base.astro`; the home `title` and `description` in `src/pages/index.astro` (title 60 characters at most, description 70 to 160); `SITE_SUMMARY`, the JSON-LD (`alternateName`, `applicationCategory`, `featureList`) and `src/data/llms.ts`; `public/manifest.json` (`name`, `short_name`, `description`).
  - After a logo change: `node scripts/icons.mjs`, then the copies outside `site/` (see the `internal/brand/` rule below, plus `plugin/assets/icon.png` and `internal/tools/icon.go`).
  - Outside `site/`: the README tagline and the descriptions in `plugin/*/` (bump the `version` of each plugin manifest you touch).
- Facts on the site must match the code and the spec (`docs/superpowers/specs/2026-12-04-whatsapp-mcp-design.md`): tools (`internal/tools`), what is stored (README, `internal/store`), retention (`internal/msgbuf`, `internal/jobs`).
- Give no duration for deletion after the device is removed on the phone: say only that it ends the session at the next connection.
- Every public text keeps the disclosure of the root `CLAUDE.md`; `internal/tools/disclosure_test.go` checks the home, privacy and terms pages, the README and `docs/self-hosting.md`. The home page is checked as `index.astro` plus its section files (`homeSectionFiles`); no "Read this before you connect" notice remains.
- Example data is fictional. Never the owner's or a real person's data. The only real profile link is the operator's own LinkedIn (`OPERATOR_LINKEDIN`, footer), exempted by name in `check-dist.mjs`; `www.linkedin.com` is on its host allowlist for that link only.
- Anyone with a WhatsApp account of their own can connect; `/terms` ("Who can use it" and the ban risk) says so.
- Edit `LEGAL_UPDATED` in `src/data/site.ts` whenever `/privacy` or `/terms` changes.
- `src/styles/tokens.css` and `public/favicon.svg` have byte-identical copies in `internal/brand/` (the server's consent and error pages). Copy them there after any change: `TestBrand_*` fails otherwise. The same holds for the font after an `@fontsource-variable/schibsted-grotesk` upgrade; its test runs only once `npm ci` has installed `node_modules`.
- The rate limits in `/terms` and `llms-full.txt` (`READS_PER_MINUTE` 120, `WRITES_PER_MINUTE` 30 in `src/data/site.ts`) must equal `RATE_LIMIT_READS` and `RATE_LIMIT_WRITES` on the deployed server; they are the server defaults. The send limits (`MAX_SEND_ITEMS`, `SEND_SPACING_SECONDS`, `SENDS_PER_HOUR`, `SENDS_PER_DAY`) are fixed in `internal/tools/send.go`.
- Build output is `build.format: 'file'`, `trailingSlash: 'never'`: the host must serve `/privacy` from `privacy.html` and `/terms` from `terms.html`. `python3 -m http.server` does not; use the `.html` URLs locally.

## Status

- Hosting: Cloudflare Workers Builds, deploy command `npx wrangler deploy`. Site uses `@astrojs/cloudflare` adapter (15+) with `cloudflare.config.ts` (Worker `whatsapp-mcp`, no bindings; `session: false` and `imageService: 'passthrough'` in `astro.config.mjs` keep KV and Images bindings out). Never add `wrangler.jsonc`: adapter throws on it without `cloudflare.config.ts`. Adapter needs `astro` 7.5+.
- Build output: adapter writes to `.cloudflare/output/v1/workers/default/assets/` (git-ignored). `scripts/copy-assets.mjs`, chained in `npm run build`, replaces `dist/` with that folder so gates and CI keep reading `dist/`.
- Local build in Claude Code sandbox: set `HOME` to writable directory (`HOME=/tmp/cfhome npm run build`); miniflare writes under `~/Library/Preferences/cloudflare`.
- Deploy only once the server answers on the `mcp.` host, so the connector URL in the hero works.
- The Go server renders no page: `GET /` redirects to `--site-url`, which must be this site's origin (spec section 5.1).
- To change a hostname, edit `SITE_URL` and `MCP_URL` in `src/data/site.ts`, then `public/robots.txt` (`Sitemap:` line).
