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
export const CONTEXT_BUDGET_MS = 120;
export const COMPACTING_QUERY = "session state decisions learnings";
export const MAX_TOOL_ERROR_CHARS = 8_000;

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

export interface HookCore {
  capture(input: CaptureInput): void;
  injectContext(key: string, query: string): Promise<string | null>;
  compactingContext(sessionID: string): Promise<string | null>;
  reportToolError(input: ToolErrorCaptureInput): void;
  flush(): Promise<void>;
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
const INLINE_ERROR = /\b(?:error|exception)\s*:/i;

export function outputErrorMarker(output: string): string | undefined {
  for (const raw of output.split(/\r?\n/)) {
    const line = raw.trim();
    if (!line) continue;
    if (ERROR_LINE.test(line) || FAILURE_LINE.test(line) || INLINE_ERROR.test(line)) {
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

function contentTerms(value: string): string[] {
  const matched = value.match(SEARCH_TERM) ?? [];
  return matched.filter((term) => !SEARCH_STOPWORDS.has(term.toLowerCase()));
}

// FTS5 treats every term as AND and rejects bare punctuation, so a natural
// question needs its first sentence and question words reduced to terms.
export function searchQuery(text: string): string {
  const trimmed = text.trim();
  if (!trimmed) return "";
  const firstSentence = trimmed.split(/[?!.\n]/, 1)[0] ?? trimmed;
  const selected = contentTerms(firstSentence);
  const terms = selected.length > 0 ? selected : contentTerms(trimmed);
  return terms.slice(0, 8).join(" ").slice(0, 2_000);
}
