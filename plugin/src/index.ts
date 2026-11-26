import type { Plugin } from "@opencode-ai/plugin";
import { createV1Adapter } from "./host-adapter";
import { writeStartupProbe } from "./probe";
import { configureTrace, pluginTrace } from "./trace";
import { tools } from "./tools";

const adapter = createV1Adapter();

function writeProbeSafely(config: unknown): void {
  try {
    writeStartupProbe(config, process.env, adapter.capabilities().assistantStream);
  } catch {
    // The probe is diagnostic. A filesystem failure must not stop the host
    // from loading the memory tools.
    console.error("[zmem] capability probe could not be written");
  }
}

export const ZmemPlugin: Plugin = async () => {
  configureTrace();
  pluginTrace("v1_server_start");
  // Record what is knowable before the config hook runs; the config hook then
  // records the observed config key. The config object is never modified.
  writeProbeSafely(undefined);

  const hooks = await adapter.register();
  pluginTrace("v1_hooks_registered", {
    capabilities: adapter.capabilities(),
  });
  return {
    config: async (config: unknown) => {
      writeProbeSafely(config);
    },
    tool: tools,
    ...hooks,
  };
};

const pluginModule = {
  id: "zmem",
  server: ZmemPlugin,
};

export default pluginModule;
