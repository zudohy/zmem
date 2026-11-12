import type { Plugin } from "@opencode-ai/plugin";
import { createMemoryHooks } from "./hooks";
import { writeStartupProbe } from "./probe";
import { configureTrace, pluginTrace } from "./trace";
import { tools } from "./tools";

function writeProbeSafely(config: unknown): void {
  try {
    writeStartupProbe(config);
  } catch {
    // The probe is diagnostic. A filesystem failure must not stop the host
    // from loading the memory tools.
    console.error("[memory-core] capability probe could not be written");
  }
}

export const MemoryCorePlugin: Plugin = async () => {
  configureTrace();
  pluginTrace("v1_server_start");
  // Record what is knowable before the config hook runs; the config hook then
  // records the observed config key. The config object is never modified.
  writeProbeSafely(undefined);

  const hooks = {
    config: async (config: unknown) => {
      writeProbeSafely(config);
    },
    tool: tools,
    ...createMemoryHooks(),
  };
  pluginTrace("v1_hooks_registered");
  return hooks;
};

const pluginModule = {
  id: "memory-core",
  server: MemoryCorePlugin,
};

export default pluginModule;
