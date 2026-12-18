// Renders public/og.png (1200x630), the social preview image, from an inline SVG holding public/favicon.svg.
// Run by hand when the design changes: `node scripts/og.mjs`, then `node scripts/optimize-images.mjs`, and commit both PNGs.
// It is not part of the build. Fonts are system fonts: librsvg cannot load the web fonts.
// Colours are the light palette of src/styles/tokens.css. The text repeats the hero of src/pages/index.astro
// and the first demo of src/components/ChatDemo.astro: change them together.
import { readFileSync } from "node:fs";
import { fileURLToPath } from "node:url";
import sharp from "sharp";

const MARK_SVG = fileURLToPath(
  new URL("../public/favicon.svg", import.meta.url),
);
const OUT = fileURLToPath(new URL("../public/og.png", import.meta.url));

const WIDTH = 1200;
const HEIGHT = 630;
const SANS = "Helvetica Neue, Helvetica, Arial, sans-serif";
const MONO = "Menlo, Courier New, monospace";

const DESK = "#f4f5f6";
const CARD = "#ffffff";
const INK = "#0d253f";
const MUTED = "#50617a";
const ACCENT = "#2340c7";
const MARK = "#d9f7ea";
const LINE = "#e3e8ee";

// The brand name beside the mark, the hero headline (one string per line) and its grey second half.
const NAME = "WhatsApp MCP";
const HEADLINE = ["Your assistant", "catches you up", "on WhatsApp."];
const SUBLINE = [
  "Claude and ChatGPT read your chats.",
  "Sending is not available yet.",
];
// Fine print under the text; the unofficial products say so here as they do everywhere else.
const FINE_PRINT = "Unofficial. Not affiliated with WhatsApp.";

// The tool call and the answer of the hero demo; `changed` is a row the assistant just wrote.
const TOOL = "read_chat";
const LEAD = "Here is where it stands:";
const FIELDS = [
  { label: "Chat", value: "Family" },
  { label: "Messages", value: "14 since 8 am" },
  { label: "Topic", value: "Sunday lunch", changed: true },
  { label: "To do", value: "Pick a time", changed: true },
];

// The mark is drawn on a 32-unit grid; 1.375x gives a 44 px mark beside the wordmark.
const MARK_SCALE = 1.375;
const MARK_X = 72;
const MARK_Y = 72;

// Inner markup of favicon.svg, so the preview always shows the shipped mark.
const mark = readFileSync(MARK_SVG, "utf8")
  .replace(/^\s*<svg[^>]*>/, "")
  .replace(/<\/svg>\s*$/, "");

// Answer panel geometry.
const PANEL_X = 680;
const PANEL_W = 448;
const ROW_TOP = 268;
const ROW_H = 64;
// Text block: lines are centred on the panel's height whatever their count.
const HEAD_SIZE = 60;
const HEAD_STEP = 72;
const SUB_STEP = 38;
const BLOCK_CENTER = 355;
const CHIP_W = 190;

const rows = FIELDS.map(({ label, value, changed, mono }, index) => {
  const y = ROW_TOP + index * ROW_H;
  const fill = changed
    ? `<rect x="${PANEL_X + 24}" y="${y}" width="${PANEL_W - 48}" height="${ROW_H}" fill="${MARK}"/>`
    : "";
  const rule =
    index > 0
      ? `<rect x="${PANEL_X + 24}" y="${y}" width="${PANEL_W - 48}" height="1" fill="${LINE}"/>`
      : "";
  return `${fill}${rule}
    <text x="${PANEL_X + 44}" y="${y + 40}" font-family="${SANS}" font-size="20" fill="${changed ? INK : MUTED}">${label}</text>
    <text x="${PANEL_X + 150}" y="${y + 40}" font-family="${mono ? MONO : SANS}" font-size="${mono ? 17 : 22}" font-weight="500" fill="${INK}">${value}</text>`;
}).join("\n    ");

// Headline then subline, stacked and centred on BLOCK_CENTER.
const blockHeight =
  (HEADLINE.length - 1) * HEAD_STEP + 24 + (SUBLINE.length - 1) * SUB_STEP;
const firstBaseline = BLOCK_CENTER - blockHeight / 2 + HEAD_SIZE / 2;
const headline = HEADLINE.map(
  (line, index) =>
    `<text x="72" y="${firstBaseline + index * HEAD_STEP}" font-size="${HEAD_SIZE}">${line}</text>`,
).join("\n    ");
const subBase = firstBaseline + (HEADLINE.length - 1) * HEAD_STEP + 64;
const subline = SUBLINE.map(
  (line, index) =>
    `<text x="72" y="${subBase + index * SUB_STEP}">${line}</text>`,
).join("\n    ");

const svg = `<svg xmlns="http://www.w3.org/2000/svg" width="${WIDTH}" height="${HEIGHT}" viewBox="0 0 ${WIDTH} ${HEIGHT}">
  <rect width="${WIDTH}" height="${HEIGHT}" fill="${DESK}"/>

  <g transform="translate(${MARK_X} ${MARK_Y}) scale(${MARK_SCALE})">${mark}</g>
  <text x="132" y="103" font-family="${SANS}" font-size="26" font-weight="700" fill="${INK}">${NAME}</text>

  <g fill="${INK}" font-family="${SANS}" font-weight="800" letter-spacing="-1.5">
    ${headline}
  </g>
  <g fill="${MUTED}" font-family="${SANS}" font-size="28">
    ${subline}
  </g>
  <text x="72" y="590" font-family="${SANS}" font-size="20" fill="${MUTED}">${FINE_PRINT}</text>

  <rect x="${PANEL_X}" y="120" width="${PANEL_W}" height="430" rx="16" fill="${CARD}" stroke="${LINE}"/>
  <rect x="${PANEL_X + 24}" y="148" width="${CHIP_W}" height="40" rx="8" fill="none" stroke="${LINE}"/>
  <text x="${PANEL_X + 40}" y="175" font-family="${MONO}" font-size="19" font-weight="700" fill="${ACCENT}">${TOOL}</text>
  <text x="${PANEL_X + 24}" y="236" font-family="${SANS}" font-size="22" fill="${INK}">${LEAD}</text>
  ${rows}
</svg>`;

await sharp(Buffer.from(svg)).png().toFile(OUT);
// bearer:disable javascript_lang_logger_leak
console.log(`wrote ${OUT}`);
