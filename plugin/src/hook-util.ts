import { createHash } from "node:crypto";
import { appendFileSync } from "node:fs";
import type {
  ContextInput,
  ContextResult,
  EventInput,
  RequestOptions,
  ToolErrorInput,
} from "./runtime";

export const CONTEXT_MARKER = "## Memory Context";
export const CONTEXT_BUDGET_MS = 800;
export const COMPACTING_QUERY = "session state decisions learnings";
export const MAX_TOOL_ERROR_CHARS = 32_000;
export const MAX_TOOL_ARGS_CHARS = 512;
export const MAX_TOOL_ERROR_SUMMARY_CHARS = 500;
export const MAX_TOOL_SUMMARY_CHARS = 512;
// Upload cap before daemon-side redaction; the daemon truncates further.
export const MAX_TOOL_BODY_UPLOAD = 64 * 1024;
// Tool starts are held only long enough to pair with the matching result.
export const MAX_PENDING_TOOL_STARTS = 256;
// Capture events buffered between flushes; the oldest is dropped on overflow.
export const MAX_QUEUED_EVENTS = 256;
export const QUEUE_FLUSH_INTERVAL_MS = 1000;
export const QUEUE_FLUSH_BATCH = 32;

const SEEN_LIMIT = 1_024;

export type SpawnFn = (command: string[]) => unknown;

export interface TaskTracker {
  track<T>(task: Promise<T>): void;
  flush(): Promise<void>;
}

export interface HookClient {
  event(input: EventInput): Promise<unknown>;
  context(input: ContextInput, options?: RequestOptions): Promise<ContextResult>;
  toolError(input: ToolErrorInput): Promise<unknown>;
}

export interface HookDeps {
  client?: HookClient;
  spawn?: SpawnFn;
  now?: () => number;
  tracker?: TaskTracker;
  home?: () => string;
}

export interface CaptureInput {
  sessionID: string;
  messageID?: string;
  agent?: string;
  text: string;
}

export interface ToolErrorCaptureInput {
  sessionID?: string;
  callID?: string;
  tool?: string;
  content: string;
  error?: string;
}

export interface ToolStartInput {
  sessionID?: string;
  callID?: string;
  tool?: string;
  args?: unknown;
}

export interface ToolResultInput {
  sessionID?: string;
  callID?: string;
  tool?: string;
  summary?: string;
  args?: string;
  exitCode?: number;
  outputBytes?: number;
  body?: string;
}

export interface DecisionInput {
  sessionID?: string;
  kind: "permission" | "command";
  decision?: string;
  permission?: string;
  command?: string;
  arguments?: string;
}

export interface HookCore {
  capture(input: CaptureInput): void;
  noteToolStart(input: ToolStartInput): void;
  reportToolResult(input: ToolResultInput): void;
  recordDecision(input: DecisionInput): void;
  injectContext(key: string, query: string): Promise<string | null>;
  compactingContext(sessionID: string): Promise<string | null>;
  reportToolError(input: ToolErrorCaptureInput): void;
  queueStats(): { pending: number; dropped: number };
  flush(): Promise<void>;
}

// summarizeToolArgs keeps the one field that identifies what a tool acted on:
// the command for a shell, the path for a file tool, the pattern for a search.
// Everything else falls back to a bounded JSON preview.
export function summarizeToolArgs(tool: string | undefined, args: unknown): string {
  const name = (tool ?? "").toLowerCase();
  const record = (args ?? {}) as Record<string, unknown>;
  const pick = (...keys: string[]): string => {
    for (const key of keys) {
      const value = record[key];
      if (typeof value === "string" && value.trim()) return value.trim();
      if (Array.isArray(value)) {
        const joined = value.filter((entry) => typeof entry === "string").join(" ");
        if (joined.trim()) return joined.trim();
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
  if (!detail || detail === "{}") return "";
  return detail.slice(0, MAX_TOOL_ARGS_CHARS);
}

export function createTaskTracker(): TaskTracker {
  const pending = new Set<Promise<unknown>>();
  return {
    track<T>(task: Promise<T>): void {
      const guarded = task.catch(() => undefined);
      pending.add(guarded);
      void guarded.finally(() => {
        pending.delete(guarded);
      });
    },
    async flush(): Promise<void> {
      while (pending.size > 0) {
        await Promise.allSettled([...pending]);
      }
    },
  };
}

export function isRecord(value: unknown): value is Record<string, unknown> {
  return typeof value === "object" && value !== null && !Array.isArray(value);
}

export function remember(seen: Set<string>, key: string): void {
  seen.add(key);
  if (seen.size <= SEEN_LIMIT) return;
  const oldest = seen.values().next().value;
  if (oldest !== undefined) seen.delete(oldest);
}

function stableHash(value: string): string {
  return createHash("sha256").update(value).digest("hex");
}

export function captureKey(
  sessionID: string,
  messageID: string | undefined,
  text: string,
): string {
  if (sessionID && messageID) return `opencode:${sessionID}:${messageID}`;
  return `opencode:hash:${stableHash(`${sessionID}\u0000${text}`)}`;
}

export function toolErrorKey(
  input: { sessionID?: string; callID?: string; tool?: string },
  content: string,
): string {
  if (input.sessionID && input.callID) {
    return `opencode:tool:${input.sessionID}:${input.callID}`;
  }
  return `opencode:tool:hash:${stableHash(
    `${input.sessionID ?? ""}\u0000${input.tool ?? ""}\u0000${content}`,
  )}`;
}

export function metadataError(metadata: unknown): string | undefined {
  if (!isRecord(metadata)) return undefined;
  const value = metadata.error;
  if (value === true) return "tool reported an error";
  if (typeof value === "string") return value.trim() || undefined;
  if (isRecord(value)) {
    if (typeof value.message === "string" && value.message.trim()) {
      return value.message.trim();
    }
    return "tool reported an error";
  }
  return undefined;
}

const ERROR_LINE = /^(?:error|exception|panic|fatal)\b\s*[:!-]/i;
const FAILURE_LINE = /^fail(?:ed|ure)?\b\s*[:!-]/i;
const CONTENT_PAYLOAD = /^(?:<path>|<content>|Read file|Name\s+Length|\{"ok":true)/i;
const CONTENT_TOOLS = new Set(["read", "glob", "grep", "list"]);

/**
 * Returns an explicit error marker from tool output. This deliberately ignores
 * source-file payloads and content-reading tools: a successful read of code
 * containing "error:" is not a tool failure. Callers should prefer
 * metadata.error and only use this for output-only failures.
 */
export function outputErrorMarker(
  output: string,
  tool?: string,
): string | undefined {
  const toolName = tool?.trim().toLowerCase();
  if (toolName && CONTENT_TOOLS.has(toolName)) return undefined;

  const lines = output.split(/\r?\n/);
  const first = lines.find((raw) => raw.trim().length > 0)?.trim();
  if (!first || CONTENT_PAYLOAD.test(first)) return undefined;

  for (const raw of lines) {
    const line = raw.trim();
    if (!line) continue;
    if (ERROR_LINE.test(line) || FAILURE_LINE.test(line)) {
      return line.slice(0, 500);
    }
  }
  return undefined;
}

export function defaultSpawn(command: string[]): unknown {
  if (typeof Bun === "undefined" || typeof Bun.spawn !== "function") return undefined;
  return Bun.spawn(command, { stdout: "ignore", stderr: "ignore" });
}

export function errorCode(error: unknown): string | undefined {
  if (error instanceof Error && error.name === "MemoryPluginError") {
    return (error as Error & { code?: string }).code ?? "error";
  }
  return error instanceof Error ? "error" : undefined;
}

export function hookTrace(record: Record<string, unknown>): void {
  const path = process.env.MEMORY_HOOK_TRACE?.trim();
  if (!path) return;
  try {
    appendFileSync(path, `${JSON.stringify(record)}\n`);
  } catch {
    return;
  }
}

const SEARCH_STOPWORDS = new Set([
  "a", "about", "an", "and", "answer", "are", "as", "at", "be", "but", "by",
  "call", "can", "could", "did", "do", "does", "else", "exactly", "for", "from",
  "had", "has", "have", "how", "i", "in", "is", "it", "me", "my", "not", "nothing",
  "of", "on", "or", "our", "please", "reply", "should", "tell", "than", "that",
  "the", "their", "these", "they", "this", "those", "to", "tools", "was", "we",
  "were", "what", "when", "where", "which", "who", "why", "will", "with", "would",
  "you", "your",
]);

const SEARCH_TERM = /[\p{L}\p{N}_]+/gu;
const SENTENCE_SPLIT = /[?!.。！？；;\n]+/;
const INSTRUCTION_PREFIX = /^(?:不要|请|只|回答|输出|记住|调用|根据|please|do not|use|answer|reply)/i;

function contentTerms(value: string): string[] {
  const matched = value.match(SEARCH_TERM) ?? [];
  return matched.filter((term) => !SEARCH_STOPWORDS.has(term.toLowerCase()));
}

function queryCandidates(text: string): string[] {
  const candidates: string[] = [];
  for (const raw of text.split(SENTENCE_SPLIT)) {
    let value = raw.trim();
    if (!value) continue;
    const colon = Math.max(value.lastIndexOf("："), value.lastIndexOf(":"));
    if (colon >= 0 && colon < value.length - 1) {
      value = value.slice(colon + 1).trim();
    }
    if (!value || INSTRUCTION_PREFIX.test(value)) continue;
    if (contentTerms(value).length > 0) candidates.push(value);
  }
  return candidates;
}

export function searchQuery(text: string): string {
  const trimmed = text.trim();
  if (!trimmed) return "";
  const candidates = queryCandidates(trimmed);
  const selected = candidates.length > 0 ? candidates : [trimmed];
  const terms = selected.flatMap(contentTerms);
  return terms.slice(0, 8).join(" ").slice(0, 2_000);
}
