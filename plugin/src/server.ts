import { tool } from "@opencode-ai/plugin";
import { createV2Adapter } from "./host-adapter";
import { type V2SessionHookContext } from "./v2-hooks";
import { writeHostProbe } from "./probe";
import { configureTrace, pluginTrace } from "./trace";
import { tools } from "./tools";

export const SERVER_PLUGIN_ID = "zmem";

export interface V2ToolContext {
  readonly agent?: string;
  readonly [key: string]: unknown;
}

export interface V2ToolRegistration {
  name: string;
  description: string;
  input: unknown;
  execute(input: unknown, context: V2ToolContext): Promise<{ content: string }>;
}

export interface V2ToolEditor {
  add(registration: V2ToolRegistration): void;
}

export interface V2PluginContext extends V2SessionHookContext {
  readonly app?: { readonly version?: string };
  readonly tool: {
    transform(edit: (editor: V2ToolEditor) => void): Promise<unknown> | unknown;
    hook?(
      name: string,
      callback: (input: unknown) => Promise<void> | void,
    ): Promise<unknown>;
  };
}

export interface V2Plugin {
  readonly id: string;
  setup(context: V2PluginContext): Promise<void>;
}

function resultContent(result: unknown): string {
  if (typeof result === "string") return result;
  if (typeof result === "object" && result !== null && "output" in result) {
    const output = (result as { output?: unknown }).output;
    if (typeof output === "string") return output;
  }
  return JSON.stringify(result);
}

async function initialize(context: V2PluginContext): Promise<void> {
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

  // Hooks first: on OpenCode 2.2.1, session hooks registered after
  // tool.transform are not invoked. The adapter owns the host mechanics.
  const registration = await adapter.register();
  pluginTrace("hooks_registered", {
    registered: registration.registered,
    unavailable: registration.unavailable,
  });

  await context.tool.transform((editor) => {
    for (const [name, definition] of Object.entries(tools)) {
      editor.add({
        name,
        description: definition.description,
        input: tool.schema.toJSONSchema(tool.schema.object(definition.args)),
        async execute(input, toolContext) {
          const result = await definition.execute(
            input as never,
            toolContext as never,
          );
          return { content: resultContent(result) };
        },
      });
    }
  });
  pluginTrace("setup_complete");
}

export function createZmemServerPlugin(): V2Plugin {
  let setupPromise: Promise<void> | undefined;
  return {
    id: SERVER_PLUGIN_ID,
    setup(context) {
      if (setupPromise) {
        pluginTrace("setup_reused");
        return setupPromise;
      }
      setupPromise = initialize(context);
      return setupPromise;
    },
  };
}

export const zmemServerPlugin = createZmemServerPlugin();

export default zmemServerPlugin;
