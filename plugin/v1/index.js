// src/hooks.ts
import { createHash as createHash2 } from "node:crypto";

// src/runtime.ts
import { readFile as readFile2 } from "node:fs/promises";
import { homedir } from "node:os";
import { join as join2 } from "node:path";

// src/spool.ts
import { appendFile, mkdir, readFile, rename, rm } from "node:fs/promises";
import { join } from "node:path";
var spoolName = "plugin-spool.jsonl";
var spoolLimit = 500;
function spoolPath(home) {
  return join(home, spoolName);
}
async function spoolPush(home, entry) {
  try {
    await mkdir(home, { recursive: true });
    await appendFile(spoolPath(home), JSON.stringify(entry) + `
`, "utf8");
  } catch {}
}
async function spoolDrain(home) {
  let raw;
  try {
    raw = await readFile(spoolPath(home), "utf8");
  } catch {
    return [];
  }
  const entries = [];
  for (const line of raw.split(`
`)) {
    if (!line.trim())
      continue;
    try {
      entries.push(JSON.parse(line));
    } catch {}
    if (entries.length >= spoolLimit)
      break;
  }
  return entries;
}
async function spoolReplace(home, entries) {
  const path = spoolPath(home);
  if (entries.length === 0) {
    await rm(path, { force: true });
    return;
  }
  const tmp = path + ".tmp";
  await writeEntries(tmp, entries);
  await rename(tmp, path);
}
async function writeEntries(path, entries) {
  const lines = entries.map((entry) => JSON.stringify(entry)).join(`
`) + `
`;
  await rm(path, { force: true });
  await appendFile(path, lines, "utf8");
}

// src/runtime.ts
var REQUEST_TIMEOUT_MS = 5000;
var DEFAULT_MEMORY_HOME = ".zmem";
var RUNTIME_FILE = "runtime.json";

class MemoryPluginError extends Error {
  code;
  status;
  daemonCode;
  constructor(code, message, details = {}) {
    super(message);
    this.name = "MemoryPluginError";
    this.code = code;
    this.status = details.status;
    this.daemonCode = details.daemonCode;
  }
}
function isRecord(value) {
  return typeof value === "object" && value !== null && !Array.isArray(value);
}
function memoryHome(env = process.env) {
  const configured = env.ZMEM_HOME?.trim() || env.MEM_HOME?.trim() || env.MEMORY_HOME?.trim();
  return configured ? configured : join2(homedir(), DEFAULT_MEMORY_HOME);
}
function isAbsoluteHttpUrl(value) {
  return /^https?:\/\/[^/]/i.test(value);
}
function pickAgentToken(agents, agentName) {
  const requested = typeof agentName === "string" ? agentName.trim() : "";
  if (requested) {
    const selected = agents[requested];
    if (typeof selected === "string" && selected.trim())
      return selected.trim();
  }
  const main = typeof agents.main === "string" ? agents.main.trim() : "";
  if (main)
    return main;
  for (const value of Object.values(agents)) {
    if (typeof value === "string" && value.trim())
      return value.trim();
  }
  return "";
}
async function readRuntime(env = process.env, agentName) {
  const home = memoryHome(env);
  const path = join2(home, RUNTIME_FILE);
  let raw;
  try {
    raw = await readFile2(path, "utf8");
  } catch {
    throw new MemoryPluginError("runtime_unavailable", "memory runtime.json is unavailable");
  }
  let decoded;
  try {
    decoded = JSON.parse(raw);
  } catch {
    throw new MemoryPluginError("runtime_unavailable", "memory runtime.json is invalid");
  }
  if (!isRecord(decoded)) {
    throw new MemoryPluginError("runtime_unavailable", "memory runtime.json is invalid");
  }
  const url = typeof decoded.url === "string" ? decoded.url.trim() : "";
  const legacyAddr = typeof decoded.addr === "string" ? decoded.addr.trim() : "";
  const addr = isAbsoluteHttpUrl(url) ? url : legacyAddr;
  if (!addr) {
    throw new MemoryPluginError("runtime_unavailable", "memory runtime.json has no daemon address");
  }
  const agents = isRecord(decoded.agents) ? decoded.agents : {};
  const token = pickAgentToken(agents, agentName);
  if (!token) {
    throw new MemoryPluginError("runtime_unavailable", "memory runtime.json has no agent token");
  }
  return { home, addr, token };
}
function baseUrl(addr) {
  const trimmed = addr.replace(/\/+$/, "");
  return /^https?:\/\//i.test(trimmed) ? trimmed : `http://${trimmed}`;
}
function parseJson(text) {
  try {
    return JSON.parse(text);
  } catch {
    return;
  }
}
function safeDaemonMessage(value) {
  if (typeof value !== "string")
    return;
  const message = value.trim();
  return message ? message.slice(0, 200) : undefined;
}
async function request(options, agentName) {
  const runtime = await readRuntime(process.env, agentName);
  const headers = {
    Accept: "application/json",
    Authorization: `Bearer ${runtime.token}`
  };
  const init = {
    method: options.method,
    headers,
    signal: options.signal ?? AbortSignal.timeout(REQUEST_TIMEOUT_MS)
  };
  if (options.body !== undefined) {
    headers["Content-Type"] = "application/json";
    init.body = JSON.stringify(options.body);
  }
  let response;
  let lastError;
  for (let attempt = 0;attempt < 2; attempt += 1) {
    try {
      response = await fetch(`${baseUrl(runtime.addr)}${options.path}`, init);
      lastError = undefined;
      break;
    } catch (error) {
      lastError = error;
    }
  }
  if (response === undefined) {
    await spoolPush(runtime.home, {
      method: options.method,
      path: options.path,
      body: options.body,
      queued_at: Date.now()
    });
    throw new MemoryPluginError("daemon_unavailable", "memory daemon is unavailable");
  }
  await spoolFlush(runtime);
  let text;
  try {
    text = await response.text();
  } catch {
    throw new MemoryPluginError("daemon_unavailable", "memory daemon is unavailable");
  }
  if (!response.ok) {
    const parsed = parseJson(text);
    const daemonError = isRecord(parsed) && isRecord(parsed.error) ? parsed.error : undefined;
    const daemonCode = typeof daemonError?.code === "string" && daemonError.code ? daemonError.code : undefined;
    const message = safeDaemonMessage(daemonError?.message) ?? `memory daemon returned HTTP ${response.status}`;
    throw new MemoryPluginError("http_error", message, {
      status: response.status,
      daemonCode
    });
  }
  if (!text.trim()) {
    throw new MemoryPluginError("invalid_response", "memory daemon returned an empty response");
  }
  const parsed = parseJson(text);
  if (parsed === undefined) {
    throw new MemoryPluginError("invalid_response", "memory daemon returned an invalid response");
  }
  return parsed;
}
async function spoolFlush(runtime) {
  const pending = await spoolDrain(runtime.home);
  if (pending.length === 0) {
    return;
  }
  const remaining = [];
  for (const entry of pending) {
    if (remaining.length > 0) {
      remaining.push(entry);
      continue;
    }
    try {
      const init = {
        method: entry.method,
        headers: {
          Accept: "application/json",
          "Content-Type": "application/json",
          Authorization: `Bearer ${runtime.token}`
        },
        signal: AbortSignal.timeout(REQUEST_TIMEOUT_MS)
      };
      if (entry.body !== undefined) {
        init.body = JSON.stringify(entry.body);
      }
      const replayed = await fetch(`${baseUrl(runtime.addr)}${entry.path}`, init);
      if (!replayed.ok) {
        remaining.push(entry);
      }
    } catch {
      remaining.push(entry);
    }
  }
  await spoolReplace(runtime.home, remaining);
}
function compact(input) {
  const output = {};
  for (const [key, value] of Object.entries(input)) {
    if (value !== undefined)
      output[key] = value;
  }
  return output;
}
function createMemoryClient(agentName) {
  return {
    add(input) {
      return request({
        method: "POST",
        path: "/v1/atoms",
        body: compact(input)
      }, agentName);
    },
    search(input) {
      return request({
        method: "POST",
        path: "/v1/search",
        body: compact(input)
      }, agentName);
    },
    get(id) {
      return request({
        method: "GET",
        path: `/v1/atoms/${encodeURIComponent(id)}`
      }, agentName);
    },
    list(input = {}) {
      const params = new URLSearchParams;
      if (input.limit !== undefined)
        params.set("limit", String(input.limit));
      if (input.include_inactive !== undefined) {
        params.set("include_inactive", String(input.include_inactive));
      }
      const query = params.toString();
      return request({
        method: "GET",
        path: `/v1/atoms${query ? `?${query}` : ""}`
      }, agentName);
    },
    update(id, status) {
      return request({
        method: "PATCH",
        path: `/v1/atoms/${encodeURIComponent(id)}`,
        body: { status }
      }, agentName);
    },
    remove(id) {
      return request({
        method: "DELETE",
        path: `/v1/atoms/${encodeURIComponent(id)}`
      }, agentName);
    },
    confirm(id) {
      return request({
        method: "POST",
        path: "/v1/confirm",
        body: { atom_id: id }
      }, agentName);
    },
    event(input) {
      return request({
        method: "POST",
        path: "/v1/events",
        body: compact(input)
      }, agentName);
    },
    context(input, options = {}) {
      return request({
        method: "POST",
        path: "/v1/context",
        body: compact(input),
        signal: options.signal
      }, agentName);
    },
    toolError(input) {
      return request({
        method: "POST",
        path: "/v1/tool-errors",
        body: compact(input)
      }, agentName);
    }
  };
}
function failureToEnvelope(error) {
  if (error instanceof MemoryPluginError) {
    const failure = {
      code: error.code,
      message: error.message
    };
    if (error.status !== undefined)
      failure.status = error.status;
    if (error.daemonCode !== undefined)
      failure.daemonCode = error.daemonCode;
    return { ok: false, error: failure };
  }
  return {
    ok: false,
    error: {
      code: "invalid_response",
      message: "memory tool could not complete the request"
    }
  };
}
async function runTool(operation) {
  let envelope;
  try {
    envelope = { ok: true, data: await operation() };
  } catch (error) {
    envelope = failureToEnvelope(error);
  }
  return JSON.stringify(envelope);
}

// src/hook-util.ts
import { createHash } from "node:crypto";
import { appendFileSync } from "node:fs";
var CONTEXT_MARKER = "## Memory Context";
var CONTEXT_BUDGET_MS = 800;
var COMPACTING_QUERY = "session state decisions learnings";
var MAX_TOOL_ERROR_CHARS = 32000;
var MAX_TOOL_ARGS_CHARS = 512;
var MAX_TOOL_ERROR_SUMMARY_CHARS = 500;
var MAX_TOOL_SUMMARY_CHARS = 512;
var MAX_TOOL_BODY_UPLOAD = 64 * 1024;
var MAX_PENDING_TOOL_STARTS = 256;
var MAX_QUEUED_EVENTS = 256;
var QUEUE_FLUSH_INTERVAL_MS = 1000;
var QUEUE_FLUSH_BATCH = 32;
var SEEN_LIMIT = 1024;
function summarizeToolArgs(tool, args) {
  const name = (tool ?? "").toLowerCase();
  const record = args ?? {};
  const pick = (...keys) => {
    for (const key of keys) {
      const value = record[key];
      if (typeof value === "string" && value.trim())
        return value.trim();
      if (Array.isArray(value)) {
        const joined = value.filter((entry) => typeof entry === "string").join(" ");
        if (joined.trim())
          return joined.trim();
      }
    }
    return "";
  };
  let detail = "";
  if (name.includes("bash") || name.includes("shell") || name.includes("command")) {
    detail = pick("command", "cmd", "script");
  } else if (name.includes("read") || name.includes("write") || name.includes("edit") || name.includes("patch")) {
    detail = pick("filePath", "file_path", "path", "filename");
  } else if (name.includes("grep") || name.includes("glob") || name.includes("search")) {
    detail = pick("pattern", "query", "regex");
  }
  if (!detail) {
    try {
      detail = JSON.stringify(args ?? {});
    } catch {
      detail = "";
    }
  }
  if (!detail || detail === "{}")
    return "";
  return detail.slice(0, MAX_TOOL_ARGS_CHARS);
}
function createTaskTracker() {
  const pending = new Set;
  return {
    track(task) {
      const guarded = task.catch(() => {
        return;
      });
      pending.add(guarded);
      guarded.finally(() => {
        pending.delete(guarded);
      });
    },
    async flush() {
      while (pending.size > 0) {
        await Promise.allSettled([...pending]);
      }
    }
  };
}
function isRecord2(value) {
  return typeof value === "object" && value !== null && !Array.isArray(value);
}
function remember(seen, key) {
  seen.add(key);
  if (seen.size <= SEEN_LIMIT)
    return;
  const oldest = seen.values().next().value;
  if (oldest !== undefined)
    seen.delete(oldest);
}
function stableHash(value) {
  return createHash("sha256").update(value).digest("hex");
}
function captureKey(sessionID, messageID, text) {
  if (sessionID && messageID)
    return `opencode:${sessionID}:${messageID}`;
  return `opencode:hash:${stableHash(`${sessionID}\x00${text}`)}`;
}
function toolErrorKey(input, content) {
  if (input.sessionID && input.callID) {
    return `opencode:tool:${input.sessionID}:${input.callID}`;
  }
  return `opencode:tool:hash:${stableHash(`${input.sessionID ?? ""}\x00${input.tool ?? ""}\x00${content}`)}`;
}
function metadataError(metadata) {
  if (!isRecord2(metadata))
    return;
  const value = metadata.error;
  if (value === true)
    return "tool reported an error";
  if (typeof value === "string")
    return value.trim() || undefined;
  if (isRecord2(value)) {
    if (typeof value.message === "string" && value.message.trim()) {
      return value.message.trim();
    }
    return "tool reported an error";
  }
  return;
}
var ERROR_LINE = /^(?:error|exception|panic|fatal)\b\s*[:!-]/i;
var FAILURE_LINE = /^fail(?:ed|ure)?\b\s*[:!-]/i;
var CONTENT_PAYLOAD = /^(?:<path>|<content>|Read file|Name\s+Length|\{"ok":true)/i;
var CONTENT_TOOLS = new Set(["read", "glob", "grep", "list"]);
function outputErrorMarker(output, tool) {
  const toolName = tool?.trim().toLowerCase();
  if (toolName && CONTENT_TOOLS.has(toolName))
    return;
  const lines = output.split(/\r?\n/);
  const first = lines.find((raw) => raw.trim().length > 0)?.trim();
  if (!first || CONTENT_PAYLOAD.test(first))
    return;
  for (const raw of lines) {
    const line = raw.trim();
    if (!line)
      continue;
    if (ERROR_LINE.test(line) || FAILURE_LINE.test(line)) {
      return line.slice(0, 500);
    }
  }
  return;
}
function defaultSpawn(command) {
  if (typeof Bun === "undefined" || typeof Bun.spawn !== "function")
    return;
  return Bun.spawn(command, { stdout: "ignore", stderr: "ignore" });
}
function errorCode(error) {
  if (error instanceof Error && error.name === "MemoryPluginError") {
    return error.code ?? "error";
  }
  return error instanceof Error ? "error" : undefined;
}
function hookTrace(record) {
  const path = process.env.MEMORY_HOOK_TRACE?.trim();
  if (!path)
    return;
  try {
    appendFileSync(path, `${JSON.stringify(record)}
`);
  } catch {
    return;
  }
}
var SEARCH_STOPWORDS = new Set([
  "a",
  "about",
  "an",
  "and",
  "answer",
  "are",
  "as",
  "at",
  "be",
  "but",
  "by",
  "call",
  "can",
  "could",
  "did",
  "do",
  "does",
  "else",
  "exactly",
  "for",
  "from",
  "had",
  "has",
  "have",
  "how",
  "i",
  "in",
  "is",
  "it",
  "me",
  "my",
  "not",
  "nothing",
  "of",
  "on",
  "or",
  "our",
  "please",
  "reply",
  "should",
  "tell",
  "than",
  "that",
  "the",
  "their",
  "these",
  "they",
  "this",
  "those",
  "to",
  "tools",
  "was",
  "we",
  "were",
  "what",
  "when",
  "where",
  "which",
  "who",
  "why",
  "will",
  "with",
  "would",
  "you",
  "your"
]);
var SEARCH_TERM = /[\p{L}\p{N}_]+/gu;
var SENTENCE_SPLIT = /[?!.。！？；;\n]+/;
var INSTRUCTION_PREFIX = /^(?:不要|请|只|回答|输出|记住|调用|根据|please|do not|use|answer|reply)/i;
function contentTerms(value) {
  const matched = value.match(SEARCH_TERM) ?? [];
  return matched.filter((term) => !SEARCH_STOPWORDS.has(term.toLowerCase()));
}
function queryCandidates(text) {
  const candidates = [];
  for (const raw of text.split(SENTENCE_SPLIT)) {
    let value = raw.trim();
    if (!value)
      continue;
    const colon = Math.max(value.lastIndexOf("："), value.lastIndexOf(":"));
    if (colon >= 0 && colon < value.length - 1) {
      value = value.slice(colon + 1).trim();
    }
    if (!value || INSTRUCTION_PREFIX.test(value))
      continue;
    if (contentTerms(value).length > 0)
      candidates.push(value);
  }
  return candidates;
}
function searchQuery(text) {
  const trimmed = text.trim();
  if (!trimmed)
    return "";
  const candidates = queryCandidates(trimmed);
  const selected = candidates.length > 0 ? candidates : [trimmed];
  const terms = selected.flatMap(contentTerms);
  return terms.slice(0, 8).join(" ").slice(0, 2000);
}

// src/hook-core.ts
function createHookCore(deps = {}) {
  const client = deps.client ?? createMemoryClient();
  const spawn = deps.spawn ?? defaultSpawn;
  const tracker = deps.tracker ?? createTaskTracker();
  const home = deps.home ?? (() => memoryHome());
  let spawnAttempted = false;
  const now = deps.now ?? Date.now;
  const toolStarts = new Map;
  const queue = [];
  let queueDropped = 0;
  let flushTimer;
  function drainQueue() {
    if (flushTimer !== undefined) {
      clearTimeout(flushTimer);
      flushTimer = undefined;
    }
    const batch = queue.splice(0, QUEUE_FLUSH_BATCH);
    return Promise.all(batch.map(async (send) => {
      try {
        await send();
      } catch (error) {
        noteFailure(error);
      }
    })).then(() => {
      if (queue.length > 0)
        scheduleFlush();
    });
  }
  function scheduleFlush() {
    if (flushTimer !== undefined)
      return;
    const handle = setTimeout(() => {
      flushTimer = undefined;
      drainQueue();
    }, QUEUE_FLUSH_INTERVAL_MS);
    if (typeof handle.unref === "function")
      handle.unref();
    flushTimer = handle;
  }
  function enqueue(send) {
    if (queue.length >= MAX_QUEUED_EVENTS) {
      queue.shift();
      queueDropped += 1;
    }
    queue.push(send);
    scheduleFlush();
  }
  function toolStartKey(input) {
    const callID = input.callID?.trim();
    if (callID)
      return `${input.sessionID ?? ""}:${callID}`;
    return `${input.sessionID ?? ""}:${input.tool ?? ""}`;
  }
  const captures = new Set;
  const toolErrors = new Set;
  const injected = new Set;
  const compacted = new Set;
  function trySpawnDaemon() {
    if (spawnAttempted)
      return;
    spawnAttempted = true;
    try {
      const child = spawn(["zmem", "daemon", "start", "--home", home()]);
      const handle = child;
      if (handle && typeof handle.unref === "function")
        handle.unref();
    } catch {
      return;
    }
  }
  function noteFailure(error) {
    const code = error instanceof Error && error.name === "MemoryPluginError" ? error.code : undefined;
    if (code === "http_error" || code === "invalid_response") {
      return;
    }
    trySpawnDaemon();
  }
  async function fetchContext(query) {
    const shaped = searchQuery(query);
    if (!shaped)
      return null;
    const controller = new AbortController;
    let timedOut = false;
    let timer;
    const timeout = new Promise((resolve) => {
      timer = setTimeout(() => {
        timedOut = true;
        controller.abort();
        resolve(null);
      }, CONTEXT_BUDGET_MS);
      const handle = timer;
      if (typeof handle.unref === "function")
        handle.unref();
    });
    try {
      const result = await Promise.race([
        client.context({ query: shaped, fallback_core: true }, { signal: controller.signal }),
        timeout
      ]);
      if (timedOut) {
        trySpawnDaemon();
        return null;
      }
      if (!isRecord2(result))
        return null;
      const text = typeof result.text === "string" ? result.text.trim() : "";
      if (!text || text === CONTEXT_MARKER)
        return null;
      return text;
    } catch (error) {
      noteFailure(error);
      return null;
    } finally {
      if (timer !== undefined)
        clearTimeout(timer);
    }
  }
  return {
    noteToolStart(input) {
      try {
        const key = toolStartKey(input);
        if (toolStarts.has(key))
          return;
        if (toolStarts.size >= MAX_PENDING_TOOL_STARTS) {
          const oldest = toolStarts.keys().next();
          if (!oldest.done)
            toolStarts.delete(oldest.value);
        }
        toolStarts.set(key, {
          tool: input.tool ?? "",
          startedAt: now(),
          args: input.args === undefined ? undefined : summarizeToolArgs(input.tool, input.args)
        });
      } catch {
        return;
      }
    },
    recordDecision(input) {
      try {
        const isCommand = input.kind === "command";
        const detail = isCommand ? [input.command, input.arguments].filter(Boolean).join(" ") : [input.permission, input.decision].filter(Boolean).join(" -> ");
        const text = (detail || input.kind).trim().slice(0, MAX_TOOL_SUMMARY_CHARS);
        if (!text)
          return;
        const metadata = {
          source: "opencode",
          hook: isCommand ? "command.execute.before" : "permission.ask",
          kind: input.kind
        };
        if (input.sessionID)
          metadata.session_id = input.sessionID;
        if (input.decision)
          metadata.decision = input.decision;
        if (input.permission)
          metadata.permission = input.permission;
        if (isCommand && input.command)
          metadata.command = input.command.slice(0, 200);
        enqueue(async () => {
          await client.event({ content: text, type: "api", metadata, extract: false });
          hookTrace({ kind: "decision", decision_kind: input.kind, text_length: text.length });
        });
      } catch {
        return;
      }
    },
    reportToolResult(input) {
      try {
        const key = toolStartKey(input);
        const started = toolStarts.get(key);
        if (started)
          toolStarts.delete(key);
        const durationMs = started ? Math.max(0, now() - started.startedAt) : 0;
        const tool = (input.tool ?? started?.tool ?? "tool").trim() || "tool";
        const args = (input.args ?? started?.args ?? "").trim();
        const body = (input.body ?? "").slice(0, MAX_TOOL_BODY_UPLOAD);
        const rawSummary = (input.summary ?? "").trim();
        const head = args ? `${tool}(${args})` : tool;
        const summary = (rawSummary ? `${head}: ${rawSummary}` : `${head}: ok`).slice(0, MAX_TOOL_SUMMARY_CHARS);
        const metadata = {
          source: "opencode",
          hook: "tool.execute.after",
          tool,
          status: "ok",
          duration_ms: String(durationMs)
        };
        if (input.sessionID)
          metadata.session_id = input.sessionID;
        if (input.callID)
          metadata.call_id = input.callID;
        if (typeof input.exitCode === "number")
          metadata.exit_code = String(input.exitCode);
        if (typeof input.outputBytes === "number") {
          metadata.output_bytes = String(input.outputBytes);
        }
        if (args)
          metadata.args = args;
        enqueue(async () => {
          await client.event({
            content: summary,
            type: "tool",
            body: body || undefined,
            metadata,
            extract: false
          });
          hookTrace({ kind: "tool-result", tool, duration_ms: durationMs });
        });
      } catch {
        return;
      }
    },
    capture(input) {
      try {
        const text = input.text.trim();
        if (!text)
          return;
        const key = captureKey(input.sessionID, input.messageID, text);
        if (captures.has(key))
          return;
        remember(captures, key);
        const metadata = {
          source: "opencode",
          session_id: input.sessionID
        };
        if (input.messageID)
          metadata.message_id = input.messageID;
        if (input.agent)
          metadata.agent = input.agent;
        const task = (async () => {
          try {
            const result = await client.event({
              content: text,
              type: "message",
              idempotency_key: key,
              metadata,
              extract: true
            });
            const event = isRecord2(result) && isRecord2(result.event) ? result.event : undefined;
            if (event) {
              hookTrace({
                kind: "capture",
                key,
                event_id: typeof event.id === "string" ? event.id : undefined
              });
            }
          } catch (error) {
            noteFailure(error);
            hookTrace({ kind: "capture", key, error: errorCode(error) });
          }
        })();
        tracker.track(task);
      } catch {
        return;
      }
    },
    async injectContext(key, query) {
      try {
        if (!key || injected.has(key))
          return null;
        const started = Date.now();
        const text = await fetchContext(query);
        const elapsed = Date.now() - started;
        if (!text) {
          hookTrace({ kind: "context", key, injected: false, elapsed_ms: elapsed });
          return null;
        }
        remember(injected, key);
        hookTrace({
          kind: "context",
          key,
          injected: true,
          elapsed_ms: elapsed,
          text_length: text.length
        });
        return text;
      } catch {
        return null;
      }
    },
    async compactingContext(sessionID) {
      try {
        if (compacted.has(sessionID))
          return null;
        const started = Date.now();
        const text = await fetchContext(COMPACTING_QUERY);
        const elapsed = Date.now() - started;
        if (!text) {
          hookTrace({
            kind: "compaction",
            session_id: sessionID,
            injected: false,
            elapsed_ms: elapsed
          });
          return null;
        }
        remember(compacted, sessionID);
        hookTrace({
          kind: "compaction",
          session_id: sessionID,
          injected: true,
          elapsed_ms: elapsed,
          text_length: text.length
        });
        return text;
      } catch {
        return null;
      }
    },
    reportToolError(input) {
      try {
        const content = input.content.trim().slice(0, MAX_TOOL_ERROR_CHARS);
        if (!content)
          return;
        const key = toolErrorKey({ sessionID: input.sessionID, callID: input.callID, tool: input.tool }, content);
        if (toolErrors.has(key))
          return;
        remember(toolErrors, key);
        const payload = { content, tool: input.tool };
        if (input.sessionID)
          payload.session_id = input.sessionID;
        if (input.callID)
          payload.call_id = input.callID;
        const errorText = input.error?.trim();
        if (errorText)
          payload.error = errorText.slice(0, 500);
        const task = (async () => {
          try {
            await client.toolError(payload);
            hookTrace({ kind: "tool-error", key, posted: true });
          } catch (error) {
            noteFailure(error);
            hookTrace({ kind: "tool-error", key, posted: false, error: errorCode(error) });
          }
        })();
        tracker.track(task);
      } catch {
        return;
      }
    },
    queueStats: () => ({ pending: queue.length, dropped: queueDropped }),
    flush: async () => {
      await drainQueue();
      await tracker.flush();
      if (queueDropped > 0) {
        hookTrace({ kind: "queue", dropped: queueDropped, pending: queue.length });
      }
    }
  };
}

// src/trace.ts
import { appendFileSync as appendFileSync2, mkdirSync } from "node:fs";
import { dirname, join as join3 } from "node:path";
var tracePath = process.env.MEMORY_TRACE_PATH?.trim() || "";
function configureTrace(home = memoryHome()) {
  tracePath = process.env.MEMORY_TRACE_PATH?.trim() || join3(home, "plugin-trace.jsonl");
}
function pluginTrace(event, fields = {}) {
  if (!tracePath)
    return;
  try {
    mkdirSync(dirname(tracePath), { recursive: true });
    appendFileSync2(tracePath, `${JSON.stringify({
      ts: new Date().toISOString(),
      pid: process.pid,
      event,
      ...fields
    })}
`);
  } catch {
    return;
  }
}

// src/hooks.ts
function textOfParts(parts) {
  const chunks = [];
  for (const part of parts) {
    if (part.type !== "text")
      continue;
    const text = part.text.trim();
    if (text)
      chunks.push(text);
  }
  return chunks.join(`
`);
}
function hasMarker(messages) {
  for (const message of messages) {
    for (const part of message.parts) {
      if (part.type === "text" && part.text.includes(CONTEXT_MARKER)) {
        return true;
      }
    }
  }
  return false;
}
function lastUserMessage(messages) {
  for (let index = messages.length - 1;index >= 0; index -= 1) {
    const message = messages[index];
    if (message?.info.role === "user")
      return message;
  }
  return;
}
function syntheticPartID(key, now) {
  const hash = createHash2("sha256").update(key).digest("hex").slice(0, 16);
  return `prt_memory_${hash}_${Math.floor(now).toString(36)}`;
}
function createMemoryHooks(deps = {}) {
  const core = createHookCore(deps);
  const now = deps.now ?? Date.now;
  return {
    "chat.message": async (input, output) => {
      try {
        const parts = Array.isArray(output?.parts) ? output.parts : [];
        const text = textOfParts(parts);
        pluginTrace("v1_chat_message", {
          sessionID: input.sessionID,
          messageID: input.messageID,
          text_length: text.length
        });
        if (!text)
          return;
        core.capture({
          sessionID: input.sessionID,
          messageID: input.messageID,
          agent: input.agent,
          text
        });
      } catch {
        return;
      }
    },
    "experimental.chat.messages.transform": async (_input, output) => {
      try {
        const messages = Array.isArray(output?.messages) ? output.messages : [];
        pluginTrace("v1_transform_enter", {
          messages: messages.length,
          marker: hasMarker(messages)
        });
        if (messages.length === 0 || hasMarker(messages))
          return;
        const target = lastUserMessage(messages);
        if (!target)
          return;
        const sessionID = target.info.sessionID;
        const messageID = target.info.id;
        if (!sessionID || !messageID)
          return;
        const key = `${sessionID}:${messageID}`;
        const query = textOfParts(target.parts);
        if (!query)
          return;
        pluginTrace("v1_transform_fetch", {
          sessionID,
          messageID,
          query_length: query.length
        });
        const text = await core.injectContext(key, query);
        if (!text || !Array.isArray(target.parts)) {
          pluginTrace("v1_transform_empty", { sessionID, messageID });
          return;
        }
        target.parts.push({
          id: syntheticPartID(key, now()),
          sessionID,
          messageID,
          type: "text",
          text,
          synthetic: true
        });
        pluginTrace("v1_transform_injected", {
          sessionID,
          messageID,
          text_length: text.length
        });
      } catch {
        return;
      }
    },
    "experimental.session.compacting": async (input, output) => {
      try {
        if (!Array.isArray(output?.context))
          return;
        const sessionID = typeof input?.sessionID === "string" && input.sessionID ? input.sessionID : "unknown";
        const text = await core.compactingContext(sessionID);
        if (!text)
          return;
        output.context.push(text);
      } catch {
        return;
      }
    },
    "permission.ask": async (input, output) => {
      try {
        const record = input ?? {};
        core.recordDecision({
          sessionID: typeof record.sessionID === "string" ? record.sessionID : undefined,
          kind: "permission",
          decision: typeof output?.status === "string" ? output.status : undefined,
          permission: typeof record.type === "string" ? record.type : undefined
        });
      } catch {
        return;
      }
    },
    "command.execute.before": async (input) => {
      try {
        core.recordDecision({
          sessionID: input.sessionID,
          kind: "command",
          command: input.command,
          arguments: input.arguments
        });
      } catch {
        return;
      }
    },
    "tool.execute.before": async (input, output) => {
      try {
        core.noteToolStart({
          sessionID: input.sessionID,
          callID: input.callID,
          tool: input.tool,
          args: output?.args
        });
      } catch {
        return;
      }
    },
    "tool.execute.after": async (input, output) => {
      try {
        const fromMetadata = metadataError(output?.metadata)?.slice(0, MAX_TOOL_ERROR_SUMMARY_CHARS);
        const rawOutput = typeof output?.output === "string" ? output.output : "";
        const fromOutput = rawOutput ? outputErrorMarker(rawOutput, input.tool) : undefined;
        if (!fromMetadata && !fromOutput) {
          core.reportToolResult({
            sessionID: input.sessionID,
            callID: input.callID,
            tool: input.tool,
            summary: typeof output?.title === "string" ? output.title : undefined,
            outputBytes: typeof output?.output === "string" ? output.output.length : 0,
            body: typeof output?.output === "string" ? output.output : undefined
          });
          return;
        }
        const content = (fromOutput ?? fromMetadata ?? "").slice(0, MAX_TOOL_ERROR_CHARS);
        if (!content.trim())
          return;
        core.reportToolError({
          sessionID: input.sessionID,
          callID: input.callID,
          tool: input.tool,
          content,
          error: fromMetadata ?? fromOutput
        });
      } catch {
        return;
      }
    },
    flush: () => core.flush()
  };
}

// src/v2-hooks.ts
function stringField(value) {
  return typeof value === "string" ? value.trim() : "";
}
function textOfContent(value) {
  if (typeof value === "string")
    return value.trim();
  if (Array.isArray(value)) {
    return value.map((part) => {
      if (typeof part === "string")
        return part;
      if (!isRecord2(part))
        return "";
      if (typeof part.text === "string")
        return part.text;
      if (part.content !== undefined)
        return textOfContent(part.content);
      return "";
    }).filter((part) => part.trim().length > 0).join(`
`).trim();
  }
  if (isRecord2(value)) {
    if (typeof value.text === "string")
      return value.text.trim();
    if (value.content !== undefined)
      return textOfContent(value.content);
    if (value.parts !== undefined)
      return textOfContent(value.parts);
  }
  return "";
}
function lastUserQuery(messages) {
  if (!Array.isArray(messages))
    return "";
  for (let index = messages.length - 1;index >= 0; index -= 1) {
    const message = messages[index];
    if (!isRecord2(message) || message.role !== "user")
      continue;
    const text = textOfContent(message.content);
    if (text)
      return text;
  }
  return "";
}
function systemHasMarker(system) {
  if (!Array.isArray(system))
    return false;
  for (const part of system) {
    if (typeof part === "string" && part.includes(CONTEXT_MARKER)) {
      return true;
    }
    if (isRecord2(part) && typeof part.text === "string" && part.text.includes(CONTEXT_MARKER)) {
      return true;
    }
  }
  return false;
}
function errorText(value) {
  if (typeof value === "string")
    return value.trim();
  if (isRecord2(value)) {
    if (typeof value.message === "string" && value.message.trim()) {
      return value.message.trim();
    }
    if (typeof value.error === "string" && value.error.trim())
      return value.error.trim();
    if (isRecord2(value.error))
      return errorText(value.error);
    try {
      return JSON.stringify(value);
    } catch {
      return "";
    }
  }
  return "";
}
function toolErrorPayload(input) {
  const tool = stringField(input.tool);
  const status = stringField(input.status);
  if (status === "error") {
    const message = (errorText(input.error) || "tool reported an error").slice(0, MAX_TOOL_ERROR_SUMMARY_CHARS);
    return { content: message, error: message };
  }
  const result = isRecord2(input.result) ? input.result : {};
  const rawContent = textOfContent(result.content) || errorText(result.output) || errorText(result.metadata);
  const fromMetadata = metadataError(result.metadata);
  if (fromMetadata) {
    return {
      content: fromMetadata.slice(0, MAX_TOOL_ERROR_SUMMARY_CHARS),
      error: fromMetadata.slice(0, MAX_TOOL_ERROR_SUMMARY_CHARS)
    };
  }
  const fromOutput = rawContent ? outputErrorMarker(rawContent, tool) : undefined;
  if (!fromOutput)
    return;
  return {
    content: fromOutput.slice(0, MAX_TOOL_ERROR_SUMMARY_CHARS),
    error: fromOutput.slice(0, MAX_TOOL_ERROR_SUMMARY_CHARS)
  };
}
async function registerMemoryHooksV2(context, deps = {}) {
  const core = createHookCore(deps);
  const registered = [];
  const unavailable = [];
  const pending = new Map;
  const session = context.session;
  if (!session || typeof session.hook !== "function") {
    unavailable.push("session");
    pluginTrace("session_unavailable");
    return { registered, unavailable, flush: core.flush };
  }
  const sessionHook = session.hook.bind(session);
  async function registerSession(name, callback) {
    try {
      await sessionHook(name, callback);
      registered.push(`session.${name}`);
      pluginTrace("session_hook_registered", { name });
    } catch {
      unavailable.push(`session.${name}`);
      pluginTrace("session_hook_register_failed", { name });
    }
  }
  await registerSession("prompt", (raw) => {
    try {
      const input = isRecord2(raw) ? raw : {};
      const sessionID = stringField(input.sessionID);
      const messageID = stringField(input.messageID);
      const prompt = isRecord2(input.prompt) ? input.prompt : {};
      const text = textOfContent(prompt.text);
      if (!sessionID || !text)
        return;
      const key = captureKey(sessionID, messageID || undefined, text);
      pending.set(sessionID, { key, query: text });
      pluginTrace("session_prompt", {
        sessionID,
        messageID,
        text_length: text.length
      });
      core.capture({ sessionID, messageID: messageID || undefined, text });
    } catch {
      return;
    }
  });
  await registerSession("context", async (raw) => {
    try {
      const input = isRecord2(raw) ? raw : {};
      const system = input.system;
      const sessionID = stringField(input.sessionID);
      pluginTrace("session_context_enter", {
        sessionID,
        system_is_array: Array.isArray(system),
        system_length: Array.isArray(system) ? system.length : 0
      });
      if (!Array.isArray(system)) {
        pluginTrace("session_context_skip", { reason: "system_not_array" });
        return;
      }
      if (systemHasMarker(system)) {
        pluginTrace("session_context_skip", { reason: "marker_present" });
        return;
      }
      const active = sessionID ? pending.get(sessionID) : undefined;
      const key = active?.key ?? (sessionID ? `${sessionID}:context` : "");
      if (!key) {
        pluginTrace("session_context_skip", { reason: "no_key" });
        return;
      }
      const query = active?.query || lastUserQuery(input.messages);
      if (!query) {
        pluginTrace("session_context_skip", { reason: "no_query" });
        return;
      }
      pluginTrace("session_context_fetch", {
        sessionID,
        key,
        query_length: query.length,
        has_pending: Boolean(active)
      });
      const text = await core.injectContext(key, query);
      if (!text) {
        pluginTrace("session_context_empty", { sessionID, key });
        return;
      }
      system.push({ type: "text", text });
      pluginTrace("session_context_injected", {
        sessionID,
        key,
        text_length: text.length
      });
    } catch {
      return;
    }
  });
  await registerSession("compaction", async (raw) => {
    try {
      const input = isRecord2(raw) ? raw : {};
      const system = input.system;
      if (!Array.isArray(system) || systemHasMarker(system))
        return;
      const sessionID = stringField(input.sessionID) || "unknown";
      const text = await core.compactingContext(sessionID);
      if (!text)
        return;
      system.push({ type: "text", text });
    } catch {
      return;
    }
  });
  const tool = context.tool;
  if (!tool || typeof tool.hook !== "function") {
    unavailable.push("tool.execute.after");
    return { registered, unavailable, flush: core.flush };
  }
  try {
    await tool.hook("execute.before", (raw) => {
      try {
        const input = isRecord2(raw) ? raw : {};
        core.noteToolStart({
          sessionID: stringField(input.sessionID) || undefined,
          callID: stringField(input.id) || undefined,
          tool: stringField(input.tool) || undefined,
          args: input.args
        });
      } catch {
        return;
      }
    });
    registered.push("tool.execute.before");
    await tool.hook("execute.after", (raw) => {
      try {
        const input = isRecord2(raw) ? raw : {};
        const payload = toolErrorPayload(input);
        if (!payload) {
          core.reportToolResult({
            sessionID: stringField(input.sessionID) || undefined,
            callID: stringField(input.id) || undefined,
            tool: stringField(input.tool) || undefined,
            summary: stringField(input.title) || undefined,
            outputBytes: typeof input.output === "string" ? input.output.length : 0,
            body: typeof input.output === "string" ? input.output : undefined
          });
          return;
        }
        core.reportToolError({
          sessionID: stringField(input.sessionID) || undefined,
          callID: stringField(input.id) || undefined,
          tool: stringField(input.tool) || undefined,
          content: payload.content,
          error: payload.error
        });
      } catch {
        return;
      }
    });
    registered.push("tool.execute.after");
  } catch {
    unavailable.push("tool.execute.after");
  }
  return { registered, unavailable, flush: core.flush };
}

// src/host-adapter.ts
function createV1Adapter() {
  return {
    capabilities: () => ({
      assistantStream: false,
      compaction: true,
      permission: true,
      commandEvents: true
    }),
    register: async (deps) => createMemoryHooks(deps)
  };
}
function createV2Adapter(context) {
  return {
    capabilities: () => ({
      assistantStream: false,
      compaction: true,
      permission: false,
      commandEvents: false
    }),
    register: (deps) => registerMemoryHooksV2(context, deps)
  };
}

// src/probe.ts
import { mkdirSync as mkdirSync2, readFileSync, writeFileSync } from "node:fs";
import { dirname as dirname2, join as join4 } from "node:path";
var PLUGIN_API_VERSION = "1.19.5";
var DEFAULT_HOST_VERSION = "2.2.1";
var PROBE_FILE = "plugin-probe.json";
function pinnedApiCapabilities() {
  return { contextAgent: true, chatMessageAgent: true };
}
function detectConfigKey(config) {
  if (typeof config === "object" && config !== null && !Array.isArray(config)) {
    if (Object.prototype.hasOwnProperty.call(config, "plugins")) {
      return "plugins";
    }
    if (Object.prototype.hasOwnProperty.call(config, "plugin")) {
      return "plugin";
    }
  }
  return "unknown";
}
function configKeyFromEnv(env = process.env) {
  const file = env.OPENCODE_CONFIG?.trim();
  if (file) {
    try {
      return detectConfigKey(JSON.parse(readFileSync(file, "utf8")));
    } catch {
      return "unknown";
    }
  }
  const inline = env.OPENCODE_CONFIG_CONTENT?.trim();
  if (inline) {
    try {
      return detectConfigKey(JSON.parse(inline));
    } catch {
      return "unknown";
    }
  }
  return "unknown";
}
function resolveProbePath(home, env = process.env) {
  const override = env.MEMORY_PROBE_PATH?.trim();
  return override ? override : join4(home, PROBE_FILE);
}
function writeProbe(path, input) {
  const document = {
    hostVersion: input.hostVersion,
    pluginApiVersion: PLUGIN_API_VERSION,
    configKey: input.configKey,
    contextAgent: input.contextAgent,
    chatMessageAgent: input.chatMessageAgent,
    assistantStream: input.assistantStream ?? false,
    checkedAt: input.checkedAt ?? new Date().toISOString(),
    home: input.home
  };
  mkdirSync2(dirname2(path), { recursive: true });
  writeFileSync(path, `${JSON.stringify(document, null, 2)}
`, "utf8");
  return document;
}
function probeInputFromEnv(config, env = process.env) {
  const home = memoryHome(env);
  const capabilities = pinnedApiCapabilities();
  return {
    hostVersion: env.OPENCODE_VERSION?.trim() || DEFAULT_HOST_VERSION,
    configKey: detectConfigKey(config),
    contextAgent: capabilities.contextAgent,
    chatMessageAgent: capabilities.chatMessageAgent,
    home
  };
}
function writeStartupProbe(config, env = process.env, assistantStream = false) {
  const input = probeInputFromEnv(config, env);
  input.assistantStream = assistantStream;
  return writeProbe(resolveProbePath(input.home, env), input);
}
function writeHostProbe(hostVersion, env = process.env, assistantStream = false) {
  const home = memoryHome(env);
  const capabilities = pinnedApiCapabilities();
  return writeProbe(resolveProbePath(home, env), {
    hostVersion: hostVersion?.trim() || env.OPENCODE_VERSION?.trim() || DEFAULT_HOST_VERSION,
    configKey: configKeyFromEnv(env),
    contextAgent: capabilities.contextAgent,
    chatMessageAgent: capabilities.chatMessageAgent,
    assistantStream,
    home
  });
}

// src/tools.ts
import { tool } from "@opencode-ai/plugin";
function fenceToolTrustedHits(response) {
  if (typeof response !== "object" || response === null)
    return response;
  const hits = response.hits;
  if (!Array.isArray(hits))
    return response;
  for (const hit of hits) {
    if (typeof hit !== "object" || hit === null)
      continue;
    const record = hit;
    if (record.trust !== "tool" || typeof record.text !== "string")
      continue;
    record.text = record.text.split(`
`).map((line) => `> ${line}`).join(`
`);
  }
  return response;
}
var tools = {
  zmem_add: tool({
    description: "Store a durable memory atom in the local memory daemon. Use for facts, preferences, decisions, and learnings worth recalling later.",
    args: {
      content: tool.schema.string().min(1).describe("Memory text to store"),
      type: tool.schema.string().optional().describe("Optional source type for the memory"),
      visibility: tool.schema.enum(["private", "namespace", "global"]).optional().describe("Who may read the memory: private (owner only), namespace, or global. Defaults to namespace."),
      idempotency_key: tool.schema.string().optional().describe("Optional key that makes a retried write idempotent"),
      metadata: tool.schema.record(tool.schema.string(), tool.schema.string()).optional().describe("Optional string metadata attached to the memory")
    },
    async execute(args, context) {
      return runTool(() => createMemoryClient(context.agent).add(args));
    }
  }),
  zmem_search: tool({
    description: 'Search stored memories by text and entity relevance. Returns ranked hits with ids, text, and scores. Use scope="failures" to search past tool failures; their text arrives fenced as quoted data.',
    args: {
      query: tool.schema.string().min(1).describe("Search query"),
      limit: tool.schema.number().int().positive().optional().describe("Maximum number of hits to return"),
      scope: tool.schema.string().optional().describe('Search surface: "failures" for tool-failure notes; omit for regular memories')
    },
    async execute(args, context) {
      return runTool(async () => {
        const response = await createMemoryClient(context.agent).search(args);
        return fenceToolTrustedHits(response);
      });
    }
  }),
  zmem_get: tool({
    description: "Fetch one memory atom by its exact id.",
    args: {
      id: tool.schema.string().min(1).describe("Memory atom id")
    },
    async execute(args, context) {
      return runTool(() => createMemoryClient(context.agent).get(args.id));
    }
  }),
  zmem_list: tool({
    description: "List memory atoms visible to the current agent, optionally including inactive atoms.",
    args: {
      limit: tool.schema.number().int().nonnegative().optional().describe("Maximum number of atoms to return"),
      include_inactive: tool.schema.boolean().optional().describe("Include deleted or expired atoms")
    },
    async execute(args, context) {
      return runTool(() => createMemoryClient(context.agent).list(args));
    }
  }),
  zmem_update: tool({
    description: "Change a memory atom's lifecycle status. Use deleted to forget, expired to retire, or active to restore.",
    args: {
      id: tool.schema.string().min(1).describe("Memory atom id"),
      status: tool.schema.enum(["deleted", "expired", "active"]).describe("New lifecycle status")
    },
    async execute(args, context) {
      return runTool(() => createMemoryClient(context.agent).update(args.id, args.status));
    }
  }),
  zmem_delete: tool({
    description: "Soft-delete a memory atom by id.",
    args: {
      id: tool.schema.string().min(1).describe("Memory atom id")
    },
    async execute(args, context) {
      return runTool(() => createMemoryClient(context.agent).remove(args.id));
    }
  }),
  zmem_confirm: tool({
    description: "Confirm that a memory atom is still accurate: refreshes its verification timestamp so mutable state stays fresh (V5.1). Use after checking that a stored fact is still correct.",
    args: {
      id: tool.schema.string().min(1).describe("Memory atom id to verify")
    },
    async execute(args, context) {
      return runTool(() => createMemoryClient(context.agent).confirm(args.id));
    }
  })
};

// src/index.ts
var adapter = createV1Adapter();
function writeProbeSafely(config) {
  try {
    writeStartupProbe(config, process.env, adapter.capabilities().assistantStream);
  } catch {
    console.error("[zmem] capability probe could not be written");
  }
}
var ZmemPlugin = async () => {
  configureTrace();
  pluginTrace("v1_server_start");
  writeProbeSafely(undefined);
  const hooks = await adapter.register();
  pluginTrace("v1_hooks_registered", {
    capabilities: adapter.capabilities()
  });
  return {
    config: async (config) => {
      writeProbeSafely(config);
    },
    tool: tools,
    ...hooks
  };
};

// src/server.ts
import { tool as tool2 } from "@opencode-ai/plugin";
var SERVER_PLUGIN_ID = "zmem";
function resultContent(result) {
  if (typeof result === "string")
    return result;
  if (typeof result === "object" && result !== null && "output" in result) {
    const output = result.output;
    if (typeof output === "string")
      return output;
  }
  return JSON.stringify(result);
}
async function initialize(context) {
  configureTrace();
  pluginTrace("setup_start", { hostVersion: context?.app?.version ?? "" });
  const adapter = createV2Adapter(context);
  try {
    writeHostProbe(context?.app?.version, process.env, adapter.capabilities().assistantStream);
    pluginTrace("probe_written", { capabilities: adapter.capabilities() });
  } catch {
    pluginTrace("probe_failed");
    console.error("[zmem] capability probe could not be written");
  }
  const registration = await adapter.register();
  pluginTrace("hooks_registered", {
    registered: registration.registered,
    unavailable: registration.unavailable
  });
  await context.tool.transform((editor) => {
    for (const [name, definition] of Object.entries(tools)) {
      editor.add({
        name,
        description: definition.description,
        input: tool2.schema.toJSONSchema(tool2.schema.object(definition.args)),
        async execute(input, toolContext) {
          const result = await definition.execute(input, toolContext);
          return { content: resultContent(result) };
        }
      });
    }
  });
  pluginTrace("setup_complete");
}
function createZmemServerPlugin() {
  let setupPromise;
  return {
    id: SERVER_PLUGIN_ID,
    setup(context) {
      if (setupPromise) {
        pluginTrace("setup_reused");
        return setupPromise;
      }
      setupPromise = initialize(context);
      return setupPromise;
    }
  };
}
var zmemServerPlugin = createZmemServerPlugin();

// src/v1-entry.ts
var serverPlugin = createZmemServerPlugin();
var v1_entry_default = {
  id: "zmem",
  server: ZmemPlugin,
  setup: (context) => serverPlugin.setup(context),
  effect: (context) => serverPlugin.setup(context)
};
export {
  v1_entry_default as default
};
