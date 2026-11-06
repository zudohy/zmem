import { tool } from "@opencode-ai/plugin";
import { createMemoryClient, runTool } from "./runtime";

export const tools = {
  memory_add: tool({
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

  memory_search: tool({
    description:
      "Search stored memories by text and entity relevance. Returns ranked hits with ids, text, and scores.",
    args: {
      query: tool.schema.string().min(1).describe("Search query"),
      limit: tool.schema
        .number()
        .int()
        .positive()
        .optional()
        .describe("Maximum number of hits to return"),
    },
    async execute(args, context) {
      return runTool(() => createMemoryClient(context.agent).search(args));
    },
  }),

  memory_get: tool({
    description: "Fetch one memory atom by its exact id.",
    args: {
      id: tool.schema.string().min(1).describe("Memory atom id"),
    },
    async execute(args, context) {
      return runTool(() => createMemoryClient(context.agent).get(args.id));
    },
  }),

  memory_list: tool({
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

  memory_update: tool({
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

  memory_delete: tool({
    description: "Soft-delete a memory atom by id.",
    args: {
      id: tool.schema.string().min(1).describe("Memory atom id"),
    },
    async execute(args, context) {
      return runTool(() => createMemoryClient(context.agent).remove(args.id));
    },
  }),
};
