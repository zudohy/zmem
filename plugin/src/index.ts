import type { Plugin } from "@opencode-ai/plugin";
import { createMemoryHooks } from "./hooks";
import { writeStartupProbe } from "./probe";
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

const MemoryCorePlugin: Plugin = async () => {
  // Record what is knowable before the config hook runs; the config hook then
  // records the observed config key. The config object is never modified.
  writeProbeSafely(undefined);

  return {
    config: async (config) => {
      writeProbeSafely(config);
    },
    tool: tools,
    ...createMemoryHooks(),
  };
};

export default MemoryCorePlugin;
