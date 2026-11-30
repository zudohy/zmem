import { readFile } from "node:fs/promises";
import { homedir } from "node:os";
import { join } from "node:path";

import { spoolDrain, spoolPush, spoolReplace, type SpoolEntry } from "./spool";

export const REQUEST_TIMEOUT_MS = 5_000;
export const DEFAULT_MEMORY_HOME = ".zmem";
export const RUNTIME_FILE = "runtime.json";

export type FailureCode =
  | "runtime_unavailable"
  | "daemon_unavailable"
  | "http_error"
  | "invalid_response";

export type AtomStatus = "deleted" | "expired" | "active";

export interface MemoryFailure {
  ok: false;
  error: {
    code: FailureCode;
    message: string;
    status?: number;
    daemonCode?: string;
  };
}

export interface MemorySuccess<T = unknown> {
  ok: true;
  data: T;
}

export type ToolEnvelope<T = unknown> = MemorySuccess<T> | MemoryFailure;

class MemoryPluginError extends Error {
  readonly code: FailureCode;
  readonly status?: number;
  readonly daemonCode?: string;

  constructor(
    code: FailureCode,
    message: string,
    details: { status?: number; daemonCode?: string } = {},
  ) {
    super(message);
    this.name = "MemoryPluginError";
    this.code = code;
    this.status = details.status;
    this.daemonCode = details.daemonCode;
  }
}

export interface ResolvedRuntime {
  home: string;
  addr: string;
  token: string;
}

export type AtomVisibility = "private" | "namespace" | "global";

export interface AddInput {
  content: string;
  type?: string;
  visibility?: AtomVisibility;
  idempotency_key?: string;
  metadata?: Record<string, string>;
}

export interface SearchInput {
  query: string;
  limit?: number;
  /** "failures" routes to the failure-note vertical facet (V3.3 §4). */
  scope?: string;
}

export interface ListInput {
  limit?: number;
  include_inactive?: boolean;
}

export interface EventInput {
  content: string;
  type?: string;
  idempotency_key?: string;
  metadata?: Record<string, string>;
  extract?: boolean;
  session_id?: string;
  run_id?: string;
  body?: string;
  trust?: string;
  occurred_at?: string;
}

export interface ContextInput {
  query: string;
  token_budget?: number;
  limit?: number;
  fallback_core?: boolean;
}

export interface ContextResult {
  text: string;
  used_tokens: number;
}

export interface ToolErrorInput {
  session_id?: string;
  call_id?: string;
  content: string;
  tool?: string;
  error?: string;
}

export interface RequestOptions {
  signal?: AbortSignal;
}

export interface MemoryClient {
  add(input: AddInput): Promise<unknown>;
  search(input: SearchInput): Promise<unknown>;
  get(id: string): Promise<unknown>;
  list(input?: ListInput): Promise<unknown>;
  update(id: string, status: AtomStatus): Promise<unknown>;
  remove(id: string): Promise<unknown>;
  confirm(id: string): Promise<unknown>;
  event(input: EventInput): Promise<unknown>;
  context(input: ContextInput, options?: RequestOptions): Promise<ContextResult>;
  toolError(input: ToolErrorInput): Promise<unknown>;
}

function isRecord(value: unknown): value is Record<string, unknown> {
  return typeof value === "object" && value !== null && !Array.isArray(value);
}

export function memoryHome(env: NodeJS.ProcessEnv = process.env): string {
  const configured =
    env.ZMEM_HOME?.trim() || env.MEM_HOME?.trim() || env.MEMORY_HOME?.trim();
  return configured ? configured : join(homedir(), DEFAULT_MEMORY_HOME);
}

function isAbsoluteHttpUrl(value: string): boolean {
  return /^https?:\/\/[^/]/i.test(value);
}

/**
 * Picks the token for one agent. The requested agent wins when runtime.json
 * has an entry for it; otherwise the historical main-token fallback applies.
 * Tokens are compared by agent id (the same id OpenCode supplies in
 * ToolContext.agent), never by display name.
 */
export function pickAgentToken(
  agents: Record<string, unknown>,
  agentName?: string,
): string {
  const requested = typeof agentName === "string" ? agentName.trim() : "";
  if (requested) {
    const selected = agents[requested];
    if (typeof selected === "string" && selected.trim()) return selected.trim();
  }
  const main = typeof agents.main === "string" ? agents.main.trim() : "";
  if (main) return main;
  for (const value of Object.values(agents)) {
    if (typeof value === "string" && value.trim()) return value.trim();
  }
  return "";
}

/**
 * Reads runtime.json fresh on every call. A rotated address, URL, or token is
 * therefore picked up without reloading the plugin. An absolute url wins over
 * addr so a TLS daemon can advertise https; addr-only files still work. When
 * agentName names an entry in the agents map that token is used, so writes are
 * attributed to the actual OpenCode agent rather than always to main.
 */
export async function readRuntime(
  env: NodeJS.ProcessEnv = process.env,
  agentName?: string,
): Promise<ResolvedRuntime> {
  const home = memoryHome(env);
  const path = join(home, RUNTIME_FILE);

  let raw: string;
  try {
    raw = await readFile(path, "utf8");
  } catch {
    throw new MemoryPluginError(
      "runtime_unavailable",
      "memory runtime.json is unavailable",
    );
  }

  let decoded: unknown;
  try {
    decoded = JSON.parse(raw);
  } catch {
    throw new MemoryPluginError(
      "runtime_unavailable",
      "memory runtime.json is invalid",
    );
  }
  if (!isRecord(decoded)) {
    throw new MemoryPluginError(
      "runtime_unavailable",
      "memory runtime.json is invalid",
    );
  }

  const url = typeof decoded.url === "string" ? decoded.url.trim() : "";
  const legacyAddr =
    typeof decoded.addr === "string" ? decoded.addr.trim() : "";
  const addr = isAbsoluteHttpUrl(url) ? url : legacyAddr;
  if (!addr) {
    throw new MemoryPluginError(
      "runtime_unavailable",
      "memory runtime.json has no daemon address",
    );
  }

  const agents = isRecord(decoded.agents) ? decoded.agents : {};
  const token = pickAgentToken(agents, agentName);
  if (!token) {
    throw new MemoryPluginError(
      "runtime_unavailable",
      "memory runtime.json has no agent token",
    );
  }

  return { home, addr, token };
}

function baseUrl(addr: string): string {
  const trimmed = addr.replace(/\/+$/, "");
  return /^https?:\/\//i.test(trimmed) ? trimmed : `http://${trimmed}`;
}

function parseJson(text: string): unknown {
  try {
    return JSON.parse(text);
  } catch {
    return undefined;
  }
}

function safeDaemonMessage(value: unknown): string | undefined {
  if (typeof value !== "string") return undefined;
  const message = value.trim();
  return message ? message.slice(0, 200) : undefined;
}

async function request<T>(
  options: {
    method: string;
    path: string;
    body?: unknown;
    signal?: AbortSignal;
  },
  agentName?: string,
): Promise<T> {
  const runtime = await readRuntime(process.env, agentName);
  const headers: Record<string, string> = {
    Accept: "application/json",
    Authorization: `Bearer ${runtime.token}`,
  };

  const init: RequestInit = {
    method: options.method,
    headers,
    signal: options.signal ?? AbortSignal.timeout(REQUEST_TIMEOUT_MS),
  };
  if (options.body !== undefined) {
    headers["Content-Type"] = "application/json";
    init.body = JSON.stringify(options.body);
  }

  let response: Response | undefined;
  let lastError: unknown;
  for (let attempt = 0; attempt < 2; attempt += 1) {
    try {
      response = await fetch(`${baseUrl(runtime.addr)}${options.path}`, init);
      lastError = undefined;
      break;
    } catch (error) {
      lastError = error;
      // One retry on a fresh connection: pooled sockets can go stale across
      // daemon restarts, and the daemon must tolerate its own maintenance.
    }
  }
  if (response === undefined) {
    await spoolPush(runtime.home, {
      method: options.method,
      path: options.path,
      body: options.body,
      queued_at: Date.now(),
    });
    throw new MemoryPluginError(
      "daemon_unavailable",
      "memory daemon is unavailable",
    );
  }

  await spoolFlush(runtime);

  let text: string;
  try {
    text = await response.text();
  } catch {
    throw new MemoryPluginError(
      "daemon_unavailable",
      "memory daemon is unavailable",
    );
  }

  if (!response.ok) {
    const parsed = parseJson(text);
    const daemonError =
      isRecord(parsed) && isRecord(parsed.error) ? parsed.error : undefined;
    const daemonCode =
      typeof daemonError?.code === "string" && daemonError.code
        ? daemonError.code
        : undefined;
    const message =
      safeDaemonMessage(daemonError?.message) ??
      `memory daemon returned HTTP ${response.status}`;
    throw new MemoryPluginError("http_error", message, {
      status: response.status,
      daemonCode,
    });
  }

  if (!text.trim()) {
    throw new MemoryPluginError(
      "invalid_response",
      "memory daemon returned an empty response",
    );
  }
  const parsed = parseJson(text);
  if (parsed === undefined) {
    throw new MemoryPluginError(
      "invalid_response",
      "memory daemon returned an invalid response",
    );
  }
  return parsed as T;
}

async function spoolFlush(runtime: ResolvedRuntime): Promise<void> {
  const pending = await spoolDrain(runtime.home);
  if (pending.length === 0) {
    return;
  }
  const remaining: SpoolEntry[] = [];
  for (const entry of pending) {
    if (remaining.length > 0) {
      remaining.push(entry);
      continue;
    }
    try {
      const init: RequestInit = {
        method: entry.method,
        headers: {
          Accept: "application/json",
          "Content-Type": "application/json",
          Authorization: `Bearer ${runtime.token}`,
        },
        signal: AbortSignal.timeout(REQUEST_TIMEOUT_MS),
      };
      if (entry.body !== undefined) {
        init.body = JSON.stringify(entry.body);
      }
      const replayed = await fetch(`${baseUrl(runtime.addr)}${entry.path}`, init);
      if (!replayed.ok) {
        remaining.push(entry);
      }
    } catch {
      remaining.push(entry);
    }
  }
  await spoolReplace(runtime.home, remaining);
}

function compact(input: Record<string, unknown>): Record<string, unknown> {
  const output: Record<string, unknown> = {};
  for (const [key, value] of Object.entries(input)) {
    if (value !== undefined) output[key] = value;
  }
  return output;
}

export function createMemoryClient(agentName?: string): MemoryClient {
  return {
    add(input) {
      return request(
        {
          method: "POST",
          path: "/v1/atoms",
          body: compact(input as unknown as Record<string, unknown>),
        },
        agentName,
      );
    },
    search(input) {
      return request(
        {
          method: "POST",
          path: "/v1/search",
          body: compact(input as unknown as Record<string, unknown>),
        },
        agentName,
      );
    },
    get(id) {
      return request(
        {
          method: "GET",
          path: `/v1/atoms/${encodeURIComponent(id)}`,
        },
        agentName,
      );
    },
    list(input = {}) {
      const params = new URLSearchParams();
      if (input.limit !== undefined) params.set("limit", String(input.limit));
      if (input.include_inactive !== undefined) {
        params.set("include_inactive", String(input.include_inactive));
      }
      const query = params.toString();
      return request(
        {
          method: "GET",
          path: `/v1/atoms${query ? `?${query}` : ""}`,
        },
        agentName,
      );
    },
    update(id, status) {
      return request(
        {
          method: "PATCH",
          path: `/v1/atoms/${encodeURIComponent(id)}`,
          body: { status },
        },
        agentName,
      );
    },
    remove(id) {
      return request(
        {
          method: "DELETE",
          path: `/v1/atoms/${encodeURIComponent(id)}`,
        },
        agentName,
      );
    },
    confirm(id) {
      return request(
        {
          method: "POST",
          path: "/v1/confirm",
          body: { atom_id: id },
        },
        agentName,
      );
    },
    event(input) {
      return request(
        {
          method: "POST",
          path: "/v1/events",
          body: compact(input as unknown as Record<string, unknown>),
        },
        agentName,
      );
    },
    context(input, options = {}) {
      return request(
        {
          method: "POST",
          path: "/v1/context",
          body: compact(input as unknown as Record<string, unknown>),
          signal: options.signal,
        },
        agentName,
      );
    },
    toolError(input) {
      return request(
        {
          method: "POST",
          path: "/v1/tool-errors",
          body: compact(input as unknown as Record<string, unknown>),
        },
        agentName,
      );
    },
  };
}

export function failureToEnvelope(error: unknown): MemoryFailure {
  if (error instanceof MemoryPluginError) {
    const failure: MemoryFailure["error"] = {
      code: error.code,
      message: error.message,
    };
    if (error.status !== undefined) failure.status = error.status;
    if (error.daemonCode !== undefined) failure.daemonCode = error.daemonCode;
    return { ok: false, error: failure };
  }
  return {
    ok: false,
    error: {
      code: "invalid_response",
      message: "memory tool could not complete the request",
    },
  };
}

/** Runs one tool operation and always resolves to a JSON envelope. */
export async function runTool<T>(operation: () => Promise<T>): Promise<string> {
  let envelope: ToolEnvelope<T>;
  try {
    envelope = { ok: true, data: await operation() };
  } catch (error) {
    envelope = failureToEnvelope(error);
  }
  return JSON.stringify(envelope);
}
