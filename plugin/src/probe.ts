import { mkdirSync, writeFileSync } from "node:fs";
import { dirname, join } from "node:path";
import { memoryHome } from "./runtime";

export const PLUGIN_API_VERSION = "1.19.5";
export const DEFAULT_HOST_VERSION = "2.2.1";
export const PROBE_FILE = "plugin-probe.json";

export type ConfigKey = "plugins" | "plugin" | "unknown";

export interface ApiCapabilities {
  contextAgent: boolean;
  chatMessageAgent: boolean;
}

export interface ProbeInput {
  hostVersion: string;
  configKey: ConfigKey;
  contextAgent: boolean;
  chatMessageAgent: boolean;
  home: string;
  checkedAt?: string;
}

export interface ProbeDocument {
  hostVersion: string;
  pluginApiVersion: string;
  configKey: ConfigKey;
  contextAgent: boolean;
  chatMessageAgent: boolean;
  checkedAt: string;
  home: string;
}

/**
 * The pinned @opencode-ai/plugin 1.19.5 contract has a required
 * ToolContext.agent and an optional agent field on the chat.message input.
 * Both capabilities are therefore available to this plugin.
 */
export function pinnedApiCapabilities(): ApiCapabilities {
  return { contextAgent: true, chatMessageAgent: true };
}

export function detectConfigKey(config: unknown): ConfigKey {
  if (typeof config === "object" && config !== null && !Array.isArray(config)) {
    if (Object.prototype.hasOwnProperty.call(config, "plugins")) {
      return "plugins";
    }
    if (Object.prototype.hasOwnProperty.call(config, "plugin")) {
      return "plugin";
    }
  }
  return "unknown";
}

export function resolveProbePath(
  home: string,
  env: NodeJS.ProcessEnv = process.env,
): string {
  const override = env.MEMORY_PROBE_PATH?.trim();
  return override ? override : join(home, PROBE_FILE);
}

/** Writes exactly the supplied probe input; no environment is read here. */
export function writeProbe(path: string, input: ProbeInput): ProbeDocument {
  const document: ProbeDocument = {
    hostVersion: input.hostVersion,
    pluginApiVersion: PLUGIN_API_VERSION,
    configKey: input.configKey,
    contextAgent: input.contextAgent,
    chatMessageAgent: input.chatMessageAgent,
    checkedAt: input.checkedAt ?? new Date().toISOString(),
    home: input.home,
  };

  mkdirSync(dirname(path), { recursive: true });
  writeFileSync(path, `${JSON.stringify(document, null, 2)}\n`, "utf8");
  return document;
}

export function probeInputFromEnv(
  config: unknown,
  env: NodeJS.ProcessEnv = process.env,
): ProbeInput {
  const home = memoryHome(env);
  const capabilities = pinnedApiCapabilities();
  return {
    hostVersion: env.OPENCODE_VERSION?.trim() || DEFAULT_HOST_VERSION,
    configKey: detectConfigKey(config),
    contextAgent: capabilities.contextAgent,
    chatMessageAgent: capabilities.chatMessageAgent,
    home,
  };
}

export function writeStartupProbe(
  config: unknown,
  env: NodeJS.ProcessEnv = process.env,
): ProbeDocument {
  const input = probeInputFromEnv(config, env);
  return writeProbe(resolveProbePath(input.home, env), input);
}
