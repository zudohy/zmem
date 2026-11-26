import { createMemoryHooks, type MemoryHooks } from "./hooks";
import {
  registerMemoryHooksV2,
  type V2HookRegistration,
  type V2SessionHookContext,
} from "./v2-hooks";
import type { HookDeps } from "./hook-util";

/**
 * What one host can give the capture layer (V3.3 §5). assistantStream is the
 * C2 slot: no shipped host exposes an assistant-message hook, so it is false
 * until a host upgrade lights it up — the adapter contract keeps that a
 * capability-probe change, never a core rewrite.
 */
export interface HostCapabilities {
  assistantStream: boolean;
  compaction: boolean;
  permission: boolean;
  commandEvents: boolean;
}

/**
 * One host's integration. Adapters own the registration mechanics and the
 * host payload shapes; the shared core owns the behavior. Entry files only
 * construct an adapter, read its capabilities, and register — no host
 * knowledge leaks into the entries.
 */
export interface HostAdapter {
  capabilities(): HostCapabilities;
}

/** V1 hosts integrate by pulling a hooks object out of the plugin. */
export interface V1Adapter extends HostAdapter {
  register(deps?: HookDeps): Promise<MemoryHooks>;
}

/** V2 hosts integrate imperatively through the runtime context. */
export interface V2Adapter extends HostAdapter {
  register(deps?: HookDeps): Promise<V2HookRegistration>;
}

export function createV1Adapter(): V1Adapter {
  return {
    capabilities: () => ({
      assistantStream: false,
      compaction: true,
      permission: true,
      commandEvents: true,
    }),
    register: async (deps) => createMemoryHooks(deps),
  };
}

export function createV2Adapter(context: V2SessionHookContext): V2Adapter {
  return {
    capabilities: () => ({
      assistantStream: false,
      compaction: true,
      permission: false,
      commandEvents: false,
    }),
    register: (deps) => registerMemoryHooksV2(context, deps),
  };
}
