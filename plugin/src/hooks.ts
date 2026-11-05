import { createHash } from "node:crypto";
import type { Hooks } from "@opencode-ai/plugin";
import type { Message, Part } from "@opencode-ai/sdk";
import {
  MemoryPluginError,
  createMemoryClient,
  memoryHome,
  type ContextInput,
  type ContextResult,
  type EventInput,
  type RequestOptions,
  type ToolErrorInput,
} from "./runtime";

/** Marker the daemon's ContextBuilder opens every block with. */
export const CONTEXT_MARKER = "## Memory Context";
/** Hard upper bound on a context fetch from inside a hook. */
export const CONTEXT_BUDGET_MS = 50;
/** Query used when the compacting hook has no user text to search with. */
export const COMPACTING_QUERY = "session state decisions learnings";
/** Tool output is capped before it reaches the daemon body limit. */
export const MAX_TOOL_ERROR_CHARS = 8_000;

const SEEN_LIMIT = 1_024;

export type SpawnFn = (command: string[]) => unknown;

export interface TaskTracker {
  track<T>(task: Promise<T>): void;
  flush(): Promise<void>;
}

/** The subset of MemoryClient the hooks call. */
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

export type MemoryHooks = {
  "chat.message": NonNullable<Hooks["chat.message"]>;
  "experimental.chat.messages.transform": NonNullable<
    Hooks["experimental.chat.messages.transform"]
  >;
  "experimental.session.compacting": NonNullable<
    Hooks["experimental.session.compacting"]
  >;
  "tool.execute.after": NonNullable<Hooks["tool.execute.after"]>;
  /** Awaits every detached capture; tests use it, production hooks never do. */
  flush(): Promise<void>;
};

/**
 * Tracks detached promises so tests can drain them. Production hooks never
 * await a task; a rejected task never escapes because track() observes it.
 */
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

function isRecord(value: unknown): value is Record<string, unknown> {
  return typeof value === "object" && value !== null && !Array.isArray(value);
}

function remember(seen: Set<string>, key: string): void {
  seen.add(key);
  if (seen.size <= SEEN_LIMIT) return;
  const oldest = seen.values().next().value;
  if (oldest !== undefined) seen.delete(oldest);
}

function stableHash(value: string): string {
  return createHash("sha256").update(value).digest("hex");
}

function textOfParts(parts: ReadonlyArray<Part>): string {
  const chunks: string[] = [];
  for (const part of parts) {
    if (part.type !== "text") continue;
    const text = part.text.trim();
    if (text) chunks.push(text);
  }
  return chunks.join("\n");
}

function hasMarker(messages: ReadonlyArray<{ parts: Part[] }>): boolean {
  for (const message of messages) {
    for (const part of message.parts) {
      if (part.type === "text" && part.text.includes(CONTEXT_MARKER)) {
        return true;
      }
    }
  }
  return false;
}

function lastUserMessage(
  messages: ReadonlyArray<{ info: Message; parts: Part[] }>,
): { info: Message; parts: Part[] } | undefined {
  for (let index = messages.length - 1; index >= 0; index -= 1) {
    const message = messages[index];
    if (message?.info.role === "user") return message;
  }
  return undefined;
}

function captureKey(sessionID: string, messageID: string | undefined, text: string): string {
  if (sessionID && messageID) return `opencode:${sessionID}:${messageID}`;
  return `opencode:hash:${stableHash(`${sessionID}\u0000${text}`)}`;
}

function toolErrorKey(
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

function metadataError(metadata: unknown): string | undefined {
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

function outputErrorMarker(output: string): string | undefined {
  for (const raw of output.split(/\r?\n/)) {
    const line = raw.trim();
    if (!line) continue;
    if (ERROR_LINE.test(line) || FAILURE_LINE.test(line) || INLINE_ERROR.test(line)) {
      return line.slice(0, 500);
    }
  }
  return undefined;
}

function syntheticPartID(key: string, now: number): string {
  return `prt_memory_${stableHash(key).slice(0, 16)}_${Math.floor(now).toString(36)}`;
}

function defaultSpawn(command: string[]): unknown {
  if (typeof Bun === "undefined" || typeof Bun.spawn !== "function") return undefined;
  return Bun.spawn(command, { stdout: "ignore", stderr: "ignore" });
}

/**
 * Builds the real OpenCode hooks. Tests inject the client, spawn, clock, and
 * task tracker so no hook reaches a real daemon or process.
 */
export function createMemoryHooks(deps: HookDeps = {}): MemoryHooks {
  const client = deps.client ?? (createMemoryClient() as HookClient);
  const spawn = deps.spawn ?? defaultSpawn;
  const now = deps.now ?? Date.now;
  const tracker = deps.tracker ?? createTaskTracker();
  const home = deps.home ?? (() => memoryHome());

  let spawnAttempted = false;
  const captures = new Set<string>();
  const toolErrors = new Set<string>();
  const injected = new Set<string>();
  const compacted = new Set<string>();

  function trySpawnDaemon(): void {
    if (spawnAttempted) return;
    spawnAttempted = true;
    try {
      const child = spawn(["mem", "daemon", "start", "--home", home()]);
      const handle = child as { unref?: () => void } | null | undefined;
      if (handle && typeof handle.unref === "function") handle.unref();
    } catch {
      // A missing executable or a spawn failure must not affect the turn.
    }
  }

  function noteFailure(error: unknown): void {
    if (
      error instanceof MemoryPluginError &&
      (error.code === "http_error" || error.code === "invalid_response")
    ) {
      return;
    }
    trySpawnDaemon();
  }

  async function fetchContext(query: string): Promise<string | null> {
    const trimmed = query.trim();
    if (!trimmed) return null;

    const controller = new AbortController();
    let timedOut = false;
    let timer: ReturnType<typeof setTimeout> | undefined;
    const timeout = new Promise<null>((resolve) => {
      timer = setTimeout(() => {
        timedOut = true;
        controller.abort();
        resolve(null);
      }, CONTEXT_BUDGET_MS);
      const handle = timer as unknown as { unref?: () => void };
      if (typeof handle.unref === "function") handle.unref();
    });

    try {
      const result = await Promise.race([
        client.context({ query: trimmed.slice(0, 2_000) }, { signal: controller.signal }),
        timeout,
      ]);
      if (timedOut) {
        trySpawnDaemon();
        return null;
      }
      if (!isRecord(result)) return null;
      const text = typeof result.text === "string" ? result.text.trim() : "";
      if (!text || text === CONTEXT_MARKER) return null;
      return text;
    } catch (error) {
      noteFailure(error);
      return null;
    } finally {
      if (timer !== undefined) clearTimeout(timer);
    }
  }

  const hooks: MemoryHooks = {
    "chat.message": async (input, output) => {
      try {
        const parts = Array.isArray(output?.parts) ? output.parts : [];
        const text = textOfParts(parts);
        if (!text) return;

        const key = captureKey(input.sessionID, input.messageID, text);
        if (captures.has(key)) return;
        remember(captures, key);

        const metadata: Record<string, string> = {
          source: "opencode",
          session_id: input.sessionID,
        };
        if (input.messageID) metadata.message_id = input.messageID;
        if (input.agent) metadata.agent = input.agent;

        const task = (async () => {
          try {
            await client.event({
              content: text,
              type: "message",
              idempotency_key: key,
              metadata,
            });
          } catch (error) {
            noteFailure(error);
          }
        })();
        tracker.track(task);
      } catch {
        // Capture is best effort and must never fail the turn.
      }
    },

    "experimental.chat.messages.transform": async (_input, output) => {
      try {
        const messages = Array.isArray(output?.messages) ? output.messages : [];
        if (messages.length === 0 || hasMarker(messages)) return;

        const target = lastUserMessage(messages);
        if (!target) return;

        const sessionID = target.info.sessionID;
        const messageID = target.info.id;
        if (!sessionID || !messageID) return;

        const key = `${sessionID}:${messageID}`;
        if (injected.has(key)) return;

        const query = textOfParts(target.parts);
        if (!query) return;

        const text = await fetchContext(query);
        if (!text || !Array.isArray(target.parts)) return;

        remember(injected, key);
        target.parts.push({
          id: syntheticPartID(key, now()),
          sessionID,
          messageID,
          type: "text",
          text,
          synthetic: true,
        });
      } catch {
        // Injection is best effort and must never fail the turn.
      }
    },

    "experimental.session.compacting": async (input, output) => {
      try {
        if (!Array.isArray(output?.context)) return;
        const sessionID =
          typeof input?.sessionID === "string" && input.sessionID ? input.sessionID : "unknown";
        if (compacted.has(sessionID)) return;

        const text = await fetchContext(COMPACTING_QUERY);
        if (!text) return;

        remember(compacted, sessionID);
        output.context.push(text);
      } catch {
        // Compaction context is best effort and must never fail the turn.
      }
    },

    "tool.execute.after": async (input, output) => {
      try {
        const fromMetadata = metadataError(output?.metadata);
        const rawOutput = typeof output?.output === "string" ? output.output : "";
        const fromOutput = rawOutput ? outputErrorMarker(rawOutput) : undefined;
        if (!fromMetadata && !fromOutput) return;

        const content = (rawOutput.trim() || fromMetadata || fromOutput || "").slice(
          0,
          MAX_TOOL_ERROR_CHARS,
        );
        if (!content.trim()) return;

        const key = toolErrorKey(input, content);
        if (toolErrors.has(key)) return;
        remember(toolErrors, key);

        const payload: ToolErrorInput = { content: content.trim(), tool: input.tool };
        const errorText = fromMetadata ?? fromOutput;
        if (errorText) payload.error = errorText.slice(0, 500);

        const task = (async () => {
          try {
            await client.toolError(payload);
          } catch (error) {
            noteFailure(error);
          }
        })();
        tracker.track(task);
      } catch {
        // Error capture is best effort and must never fail the tool result.
      }
    },

    flush: () => tracker.flush(),
  };

  return hooks;
}
