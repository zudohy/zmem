// Regenerates docs/zmem-lifecycle.{excalidraw,svg} — one long prompt's life:
// capture -> pipeline -> store -> retrieval -> decay -> death.
//
//   bun scripts/lifecycle-diagram.mjs
//
// Same visual language as scripts/architecture-diagram.mjs (hand-drawn paths,
// group panels, open-V heads, 8/10 dashes).
import { writeFileSync } from "node:fs";
import { dirname, join } from "node:path";
import { fileURLToPath } from "node:url";

const HERE = dirname(fileURLToPath(import.meta.url));
const OUT_DIR = join(HERE, "..", "docs");

const COLS = [250, 500, 750, 1000, 1250];
const BOX_W = 210;
const BOX_H = 84;
const LANE_L = 60;
const LANE_W = 1430;
const INK = "#1e1e1e";
const GROUP_STROKE = "#868e96";
const GROUP_FILL = "#f8f9fa";

const FILL = {
  intake: "#a5d8ff",
  pipe: "#ffec99",
  store: "#ffd8a8",
  use: "#b2f2bb",
  death: "#ffc9c9",
  escape: "#e9ecef",
};

const lanes = [
  { id: "g1", y: 120, h: 138, label: "① 摄入 · 捕获一条长提示词", kind: "intake" },
  { id: "g2", y: 288, h: 138, label: "② 加工 · 切成可验证的原子", kind: "pipe" },
  { id: "g3", y: 456, h: 138, label: "③ 落库 · WAL 写完即索引", kind: "store" },
  { id: "g4", y: 624, h: 138, label: "④ 消费 · 检索、注入、计数", kind: "use" },
  { id: "g5", y: 792, h: 138, label: "⑤ 消亡 · 衰减、过期、清除", kind: "death" },
];

// id, 名称, 细节, 泳道, 列, 宽, kind
const nodes = [
  ["prompt", "用户长提示词", "自由文本 · 一条消息", "g1", 0, 0, "intake"],
  ["hook", "插件钩子捕获", "chat.message · session.prompt", "g1", 1, 0, "intake"],
  ["boundary", "边界脱敏 + 幂等键", "密钥模式 · content_hash", "g1", 2, 0, "intake"],
  ["transport", "HTTP /v1", "runtime.json 令牌 · 5s 超时", "g1", 3, 0, "intake"],
  ["router", "路由 + 鉴权", "令牌 → agent → 命名空间", "g1", 4, 0, "intake"],

  ["admission", "admission", "重复消息直接返回", "g2", 0, 0, "pipe"],
  ["redaction", "redaction", "Bearer · token · 私钥", "g2", 1, 0, "pipe"],
  ["atomizer", "atomizer", "长文切成多条 claim", "g2", 2, 0, "pipe"],
  ["normalize", "normalize", "主谓宾 · 实体 · 日期", "g2", 3, 0, "pipe"],
  ["validate", "validate", "原子性 · 证据 span · 丢弃", "g2", 4, 0, "pipe"],

  ["commit", "commit", "去重 · 冲突 → supersede", "g3", 0, 0, "store"],
  ["sqlite", "SQLite（WAL）", "atoms · claims · entities · edges", "g3", 1, 460, "store"],
  ["index", "索引与账本", "FTS5 触发器 · memory_events · source_events", "g3", 3, 460, "store"],

  ["search", "search / context", "BM25 + 实体 → RRF → 预算", "g4", 0, 0, "use"],
  ["inject", "注入回对话", "不可信围栏 · 一次性", "g4", 1, 0, "use"],
  ["accessed", "accessed 事件", "access_count++ · last_accessed", "g4", 2, 0, "use"],
  ["decay", "时间衰减", "半衰期加权，查询期计算", "g4", 3, 0, "use"],
  ["sink", "分数自然沉底", "旧事实不再被召回", "g4", 4, 0, "use"],

  ["supersede", "被新事实取代", "旧版 valid_to，链不断", "g5", 0, 0, "death"],
  ["ttl", "TTL 到期", "jobs 扫描 → expired", "g5", 1, 0, "death"],
  ["softdel", "用户删除", "zmem delete → 软删", "g5", 2, 0, "death"],
  ["purge", "prune / purge", "超过 purge-after 才物理删除", "g5", 3, 0, "death"],
  ["archive", "导出 .mem / 备份", "artifact 不导出 · 保留摘要", "g5", 4, 0, "escape"],
];

const laneMap = new Map(lanes.map((l) => [l.id, l]));
const boxes = new Map();
for (const [id, name, detail, laneId, col, width, kind] of nodes) {
  const lane = laneMap.get(laneId);
  const wide = width && width > BOX_W;
  boxes.set(id, {
    id,
    name,
    detail,
    laneId,
    kind,
    x: COLS[col],
    y: lane.y + 42,
    w: wide ? width : BOX_W,
    h: BOX_H,
  });
}

const edges = [
  ["prompt", "hook", "call"],
  ["hook", "boundary", "call"],
  ["boundary", "transport", "call"],
  ["transport", "router", "call"],
  ["router", "admission", "call"],
  ["admission", "redaction", "call"],
  ["redaction", "atomizer", "call"],
  ["atomizer", "normalize", "call"],
  ["normalize", "validate", "call"],
  ["validate", "commit", "write"],
  ["commit", "sqlite", "write"],
  ["sqlite", "index", "write"],
  ["index", "search", "read"],
  ["search", "inject", "read"],
  ["inject", "accessed", "read"],
  ["accessed", "decay", "read"],
  ["decay", "sink", "read"],
  ["sink", "supersede", "death"],
  ["supersede", "ttl", "death"],
  ["ttl", "softdel", "death"],
  ["softdel", "purge", "death"],
  ["purge", "archive", "dash"],
];

const KIND = {
  call: { color: "#343a40", width: 2, dash: "" },
  write: { color: "#e8590c", width: 2.2, dash: "" },
  read: { color: "#2f9e44", width: 2.2, dash: "" },
  death: { color: "#c92a2a", width: 2.2, dash: "" },
  dash: { color: "#868e96", width: 2, dash: "8 10" },
};

function route(a, b) {
  const aBottom = a.y + a.h;
  const bTop = b.y;
  const bBottom = b.y + b.h;
  const aCx = a.x + a.w / 2;
  const bCx = b.x + b.w / 2;

  if (bTop >= aBottom) {
    const gap = bTop - aBottom;
    if (Math.abs(bCx - aCx) < 2) return [[aCx, aBottom], [aCx, bTop]];
    if (gap < 30) return [[aCx, aBottom], [bCx, bTop]];
    const midY = (aBottom + bTop) / 2;
    return [[aCx, aBottom], [aCx, midY], [bCx, midY], [bCx, bTop]];
  }
  if (bBottom <= a.y) {
    const midY = (a.y + bBottom) / 2;
    if (Math.abs(bCx - aCx) < 2) return [[aCx, a.y], [aCx, bBottom]];
    return [[aCx, a.y], [aCx, midY], [bCx, midY], [bCx, bBottom]];
  }
  const sy = a.y + a.h / 2;
  const ty = b.y + b.h / 2;
  if (bCx >= aCx) {
    const sx = a.x + a.w;
    const tx = b.x;
    if (Math.abs(ty - sy) < 2) return [[sx, sy], [tx, ty]];
    const midX = (sx + tx) / 2;
    return [[sx, sy], [midX, sy], [midX, ty], [tx, ty]];
  }
  const sx = a.x;
  const tx = b.x + b.w;
  if (Math.abs(ty - sy) < 2) return [[sx, sy], [tx, ty]];
  const midX = (sx + tx) / 2;
  return [[sx, sy], [midX, sy], [midX, ty], [tx, ty]];
}

const edgePoints = (from, to) => route(boxes.get(from), boxes.get(to));

/* ---------- CJK-aware metrics ---------- */
const isWide = (cp) =>
  cp >= 0x1100 &&
  (cp <= 0x115f ||
    (cp >= 0x2e80 && cp <= 0xa4cf) ||
    (cp >= 0xac00 && cp <= 0xd7a3) ||
    (cp >= 0xf900 && cp <= 0xfaff) ||
    (cp >= 0xfe30 && cp <= 0xfe6f) ||
    (cp >= 0xff00 && cp <= 0xff60) ||
    (cp >= 0x20000 && cp <= 0x3fffd));

const charW = (ch, size) => (isWide(ch.codePointAt(0)) ? size : size * 0.58);
const measure = (text, size) => [...text].reduce((s, ch) => s + charW(ch, size), 0);

function wrapCJK(text, maxWidth, size) {
  const tokens = [];
  for (const raw of String(text).split("\n")) {
    let word = "";
    for (const ch of raw) {
      if (ch === " ") {
        if (word) tokens.push(word);
        word = "";
        tokens.push(" ");
      } else if (isWide(ch.codePointAt(0))) {
        if (word) tokens.push(word);
        word = "";
        tokens.push(ch);
      } else {
        word += ch;
      }
    }
    if (word) tokens.push(word);
    tokens.push("\n");
  }
  const lines = [];
  let line = "";
  for (const token of tokens) {
    if (token === "\n") {
      lines.push(line.trimEnd());
      line = "";
      continue;
    }
    if (token === " ") {
      if (line && !line.endsWith(" ")) line += " ";
      continue;
    }
    const candidate = line + token;
    if (measure(candidate, size) <= maxWidth || !line) line = candidate;
    else {
      lines.push(line.trimEnd());
      line = token;
    }
  }
  if (line) lines.push(line.trimEnd());
  return lines.filter((l, i, arr) => l.length > 0 || arr.length === 1);
}

const NAME_SIZE = 18;
const DETAIL_SIZE = 14;

let nonce = 5;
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
  strokeWidth: 2,
  strokeStyle: "solid",
  roughness: 1,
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

const elements = [];

for (const lane of lanes) {
  elements.push(
    base(lane.id, "rectangle", LANE_L, lane.y, {
      width: LANE_W,
      height: lane.h,
      strokeColor: GROUP_STROKE,
      backgroundColor: GROUP_FILL,
      strokeWidth: 1,
      roundness: null,
    }),
  );
  elements.push(
    base(`${lane.id}_label`, "text", LANE_L + 16, lane.y + 14, {
      width: 420,
      height: 24,
      strokeColor: "#495057",
      fontSize: 16,
      fontFamily: 1,
      text: lane.label,
      textAlign: "left",
      verticalAlign: "middle",
      containerId: null,
      originalText: lane.label,
      autoResize: true,
      lineHeight: 1.25,
    }),
  );
}

elements.push(
  base("title", "text", 24, 24, {
    width: 1000,
    height: 44,
    strokeColor: INK,
    fontSize: 32,
    fontFamily: 1,
    text: "一条长提示词的一生：捕获 → 落库 → 召回 → 消亡",
    textAlign: "left",
    verticalAlign: "middle",
    containerId: null,
    originalText: "一条长提示词的一生：捕获 → 落库 → 召回 → 消亡",
    autoResize: true,
    lineHeight: 1.25,
  }),
);

for (const box of boxes.values()) {
  const fill = FILL[box.kind] || "#ffffff";
  const nameLines = wrapCJK(box.name, box.w - 28, NAME_SIZE);
  const detailLines = wrapCJK(box.detail, box.w - 28, DETAIL_SIZE);
  const gid = `grp_${box.id}`;
  elements.push(
    base(box.id, "rectangle", box.x, box.y, {
      width: box.w,
      height: box.h,
      strokeColor: INK,
      backgroundColor: fill,
      strokeWidth: 2,
      roundness: { type: 3 },
      groupIds: [gid],
    }),
  );
  const nameH = nameLines.length * NAME_SIZE * 1.25;
  const detailH = detailLines.length * DETAIL_SIZE * 1.25;
  const top = box.y + (box.h - (nameH + 4 + detailH)) / 2;
  elements.push(
    base(`t_${box.id}`, "text", box.x + 12, top, {
      width: box.w - 24,
      height: Math.round(nameH),
      strokeColor: INK,
      fontSize: NAME_SIZE,
      fontFamily: 1,
      text: nameLines.join("\n"),
      textAlign: "center",
      verticalAlign: "top",
      containerId: null,
      originalText: box.name,
      autoResize: true,
      lineHeight: 1.25,
      groupIds: [gid],
    }),
  );
  elements.push(
    base(`${box.id}_detail`, "text", box.x + 12, top + nameH + 4, {
      width: box.w - 24,
      height: Math.round(detailH),
      strokeColor: "#495057",
      fontSize: DETAIL_SIZE,
      fontFamily: 1,
      text: detailLines.join("\n"),
      textAlign: "center",
      verticalAlign: "top",
      containerId: null,
      originalText: box.detail,
      autoResize: true,
      lineHeight: 1.25,
      groupIds: [gid],
    }),
  );
}

for (const [from, to, kind] of edges) {
  const a = boxes.get(from);
  const b = boxes.get(to);
  if (!a || !b) throw new Error(`unknown edge ${from} -> ${to}`);
  const pts = edgePoints(from, to);
  const xs = pts.map((p) => p[0]);
  const ys = pts.map((p) => p[1]);
  const minX = Math.min(...xs);
  const minY = Math.min(...ys);
  const maxX = Math.max(...xs);
  const maxY = Math.max(...ys);
  const k = KIND[kind];
  elements.push(
    base(`edge_${from}_${to}`, "arrow", minX, minY, {
      width: Math.max(1, maxX - minX),
      height: Math.max(1, maxY - minY),
      strokeColor: k.color,
      strokeWidth: k.width,
      strokeStyle: kind === "dash" ? "dashed" : "solid",
      roundness: null,
      points: pts.map((p) => [p[0] - minX, p[1] - minY]),
      lastCommittedPoint: null,
      startBinding: { elementId: a.id, focus: 0, gap: 4 },
      endBinding: { elementId: b.id, focus: 0, gap: 4 },
      startArrowhead: null,
      endArrowhead: "arrow",
      elbowed: false,
    }),
  );
}

/* ---------- self checks ---------- */
const problems = [];
const ids = new Set();
for (const el of elements) {
  if (ids.has(el.id)) problems.push(`duplicate id ${el.id}`);
  ids.add(el.id);
}
for (const el of elements) {
  if (el.containerId && !ids.has(el.containerId)) problems.push(`dangling container ${el.id}`);
  if (el.type === "arrow") {
    for (const key of ["startBinding", "endBinding"]) {
      const bind = el[key];
      if (!bind || !ids.has(bind.elementId)) problems.push(`dangling ${key} ${el.id}`);
    }
  }
}

const boxList = [...boxes.values()];
for (let i = 0; i < boxList.length; i += 1) {
  for (let j = i + 1; j < boxList.length; j += 1) {
    const a = boxList[i];
    const b = boxList[j];
    if (a.x < b.x + b.w && a.x + a.w > b.x && a.y < b.y + b.h && a.y + a.h > b.y) {
      problems.push(`boxes overlap: ${a.id} / ${b.id}`);
    }
  }
}

const inside = (px, py, box) =>
  px > box.x + 1 && px < box.x + box.w - 1 && py > box.y + 1 && py < box.y + box.h - 1;
for (const [from, to] of edges) {
  const pts = edgePoints(from, to);
  for (let i = 0; i < pts.length - 1; i += 1) {
    const [x1, y1] = pts[i];
    const [x2, y2] = pts[i + 1];
    for (let t = 0.05; t < 1; t += 0.1) {
      const px = x1 + (x2 - x1) * t;
      const py = y1 + (y2 - y1) * t;
      for (const box of boxList) {
        if (box.id === from || box.id === to) continue;
        if (inside(px, py, box)) problems.push(`edge ${from}->${to} crosses ${box.id}`);
      }
    }
  }
}

for (const box of boxList) {
  const lane = laneMap.get(box.laneId);
  const nameLines = wrapCJK(box.name, box.w - 28, NAME_SIZE);
  const detailLines = wrapCJK(box.detail, box.w - 28, DETAIL_SIZE);
  const nameW = Math.max(...nameLines.map((l) => measure(l, NAME_SIZE)));
  const detailW = Math.max(...detailLines.map((l) => measure(l, DETAIL_SIZE)));
  const textH = nameLines.length * NAME_SIZE * 1.25 + 4 + detailLines.length * DETAIL_SIZE * 1.25;
  if (nameW > box.w - 20) problems.push(`name overflow ${box.id} (${Math.round(nameW)})`);
  if (detailW > box.w - 20) problems.push(`detail overflow ${box.id} (${Math.round(detailW)})`);
  if (textH > box.h - 10) problems.push(`text too tall ${box.id} (${Math.round(textH)})`);
  if (box.y + box.h > lane.y + lane.h - 4) problems.push(`card overflows group ${box.id}`);
  if (box.y < lane.y + 36) problems.push(`card hits group label ${box.id}`);
}

const onBorder = (p, box) => {
  const nearX = Math.abs(p[0] - box.x) < 2 || Math.abs(p[0] - (box.x + box.w)) < 2;
  const nearY = Math.abs(p[1] - box.y) < 2 || Math.abs(p[1] - (box.y + box.h)) < 2;
  const inX = p[0] >= box.x - 1 && p[0] <= box.x + box.w + 1;
  const inY = p[1] >= box.y - 1 && p[1] <= box.y + box.h + 1;
  return inX && inY && (nearX || nearY);
};
for (const [from, to] of edges) {
  const pts = edgePoints(from, to);
  if (!onBorder(pts[0], boxes.get(from))) problems.push(`edge ${from}->${to} start off border`);
  if (!onBorder(pts[pts.length - 1], boxes.get(to))) problems.push(`edge ${from}->${to} end off border`);
}

const uniq = [...new Set(problems)];
if (uniq.length) {
  console.error(`SELF-CHECK FAILED (${uniq.length})`);
  for (const p of uniq.slice(0, 20)) console.error(" -", p);
  process.exit(1);
}

const doc = {
  type: "excalidraw",
  version: 2,
  source: "https://excalidraw.com",
  elements,
  appState: { gridSize: null, viewBackgroundColor: "#ffffff" },
  files: {},
};
writeFileSync(`${OUT_DIR}/zmem-lifecycle.excalidraw`, `${JSON.stringify(doc, null, 2)}\n`, "utf8");

/* ---------- svg ---------- */
const esc = (s) =>
  String(s).replace(/&/g, "&amp;").replace(/</g, "&lt;").replace(/>/g, "&gt;").replace(/"/g, "&quot;");

const rnd = (seed) => {
  const x = Math.sin(seed * 127.1) * 43758.5453;
  return x - Math.floor(x);
};
const jit = (seed, amount) => (rnd(seed) - 0.5) * 2 * amount;

let seed = 1;
const nextSeed = () => (seed += 13.37);

function roughSegment(x1, y1, x2, y2, amp = 0.9) {
  const s = nextSeed();
  const dx = x2 - x1;
  const dy = y2 - y1;
  const c1x = x1 + dx * 0.33 + jit(s, amp);
  const c1y = y1 + dy * 0.33 + jit(s + 1, amp);
  const c2x = x1 + dx * 0.66 + jit(s + 2, amp);
  const c2y = y1 + dy * 0.66 + jit(s + 3, amp);
  return `C${c1x.toFixed(1)} ${c1y.toFixed(1)}, ${c2x.toFixed(1)} ${c2y.toFixed(1)}, ${x2.toFixed(1)} ${y2.toFixed(1)}`;
}

function roughRectPath(x, y, w, h, r) {
  const s = nextSeed();
  const j = (i) => jit(s + i, 0.8);
  const x2 = x + w;
  const y2 = y + h;
  const rr = Math.min(r, w / 2, h / 2);
  return [
    `M${(x + rr + j(1)).toFixed(1)} ${(y + j(2)).toFixed(1)}`,
    roughSegment(x + rr, y, x2 - rr, y, 0.7),
    `Q${(x2 + j(3)).toFixed(1)} ${(y + j(4)).toFixed(1)} ${(x2 + j(5)).toFixed(1)} ${(y + rr + j(6)).toFixed(1)}`,
    roughSegment(x2, y + rr, x2, y2 - rr, 0.7),
    `Q${(x2 + j(7)).toFixed(1)} ${(y2 + j(8)).toFixed(1)} ${(x2 - rr + j(9)).toFixed(1)} ${(y2 + j(10)).toFixed(1)}`,
    roughSegment(x2 - rr, y2, x + rr, y2, 0.7),
    `Q${(x + j(11)).toFixed(1)} ${(y2 + j(12)).toFixed(1)} ${(x + j(13)).toFixed(1)} ${(y2 - rr + j(14)).toFixed(1)}`,
    roughSegment(x, y2 - rr, x, y + rr, 0.7),
    `Q${(x + j(15)).toFixed(1)} ${(y + j(16)).toFixed(1)} ${(x + rr + j(17)).toFixed(1)} ${(y + j(18)).toFixed(1)}`,
    "Z",
  ].join(" ");
}

const roughPolyline = (pts) => {
  let d = `M${pts[0][0].toFixed(1)} ${pts[0][1].toFixed(1)}`;
  for (let i = 0; i < pts.length - 1; i += 1) {
    d += ` ${roughSegment(pts[i][0], pts[i][1], pts[i + 1][0], pts[i + 1][1])}`;
  }
  return d;
};

const arrowHead = (pts) => {
  const tip = pts[pts.length - 1];
  const prev = pts[pts.length - 2];
  const ang = Math.atan2(tip[1] - prev[1], tip[0] - prev[0]);
  const len = 11;
  const spread = 0.42;
  const a1 = [tip[0] - Math.cos(ang - spread) * len, tip[1] - Math.sin(ang - spread) * len];
  const a2 = [tip[0] - Math.cos(ang + spread) * len, tip[1] - Math.sin(ang + spread) * len];
  return [
    `M${a1[0].toFixed(1)} ${a1[1].toFixed(1)} L${tip[0].toFixed(1)} ${tip[1].toFixed(1)}`,
    `M${a2[0].toFixed(1)} ${a2[1].toFixed(1)} L${tip[0].toFixed(1)} ${tip[1].toFixed(1)}`,
  ];
};

const FONT_STACK =
  'Excalifont, Xiaolai, "Comic Sans MS", "Segoe Print", "Microsoft YaHei", "PingFang SC", "Noto Sans CJK SC", sans-serif';
const pad = 30;
const W = LANE_L + LANE_W + 40 + pad * 2;
const H = 960 + pad * 2;
const svg = [];
svg.push(
  `<svg xmlns="http://www.w3.org/2000/svg" viewBox="${-pad} ${-pad} ${W} ${H}" width="${W}" height="${H}" role="img" aria-label="zmem 记忆生命周期">`,
);
svg.push(`<rect x="${-pad}" y="${-pad}" width="${W}" height="${H}" fill="#ffffff"/>`);
svg.push(`<g font-family='${FONT_STACK}' stroke-linecap="round">`);

for (const lane of lanes) {
  svg.push(`<path d="${roughRectPath(LANE_L, lane.y, LANE_W, lane.h, 0)}" fill="${GROUP_FILL}" stroke="none"/>`);
  svg.push(
    `<path d="${roughRectPath(LANE_L, lane.y, LANE_W, lane.h, 0)}" fill="none" stroke="${GROUP_STROKE}" stroke-width="1"/>`,
  );
  svg.push(`<text x="${LANE_L + 16}" y="${lane.y + 26}" font-size="16" fill="#495057">${esc(lane.label)}</text>`);
}

for (const [from, to, kind] of edges) {
  const pts = edgePoints(from, to);
  const k = KIND[kind];
  svg.push(
    `<path d="${roughPolyline(pts)}" fill="none" stroke="${k.color}" stroke-width="${k.width}"${k.dash ? ` stroke-dasharray="${k.dash}"` : ""}/>`,
  );
  for (const head of arrowHead(pts)) {
    svg.push(`<path d="${head}" fill="none" stroke="${k.color}" stroke-width="${k.width}"/>`);
  }
}

for (const box of boxes.values()) {
  const fill = FILL[box.kind] || "#ffffff";
  const r = Math.round(box.h * 0.26);
  svg.push(`<path d="${roughRectPath(box.x, box.y, box.w, box.h, r)}" fill="${fill}" fill-opacity="0.6" stroke="none"/>`);
  svg.push(`<path d="${roughRectPath(box.x, box.y, box.w, box.h, r)}" fill="none" stroke="${INK}" stroke-width="2"/>`);

  const nameLines = wrapCJK(box.name, box.w - 28, NAME_SIZE);
  const detailLines = wrapCJK(box.detail, box.w - 28, DETAIL_SIZE);
  const nameH = nameLines.length * NAME_SIZE * 1.25;
  const detailH = detailLines.length * DETAIL_SIZE * 1.25;
  const top = box.y + (box.h - (nameH + 4 + detailH)) / 2;
  nameLines.forEach((line, i) => {
    svg.push(
      `<text x="${box.x + box.w / 2}" y="${(top + (i + 1) * NAME_SIZE * 1.25 - 4).toFixed(1)}" font-size="${NAME_SIZE}" fill="${INK}" text-anchor="middle">${esc(line)}</text>`,
    );
  });
  detailLines.forEach((line, i) => {
    svg.push(
      `<text x="${box.x + box.w / 2}" y="${(top + nameH + 4 + (i + 1) * DETAIL_SIZE * 1.25 - 3).toFixed(1)}" font-size="${DETAIL_SIZE}" fill="#495057" text-anchor="middle">${esc(line)}</text>`,
    );
  });
}

svg.push(`<text x="24" y="56" font-size="32" fill="${INK}">${esc("一条长提示词的一生：捕获 → 落库 → 召回 → 消亡")}</text>`);
svg.push(
  `<text x="24" y="88" font-size="16" fill="#495057">${esc("橙色 = 写入链路 · 绿色 = 读取链路 · 红色 = 生命周期终点 · 虚线 = 归档逃生")}</text>`,
);
svg.push(
  `<text x="24" y="${H - pad - 6}" font-size="15" fill="#495057">${esc(
    "物理删除只发生在 purge；衰减是查询期打分、不改库。新增过程层：runs · run_steps · artifacts（30 天）· retro（episodic 汇总）· failures lane（不索引）。",
  )}</text>`,
);
svg.push(`</g></svg>`);
writeFileSync(`${OUT_DIR}/zmem-lifecycle.svg`, `${svg.join("\n")}\n`, "utf8");

console.log(`OK elements=${elements.length} nodes=${boxes.size} edges=${edges.length}`);
