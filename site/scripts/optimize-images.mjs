// Writes public/og-optimized.png, the social preview the pages reference, from public/og.png (kept as the original).
// Run by hand after `node scripts/og.mjs`: `node scripts/optimize-images.mjs`, then commit both PNGs.
// A 256-colour palette keeps the flat UI colours and text edges of the image intact at a fraction of the size.
import { statSync } from 'node:fs';
import { fileURLToPath } from 'node:url';
import sharp from 'sharp';

const SOURCE = fileURLToPath(new URL('../public/og.png', import.meta.url));
const OUT = fileURLToPath(new URL('../public/og-optimized.png', import.meta.url));

// Highest zlib level and the largest palette PNG allows: smallest file without visible banding.
const COMPRESSION_LEVEL = 9;
const PALETTE_COLOURS = 256;
// libimagequant effort from 1 to 10: the slowest search gives the best palette for a one-off run.
const QUANTIZE_EFFORT = 10;

await sharp(SOURCE)
  .png({ palette: true, colours: PALETTE_COLOURS, compressionLevel: COMPRESSION_LEVEL, effort: QUANTIZE_EFFORT })
  .toFile(OUT);
// bearer:disable javascript_lang_logger_leak
console.log(`wrote ${OUT}: ${statSync(SOURCE).size} B -> ${statSync(OUT).size} B`);
