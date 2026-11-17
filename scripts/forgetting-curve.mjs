// Regenerates docs/zmem-decay-curve.{excalidraw,svg} — the query-time decay
// curve that internal/retrieval/decay.go actually applies:
//
//   multiplier(days) = clamp(0.3 + 1.2 * exp(-days / halfLifeDays), 0.3, 1.5)
//
//   bun scripts/forgetting-curve.mjs
import { writeFileSync } from "node:fs";
import { dirname, join } from "node:path";
import { fileURLToPath } from "node:url";

const HERE = dirname(fileURLToPath(import.meta.url));
const OUT_DIR = join(HERE, "..", "docs");

const INK = "#1e1e1e";
const MUTED = "#495057";
const GRID = "#e9ecef";
const CURVE = "#e8590c";
const CURVE_FAST = "#868e96";
const CURVE_RESET = "#2f9e44";

const PLOT = { x0: 130, x1: 1130, y0: 120, y1: 620 };
const MAX_DAYS = 180;
const MIN_M = 0.3;
const MAX_M = 1.5;

const decay = (days, halfLife) => {
  const raw = 0.3 + 1.2 * Math.exp(-days / halfLife);
  return Math.min(MAX_M, Math.max(MIN_M, raw));
};

const sx = (days) => PLOT.x0 + (days / MAX_DAYS) * (PLOT.x1 - PLOT.x0);
const sy = (m) => PLOT.y1 - ((m - MIN_M) / (MAX_M - MIN_M)) * (PLOT.y1 - PLOT.y0);

const sample = (fn, step = 1) => {
  const pts = [];
  for (let d = 0; d <= MAX_DAYS; d += step) pts.push([sx(d), sy(fn(d))]);
  if (pts[pts.length - 1][0] < sx(MAX_DAYS)) pts.push([sx(MAX_DAYS), sy(fn(MAX_DAYS))]);
  return pts;
};

// main curve: the default 30-day half-life
const mainCurve = sample((d) => decay(d, 30), 2);
// comparison: a 7-day half-life
const fastCurve = sample((d) => decay(d, 7), 2);
// access resets the reference: three cycles that each restart at day 0
const resetSegments = [];
for (const start of [0, 45, 90]) {
  const seg = [];
  const end = Math.min(start + 45, MAX_DAYS);
  for (let d = start; d <= end; d += 2) seg.push([sx(d), sy(decay(d - start, 30))]);
  resetSegments.push(seg);
}

/* ---------------- geometry self-checks ---------------- */
const problems = [];
const inRange = (v) => v >= MIN_M - 1e-9 && v <= MAX_M + 1e-9;
for (const d of [0, 1, 7, 15, 30, 45, 60, 90, 120, 180]) {
  if (!inRange(decay(d, 30))) problems.push(`decay(${d}) out of range`);
}
if (Math.abs(decay(0, 30) - 1.5) > 1e-9) problems.push("decay(0) must be 1.5");
if (decay(180, 30) > 0.305) problems.push("180d should sit on the 0.3 floor");
for (let i = 1; i < mainCurve.length; i += 1) {
  if (mainCurve[i][1] < mainCurve[i - 1][1] - 1e-6) problems.push("main curve is not monotonic");
}
for (const pts of [...resetSegments, fastCurve]) {
  for (const [x, y] of pts) {
    if (!Number.isFinite(x) || !Number.isFinite(y)) problems.push("non-finite point");
    if (x < PLOT.x0 - 1 || x > PLOT.x1 + 1) problems.push("point outside plot x");
    if (y < PLOT.y0 - 1 || y > PLOT.y1 + 1) problems.push("point outside plot y");
  }
}
if (problems.length) {
  console.error(`SELF-CHECK FAILED (${problems.length})`);
  for (const p of problems.slice(0, 12)) console.error(" -", p);
  process.exit(1);
}

/* ---------------- excalidraw scene ---------------- */
let nonce = 3;
const base = (id, type, x, y, extra) => ({
  id,
  type,
  x,
  y,
  width: 0,
  height: 0,
  angle: 0,
  strokeColor: INK,
  backgroundColor: "transparent",
  fillStyle: "solid",
  strokeWidth: 1.5,
  strokeStyle: "solid",
  roughness: 0,
  opacity: 100,
  groupIds: [],
  frameId: null,
  roundness: null,
  seed: (nonce * 1103515245 + 12345) % 2147483647,
  version: 1,
  versionNonce: (nonce++ * 2654435761) % 2147483647,
  isDeleted: false,
  boundElements: null,
  updated: 1,
  link: null,
  locked: false,
  ...extra,
});

const text = (id, x, y, body, size, color, align = "left", width = 320) =>
  base(id, "text", x, y, {
    width,
    height: Math.round(size * 1.3),
    strokeColor: color,
    fontSize: size,
    fontFamily: 1,
    text: body,
    textAlign: align,
    verticalAlign: "middle",
    containerId: null,
    originalText: body,
    autoResize: true,
    lineHeight: 1.25,
  });

const lineEl = (id, pts, color, width, dash = false) => {
  const xs = pts.map((p) => p[0]);
  const ys = pts.map((p) => p[1]);
  const minX = Math.min(...xs);
  const minY = Math.min(...ys);
  return base(id, "line", minX, minY, {
    width: Math.max(1, Math.max(...xs) - minX),
    height: Math.max(1, Math.max(...ys) - minY),
    strokeColor: color,
    strokeWidth: width,
    strokeStyle: dash ? "dashed" : "solid",
    points: pts.map((p) => [p[0] - minX, p[1] - minY]),
    lastCommittedPoint: null,
    startBinding: null,
    endBinding: null,
    startArrowhead: null,
    endArrowhead: null,
  });
};

const elements = [];
const FONT = 1;

// grid
for (let d = 0; d <= MAX_DAYS; d += 30) {
  elements.push(lineEl(`grid_x_${d}`, [[sx(d), PLOT.y0], [sx(d), PLOT.y1]], GRID, 1));
}
for (let i = 0; i <= 4; i += 1) {
  const m = MIN_M + ((MAX_M - MIN_M) / 4) * i;
  elements.push(lineEl(`grid_y_${i}`, [[PLOT.x0, sy(m)], [PLOT.x1, sy(m)]], GRID, 1));
}

// axes
elements.push(lineEl("axis_x", [[PLOT.x0, PLOT.y1], [PLOT.x1 + 12, PLOT.y1]], INK, 2));
elements.push(lineEl("axis_y", [[PLOT.x0, PLOT.y1], [PLOT.x0, PLOT.y0 - 12]], INK, 2));

// ticks + labels
for (let d = 0; d <= MAX_DAYS; d += 30) {
  elements.push(lineEl(`tick_x_${d}`, [[sx(d), PLOT.y1], [sx(d), PLOT.y1 + 6]], INK, 1.5));
  elements.push(text(`ticklbl_x_${d}`, sx(d) - 18, PLOT.y1 + 10, `${d}`, 14, MUTED, "center", 60));
}
for (let i = 0; i <= 4; i += 1) {
  const m = MIN_M + ((MAX_M - MIN_M) / 4) * i;
  elements.push(lineEl(`tick_y_${i}`, [[PLOT.x0 - 6, sy(m)], [PLOT.x0, sy(m)]], INK, 1.5));
  elements.push(text(`ticklbl_y_${i}`, PLOT.x0 - 58, sy(m) - 9, m.toFixed(1), 14, MUTED, "right", 50));
}

// floor + half-life reference
elements.push(lineEl("floor", [[PLOT.x0, sy(0.3)], [PLOT.x1, sy(0.3)]], CURVE, 1.2, true));
elements.push(text("floor_note", PLOT.x1 - 190, sy(0.3) + 8, "下限 0.3（不会归零）", 13, CURVE, "left", 200));

// curves
elements.push(lineEl("curve_main", mainCurve, CURVE, 2.6));
elements.push(lineEl("curve_fast", fastCurve, CURVE_FAST, 1.8, true));
for (const [i, seg] of resetSegments.entries()) {
  elements.push(lineEl(`curve_reset_${i}`, seg, CURVE_RESET, 1.8, true));
}

// labels
elements.push(text("title", 24, 22, "遗忘曲线：查询期衰减（默认半衰期 30 天）", 30, INK, "left", 900));
elements.push(
  text("formula", 24, 66, "multiplier = 0.3 + 1.2 · e^(−days / 30)   夹在 [0.3, 1.5]，不写库", 15, MUTED, "left", 900),
);
elements.push(text("axis_x_label", PLOT.x1 - 60, PLOT.y1 + 40, "距上次访问（天）", 15, MUTED, "left", 220));
elements.push(text("axis_y_label", PLOT.x0 - 116, PLOT.y0 - 46, "分数倍数", 15, MUTED, "left", 120));

elements.push(text("cap_main", sx(96) + 6, sy(decay(96, 30)) - 34, "30 天半衰期（默认）", 15, CURVE, "left", 240));
elements.push(text("cap_fast", sx(58) + 4, sy(decay(58, 7)) - 30, "7 天半衰期", 15, CURVE_FAST, "left", 160));
elements.push(text("cap_reset", sx(4), sy(1.5) - 40, "每次访问重置计时", 15, CURVE_RESET, "left", 200));

const scene = {
  type: "excalidraw",
  version: 2,
  source: "https://excalidraw.com",
  elements,
  appState: { gridSize: null, viewBackgroundColor: "#ffffff" },
  files: {},
};
writeFileSync(`${OUT_DIR}/zmem-decay-curve.excalidraw`, `${JSON.stringify(scene, null, 2)}\n`, "utf8");

/* ---------------- svg ---------------- */
const esc = (s) =>
  String(s).replace(/&/g, "&amp;").replace(/</g, "&lt;").replace(/>/g, "&gt;").replace(/"/g, "&quot;");
const path = (pts) => pts.map((p, i) => `${i ? "L" : "M"}${p[0].toFixed(1)} ${p[1].toFixed(1)}`).join(" ");
const FONT_STACK =
  'Excalifont, Xiaolai, "Comic Sans MS", "Segoe Print", "Microsoft YaHei", "PingFang SC", "Noto Sans CJK SC", sans-serif';

const pad = 24;
const W = 1180;
const H = 720;
const svg = [];
svg.push(
  `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 ${W} ${H}" width="${W}" height="${H}" role="img" aria-label="zmem 遗忘曲线">`,
);
svg.push(`<rect x="0" y="0" width="${W}" height="${H}" fill="#ffffff"/>`);
svg.push(`<g font-family='${FONT_STACK}'>`);

for (let d = 0; d <= MAX_DAYS; d += 30) {
  svg.push(`<line x1="${sx(d)}" y1="${PLOT.y0}" x2="${sx(d)}" y2="${PLOT.y1}" stroke="${GRID}" stroke-width="1"/>`);
}
for (let i = 0; i <= 4; i += 1) {
  const m = MIN_M + ((MAX_M - MIN_M) / 4) * i;
  svg.push(`<line x1="${PLOT.x0}" y1="${sy(m)}" x2="${PLOT.x1}" y2="${sy(m)}" stroke="${GRID}" stroke-width="1"/>`);
}
svg.push(`<line x1="${PLOT.x0}" y1="${PLOT.y1}" x2="${PLOT.x1 + 12}" y2="${PLOT.y1}" stroke="${INK}" stroke-width="2"/>`);
svg.push(`<line x1="${PLOT.x0}" y1="${PLOT.y1}" x2="${PLOT.x0}" y2="${PLOT.y0 - 12}" stroke="${INK}" stroke-width="2"/>`);

for (let d = 0; d <= MAX_DAYS; d += 30) {
  svg.push(`<line x1="${sx(d)}" y1="${PLOT.y1}" x2="${sx(d)}" y2="${PLOT.y1 + 6}" stroke="${INK}" stroke-width="1.5"/>`);
  svg.push(`<text x="${sx(d)}" y="${PLOT.y1 + 26}" font-size="14" fill="${MUTED}" text-anchor="middle">${d}</text>`);
}
for (let i = 0; i <= 4; i += 1) {
  const m = MIN_M + ((MAX_M - MIN_M) / 4) * i;
  svg.push(`<line x1="${PLOT.x0 - 6}" y1="${sy(m)}" x2="${PLOT.x0}" y2="${sy(m)}" stroke="${INK}" stroke-width="1.5"/>`);
  svg.push(`<text x="${PLOT.x0 - 12}" y="${sy(m) + 5}" font-size="14" fill="${MUTED}" text-anchor="end">${m.toFixed(1)}</text>`);
}

svg.push(`<line x1="${PLOT.x0}" y1="${sy(0.3)}" x2="${PLOT.x1}" y2="${sy(0.3)}" stroke="${CURVE}" stroke-width="1.2" stroke-dasharray="6 5"/>`);
svg.push(`<text x="${PLOT.x1 - 8}" y="${sy(0.3) - 8}" font-size="13" fill="${CURVE}" text-anchor="end">下限 0.3（不会归零）</text>`);

svg.push(`<path d="${path(mainCurve)}" fill="none" stroke="${CURVE}" stroke-width="2.6" stroke-linejoin="round"/>`);
svg.push(`<path d="${path(fastCurve)}" fill="none" stroke="${CURVE_FAST}" stroke-width="1.8" stroke-dasharray="7 5"/>`);
for (const seg of resetSegments) {
  svg.push(`<path d="${path(seg)}" fill="none" stroke="${CURVE_RESET}" stroke-width="1.8" stroke-dasharray="4 4" opacity="0.9"/>`);
}

svg.push(`<text x="24" y="46" font-size="30" fill="${INK}">遗忘曲线：查询期衰减（默认半衰期 30 天）</text>`);
svg.push(
  `<text x="24" y="76" font-size="15" fill="${MUTED}">multiplier = 0.3 + 1.2 · e^(−days / 30)   夹在 [0.3, 1.5]，不写库</text>`,
);
svg.push(`<text x="${PLOT.x1 - 130}" y="${PLOT.y1 + 52}" font-size="15" fill="${MUTED}">距上次访问（天）</text>`);
svg.push(`<text x="${PLOT.x0 - 118}" y="${PLOT.y0 - 26}" font-size="15" fill="${MUTED}">分数倍数</text>`);
svg.push(`<text x="${sx(96) + 4}" y="${sy(decay(96, 30)) - 22}" font-size="15" fill="${CURVE}">30 天半衰期（默认）</text>`);
svg.push(`<text x="${sx(58) + 2}" y="${sy(decay(58, 7)) - 16}" font-size="15" fill="${CURVE_FAST}">7 天半衰期</text>`);
svg.push(`<text x="${sx(1) + 2}" y="${sy(1.5) - 26}" font-size="15" fill="${CURVE_RESET}">每次访问重置计时</text>`);
svg.push(
  `<text x="24" y="${H - pad - 2}" font-size="14" fill="${MUTED}">分数只在检索时乘以该系数；access_count 与 last_accessed 决定 days，TTL 过期才改状态。</text>`,
);
svg.push(`</g></svg>`);
writeFileSync(`${OUT_DIR}/zmem-decay-curve.svg`, `${svg.join("\n")}\n`, "utf8");

console.log(
  `OK elements=${elements.length} mainPoints=${mainCurve.length} fastPoints=${fastCurve.length} mid=${decay(30, 30).toFixed(3)}`,
);
