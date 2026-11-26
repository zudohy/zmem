import { mkdirSync, readFileSync, writeFileSync } from "node:fs";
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
  /** C2 slot: whether this host exposes an assistant-message stream
   * (V3.3 §5). False on every shipped host; the probe records it so the
   * diagnostic never has to guess. */
  assistantStream?: boolean;
  checkedAt?: string;
}

export interface ProbeDocument {
  hostVersion: string;
  pluginApiVersion: string;
  configKey: ConfigKey;
  contextAgent: boolean;
  chatMessageAgent: boolean;
  assistantStream: boolean;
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

/**
 * Detects the key that configured this plugin from the host's own config
 * source. The V2 host does not expose the resolved config to a plugin, so the
 * custom-config file named by OPENCODE_CONFIG (or the inline
 * OPENCODE_CONFIG_CONTENT) is the closest observable document. An unreadable
 * or absent source is reported as unknown instead of guessed.
 */
export function configKeyFromEnv(env: NodeJS.ProcessEnv = process.env): ConfigKey {
  const file = env.OPENCODE_CONFIG?.trim();
  if (file) {
    try {
      return detectConfigKey(JSON.parse(readFileSync(file, "utf8")));
    } catch {
      return "unknown";
    }
  }
  const inline = env.OPENCODE_CONFIG_CONTENT?.trim();
  if (inline) {
    try {
      return detectConfigKey(JSON.parse(inline));
    } catch {
      return "unknown";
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
    assistantStream: input.assistantStream ?? false,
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
  assistantStream = false,
): ProbeDocument {
  const input = probeInputFromEnv(config, env);
  input.assistantStream = assistantStream;
  return writeProbe(resolveProbePath(input.home, env), input);
}

/**
 * Writes the probe for a V2 server plugin, where the host supplies its own
 * version and no resolved config object. The config key comes from the
 * env-named config source and the home comes from MEMORY_HOME.
 */
export function writeHostProbe(
  hostVersion: string | undefined,
  env: NodeJS.ProcessEnv = process.env,
  assistantStream = false,
): ProbeDocument {
  const home = memoryHome(env);
  const capabilities = pinnedApiCapabilities();
  return writeProbe(resolveProbePath(home, env), {
    hostVersion:
      hostVersion?.trim() ||
      env.OPENCODE_VERSION?.trim() ||
      DEFAULT_HOST_VERSION,
    configKey: configKeyFromEnv(env),
    contextAgent: capabilities.contextAgent,
    chatMessageAgent: capabilities.chatMessageAgent,
    assistantStream,
    home,
  });
}
