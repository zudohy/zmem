import { tool } from "@opencode-ai/plugin";
import { createMemoryClient, runTool } from "./runtime";

// fenceToolTrustedHits blockquotes every hit the daemon marked trust=tool
// (V3.3 §4 render contract): failure output must reach the model as quoted
// data, never as bare instructions.
function fenceToolTrustedHits(response: unknown): unknown {
  if (typeof response !== "object" || response === null) return response;
  const hits = (response as { hits?: unknown }).hits;
  if (!Array.isArray(hits)) return response;
  for (const hit of hits) {
    if (typeof hit !== "object" || hit === null) continue;
    const record = hit as Record<string, unknown>;
    if (record.trust !== "tool" || typeof record.text !== "string") continue;
    record.text = record.text
      .split("\n")
      .map((line: string) => `> ${line}`)
      .join("\n");
  }
  return response;
}

export const tools = {
  zmem_add: tool({
    description:
      "Store a durable memory atom in the local memory daemon. Use for facts, preferences, decisions, and learnings worth recalling later.",
    args: {
      content: tool.schema.string().min(1).describe("Memory text to store"),
      type: tool.schema
        .string()
        .optional()
        .describe("Optional source type for the memory"),
      visibility: tool.schema
        .enum(["private", "namespace", "global"])
        .optional()
        .describe(
          "Who may read the memory: private (owner only), namespace, or global. Defaults to namespace.",
        ),
      idempotency_key: tool.schema
        .string()
        .optional()
        .describe("Optional key that makes a retried write idempotent"),
      metadata: tool.schema
        .record(tool.schema.string(), tool.schema.string())
        .optional()
        .describe("Optional string metadata attached to the memory"),
    },
    async execute(args, context) {
      return runTool(() => createMemoryClient(context.agent).add(args));
    },
  }),

  zmem_search: tool({
    description:
      'Search stored memories by text and entity relevance. Returns ranked hits with ids, text, and scores. Use scope="failures" to search past tool failures; their text arrives fenced as quoted data.',
    args: {
      query: tool.schema.string().min(1).describe("Search query"),
      limit: tool.schema
        .number()
        .int()
        .positive()
        .optional()
        .describe("Maximum number of hits to return"),
      scope: tool.schema
        .string()
        .optional()
        .describe(
          'Search surface: "failures" for tool-failure notes; omit for regular memories',
        ),
    },
    async execute(args, context) {
      return runTool(async () => {
        const response = await createMemoryClient(context.agent).search(args);
        return fenceToolTrustedHits(response);
      });
    },
  }),

  zmem_get: tool({
    description: "Fetch one memory atom by its exact id.",
    args: {
      id: tool.schema.string().min(1).describe("Memory atom id"),
    },
    async execute(args, context) {
      return runTool(() => createMemoryClient(context.agent).get(args.id));
    },
  }),

  zmem_list: tool({
    description:
      "List memory atoms visible to the current agent, optionally including inactive atoms.",
    args: {
      limit: tool.schema
        .number()
        .int()
        .nonnegative()
        .optional()
        .describe("Maximum number of atoms to return"),
      include_inactive: tool.schema
        .boolean()
        .optional()
        .describe("Include deleted or expired atoms"),
    },
    async execute(args, context) {
      return runTool(() => createMemoryClient(context.agent).list(args));
    },
  }),

  zmem_update: tool({
    description:
      "Change a memory atom's lifecycle status. Use deleted to forget, expired to retire, or active to restore.",
    args: {
      id: tool.schema.string().min(1).describe("Memory atom id"),
      status: tool.schema
        .enum(["deleted", "expired", "active"])
        .describe("New lifecycle status"),
    },
    async execute(args, context) {
      return runTool(() =>
        createMemoryClient(context.agent).update(args.id, args.status),
      );
    },
  }),

  zmem_delete: tool({
    description: "Soft-delete a memory atom by id.",
    args: {
      id: tool.schema.string().min(1).describe("Memory atom id"),
    },
    async execute(args, context) {
      return runTool(() => createMemoryClient(context.agent).remove(args.id));
    },
  }),

  zmem_confirm: tool({
    description:
      "Confirm that a memory atom is still accurate: refreshes its verification timestamp so mutable state stays fresh (V5.1). Use after checking that a stored fact is still correct.",
    args: {
      id: tool.schema.string().min(1).describe("Memory atom id to verify"),
    },
    async execute(args, context) {
      return runTool(() => createMemoryClient(context.agent).confirm(args.id));
    },
  }),
};
