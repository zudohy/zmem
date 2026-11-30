// Regenerates docs/diagrams/zmem-architecture-v5.1-20261127.{excalidraw,svg}.
//
//   bun scripts/architecture-diagram-v5.mjs
//
// V5 design diagram: the current (V4.3-era) architecture as the baseline, with
// the six V5 modification points marked by bottom-right corner tags:
//   orange tag "S# 改"  = modified component (S1 S2 S4 S5 S6)
//   green  box + tag    = new component   (S3 observation channel)
// Style follows the excalix export like scripts/architecture-diagram.mjs:
// hand-drawn cubic paths, Excalifont-first stack, #f8f9fa group panels,
// open-V arrowheads, 8/10 dash for optional/sleep-time edges. Text is measured
// per glyph (CJK = 1em, Latin = 0.58em). The script refuses to write a scene
// when ids or bindings dangle, two cards overlap, a connector crosses a card,
// an endpoint sits off a border, a tag collides, or text does not fit.
import { writeFileSync } from "node:fs";
import { dirname, join } from "node:path";
import { fileURLToPath } from "node:url";

const HERE = dirname(fileURLToPath(import.meta.url));
const OUT_DIR = join(HERE, "..", "docs", "diagrams");
const COLS = [250, 500, 750, 1000];
const BOX_W = 210;
const BOX_H = 78;
const LANE_L = 60;
const LANE_W = 1230;
const INK = "#1e1e1e";
const GROUP_STROKE = "#868e96";
const GROUP_FILL = "#f8f9fa";

// V5 marks
const MARK_STROKE = "#e8590c";
const MARK_FILL = "#ffe8cc";
const MARK_TEXT = "#d9480f";
const NEW_STROKE = "#2f9e44";
const NEW_FILL = "#d3f9d8";
const NEW_TEXT = "#2b8a3e";

const FILL = {
  client: "#a5d8ff",
  adapter: "#99e9f2",
  transport: "#d0bfff",
  daemon: "#ffc9c9",
  write: "#ffec99",
  read: "#b2f2bb",
  store: "#ffd8a8",
  ops: "#eebefa",
  settle: "#e9ecef",
  v5new: NEW_FILL,
};

const lanes = [
  { id: "gA", y: 110, h: 132, label: "客户端", kind: "client" },
  { id: "gB", y: 262, h: 132, label: "接入层", kind: "adapter" },
  { id: "gC", y: 414, h: 132, label: "传输", kind: "transport" },
  { id: "gD", y: 566, h: 246, label: "守护进程", kind: "daemon" },
  { id: "gE", y: 832, h: 132, label: "写入流水线", kind: "write" },
  { id: "gF", y: 984, h: 132, label: "读取链路", kind: "read" },
  { id: "gG", y: 1136, h: 132, label: "存储", kind: "store" },
  { id: "gH", y: 1288, h: 132, label: "整理层（V4.3 基线）", kind: "settle" },
  { id: "gI", y: 1440, h: 132, label: "运维", kind: "ops" },
  { id: "gJ", y: 1592, h: 200, label: "V5 修改点图例", kind: "settle" },
];

// id, 名称, 细节, 泳道, 列, 行, 宽, kind, 虚线?, mark?
const nodes = [
  ["hostV1", "OpenCode 宿主 V1", "插件入口 \".\"", "gA", 0, 0, 0, "client"],
  ["hostV2", "OpenCode 宿主 V2", "插件入口 \"./server\"", "gA", 1, 0, 0, "client"],
  ["cli", "zmem 命令行", "单个 Go 二进制", "gA", 2, 0, 0, "client"],
  ["mcpClient", "MCP 客户端", "任意宿主", "gA", 3, 0, 0, "client"],

  ["plugin", "OpenCode 插件", "工具 · 钩子 · 队列分级", "gB", 0, 0, 0, "adapter"],
  ["cliCmds", "命令行子命令", "add · search · doctor", "gB", 1, 0, 0, "adapter"],
  ["mcpStdio", "MCP stdio 桥", "JSON-RPC", "gB", 2, 0, 0, "adapter"],
  ["uiProxy", "UI 代理", "只读观察台 · 注入令牌", "gB", 3, 0, 0, "adapter"],

  ["runtime", "runtime.json", "地址 + 各 agent 令牌", "gC", 0, 0, 0, "transport"],
  ["http", "HTTP /v1", "本机明文 · 远程 TLS", "gC", 1, 0, 0, "transport"],

  ["router", "路由 + 鉴权 + 处理器", "令牌 → agent → 命名空间", "gD", 0, 0, 460, "daemon"],
  ["llm", "LLM 抽取器", "可选（--llm）", "gD", 3, 0, 0, "optional", true],
  ["writeH", "写入处理器", "atoms · events · runs", "gD", 0, 1, 0, "daemon"],
  ["watcher", "观察通道 watcher", "类型枚举探针 · 同值=验证/新值=替代", "gD", 1, 1, 0, "v5new", false, { tag: "S3", label: "新增" }],
  ["readH", "读取处理器", "search · context", "gD", 2, 1, 0, "daemon"],

  ["admission", "准入", "幂等校验", "gE", 0, 0, 0, "write"],
  ["redaction", "脱敏", "密钥模式匹配", "gE", 1, 0, 0, "write"],
  ["atomizer", "原子化 + 归一化", "claim · 实体 · 证据 · fact_class", "gE", 2, 0, 0, "write", false, { tag: "S1", label: "改" }],
  ["commit", "提交", "去重 · 单值谓词槽位替代", "gE", 3, 0, 0, "write", false, { tag: "S2", label: "改" }],

  ["retr", "检索通道", "FTS5 BM25 · 实体图", "gF", 0, 0, 0, "read"],
  ["rrf", "RRF 融合", "排名合并", "gF", 1, 0, 0, "read"],
  ["decay", "时间衰减", "半衰期 + 查询期派生陈旧度", "gF", 2, 0, 0, "read", false, { tag: "S4", label: "改" }],
  ["context", "上下文装配", "预算 · 围栏 · 信源与陈旧度标注", "gF", 3, 0, 0, "read", false, { tag: "S5", label: "改" }],

  ["store", "SQLite（WAL）存储", "zmem.db · atoms · entities · FTS5 · runs · steps · 槽位 valid_to · verified_at", "gG", 0, 0, 960, "store"],

  ["engine", "Procedural Engine", "MINE→INDUCE→VERIFY", "gH", 0, 0, 0, "settle"],
  ["dedup", "Semantic Dedup L4", "聚类 >0.90 → 合并", "gH", 1, 0, 0, "settle"],
  ["skillrev", "Skill Revision", "PEMS 重评 · superseded", "gH", 2, 0, 0, "settle"],
  ["traceAPI", "trace API", "/v1/trace/{atom-id}", "gH", 3, 0, 0, "settle"],

  ["ops", "运维", "doctor 新鲜度审计 · prune --stale · .mem 导出/导入 · 备份", "gI", 0, 0, 960, "ops", false, { tag: "S6", label: "改" }],
];

const laneMap = new Map(lanes.map((l) => [l.id, l]));
const boxes = new Map();
for (const [id, name, detail, laneId, col, row, width, kind, dashed, mark] of nodes) {
  const lane = laneMap.get(laneId);
  const wide = width && width > BOX_W;
  boxes.set(id, {
    id,
    name,
    detail,
    laneId,
    kind,
    dashed: Boolean(dashed),
    mark: mark || null,
    x: wide ? COLS[0] : COLS[col],
    y: lane.y + (row === 1 ? 148 : 40),
    w: wide ? width : BOX_W,
    h: BOX_H,
  });
}

const edges = [
  ["hostV1", "plugin", "call"],
  ["hostV2", "plugin", "call"],
  ["cli", "cliCmds", "call"],
  ["mcpClient", "mcpStdio", "call"],
  ["uiProxy", "http", "call"],

  ["plugin", "runtime", "call"],
  ["cliCmds", "runtime", "call"],
  ["mcpStdio", "runtime", "call"],
  ["runtime", "http", "call"],

  ["http", "router", "call"],
  ["router", "writeH", "call"],
  ["router", "readH", "call"],
  ["router", "llm", "dash"],
  ["llm", "atomizer", "dash"],

  ["watcher", "admission", "call"],
  ["writeH", "admission", "call"],
  ["admission", "redaction", "call"],
  ["redaction", "atomizer", "call"],
  ["atomizer", "commit", "call"],

  ["readH", "retr", "call"],
  ["retr", "rrf", "call"],
  ["rrf", "decay", "call"],
  ["decay", "context", "call"],

  ["retr", "store", "call"],
  ["commit", "store", "call"],

  ["store", "engine", "dash"],
  ["store", "dedup", "dash"],
  ["store", "skillrev", "dash"],
  ["store", "traceAPI", "dash"],
  ["store", "ops", "dash"],
];

const KIND = {
  call: { width: 2, dash: "" },
  dash: { width: 2.5, dash: "8 10" },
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

// llm sits above the empty gD row1 col3 slot; dive through it, cross the
// gD/gE lane gap, then drop into the atomizer top.
function llmToAtomizer(a, b) {
  const gapY = 822;
  return [
    [a.x + a.w / 2, a.y + a.h],
    [a.x + a.w / 2, gapY],
    [b.x + b.w / 2, gapY],
    [b.x + b.w / 2, b.y],
  ];
}

// readH escapes right past the empty col3 slot, drops through the gE/gF gap,
// then runs left to enter retr from the top.
function readHToRetr(a, b) {
  const corridor = 1262;
  const gapY = 970;
  return [
    [a.x + a.w, a.y + a.h / 2],
    [corridor, a.y + a.h / 2],
    [corridor, gapY],
    [b.x + b.w / 2, gapY],
    [b.x + b.w / 2, b.y],
  ];
}

// commit drops below the write lane, takes the right corridor past the read
// lane, then enters the store top from the strip above it.
function commitToStore(a, b) {
  const corridor = 1245;
  const gapY = 968;
  const stripY = 1148;
  return [
    [a.x + a.w / 2, a.y + a.h],
    [a.x + a.w / 2, gapY],
    [corridor, gapY],
    [corridor, stripY],
    [1150, stripY],
    [1150, b.y],
  ];
}

// store to ops: right corridor again, past the settlement lane boxes.
function storeToOps(a, b) {
  const corridor = 1245;
  const gapY = 1270;
  const stripY = 1460;
  return [
    [1150, a.y + a.h],
    [1150, gapY],
    [corridor, gapY],
    [corridor, stripY],
    [1150, stripY],
    [1150, b.y],
  ];
}

const CUSTOM = {
  "llm->atomizer": llmToAtomizer,
  "readH->retr": readHToRetr,
  "commit->store": commitToStore,
  "store->ops": storeToOps,
};
const edgePoints = (from, to) => {
  const custom = CUSTOM[`${from}->${to}`];
  const a = boxes.get(from);
  const b = boxes.get(to);
  return custom ? custom(a, b) : route(a, b);
};

/* ---------- text metrics (CJK aware) ---------- */
const isWide = (cp) =>
  cp >= 0x1100 &&
  (cp <= 0x115f ||
    cp === 0x2329 ||
    cp === 0x232a ||
    (cp >= 0x2e80 && cp <= 0xa4cf) ||
    (cp >= 0xac00 && cp <= 0xd7a3) ||
    (cp >= 0xf900 && cp <= 0xfaff) ||
    (cp >= 0xfe30 && cp <= 0xfe6f) ||
    (cp >= 0xff00 && cp <= 0xff60) ||
    (cp >= 0xffe0 && cp <= 0xffe6) ||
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
const CHIP_SIZE = 13;
const CHIP_H = 24;
const chipW = (label) => (label.length > 1 ? 76 : 56);
const chipRect = (box) => {
  const w = chipW(box.mark.label);
  return {
    x: box.x + box.w - w - 2,
    y: box.y + box.h - 12,
    w,
    h: CHIP_H,
    text: `${box.mark.tag} ${box.mark.label}`,
    isNew: box.mark.label === "新增",
  };
};

/* ---------- excalidraw scene ---------- */
let nonce = 17;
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
      width: 300,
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

const TITLE = "zmem V5.1 架构：断言-现实同步（终版 · 五轮自检收敛）";
const SUBTITLE = "橙色角标 = 修改点 · 绿色 = 新增 · 实线 = 调用 · 虚线 = sleep-time · 效度与衰减同为查询期分数";
elements.push(
  base("title", "text", 24, 24, {
    width: 1100,
    height: 44,
    strokeColor: INK,
    fontSize: 32,
    fontFamily: 1,
    text: TITLE,
    textAlign: "left",
    verticalAlign: "middle",
    containerId: null,
    originalText: TITLE,
    autoResize: true,
    lineHeight: 1.25,
  }),
);
elements.push(
  base("subtitle", "text", 24, 78, {
    width: 1100,
    height: 24,
    strokeColor: "#495057",
    fontSize: 16,
    fontFamily: 1,
    text: SUBTITLE,
    textAlign: "left",
    verticalAlign: "middle",
    containerId: null,
    originalText: SUBTITLE,
    autoResize: true,
    lineHeight: 1.25,
  }),
);

const chips = [];
for (const box of boxes.values()) {
  const fill = FILL[box.kind] || "#ffffff";
  const marked = Boolean(box.mark);
  const stroke = box.kind === "v5new" ? NEW_STROKE : marked ? MARK_STROKE : INK;
  const nameLines = wrapCJK(box.name, box.w - 28, NAME_SIZE);
  const detailLines = wrapCJK(box.detail, box.w - 28, DETAIL_SIZE);
  const gid = `grp_${box.id}`;
  elements.push(
    base(box.id, "rectangle", box.x, box.y, {
      width: box.w,
      height: box.h,
      strokeColor: stroke,
      backgroundColor: box.dashed ? "transparent" : fill,
      strokeWidth: box.dashed ? 2.5 : marked ? 2.5 : 2,
      strokeStyle: box.dashed ? "dashed" : "solid",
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
  if (marked) {
    const c = chipRect(box);
    chips.push({ ...c, host: box.id });
    const cgid = `grp_chip_${box.id}`;
    elements.push(
      base(`chip_${box.id}`, "rectangle", c.x, c.y, {
        width: c.w,
        height: c.h,
        strokeColor: c.isNew ? NEW_STROKE : MARK_STROKE,
        backgroundColor: c.isNew ? NEW_FILL : MARK_FILL,
        strokeWidth: 1.5,
        roundness: { type: 3 },
        groupIds: [cgid],
      }),
    );
    elements.push(
      base(`chip_t_${box.id}`, "text", c.x + 4, c.y + 4, {
        width: c.w - 8,
        height: 17,
        strokeColor: c.isNew ? NEW_TEXT : MARK_TEXT,
        fontSize: CHIP_SIZE,
        fontFamily: 1,
        text: c.text,
        textAlign: "center",
        verticalAlign: "middle",
        containerId: null,
        originalText: c.text,
        autoResize: true,
        lineHeight: 1.25,
        groupIds: [cgid],
      }),
    );
  }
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
      strokeColor: INK,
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

/* legend */
const LEGEND_TITLE = "V5.1 修改点图例（基线 = V4.3 · 五轮自检收敛后终版）";
const LEGEND_LINES = [
  "S1 事实双类：state / evergreen 分类，state 封顶 importance 0.69（原子化）",
  "S2 槽位替代：谓词单值即替代（不看分类）；同档 newest-wins，跨档矛盾共存+围栏（提交）",
  "S3 观察通道【新增】：类型枚举探针；同值=验证事件，新值=替代事件（守护进程）",
  "S4 陈旧度：查询期派生 (now−verified_at)/horizon，与 decay 同构、零写入（读取链路）",
  "S5 信源呈现：[日期·信源·已证实/超龄/协同] 围栏；协同需跨会话独立（上下文装配）",
  "S6 新鲜度审计：doctor 报超龄槽位与矛盾对 · prune --stale 留存线 180d（运维）",
  "写入面仅替代/验证两种；TTL 三态已在第 4 轮自检废除，改为查询期派生（整理层为 V4.3 基线）",
];
const legendBox = { x: COLS[0], y: 1632, w: 960, h: 150 };
elements.push(
  base("legend", "rectangle", legendBox.x, legendBox.y, {
    width: legendBox.w,
    height: legendBox.h,
    strokeColor: GROUP_STROKE,
    backgroundColor: "#ffffff",
    strokeWidth: 1,
    roundness: { type: 3 },
  }),
);
elements.push(
  base("legend_title", "text", legendBox.x + 16, legendBox.y + 12, {
    width: 800,
    height: 20,
    strokeColor: INK,
    fontSize: 16,
    fontFamily: 1,
    text: LEGEND_TITLE,
    textAlign: "left",
    verticalAlign: "top",
    containerId: null,
    originalText: LEGEND_TITLE,
    autoResize: true,
    lineHeight: 1.25,
  }),
);
elements.push(
  base("legend_body", "text", legendBox.x + 16, legendBox.y + 36, {
    width: legendBox.w - 32,
    height: LEGEND_LINES.length * 14 * 1.25,
    strokeColor: "#495057",
    fontSize: 14,
    fontFamily: 1,
    text: LEGEND_LINES.join("\n"),
    textAlign: "left",
    verticalAlign: "top",
    containerId: null,
    originalText: LEGEND_LINES.join("\n"),
    autoResize: true,
    lineHeight: 1.25,
  }),
);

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

// chips: never touch another box, never touch another chip, stay in the lane.
for (const c of chips) {
  const host = boxes.get(c.host);
  for (const box of boxList) {
    if (box.id === c.host) continue;
    if (c.x < box.x + box.w && c.x + c.w > box.x && c.y < box.y + box.h && c.y + c.h > box.y) {
      problems.push(`chip ${c.host} hits box ${box.id}`);
    }
  }
  for (const o of chips) {
    if (o.host === c.host) continue;
    if (c.x < o.x + o.w && c.x + c.w > o.x && c.y < o.y + o.h && c.y + c.h > o.y) {
      problems.push(`chip ${c.host} hits chip ${o.host}`);
    }
  }
  const lane = laneMap.get(host.laneId);
  if (c.y + c.h > lane.y + lane.h) problems.push(`chip ${c.host} overflows lane`);
  if (c.x + c.w > LANE_L + LANE_W) problems.push(`chip ${c.host} overflows lane width`);
}

const obstacles = [
  ...boxList.map((b) => ({ id: b.id, x: b.x, y: b.y, w: b.w, h: b.h, chip: false })),
  ...chips.map((c) => ({ id: `chip_${c.host}`, x: c.x, y: c.y, w: c.w, h: c.h, chip: true })),
];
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
      for (const box of obstacles) {
        if (!box.chip && (box.id === from || box.id === to)) continue;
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
  if (box.y + box.h > lane.y + lane.h - 6) problems.push(`card overflows group ${box.id}`);
  if (box.y < lane.y + 34) problems.push(`card hits group label ${box.id}`);
}
for (const c of chips) {
  const w = measure(c.text, CHIP_SIZE);
  if (w > c.w - 8) problems.push(`chip text overflow ${c.host} (${Math.round(w)})`);
}
for (const line of LEGEND_LINES) {
  const w = measure(line, 14);
  if (w > legendBox.w - 40) problems.push(`legend line overflow (${Math.round(w)}): ${line.slice(0, 18)}`);
}
if (legendBox.y + legendBox.h > laneMap.get("gJ").y + laneMap.get("gJ").h) {
  problems.push("legend overflows its lane");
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
  for (const p of uniq.slice(0, 30)) console.error(" -", p);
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
writeFileSync(`${OUT_DIR}/zmem-architecture-v5.1-20261127.excalidraw`, `${JSON.stringify(doc, null, 2)}\n`, "utf8");

/* ---------- svg: hand-drawn paths like an excalidraw export ---------- */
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

function roughPolyline(pts) {
  let d = `M${pts[0][0].toFixed(1)} ${pts[0][1].toFixed(1)}`;
  for (let i = 0; i < pts.length - 1; i += 1) {
    d += ` ${roughSegment(pts[i][0], pts[i][1], pts[i + 1][0], pts[i + 1][1])}`;
  }
  return d;
}

function arrowHead(pts) {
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
}

const FONT_STACK =
  'Excalifont, Xiaolai, "Comic Sans MS", "Segoe Print", "Microsoft YaHei", "PingFang SC", "Noto Sans CJK SC", sans-serif';
const pad = 30;
const W = LANE_L + LANE_W + 40 + pad * 2;
const H = 1792 + pad * 2;
const svg = [];
svg.push(
  `<svg xmlns="http://www.w3.org/2000/svg" viewBox="${-pad} ${-pad} ${W} ${H}" width="${W}" height="${H}" role="img" aria-label="zmem V5 架构图（修改点标记）">`,
);
svg.push(`<rect x="${-pad}" y="${-pad}" width="${W}" height="${H}" fill="#ffffff"/>`);
svg.push(`<g font-family='${FONT_STACK}' stroke-linecap="round">`);

for (const lane of lanes) {
  svg.push(`<path d="${roughRectPath(LANE_L, lane.y, LANE_W, lane.h, 0)}" fill="${GROUP_FILL}" stroke="none"/>`);
  svg.push(`<path d="${roughRectPath(LANE_L, lane.y, LANE_W, lane.h, 0)}" fill="none" stroke="${GROUP_STROKE}" stroke-width="1"/>`);
  svg.push(
    `<text x="${LANE_L + 16}" y="${lane.y + 24}" font-size="16" fill="#495057">${esc(lane.label)}</text>`,
  );
}

for (const box of boxes.values()) {
  const fill = FILL[box.kind] || "#ffffff";
  const marked = Boolean(box.mark);
  const stroke = box.kind === "v5new" ? NEW_STROKE : marked ? MARK_STROKE : INK;
  const r = Math.round(box.h * 0.28);
  if (!box.dashed) {
    svg.push(`<path d="${roughRectPath(box.x, box.y, box.w, box.h, r)}" fill="${fill}" stroke="none"/>`);
  }
  svg.push(
    `<path d="${roughRectPath(box.x, box.y, box.w, box.h, r)}" fill="none" stroke="${stroke}" stroke-width="${box.dashed ? 2.5 : marked ? 2.5 : 2}"${box.dashed ? ' stroke-dasharray="8 10"' : ""}/>`,
  );
}

for (const [from, to, kind] of edges) {
  const pts = edgePoints(from, to);
  const k = KIND[kind];
  svg.push(
    `<path d="${roughPolyline(pts)}" fill="none" stroke="${INK}" stroke-width="${k.width}"${k.dash ? ` stroke-dasharray="${k.dash}"` : ""}/>`,
  );
  for (const head of arrowHead(pts)) {
    svg.push(`<path d="${head}" fill="none" stroke="${INK}" stroke-width="${k.width}"/>`);
  }
}

for (const box of boxes.values()) {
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

for (const c of chips) {
  const stroke = c.isNew ? NEW_STROKE : MARK_STROKE;
  const fill = c.isNew ? NEW_FILL : MARK_FILL;
  const color = c.isNew ? NEW_TEXT : MARK_TEXT;
  svg.push(`<path d="${roughRectPath(c.x, c.y, c.w, c.h, 7)}" fill="${fill}" stroke="none"/>`);
  svg.push(`<path d="${roughRectPath(c.x, c.y, c.w, c.h, 7)}" fill="none" stroke="${stroke}" stroke-width="1.5"/>`);
  svg.push(
    `<text x="${(c.x + c.w / 2).toFixed(1)}" y="${(c.y + 17).toFixed(1)}" font-size="${CHIP_SIZE}" fill="${color}" text-anchor="middle">${esc(c.text)}</text>`,
  );
}

svg.push(`<path d="${roughRectPath(legendBox.x, legendBox.y, legendBox.w, legendBox.h, 8)}" fill="#ffffff" stroke="none"/>`);
svg.push(`<path d="${roughRectPath(legendBox.x, legendBox.y, legendBox.w, legendBox.h, 8)}" fill="none" stroke="${GROUP_STROKE}" stroke-width="1"/>`);
svg.push(
  `<text x="${legendBox.x + 16}" y="${legendBox.y + 30}" font-size="16" fill="${INK}">${esc(LEGEND_TITLE)}</text>`,
);
LEGEND_LINES.forEach((line, i) => {
  svg.push(
    `<text x="${legendBox.x + 16}" y="${(legendBox.y + 54 + i * 17.5).toFixed(1)}" font-size="14" fill="#495057">${esc(line)}</text>`,
  );
});

svg.push(`<text x="24" y="56" font-size="32" fill="${INK}">${esc(TITLE)}</text>`);
svg.push(`<text x="24" y="88" font-size="16" fill="#495057">${esc(SUBTITLE)}</text>`);
svg.push(`</g></svg>`);
writeFileSync(`${OUT_DIR}/zmem-architecture-v5.1-20261127.svg`, `${svg.join("\n")}\n`, "utf8");

console.log(`OK elements=${elements.length} nodes=${boxes.size} edges=${edges.length} chips=${chips.length}`);
