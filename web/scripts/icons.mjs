// Renders the app icons from public/icon.svg (the design's teal garage door).
// iOS needs PNG home-screen icons; Android wants 192/512 and a maskable one
// whose drawing stays inside the middle 80% circle.
import { readFileSync, writeFileSync } from "node:fs";
import { Resvg } from "@resvg/resvg-js";

const svg = readFileSync("public/icon.svg", "utf8");
// Maskable: same tile, glyph shrunk to 80% around the centre.
const maskable = svg.replace(
  /(<rect width="100" height="100" fill="#1D1C1A"\/>)(.*)(<\/svg>)/,
  '$1<g transform="translate(50 50) scale(0.8) translate(-50 -50)">$2</g>$3',
);
const out = [
  ["public/apple-touch-icon.png", svg, 180],
  ["public/icon-192.png", svg, 192],
  ["public/icon-512.png", svg, 512],
  ["public/icon-maskable-512.png", maskable, 512],
];
for (const [file, src, size] of out) {
  const png = new Resvg(src, { fitTo: { mode: "width", value: size } }).render().asPng();
  writeFileSync(file, png);
}
console.log("icons:", out.map(([f]) => f).join(", "));
