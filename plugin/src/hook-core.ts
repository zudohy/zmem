import { createMemoryClient, memoryHome } from "./runtime";
import {
  COMPACTING_QUERY,
  CONTEXT_MARKER,
  CONTEXT_BUDGET_MS,
  MAX_TOOL_ERROR_CHARS,
  MAX_PENDING_TOOL_STARTS,
  MAX_QUEUED_EVENTS,
  QUEUE_FLUSH_BATCH,
  QUEUE_FLUSH_INTERVAL_MS,
  MAX_TOOL_BODY_UPLOAD,
  MAX_TOOL_SUMMARY_CHARS,
  captureKey,
  createTaskTracker,
  defaultSpawn,
  errorCode,
  hookTrace,
  isRecord,
  remember,
  searchQuery,
  summarizeToolArgs,
  toolErrorKey,
  type CaptureInput,
  type HookClient,
  type HookCore,
  type HookDeps,
  type DecisionInput,
  type ToolErrorCaptureInput,
  type ToolResultInput,
  type ToolStartInput,
} from "./hook-util";
import type { ToolErrorInput } from "./runtime";

export function createHookCore(deps: HookDeps = {}): HookCore {
  const client = deps.client ?? (createMemoryClient() as HookClient);
  const spawn = deps.spawn ?? defaultSpawn;
  const tracker = deps.tracker ?? createTaskTracker();
  const home = deps.home ?? (() => memoryHome());

  let spawnAttempted = false;
  const now = deps.now ?? Date.now;
  // callID -> start time, so a result can carry its duration.
  const toolStarts = new Map<string, { tool: string; startedAt: number; args?: string }>();
  // Low-priority capture queue: prompts stay synchronous, tool results and
  // decisions are batched so a burst cannot stall the host.
  const queue: Array<() => Promise<unknown>> = [];
  let queueDropped = 0;
  let flushTimer: ReturnType<typeof setTimeout> | undefined;

  function drainQueue(): Promise<void> {
    if (flushTimer !== undefined) {
      clearTimeout(flushTimer);
      flushTimer = undefined;
    }
    const batch = queue.splice(0, QUEUE_FLUSH_BATCH);
    return Promise.all(
      batch.map(async (send) => {
        try {
          await send();
        } catch (error) {
          noteFailure(error);
        }
      }),
    ).then(() => {
      if (queue.length > 0) scheduleFlush();
    });
  }

  function scheduleFlush(): void {
    if (flushTimer !== undefined) return;
    const handle = setTimeout(() => {
      flushTimer = undefined;
      void drainQueue();
    }, QUEUE_FLUSH_INTERVAL_MS) as unknown as { unref?: () => void };
    if (typeof handle.unref === "function") handle.unref();
    flushTimer = handle as unknown as ReturnType<typeof setTimeout>;
  }

  function enqueue(send: () => Promise<unknown>): void {
    if (queue.length >= MAX_QUEUED_EVENTS) {
      queue.shift();
      queueDropped += 1;
    }
    queue.push(send);
    scheduleFlush();
  }

  function toolStartKey(input: ToolStartInput): string {
    const callID = input.callID?.trim();
    if (callID) return `${input.sessionID ?? ""}:${callID}`;
    return `${input.sessionID ?? ""}:${input.tool ?? ""}`;
  }
  const captures = new Set<string>();
  const toolErrors = new Set<string>();
  const injected = new Set<string>();
  const compacted = new Set<string>();

  function trySpawnDaemon(): void {
    if (spawnAttempted) return;
    spawnAttempted = true;
    try {
      const child = spawn(["zmem", "daemon", "start", "--home", home()]);
      const handle = child as { unref?: () => void } | null | undefined;
      if (handle && typeof handle.unref === "function") handle.unref();
    } catch {
      return;
    }
  }

  function noteFailure(error: unknown): void {
    const code =
      error instanceof Error && error.name === "MemoryPluginError"
        ? (error as Error & { code?: string }).code
        : undefined;
    if (code === "http_error" || code === "invalid_response") {
      return;
    }
    trySpawnDaemon();
  }

  async function fetchContext(query: string): Promise<string | null> {
    const shaped = searchQuery(query);
    if (!shaped) return null;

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
        client.context(
          { query: shaped, fallback_core: true },
          { signal: controller.signal },
        ),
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

  return {
    noteToolStart(input: ToolStartInput): void {
      try {
        const key = toolStartKey(input);
        if (toolStarts.has(key)) return;
        if (toolStarts.size >= MAX_PENDING_TOOL_STARTS) {
          const oldest = toolStarts.keys().next();
          if (!oldest.done) toolStarts.delete(oldest.value);
        }
        toolStarts.set(key, {
          tool: input.tool ?? "",
          startedAt: now(),
          args: input.args === undefined ? undefined : summarizeToolArgs(input.tool, input.args),
        });
      } catch {
        return;
      }
    },

    recordDecision(input: DecisionInput): void {
      try {
        const isCommand = input.kind === "command";
        const detail = isCommand
          ? [input.command, input.arguments].filter(Boolean).join(" ")
          : [input.permission, input.decision].filter(Boolean).join(" -> ");
        const text = (detail || input.kind).trim().slice(0, MAX_TOOL_SUMMARY_CHARS);
        if (!text) return;

        const metadata: Record<string, string> = {
          source: "opencode",
          hook: isCommand ? "command.execute.before" : "permission.ask",
          kind: input.kind,
        };
        if (input.sessionID) metadata.session_id = input.sessionID;
        if (input.decision) metadata.decision = input.decision;
        if (input.permission) metadata.permission = input.permission;
        if (isCommand && input.command) metadata.command = input.command.slice(0, 200);

        enqueue(async () => {
          await client.event({ content: text, type: "api", metadata, extract: false });
          hookTrace({ kind: "decision", decision_kind: input.kind, text_length: text.length });
        });
      } catch {
        return;
      }
    },

    reportToolResult(input: ToolResultInput): void {
      try {
        const key = toolStartKey(input);
        const started = toolStarts.get(key);
        if (started) toolStarts.delete(key);
        const durationMs = started ? Math.max(0, now() - started.startedAt) : 0;
        const tool = (input.tool ?? started?.tool ?? "tool").trim() || "tool";
        const args = (input.args ?? started?.args ?? "").trim();
        const body = (input.body ?? "").slice(0, MAX_TOOL_BODY_UPLOAD);
        const rawSummary = (input.summary ?? "").trim();
        const head = args ? `${tool}(${args})` : tool;
        const summary = (rawSummary ? `${head}: ${rawSummary}` : `${head}: ok`).slice(0, MAX_TOOL_SUMMARY_CHARS);

        const metadata: Record<string, string> = {
          source: "opencode",
          hook: "tool.execute.after",
          tool,
          status: "ok",
          duration_ms: String(durationMs),
        };
        if (input.sessionID) metadata.session_id = input.sessionID;
        if (input.callID) metadata.call_id = input.callID;
        if (typeof input.exitCode === "number") metadata.exit_code = String(input.exitCode);
        if (typeof input.outputBytes === "number") {
          metadata.output_bytes = String(input.outputBytes);
        }
        if (args) metadata.args = args;

        enqueue(async () => {
          await client.event({
            content: summary,
            type: "tool",
            body: body || undefined,
            metadata,
            extract: false,
          });
          hookTrace({ kind: "tool-result", tool, duration_ms: durationMs });
        });
      } catch {
        return;
      }
    },

    capture(input: CaptureInput): void {
      try {
        const text = input.text.trim();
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
            const result = await client.event({
              content: text,
              type: "message",
              idempotency_key: key,
              metadata,
              extract: true,
            });
            const event =
              isRecord(result) && isRecord(result.event) ? result.event : undefined;
            if (event) {
              hookTrace({
                kind: "capture",
                key,
                event_id: typeof event.id === "string" ? event.id : undefined,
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

    async injectContext(key: string, query: string): Promise<string | null> {
      try {
        if (!key || injected.has(key)) return null;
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
          text_length: text.length,
        });
        return text;
      } catch {
        return null;
      }
    },

    async compactingContext(sessionID: string): Promise<string | null> {
      try {
        if (compacted.has(sessionID)) return null;
        const started = Date.now();
        const text = await fetchContext(COMPACTING_QUERY);
        const elapsed = Date.now() - started;
        if (!text) {
          hookTrace({
            kind: "compaction",
            session_id: sessionID,
            injected: false,
            elapsed_ms: elapsed,
          });
          return null;
        }
        remember(compacted, sessionID);
        hookTrace({
          kind: "compaction",
          session_id: sessionID,
          injected: true,
          elapsed_ms: elapsed,
          text_length: text.length,
        });
        return text;
      } catch {
        return null;
      }
    },

    reportToolError(input: ToolErrorCaptureInput): void {
      try {
        const content = input.content.trim().slice(0, MAX_TOOL_ERROR_CHARS);
        if (!content) return;

        const key = toolErrorKey(
          { sessionID: input.sessionID, callID: input.callID, tool: input.tool },
          content,
        );
        if (toolErrors.has(key)) return;
        remember(toolErrors, key);

        const payload: ToolErrorInput = { content, tool: input.tool };
        if (input.sessionID) payload.session_id = input.sessionID;
        if (input.callID) payload.call_id = input.callID;
        const errorText = input.error?.trim();
        if (errorText) payload.error = errorText.slice(0, 500);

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
    },
  };
}
