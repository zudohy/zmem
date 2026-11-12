import { afterAll, afterEach, describe, expect, test } from "bun:test";
import { mkdtempSync, readFileSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { tool } from "@opencode-ai/plugin";
import plugin from "./index";
import {
  DEFAULT_HOST_VERSION,
  PLUGIN_API_VERSION,
  configKeyFromEnv,
  detectConfigKey,
  pinnedApiCapabilities,
  resolveProbePath,
  writeHostProbe,
  writeProbe,
  writeStartupProbe,
} from "./probe";
import { readRuntime } from "./runtime";
import {
  createMemoryCoreServerPlugin,
  type V2ToolRegistration,
} from "./server";
import { tools } from "./tools";

type AnyTool = {
  execute: (args: never, context: never) => Promise<unknown>;
};

type AnyToolDefinition = {
  args: Parameters<typeof tool>[0]["args"];
};

interface RecordedRequest {
  method: string;
  path: string;
  search: string;
  authorization: string | null;
  body: string;
}

const originalMemHome = process.env.MEM_HOME;
const originalMemoryHome = process.env.MEMORY_HOME;
const originalProbePath = process.env.MEMORY_PROBE_PATH;
const originalHostVersion = process.env.OPENCODE_VERSION;
const originalConfigPath = process.env.OPENCODE_CONFIG;

// MEM_HOME takes precedence in memoryHome, so keep the ambient value out of
// tests that exercise MEMORY_HOME and restore it after the suite.
delete process.env.MEM_HOME;

const homes: string[] = [];
const servers: Array<ReturnType<typeof Bun.serve>> = [];

afterAll(() => {
  restoreEnv("MEM_HOME", originalMemHome);
});

afterEach(async () => {
  for (const server of servers.splice(0)) {
    try {
      await server.stop(true);
    } catch {
      // The server may already be stopped by the test itself.
    }
  }
  for (const home of homes.splice(0)) {
    rmSync(home, { recursive: true, force: true });
  }
  restoreEnv("MEMORY_HOME", originalMemoryHome);
  restoreEnv("MEMORY_PROBE_PATH", originalProbePath);
  restoreEnv("OPENCODE_VERSION", originalHostVersion);
  restoreEnv("OPENCODE_CONFIG", originalConfigPath);
});

function restoreEnv(name: string, value: string | undefined): void {
  if (value === undefined) {
    delete process.env[name];
  } else {
    process.env[name] = value;
  }
}

function tempHome(): string {
  const home = mkdtempSync(join(tmpdir(), "memory-core-plugin-"));
  homes.push(home);
  return home;
}

function writeRuntime(
  home: string,
  addr: string,
  token = "test-token",
  agents?: Record<string, string>,
  url?: string,
): void {
  writeFileSync(
    join(home, "runtime.json"),
    JSON.stringify({
      version: 1,
      addr,
      ...(url ? { url } : {}),
      agents: agents ?? { main: token },
    }),
    "utf8",
  );
}

function jsonResponse(data: unknown, status = 200): Response {
  return new Response(JSON.stringify(data), {
    status,
    headers: { "content-type": "application/json" },
  });
}

function fakeDaemonResponse(
  method: string,
  path: string,
  body: string,
): Response {
  if (method === "POST" && path === "/v1/atoms") {
    return jsonResponse(
      {
        source_event_id: "event-1",
        created: true,
        atoms: [
          { id: "atom-1", text: "hello", status: "active", kind: "note" },
        ],
        rejected: 0,
      },
      201,
    );
  }
  if (method === "POST" && path === "/v1/search") {
    return jsonResponse({
      hits: [{ id: "atom-1", text: "hello", score: 1 }],
    });
  }
  if (method === "GET" && path === "/v1/atoms") {
    return jsonResponse({
      atoms: [{ id: "atom-1", text: "hello", status: "active" }],
    });
  }
  if (method === "GET" && path.startsWith("/v1/atoms/")) {
    return jsonResponse({
      atom: {
        id: decodeURIComponent(path.slice("/v1/atoms/".length)),
        text: "hello",
        status: "active",
      },
    });
  }
  if (method === "PATCH" && path.startsWith("/v1/atoms/")) {
    const payload = JSON.parse(body) as { status?: string };
    return jsonResponse({
      atom: {
        id: decodeURIComponent(path.slice("/v1/atoms/".length)),
        status: payload.status,
      },
    });
  }
  if (method === "DELETE" && path.startsWith("/v1/atoms/")) {
    return jsonResponse({
      atom: {
        id: decodeURIComponent(path.slice("/v1/atoms/".length)),
        status: "deleted",
      },
    });
  }
  return jsonResponse(
    { error: { code: "not_found", message: "endpoint not found" } },
    404,
  );
}

function startFakeDaemon(options: {
  status?: number;
  errorCode?: string;
  errorMessage?: string;
  rawBody?: string;
} = {}): {
  requests: RecordedRequest[];
  addr: string;
} {
  const requests: RecordedRequest[] = [];
  const server = Bun.serve({
    hostname: "127.0.0.1",
    port: 0,
    async fetch(request) {
      const url = new URL(request.url);
      const body = await request.text();
      requests.push({
        method: request.method,
        path: url.pathname,
        search: url.search,
        authorization: request.headers.get("authorization"),
        body,
      });

      if (options.rawBody !== undefined) {
        return new Response(options.rawBody, {
          status: options.status ?? 200,
          headers: { "content-type": "application/json" },
        });
      }
      if (options.status !== undefined && options.status >= 400) {
        return jsonResponse(
          {
            error: {
              code: options.errorCode ?? "bad_request",
              message: options.errorMessage ?? "request rejected",
            },
          },
          options.status,
        );
      }
      return fakeDaemonResponse(request.method, url.pathname, body);
    },
  });
  servers.push(server);
  return { requests, addr: `127.0.0.1:${server.port}` };
}

function toolContext(agent = "main") {
  return {
    sessionID: "session-test",
    messageID: "message-test",
    agent,
    directory: process.cwd(),
    worktree: process.cwd(),
    abort: new AbortController().signal,
    metadata() {},
    async ask() {},
  };
}

async function callTool(
  definition: AnyTool,
  args: unknown,
  context: unknown,
): Promise<Record<string, any>> {
  const result = await definition.execute(args as never, context as never);
  return JSON.parse(String(result)) as Record<string, any>;
}

function validate(
  definition: AnyToolDefinition,
  value: unknown,
): ReturnType<ReturnType<typeof tool.schema.object>["safeParse"]> {
  return tool.schema.object(definition.args).safeParse(value);
}

describe("tool schemas", () => {
  test("accept documented valid arguments", () => {
    expect(validate(tools.memory_add, { content: "hello" }).success).toBe(true);
    expect(
      validate(tools.memory_add, {
        content: "hello",
        type: "note",
        idempotency_key: "key-1",
        metadata: { source: "test" },
      }).success,
    ).toBe(true);
    for (const visibility of ["private", "namespace", "global"]) {
      expect(
        validate(tools.memory_add, { content: "hello", visibility }).success,
      ).toBe(true);
    }
    expect(validate(tools.memory_search, { query: "hello" }).success).toBe(true);
    expect(validate(tools.memory_get, { id: "atom-1" }).success).toBe(true);
    expect(validate(tools.memory_list, {}).success).toBe(true);
    expect(
      validate(tools.memory_list, { limit: 5, include_inactive: true }).success,
    ).toBe(true);
    expect(
      validate(tools.memory_update, { id: "atom-1", status: "deleted" }).success,
    ).toBe(true);
    expect(validate(tools.memory_delete, { id: "atom-1" }).success).toBe(true);
  });

  test("reject invalid arguments", () => {
    expect(validate(tools.memory_add, {}).success).toBe(false);
    expect(
      validate(tools.memory_add, { content: "hello", visibility: "secret" })
        .success,
    ).toBe(false);
    expect(validate(tools.memory_search, {}).success).toBe(false);
    expect(validate(tools.memory_get, {}).success).toBe(false);
    expect(validate(tools.memory_list, { limit: -1 }).success).toBe(false);
    expect(
      validate(tools.memory_update, { id: "atom-1", status: "superseded" })
        .success,
    ).toBe(false);
    expect(validate(tools.memory_delete, {}).success).toBe(false);
  });
});

describe("tools against a fake daemon", () => {
  test("routes all six tools with bearer auth and encoded ids", async () => {
    const home = tempHome();
    const daemon = startFakeDaemon();
    writeRuntime(home, daemon.addr, "token-123");
    process.env.MEMORY_HOME = home;
    const context = toolContext();

    const added = await callTool(
      tools.memory_add,
      {
        content: "hello",
        type: "note",
        idempotency_key: "key-1",
        metadata: { source: "test" },
      },
      context,
    );
    expect(added).toEqual({
      ok: true,
      data: {
        source_event_id: "event-1",
        created: true,
        atoms: [
          { id: "atom-1", text: "hello", status: "active", kind: "note" },
        ],
        rejected: 0,
      },
    });
    let last = daemon.requests.at(-1)!;
    expect(last).toMatchObject({
      method: "POST",
      path: "/v1/atoms",
      search: "",
      authorization: "Bearer token-123",
    });
    expect(JSON.parse(last.body)).toEqual({
      content: "hello",
      type: "note",
      idempotency_key: "key-1",
      metadata: { source: "test" },
    });

    const searched = await callTool(
      tools.memory_search,
      { query: "hello", limit: 3 },
      context,
    );
    expect(searched.ok).toBe(true);
    last = daemon.requests.at(-1)!;
    expect(last).toMatchObject({
      method: "POST",
      path: "/v1/search",
      search: "",
      authorization: "Bearer token-123",
    });
    expect(JSON.parse(last.body)).toEqual({ query: "hello", limit: 3 });

    const fetched = await callTool(
      tools.memory_get,
      { id: "atom/one" },
      context,
    );
    expect(fetched.ok).toBe(true);
    last = daemon.requests.at(-1)!;
    expect(last.method).toBe("GET");
    expect(last.path).toBe("/v1/atoms/atom%2Fone");
    expect(last.body).toBe("");

    const listed = await callTool(
      tools.memory_list,
      { limit: 5, include_inactive: true },
      context,
    );
    expect(listed.ok).toBe(true);
    last = daemon.requests.at(-1)!;
    expect(last.method).toBe("GET");
    expect(last.path).toBe("/v1/atoms");
    expect(last.search).toBe("?limit=5&include_inactive=true");

    const updated = await callTool(
      tools.memory_update,
      { id: "atom/one", status: "deleted" },
      context,
    );
    expect(updated.ok).toBe(true);
    last = daemon.requests.at(-1)!;
    expect(last.method).toBe("PATCH");
    expect(last.path).toBe("/v1/atoms/atom%2Fone");
    expect(JSON.parse(last.body)).toEqual({ status: "deleted" });

    const removed = await callTool(
      tools.memory_delete,
      { id: "atom/one" },
      context,
    );
    expect(removed.ok).toBe(true);
    last = daemon.requests.at(-1)!;
    expect(last.method).toBe("DELETE");
    expect(last.path).toBe("/v1/atoms/atom%2Fone");
  });

  test("memory_add forwards visibility only when supplied", async () => {
    const home = tempHome();
    const daemon = startFakeDaemon();
    writeRuntime(home, daemon.addr, "token-visibility");
    process.env.MEMORY_HOME = home;
    const context = toolContext();

    const privateAdd = await callTool(
      tools.memory_add,
      { content: "private fact", visibility: "private" },
      context,
    );
    expect(privateAdd.ok).toBe(true);
    expect(JSON.parse(daemon.requests.at(-1)!.body)).toEqual({
      content: "private fact",
      visibility: "private",
    });

    const defaultAdd = await callTool(
      tools.memory_add,
      { content: "default fact" },
      context,
    );
    expect(defaultAdd.ok).toBe(true);
    expect(JSON.parse(daemon.requests.at(-1)!.body)).toEqual({
      content: "default fact",
    });
  });

  test("reads runtime.json on every call so rotation is picked up", async () => {
    const home = tempHome();
    const first = startFakeDaemon();
    const second = startFakeDaemon();
    writeRuntime(home, first.addr, "token-first");
    process.env.MEMORY_HOME = home;
    const context = toolContext();

    await callTool(tools.memory_list, {}, context);
    writeRuntime(home, second.addr, "token-second");
    await callTool(tools.memory_list, {}, context);

    expect(first.requests).toHaveLength(1);
    expect(second.requests).toHaveLength(1);
    expect(second.requests[0]!.authorization).toBe("Bearer token-second");
  });

  test("prefers the published runtime url over addr", async () => {
    const home = tempHome();
    const daemon = startFakeDaemon();
    writeRuntime(
      home,
      "127.0.0.1:1",
      "url-token",
      undefined,
      `http://${daemon.addr}`,
    );
    process.env.MEMORY_HOME = home;

    const listed = await callTool(tools.memory_list, {}, toolContext());

    expect(listed.ok).toBe(true);
    expect(daemon.requests).toHaveLength(1);
    expect(daemon.requests[0]!.authorization).toBe("Bearer url-token");
  });

  test("readRuntime accepts an absolute https url and falls back to addr", async () => {
    const home = tempHome();
    writeRuntime(
      home,
      "127.0.0.1:1",
      "url-token",
      undefined,
      "https://memory.example:7717/",
    );
    const secure = await readRuntime({ MEMORY_HOME: home }, "main");
    expect(secure.addr).toBe("https://memory.example:7717/");

    writeRuntime(home, "127.0.0.1:2", "addr-token");
    const legacy = await readRuntime({ MEMORY_HOME: home }, "main");
    expect(legacy.addr).toBe("127.0.0.1:2");

    writeRuntime(home, "127.0.0.1:3", "addr-token", undefined, "ftp://bad");
    const invalidUrl = await readRuntime({ MEMORY_HOME: home }, "main");
    expect(invalidUrl.addr).toBe("127.0.0.1:3");
  });

  test("uses the first agent token when main is absent", async () => {
    const home = tempHome();
    const daemon = startFakeDaemon();
    writeRuntime(home, daemon.addr, "", { worker: "worker-token" });
    process.env.MEMORY_HOME = home;

    await callTool(tools.memory_list, {}, toolContext());

    expect(daemon.requests).toHaveLength(1);
    expect(daemon.requests[0]!.authorization).toBe("Bearer worker-token");
  });

  test("selects the ToolContext agent token and falls back to main", async () => {
    const home = tempHome();
    const daemon = startFakeDaemon();
    writeRuntime(home, daemon.addr, "", {
      main: "main-token",
      build: "build-token",
      general: "general-token",
    });
    process.env.MEMORY_HOME = home;

    await callTool(tools.memory_add, { content: "hello" }, toolContext("general"));
    expect(daemon.requests.at(-1)!.authorization).toBe("Bearer general-token");

    await callTool(tools.memory_add, { content: "hello" }, toolContext("build"));
    expect(daemon.requests.at(-1)!.authorization).toBe("Bearer build-token");

    await callTool(
      tools.memory_add,
      { content: "hello" },
      toolContext("unconfigured-agent"),
    );
    expect(daemon.requests.at(-1)!.authorization).toBe("Bearer main-token");
  });

  test("maps daemon HTTP errors to http_error with status and daemon code", async () => {
    const home = tempHome();
    const daemon = startFakeDaemon({
      status: 400,
      errorCode: "invalid_content",
      errorMessage: "content failed admission",
    });
    writeRuntime(home, daemon.addr, "secret-token");
    process.env.MEMORY_HOME = home;

    const result = await callTool(
      tools.memory_add,
      { content: "x" },
      toolContext(),
    );

    expect(result).toEqual({
      ok: false,
      error: {
        code: "http_error",
        message: "content failed admission",
        status: 400,
        daemonCode: "invalid_content",
      },
    });
    expect(JSON.stringify(result)).not.toContain("secret-token");
  });

  test("maps non-JSON success bodies to invalid_response", async () => {
    const home = tempHome();
    const daemon = startFakeDaemon({ rawBody: "not json" });
    writeRuntime(home, daemon.addr);
    process.env.MEMORY_HOME = home;

    const result = await callTool(
      tools.memory_search,
      { query: "hello" },
      toolContext(),
    );

    expect(result.ok).toBe(false);
    expect(result.error.code).toBe("invalid_response");
  });
});

describe("tool failures", () => {
  test("a down daemon yields daemon_unavailable for every tool and never throws", async () => {
    const home = tempHome();
    const probe = Bun.serve({
      hostname: "127.0.0.1",
      port: 0,
      fetch() {
        return new Response("unused");
      },
    });
    const addr = `127.0.0.1:${probe.port}`;
    await probe.stop(true);
    writeRuntime(home, addr, "down-token");
    process.env.MEMORY_HOME = home;
    const context = toolContext();

    const calls: Array<[AnyTool, unknown]> = [
      [tools.memory_add, { content: "hello" }],
      [tools.memory_search, { query: "hello" }],
      [tools.memory_get, { id: "atom-1" }],
      [tools.memory_list, {}],
      [tools.memory_update, { id: "atom-1", status: "deleted" }],
      [tools.memory_delete, { id: "atom-1" }],
    ];

    for (const [definition, args] of calls) {
      const result = await callTool(definition, args, context);
      expect(result).toEqual({
        ok: false,
        error: {
          code: "daemon_unavailable",
          message: "memory daemon is unavailable",
        },
      });
    }
  });

  test("missing, malformed, or incomplete runtime.json yields runtime_unavailable", async () => {
    const context = toolContext();

    const missing = tempHome();
    process.env.MEMORY_HOME = missing;
    let result = await callTool(
      tools.memory_search,
      { query: "hello" },
      context,
    );
    expect(result.error.code).toBe("runtime_unavailable");

    const malformed = tempHome();
    writeFileSync(join(malformed, "runtime.json"), "{", "utf8");
    process.env.MEMORY_HOME = malformed;
    result = await callTool(tools.memory_search, { query: "hello" }, context);
    expect(result.error.code).toBe("runtime_unavailable");

    const noAddr = tempHome();
    writeFileSync(
      join(noAddr, "runtime.json"),
      JSON.stringify({ version: 1, agents: { main: "token" } }),
      "utf8",
    );
    process.env.MEMORY_HOME = noAddr;
    result = await callTool(tools.memory_search, { query: "hello" }, context);
    expect(result.error.code).toBe("runtime_unavailable");

    const noToken = tempHome();
    writeFileSync(
      join(noToken, "runtime.json"),
      JSON.stringify({ version: 1, addr: "127.0.0.1:1", agents: {} }),
      "utf8",
    );
    process.env.MEMORY_HOME = noToken;
    result = await callTool(tools.memory_search, { query: "hello" }, context);
    expect(result.error.code).toBe("runtime_unavailable");
  });
});

describe("capability probe", () => {
  test("writeProbe records host, API, config, capability, timestamp, and home", () => {
    const home = tempHome();
    const path = join(home, "state", "plugin-probe.json");
    const capabilities = pinnedApiCapabilities();
    const config = { plugins: ["C:/plugin"] };

    const document = writeProbe(path, {
      hostVersion: DEFAULT_HOST_VERSION,
      configKey: detectConfigKey(config),
      contextAgent: capabilities.contextAgent,
      chatMessageAgent: capabilities.chatMessageAgent,
      home,
    });

    const written = JSON.parse(readFileSync(path, "utf8")) as Record<
      string,
      unknown
    >;
    expect(written).toEqual(document as unknown as Record<string, unknown>);
    expect(written.hostVersion).toBe(DEFAULT_HOST_VERSION);
    expect(written.pluginApiVersion).toBe(PLUGIN_API_VERSION);
    expect(written.configKey).toBe("plugins");
    expect(typeof written.contextAgent).toBe("boolean");
    expect(typeof written.chatMessageAgent).toBe("boolean");
    expect(written.home).toBe(home);
    expect(Number.isNaN(Date.parse(String(written.checkedAt)))).toBe(false);
  });

  test("detectConfigKey distinguishes plugins, plugin, and unknown", () => {
    expect(detectConfigKey({ plugins: [] })).toBe("plugins");
    expect(detectConfigKey({ plugin: [] })).toBe("plugin");
    expect(detectConfigKey({})).toBe("unknown");
    expect(detectConfigKey(null)).toBe("unknown");
  });

  test("resolveProbePath honors MEMORY_PROBE_PATH", () => {
    const home = tempHome();
    expect(resolveProbePath(home, { MEMORY_PROBE_PATH: "" })).toBe(
      join(home, "plugin-probe.json"),
    );
    expect(
      resolveProbePath(home, { MEMORY_PROBE_PATH: join(home, "custom.json") }),
    ).toBe(join(home, "custom.json"));
  });

  test("writeStartupProbe reads MEMORY_HOME, MEMORY_PROBE_PATH, and OPENCODE_VERSION", () => {
    const home = tempHome();
    const path = join(home, "probe.json");
    const env: NodeJS.ProcessEnv = {
      ...process.env,
      MEMORY_HOME: home,
      MEMORY_PROBE_PATH: path,
      OPENCODE_VERSION: "",
    };

    const document = writeStartupProbe({ plugins: [] }, env);

    expect(document.hostVersion).toBe(DEFAULT_HOST_VERSION);
    expect(document.configKey).toBe("plugins");
    expect(document.home).toBe(home);
    expect(JSON.parse(readFileSync(path, "utf8"))).toEqual(
      document as unknown as Record<string, unknown>,
    );
  });

  test("MEM_HOME wins over MEMORY_HOME for the plugin home", () => {
    const primary = tempHome();
    const fallback = tempHome();

    const document = writeHostProbe("2.2.1", {
      MEM_HOME: primary,
      MEMORY_HOME: fallback,
    });

    expect(document.home).toBe(primary);
    const written = JSON.parse(
      readFileSync(join(primary, "plugin-probe.json"), "utf8"),
    ) as Record<string, unknown>;
    expect(written.home).toBe(primary);
  });

  test("the plugin exposes config and tool hooks and does not modify config", async () => {
    const home = tempHome();
    const probePath = join(home, "probe.json");
    process.env.MEMORY_HOME = home;
    process.env.MEMORY_PROBE_PATH = probePath;

    const hooks = await plugin.server({} as never);
    expect(Object.keys(hooks.tool ?? {}).sort()).toEqual([
      "memory_add",
      "memory_delete",
      "memory_get",
      "memory_list",
      "memory_search",
      "memory_update",
    ]);

    const config = { plugins: ["C:/plugin"], model: "test/model" };
    const before = JSON.parse(JSON.stringify(config));
    await hooks.config?.(config as never);

    expect(config).toEqual(before);
    const written = JSON.parse(readFileSync(probePath, "utf8")) as Record<
      string,
      unknown
    >;
    expect(written.configKey).toBe("plugins");
    expect(written.home).toBe(home);
    expect(typeof written.checkedAt).toBe("string");
  });
});

describe("V2 server plugin", () => {
  test("registers six tools and routes writes by context.agent", async () => {
    const home = tempHome();
    const daemon = startFakeDaemon();
    writeRuntime(home, daemon.addr, "", {
      main: "main-token",
      build: "build-token",
      general: "general-token",
    });
    process.env.MEMORY_HOME = home;
    const configPath = join(home, "opencode.json");
    writeFileSync(
      configPath,
      JSON.stringify({ plugins: ["C:/memory-core/plugin"] }),
      "utf8",
    );
    process.env.OPENCODE_CONFIG = configPath;

    const registered: V2ToolRegistration[] = [];
    const plugin = createMemoryCoreServerPlugin();
    await plugin.setup({
      app: { version: "2.2.1" },
      tool: {
        transform(edit) {
          edit({
            add(registration) {
              registered.push(registration);
            },
          });
        },
      },
    });

    expect(registered.map((entry) => entry.name).sort()).toEqual([
      "memory_add",
      "memory_delete",
      "memory_get",
      "memory_list",
      "memory_search",
      "memory_update",
    ]);

    const add = registered.find((entry) => entry.name === "memory_add")!;
    const added = await add.execute({ content: "hello" }, { agent: "general" });
    expect(JSON.parse(added.content)).toMatchObject({ ok: true });
    expect(daemon.requests.at(-1)!.authorization).toBe("Bearer general-token");

    const search = registered.find((entry) => entry.name === "memory_search")!;
    await search.execute({ query: "hello" }, { agent: "build" });
    expect(daemon.requests.at(-1)!.authorization).toBe("Bearer build-token");

    const probe = JSON.parse(
      readFileSync(join(home, "plugin-probe.json"), "utf8"),
    ) as Record<string, unknown>;
    expect(probe.hostVersion).toBe("2.2.1");
    expect(probe.configKey).toBe("plugins");
    expect(probe.home).toBe(home);
  });

  test("runs host setup once and shares the tool registry across agents", async () => {
    const home = tempHome();
    process.env.MEMORY_HOME = home;
    const configPath = join(home, "opencode.json");
    writeFileSync(
      configPath,
      JSON.stringify({ plugins: ["C:/memory-core/plugin"] }),
      "utf8",
    );
    process.env.OPENCODE_CONFIG = configPath;

    const registered: V2ToolRegistration[] = [];
    const hooks: string[] = [];
    const plugin = createMemoryCoreServerPlugin();
    const context = {
      app: { version: "2.2.1" },
      tool: {
        transform(edit: (editor: { add: (value: V2ToolRegistration) => void }) => void) {
          edit({
            add(registration: V2ToolRegistration) {
              registered.push(registration);
            },
          });
        },
        async hook(name: string) {
          hooks.push(`tool.${name}`);
          return {};
        },
      },
      session: {
        async hook(name: string) {
          hooks.push(`session.${name}`);
          return {};
        },
      },
    };

    await plugin.setup(context);
    await plugin.setup(context);

    expect(registered.map((entry) => entry.name).sort()).toEqual([
      "memory_add",
      "memory_delete",
      "memory_get",
      "memory_list",
      "memory_search",
      "memory_update",
    ]);
    expect(hooks.sort()).toEqual([
      "session.compaction",
      "session.context",
      "session.prompt",
      "tool.execute.after",
    ]);
  });

  test("registers the V2 session and tool hooks on the loaded server entry", async () => {
    const home = tempHome();
    process.env.MEMORY_HOME = home;
    const configPath = join(home, "opencode.json");
    writeFileSync(
      configPath,
      JSON.stringify({ plugins: ["C:/memory-core/plugin"] }),
      "utf8",
    );
    process.env.OPENCODE_CONFIG = configPath;

    const hooks: string[] = [];
    const plugin = createMemoryCoreServerPlugin();
    await plugin.setup({
      app: { version: "2.2.1" },
      tool: {
        transform(edit) {
          edit({ add() {} });
        },
        async hook(name) {
          hooks.push(`tool.${name}`);
          return {};
        },
      },
      session: {
        async hook(name) {
          hooks.push(`session.${name}`);
          return {};
        },
      },
    });

    expect(hooks.sort()).toEqual([
      "session.compaction",
      "session.context",
      "session.prompt",
      "tool.execute.after",
    ]);
  });

  test("records the host config key from OPENCODE_CONFIG", () => {
    const home = tempHome();
    const pluginsPath = join(home, "plugins.json");
    const pluginPath = join(home, "plugin.json");
    writeFileSync(pluginsPath, JSON.stringify({ plugins: [] }), "utf8");
    writeFileSync(pluginPath, JSON.stringify({ plugin: [] }), "utf8");

    expect(configKeyFromEnv({ OPENCODE_CONFIG: pluginsPath })).toBe("plugins");
    expect(configKeyFromEnv({ OPENCODE_CONFIG: pluginPath })).toBe("plugin");
    expect(configKeyFromEnv({ OPENCODE_CONFIG: join(home, "missing.json") }))
      .toBe("unknown");
    expect(configKeyFromEnv({})).toBe("unknown");
    expect(
      configKeyFromEnv({
        OPENCODE_CONFIG_CONTENT: JSON.stringify({ plugins: [] }),
      }),
    ).toBe("plugins");

    const document = writeHostProbe("2.2.1", {
      MEMORY_HOME: home,
      OPENCODE_CONFIG: pluginsPath,
    });
    expect(document.hostVersion).toBe("2.2.1");
    expect(document.configKey).toBe("plugins");
    expect(document.home).toBe(home);
    expect(document.pluginApiVersion).toBe(PLUGIN_API_VERSION);
  });
});
