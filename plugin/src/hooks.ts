import { createHash } from "node:crypto";
import type { Hooks } from "@opencode-ai/plugin";
import type { Message, Part } from "@opencode-ai/sdk";
import { createHookCore } from "./hook-core";
import {
  CONTEXT_MARKER,
  MAX_TOOL_ERROR_CHARS,
  MAX_TOOL_ERROR_SUMMARY_CHARS,
  metadataError,
  outputErrorMarker,
  type HookDeps,
} from "./hook-util";
import { pluginTrace } from "./trace";

export {
  COMPACTING_QUERY,
  CONTEXT_BUDGET_MS,
  CONTEXT_MARKER,
  createTaskTracker,
  searchQuery,
  type HookClient,
  type HookDeps,
  type SpawnFn,
  type TaskTracker,
} from "./hook-util";

export type MemoryHooks = {
  "chat.message": NonNullable<Hooks["chat.message"]>;
  "experimental.chat.messages.transform": NonNullable<
    Hooks["experimental.chat.messages.transform"]
  >;
  "experimental.session.compacting": NonNullable<
    Hooks["experimental.session.compacting"]
  >;
  "permission.ask": NonNullable<Hooks["permission.ask"]>;
  "command.execute.before": NonNullable<Hooks["command.execute.before"]>;
  "tool.execute.before": NonNullable<Hooks["tool.execute.before"]>;
  "tool.execute.after": NonNullable<Hooks["tool.execute.after"]>;
  flush(): Promise<void>;
};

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

function syntheticPartID(key: string, now: number): string {
  const hash = createHash("sha256").update(key).digest("hex").slice(0, 16);
  return `prt_memory_${hash}_${Math.floor(now).toString(36)}`;
}

export function createMemoryHooks(deps: HookDeps = {}): MemoryHooks {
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
          text_length: text.length,
        });
        if (!text) return;
        core.capture({
          sessionID: input.sessionID,
          messageID: input.messageID,
          agent: input.agent,
          text,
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
          marker: hasMarker(messages),
        });
        if (messages.length === 0 || hasMarker(messages)) return;

        const target = lastUserMessage(messages);
        if (!target) return;

        const sessionID = target.info.sessionID;
        const messageID = target.info.id;
        if (!sessionID || !messageID) return;

        const key = `${sessionID}:${messageID}`;
        const query = textOfParts(target.parts);
        if (!query) return;

        pluginTrace("v1_transform_fetch", {
          sessionID,
          messageID,
          query_length: query.length,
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
          synthetic: true,
        });
        pluginTrace("v1_transform_injected", {
          sessionID,
          messageID,
          text_length: text.length,
        });
      } catch {
        return;
      }
    },

    "experimental.session.compacting": async (input, output) => {
      try {
        if (!Array.isArray(output?.context)) return;
        const sessionID =
          typeof input?.sessionID === "string" && input.sessionID
            ? input.sessionID
            : "unknown";
        const text = await core.compactingContext(sessionID);
        if (!text) return;
        output.context.push(text);
      } catch {
        return;
      }
    },

    "permission.ask": async (input, output) => {
      try {
        const record = (input ?? {}) as Record<string, unknown>;
        core.recordDecision({
          sessionID: typeof record.sessionID === "string" ? record.sessionID : undefined,
          kind: "permission",
          decision: typeof output?.status === "string" ? output.status : undefined,
          permission: typeof record.type === "string" ? record.type : undefined,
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
          arguments: input.arguments,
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
          args: output?.args,
        });
      } catch {
        return;
      }
    },

    "tool.execute.after": async (input, output) => {
      try {
        const fromMetadata = metadataError(output?.metadata)?.slice(
          0,
          MAX_TOOL_ERROR_SUMMARY_CHARS,
        );
        const rawOutput = typeof output?.output === "string" ? output.output : "";
        const fromOutput = rawOutput
          ? outputErrorMarker(rawOutput, input.tool)
          : undefined;
        if (!fromMetadata && !fromOutput) {
          core.reportToolResult({
            sessionID: input.sessionID,
            callID: input.callID,
            tool: input.tool,
            summary: typeof output?.title === "string" ? output.title : undefined,
            outputBytes: typeof output?.output === "string" ? output.output.length : 0,
            body: typeof output?.output === "string" ? output.output : undefined,
          });
          return;
        }

        // Store the failure signal, not the whole tool output. A real error can
        // still carry a long stack trace, so keep the daemon's hard cap as a
        // final guard without turning every failure into an 8K atom.
        const content = (fromOutput ?? fromMetadata ?? "").slice(
          0,
          MAX_TOOL_ERROR_CHARS,
        );
        if (!content.trim()) return;

        core.reportToolError({
          sessionID: input.sessionID,
          callID: input.callID,
          tool: input.tool,
          content,
          error: fromMetadata ?? fromOutput,
        });
      } catch {
        return;
      }
    },

    flush: () => core.flush(),
  };
}
