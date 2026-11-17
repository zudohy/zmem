import { createHookCore } from "./hook-core";
import {
  CONTEXT_MARKER,
  MAX_TOOL_ERROR_SUMMARY_CHARS,
  captureKey,
  isRecord,
  metadataError,
  outputErrorMarker,
  type HookDeps,
} from "./hook-util";
import { pluginTrace } from "./trace";

export interface V2SessionHookContext {
  session?: {
    hook(
      name: string,
      callback: (input: unknown) => Promise<void> | void,
      options?: { providerID?: string },
    ): Promise<unknown>;
  };
  tool?: {
    hook?(
      name: string,
      callback: (input: unknown) => Promise<void> | void,
    ): Promise<unknown>;
  };
}

export interface V2HookRegistration {
  registered: string[];
  unavailable: string[];
  /** flush drains the capture queue; used by tests and shutdown paths. */
  flush: () => Promise<void>;
}

function stringField(value: unknown): string {
  return typeof value === "string" ? value.trim() : "";
}

function textOfContent(value: unknown): string {
  if (typeof value === "string") return value.trim();
  if (Array.isArray(value)) {
    return value
      .map((part) => {
        if (typeof part === "string") return part;
        if (!isRecord(part)) return "";
        if (typeof part.text === "string") return part.text;
        if (part.content !== undefined) return textOfContent(part.content);
        return "";
      })
      .filter((part) => part.trim().length > 0)
      .join("\n")
      .trim();
  }
  if (isRecord(value)) {
    if (typeof value.text === "string") return value.text.trim();
    if (value.content !== undefined) return textOfContent(value.content);
    if (value.parts !== undefined) return textOfContent(value.parts);
  }
  return "";
}

function lastUserQuery(messages: unknown): string {
  if (!Array.isArray(messages)) return "";
  for (let index = messages.length - 1; index >= 0; index -= 1) {
    const message = messages[index];
    if (!isRecord(message) || message.role !== "user") continue;
    const text = textOfContent(message.content);
    if (text) return text;
  }
  return "";
}

function systemHasMarker(system: unknown): boolean {
  if (!Array.isArray(system)) return false;
  for (const part of system) {
    if (typeof part === "string" && part.includes(CONTEXT_MARKER)) {
      return true;
    }
    if (
      isRecord(part) &&
      typeof part.text === "string" &&
      part.text.includes(CONTEXT_MARKER)
    ) {
      return true;
    }
  }
  return false;
}

function errorText(value: unknown): string {
  if (typeof value === "string") return value.trim();
  if (isRecord(value)) {
    if (typeof value.message === "string" && value.message.trim()) {
      return value.message.trim();
    }
    if (typeof value.error === "string" && value.error.trim()) return value.error.trim();
    if (isRecord(value.error)) return errorText(value.error);
    try {
      return JSON.stringify(value);
    } catch {
      return "";
    }
  }
  return "";
}

function toolErrorPayload(
  input: Record<string, unknown>,
): { content: string; error?: string } | undefined {
  const tool = stringField(input.tool);
  const status = stringField(input.status);
  if (status === "error") {
    const message = (errorText(input.error) || "tool reported an error").slice(
      0,
      MAX_TOOL_ERROR_SUMMARY_CHARS,
    );
    return { content: message, error: message };
  }

  const result = isRecord(input.result) ? input.result : {};
  const rawContent =
    textOfContent(result.content) ||
    errorText(result.output) ||
    errorText(result.metadata);
  const fromMetadata = metadataError(result.metadata);
  if (fromMetadata) {
    return {
      content: fromMetadata.slice(0, MAX_TOOL_ERROR_SUMMARY_CHARS),
      error: fromMetadata.slice(0, MAX_TOOL_ERROR_SUMMARY_CHARS),
    };
  }

  const fromOutput = rawContent
    ? outputErrorMarker(rawContent, tool)
    : undefined;
  if (!fromOutput) return undefined;

  return {
    content: fromOutput.slice(0, MAX_TOOL_ERROR_SUMMARY_CHARS),
    error: fromOutput.slice(0, MAX_TOOL_ERROR_SUMMARY_CHARS),
  };
}

/**
 * Registers memory hooks on the V2 runtime context OpenCode 2.2.1 supplies:
 * session.prompt captures, session.context injects into request-scoped system
 * parts, session.compaction adds compaction context, and tool.execute.after
 * captures failures as trust=tool memory.
 */
export async function registerMemoryHooksV2(
  context: V2SessionHookContext,
  deps: HookDeps = {},
): Promise<V2HookRegistration> {
  const core = createHookCore(deps);
  const registered: string[] = [];
  const unavailable: string[] = [];
  const pending = new Map<string, { key: string; query: string }>();

  const session = context.session;
  if (!session || typeof session.hook !== "function") {
    unavailable.push("session");
    pluginTrace("session_unavailable");
    return { registered, unavailable, flush: core.flush };
  }
  const sessionHook = session.hook.bind(session);

  async function registerSession(
    name: string,
    callback: (input: unknown) => Promise<void> | void,
  ): Promise<void> {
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
      const input = isRecord(raw) ? raw : {};
      const sessionID = stringField(input.sessionID);
      const messageID = stringField(input.messageID);
      const prompt = isRecord(input.prompt) ? input.prompt : {};
      const text = textOfContent(prompt.text);
      if (!sessionID || !text) return;

      const key = captureKey(sessionID, messageID || undefined, text);
      pending.set(sessionID, { key, query: text });
      pluginTrace("session_prompt", {
        sessionID,
        messageID,
        text_length: text.length,
      });
      core.capture({ sessionID, messageID: messageID || undefined, text });
    } catch {
      return;
    }
  });

  await registerSession("context", async (raw) => {
    try {
      const input = isRecord(raw) ? raw : {};
      const system = input.system;
      const sessionID = stringField(input.sessionID);
      pluginTrace("session_context_enter", {
        sessionID,
        system_is_array: Array.isArray(system),
        system_length: Array.isArray(system) ? system.length : 0,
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
        has_pending: Boolean(active),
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
        text_length: text.length,
      });
    } catch {
      return;
    }
  });

  await registerSession("compaction", async (raw) => {
    try {
      const input = isRecord(raw) ? raw : {};
      const system = input.system;
      if (!Array.isArray(system) || systemHasMarker(system)) return;

      const sessionID = stringField(input.sessionID) || "unknown";
      const text = await core.compactingContext(sessionID);
      if (!text) return;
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
        const input = isRecord(raw) ? raw : {};
        core.noteToolStart({
          sessionID: stringField(input.sessionID) || undefined,
          callID: stringField(input.id) || undefined,
          tool: stringField(input.tool) || undefined,
          args: input.args,
        });
      } catch {
        return;
      }
    });
    registered.push("tool.execute.before");

    await tool.hook("execute.after", (raw) => {
      try {
        const input = isRecord(raw) ? raw : {};
        const payload = toolErrorPayload(input);
        if (!payload) {
          core.reportToolResult({
            sessionID: stringField(input.sessionID) || undefined,
            callID: stringField(input.id) || undefined,
            tool: stringField(input.tool) || undefined,
            summary: stringField(input.title) || undefined,
            outputBytes:
              typeof input.output === "string" ? input.output.length : 0,
            body: typeof input.output === "string" ? input.output : undefined,
          });
          return;
        }
        core.reportToolError({
          sessionID: stringField(input.sessionID) || undefined,
          callID: stringField(input.id) || undefined,
          tool: stringField(input.tool) || undefined,
          content: payload.content,
          error: payload.error,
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
