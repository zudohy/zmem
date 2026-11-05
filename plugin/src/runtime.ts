import { readFile } from "node:fs/promises";
import { homedir } from "node:os";
import { join } from "node:path";

export const REQUEST_TIMEOUT_MS = 5_000;
export const DEFAULT_MEMORY_HOME = ".memory-core";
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

export class MemoryPluginError extends Error {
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

export interface AddInput {
  content: string;
  type?: string;
  idempotency_key?: string;
  metadata?: Record<string, string>;
}

export interface SearchInput {
  query: string;
  limit?: number;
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
}

export interface ContextInput {
  query: string;
  token_budget?: number;
  limit?: number;
}

export interface ContextResult {
  text: string;
  used_tokens: number;
}

export interface ToolErrorInput {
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
  event(input: EventInput): Promise<unknown>;
  context(input: ContextInput, options?: RequestOptions): Promise<ContextResult>;
  toolError(input: ToolErrorInput): Promise<unknown>;
}

function isRecord(value: unknown): value is Record<string, unknown> {
  return typeof value === "object" && value !== null && !Array.isArray(value);
}

export function memoryHome(env: NodeJS.ProcessEnv = process.env): string {
  const configured = env.MEMORY_HOME?.trim();
  return configured ? configured : join(homedir(), DEFAULT_MEMORY_HOME);
}

function pickToken(agents: Record<string, unknown>): string {
  const main = typeof agents.main === "string" ? agents.main.trim() : "";
  if (main) return main;
  for (const value of Object.values(agents)) {
    if (typeof value === "string" && value.trim()) return value.trim();
  }
  return "";
}

/**
 * Reads runtime.json fresh on every call. A rotated address or token is
 * therefore picked up without reloading the plugin.
 */
export async function readRuntime(env: NodeJS.ProcessEnv = process.env): Promise<ResolvedRuntime> {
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

  const addr = typeof decoded.addr === "string" ? decoded.addr.trim() : "";
  if (!addr) {
    throw new MemoryPluginError(
      "runtime_unavailable",
      "memory runtime.json has no daemon address",
    );
  }

  const agents = isRecord(decoded.agents) ? decoded.agents : {};
  const token = pickToken(agents);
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

async function request<T>(options: {
  method: string;
  path: string;
  body?: unknown;
  signal?: AbortSignal;
}): Promise<T> {
  const runtime = await readRuntime();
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

  let response: Response;
  try {
    response = await fetch(`${baseUrl(runtime.addr)}${options.path}`, init);
  } catch {
    throw new MemoryPluginError(
      "daemon_unavailable",
      "memory daemon is unavailable",
    );
  }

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

function compact(input: Record<string, unknown>): Record<string, unknown> {
  const output: Record<string, unknown> = {};
  for (const [key, value] of Object.entries(input)) {
    if (value !== undefined) output[key] = value;
  }
  return output;
}

export function createMemoryClient(): MemoryClient {
  return {
    add(input) {
      return request({
        method: "POST",
        path: "/v1/atoms",
        body: compact(input as unknown as Record<string, unknown>),
      });
    },
    search(input) {
      return request({
        method: "POST",
        path: "/v1/search",
        body: compact(input as unknown as Record<string, unknown>),
      });
    },
    get(id) {
      return request({
        method: "GET",
        path: `/v1/atoms/${encodeURIComponent(id)}`,
      });
    },
    list(input = {}) {
      const params = new URLSearchParams();
      if (input.limit !== undefined) params.set("limit", String(input.limit));
      if (input.include_inactive !== undefined) {
        params.set("include_inactive", String(input.include_inactive));
      }
      const query = params.toString();
      return request({
        method: "GET",
        path: `/v1/atoms${query ? `?${query}` : ""}`,
      });
    },
    update(id, status) {
      return request({
        method: "PATCH",
        path: `/v1/atoms/${encodeURIComponent(id)}`,
        body: { status },
      });
    },
    remove(id) {
      return request({
        method: "DELETE",
        path: `/v1/atoms/${encodeURIComponent(id)}`,
      });
    },
    event(input) {
      return request({
        method: "POST",
        path: "/v1/events",
        body: compact(input as unknown as Record<string, unknown>),
      });
    },
    context(input, options = {}) {
      return request({
        method: "POST",
        path: "/v1/context",
        body: compact(input as unknown as Record<string, unknown>),
        signal: options.signal,
      });
    },
    toolError(input) {
      return request({
        method: "POST",
        path: "/v1/tool-errors",
        body: compact(input as unknown as Record<string, unknown>),
      });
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
