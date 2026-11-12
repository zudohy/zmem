# memory-core current architecture

中文版：[`ARCHITECTURE_CURRENT.zh-CN.md`](ARCHITECTURE_CURRENT.zh-CN.md)

This is the current architecture view. It replaces the stale atomizer/reextract
model in `ARCHITECTURE_DIAGRAM.md`.

The diagrams are Markdown + Mermaid so GitHub renders them directly. The layout
follows the C4-style split used by mature GitHub projects:

- Level 1: system context
- Level 2: deployable containers
- Level 3: components and runtime flows
- Separate sequence diagrams for write and read paths
- Separate ER diagram for the persistence model

References used for the documentation style:

- [GitHub Docs: creating diagrams](https://docs.github.com/en/get-started/writing-on-github/working-with-advanced-formatting/creating-diagrams)
- [pypi/warehouse architecture](https://github.com/pypi/warehouse/blob/main/docs/dev/architecture.md)
- [lthoangg/openagentd architecture](https://github.com/lthoangg/openagentd/blob/main/documents/docs/architecture.md)
- [podaac/hydrocron architecture](https://github.com/podaac/hydrocron/blob/develop/ARCHITECTURE.md)

---

## 1. System context

```mermaid
flowchart LR
    Dev["Developer / operator"]
    Agent["OpenCode 2.2.1\nmain agent + subagents"]
    Plugin["memory-core plugin\nV2 server.ts"]
    CLI["mem CLI"]
    MCPClient["MCP client"]
    MCPServer["mem mcp --stdio"]
    UI["Memory Inspector\n127.0.0.1:7718"]
    Daemon["mem daemon\n127.0.0.1:7717\nHTTP or TLS"]
    LLM["OpenAI-compatible LLM\nArk / local endpoint"]
    DB[("memory.db\nSQLite WAL + FTS5")]
    Archive[(".mem archive")]

    Dev --> CLI
    Dev --> Agent
    Agent --> Plugin
    MCPClient --> MCPServer
    MCPServer -->|"HTTP + bearer token"| Daemon
    UI -->|"/api/*"| Daemon
    CLI -->|"HTTP when daemon healthy\notherwise direct store"| Daemon
    Plugin -->|"HTTP + bearer token"| Daemon
    Daemon --> DB
    Daemon --> LLM
    Daemon --> Archive
    CLI --> Archive

    classDef person fill:#08427b,color:#fff,stroke:#052e56;
    classDef external fill:#7d8998,color:#fff,stroke:#5b636e;
    classDef store fill:#3b48cc,color:#fff,stroke:#28329c;
    classDef service fill:#f58536,color:#fff,stroke:#b85f1d;
    class Dev,Agent person;
    class Plugin,CLI,MCPClient,MCPServer,UI,LLM external;
    class Daemon service;
    class DB,Archive store;
```

Key properties:

- One Go binary provides CLI, daemon, and MCP bridge.
- The plugin is a separate Bun/TypeScript package.
- Default runtime is loopback-only; a non-loopback bind requires TLS.
- No Postgres, Neo4j, Redis, vector database, Docker, telemetry, or cloud sync.

---

## 2. Container view

```mermaid
flowchart TB
    subgraph Host["OpenCode 2.2.1 host"]
        OC["main agent / subagents"]
        Hooks["session hooks\nprompt / context / compaction\ntool.execute.after"]
        Tools["memory tools\nadd / search / get / list\nupdate / delete"]
        OC --> Hooks
        OC --> Tools
    end

    subgraph Binary["mem binary"]
        CLI["CLI\ninit / add / search / get / list\nupdate / delete / export / import\ndoctor / prune / daemon / mcp / ui"]
        Serve["daemon server"]
        MCP["MCP stdio bridge"]
        Direct["direct store mode\nonly when daemon is down"]
    CLI --> Serve
    CLI --> Direct
    MCP --> Serve
    Serve --> HTTP
    Direct --> SQLite
    end

    subgraph Daemon["daemon process"]
        HTTP["HTTP/TLS listener"]
        Auth["auth + actor spoof rejection"]
        Access["namespace / visibility / shares"]
        Handlers["REST handlers"]
        Writer["single-writer queue"]
        Auto["auto extraction worker"]
        Core["core engine\npipeline / retrieval / lifecycle / export"]
        HTTP --> Auth --> Access --> Handlers
        Handlers --> Writer
        Handlers --> Core
        Auto --> Writer
        Writer --> Core
    end

    subgraph Store["MEM_HOME"]
        SQLite[("memory.db\nSQLite WAL + FTS5")]
        Runtime["runtime.json\naddr/url + per-agent tokens"]
        Lock["mem.lock"]
        Log["daemon.log"]
        Trace["plugin-probe.json\nplugin-trace.jsonl"]
        Archive[(".mem archive")]
    end

    Plugin["memory-core plugin"]
    LLM["LLM provider"]
    Inspector["Memory Inspector UI"]

    Hooks --> Plugin
    Tools --> Plugin
    Plugin -->|"HTTP + bearer"| HTTP
    CLI -->|"HTTP + bearer"| HTTP
    MCP -->|"HTTP + bearer"| HTTP
    Inspector -->|"/api reverse proxy"| HTTP
    Core --> SQLite
    Auto --> LLM
    Serve --> Runtime
    Plugin --> Runtime
    Serve --> Lock
    Serve --> Log
    Plugin --> Trace
    Core --> Archive

    classDef external fill:#7d8998,color:#fff,stroke:#5b636e;
    classDef service fill:#f58536,color:#fff,stroke:#b85f1d;
    classDef store fill:#3b48cc,color:#fff,stroke:#28329c;
    classDef actor fill:#08427b,color:#fff,stroke:#052e56;
    class OC,Plugin,CLI,MCP,Inspector,LLM external;
    class Serve,Daemon,Core service;
    class SQLite,Runtime,Lock,Log,Trace,Archive store;
    class Hooks,Tools actor;
```

---

## 3. Component view

```mermaid
flowchart LR
    subgraph Plugin["plugin/src"]
        Server["server.ts\nV2 setup"]
        V2Hooks["v2-hooks.ts\nsession hooks"]
        LegacyHooks["hooks.ts\nV1 legacy"]
        HookCore["hook-core.ts\ncapture / context / tool errors"]
        HookUtil["hook-util.ts\nmarker / trace / query shaping"]
        Runtime["runtime.ts\nruntime.json + HTTP client"]
        Probe["probe.ts\nhost capability probe"]
        Trace["trace.ts\nplugin trace"]
        ToolDefs["tools.ts\n6 memory tools"]
    end

    subgraph Daemon["internal/daemon"]
        ServerGo["server.go\nroute + middleware"]
        AuthGo["auth.go\nbearer -> agent"]
        AccessGo["access.go\ntenancy / visibility / shares"]
        PipelineH["pipeline_handlers.go\natoms / events / prune / reextract"]
        ContextH["context_handlers.go\ncontext + tool errors"]
        Handlers["handlers.go\natoms / events / search / doctor"]
        AutoExtract["auto_extract.go\nbackground extraction"]
        LLMExtract["llm_extract.go\natom / entity / edge commit"]
        Writer["writer.go\nsingle-writer queue"]
        ShareH["tenancy_handlers.go\nnamespaces / agents / shares"]
    end

    subgraph Core["internal core"]
        Admission["pipeline/admission.go\nredaction + idempotency"]
        Normalize["pipeline/normalize.go\nclaim normalization"]
        Validate["pipeline/validate.go\natomicity + evidence"]
        Commit["pipeline/commit.go\nversion / dedup / conflict"]
        Candidate["pipeline/candidate.go\ncandidate model"]
        FTS["retrieval/fts.go\nFTS5 BM25"]
        Entity["retrieval/entity.go\nentity/alias lane"]
        Fusion["retrieval/fusion.go\nRRF"]
        Decay["retrieval/decay.go\nrecency decay"]
        ContextBuilder["retrieval/context.go\nbudget / dedupe / fence"]
        Lifecycle["lifecycle/lifecycle.go\nstatus / history"]
        Exporter["export/export.go\n.mem archive"]
        Importer["export/import.go\nrestore / replace"]
        Jobs["jobs/worker.go\ndurable job worker"]
        Segment["segment/segment.go\ngse Chinese FTS"]
        LLMClient["llm/extractor.go\nOpenAI-compatible chat"]
        OpenCodeConfig["llm/opencode.go\nauto-read OpenCode provider"]
    end

    subgraph Store["internal/store"]
        StoreAtoms["atoms.go\nversions / single-slot"]
        StoreEvents["events.go\nmemory_events"]
        StoreSource["source_events.go"]
        StoreGraph["entities.go / edges.go"]
        StoreTenancy["tenancy.go\nagents / namespaces / shares"]
        StoreLinks["links.go\natom_links"]
        StoreFTS["fts.go\nindex + rebuild"]
        StoreMigrate["migrate.go\nschema 001"]
        StorePrune["prune.go / maintenance.go"]
    end

    Server --> V2Hooks
    Server --> ToolDefs
    Server --> Probe
    Server --> Trace
    V2Hooks --> HookCore
    LegacyHooks --> HookCore
    HookCore --> HookUtil
    HookCore --> Runtime

    ServerGo --> AuthGo --> AccessGo --> Handlers
    ServerGo --> PipelineH
    ServerGo --> ContextH
    ServerGo --> ShareH
    PipelineH --> Writer
    Handlers --> Writer
    AutoExtract --> LLMClient
    AutoExtract --> LLMExtract
    LLMExtract --> Core
    Writer --> Core
    ContextH --> FTS
    ContextH --> Entity
    FTS --> Fusion
    Entity --> Fusion
    Fusion --> Decay --> ContextBuilder
    Core --> Lifecycle
    Core --> Exporter
    Core --> Importer
    Core --> Jobs
    FTS --> Segment
    LLMClient --> OpenCodeConfig
    Core --> StoreAtoms
    Core --> StoreEvents
    Core --> StoreSource
    Core --> StoreGraph
    Core --> StoreTenancy
    Core --> StoreLinks
    Core --> StoreFTS
    Core --> StoreMigrate
    Core --> StorePrune

    classDef plugin fill:#a35cff,color:#fff,stroke:#7734b8;
    classDef daemon fill:#f58536,color:#fff,stroke:#b85f1d;
    classDef core fill:#5b7cfa,color:#fff,stroke:#3c55b5;
    classDef store fill:#3b48cc,color:#fff,stroke:#28329c;
    class Server,V2Hooks,LegacyHooks,HookCore,HookUtil,Runtime,Probe,Trace,ToolDefs plugin;
    class ServerGo,AuthGo,AccessGo,PipelineH,ContextH,Handlers,AutoExtract,LLMExtract,Writer,ShareH daemon;
    class Admission,Normalize,Validate,Commit,Candidate,FTS,Entity,Fusion,Decay,ContextBuilder,Lifecycle,Exporter,Importer,Jobs,Segment,LLMClient,OpenCodeConfig core;
    class StoreAtoms,StoreEvents,StoreSource,StoreGraph,StoreTenancy,StoreLinks,StoreFTS,StoreMigrate,StorePrune store;
```

---

## 4. Auto capture and extraction

```mermaid
sequenceDiagram
    autonumber
    participant OC as OpenCode session
    participant P as memory-core plugin
    participant D as mem daemon
    participant A as admission
    participant Q as extraction queue
    participant W as extraction worker
    participant L as LLM provider
    participant S as SQLite

    OC->>P: session.prompt
    P->>P: captureKey(sessionID, messageID, text)
    P->>D: POST /v1/events {content, extract:true}
    D->>A: Ingest(source_event)
    A->>A: validate + redact
    A->>S: INSERT source_events
    D-->>P: 201 {source_event}
    D->>Q: enqueue extraction job
    Q-->>W: job
    W->>L: POST chat/completions
    L-->>W: entities + edges + atoms
    W->>D: submitWrite(commitLLM)
    D->>S: INSERT entities / edges / memory_atoms
    D->>S: append memory_events
    W-->>D: done
```

Current limits:

- The queue is in-process and bounded; it is not a durable `jobs` table job.
- Extraction errors are currently silent; add `plugin-trace`/daemon logging for observability.
- No LLM configured means source event only, no atom.
- `extract:true` is sent by the plugin; plain `/v1/events` callers keep old source-only behavior.

---

## 5. Auto context injection

```mermaid
sequenceDiagram
    autonumber
    participant OC as OpenCode session
    participant P as memory-core plugin
    participant D as mem daemon
    participant N as query normalizer
    participant F as FTS5 lane
    participant E as entity lane
    participant R as RRF + decay
    participant C as ContextBuilder
    participant S as SQLite

    OC->>P: session.context {system, messages}
    P->>P: pending prompt lookup / lastUserQuery
    P->>D: POST /v1/context {query, fallback_core:true}
    D->>N: trim + CJK/ASCII terms
    N->>F: full query
    N->>E: full query
    F-->>R: BM25 hits
    E-->>R: entity hits
    R->>R: reciprocal-rank fusion + recency decay
    alt no relevant hits
        D->>S: recent authorized atoms
        S-->>D: core fallback atoms
    end
    D->>C: assemble budget / dedupe / fence
    C-->>D: ## Memory Context
    D-->>P: {text, used_tokens}
    P->>OC: append text part to system
```

Injection rules:

- `## Memory Context` marker.
- `trust=tool`/`external` is fenced under the untrusted header and `> ` blockquote.
- One injection per prompt key.
- Empty context is not injected.
- `fallback_core:true` injects up to 8 recent authorized atoms when search is empty.
- Context does not update `access_count`/`last_accessed`; those fields are not a reliable injection signal.

---

## 6. Manual tool and CLI flows

```mermaid
flowchart LR
    Tool["memory_add / memory_search\nmemory_get / memory_list\nmemory_update / memory_delete"]
    CLI["mem CLI"]
    MCP["mem mcp --stdio"]
    API["/v1/* REST API"]
    Writer["writer queue"]
    Store[("SQLite")]

    Tool -->|"HTTP + bearer"| API
    CLI -->|"HTTP or direct"| API
    MCP -->|"HTTP"| API
    API -->|"mutations"| Writer --> Store
    API -->|"reads"| Store
```

### REST surface

| Area | Endpoints |
|---|---|
| Health / diagnostics | `GET /health`, `GET /v1/doctor` |
| Source events | `POST /v1/events`, `GET /v1/events` |
| Atoms | `GET/POST /v1/atoms`, `GET/PATCH/DELETE /v1/atoms/{id}` |
| Search / context | `POST /v1/search`, `POST /v1/context` |
| Extraction | `POST /v1/reextract` (V2: `501 not_implemented`) |
| Retention | `POST /v1/prune` |
| Tool errors | `POST /v1/tool-errors` |
| Tenancy | `GET/POST /v1/namespaces`, `GET/PATCH/DELETE /v1/namespaces/{id}` |
| Agents | `GET/POST /v1/agents`, `GET/PATCH/DELETE /v1/agents/{id}` |
| Shares | `GET/POST /v1/shares`, `DELETE /v1/shares/{id}` |
| Archive | `POST /v1/export`, `POST /v1/import` |

### CLI surface

```text
init
add <text|-> [--visibility S] [--llm]
search <query> [--limit N]
get <id>
list [--include-inactive] [--limit N]
update <id> --status S
delete <id>
export <path>
import <path> [--force]
reextract --source <event-id> [--apply]
doctor
prune
daemon [--addr H:P] [--tls-cert F --tls-key F]
daemon start | stop | status
mcp --stdio
ui [--addr H:P]
```

---

## 7. Persistence model

```mermaid
erDiagram
    namespaces ||--o{ agents : contains
    namespaces ||--o{ source_events : owns
    namespaces ||--o{ entities : owns
    namespaces ||--o{ edges : owns
    namespaces ||--o{ memory_atoms : owns
    namespaces ||--o{ jobs : owns
    agents ||--o{ source_events : writes
    agents ||--o{ memory_atoms : owns
    source_events ||--o{ memory_atoms : evidence
    entities ||--o{ edges : source
    entities ||--o{ edges : target
    entities ||--o{ memory_atoms : subject
    entities ||--o{ memory_atoms : object
    memory_atoms ||--o{ memory_events : produces
    memory_atoms ||--o{ atom_links : from
    memory_atoms ||--o{ atom_links : to
    memory_atoms ||--o{ atom_entities : mentions
    entities ||--o{ atom_entities : appears
    agents ||--o{ shares : grants
    memory_atoms ||--o{ shares : shared
    memory_atoms ||--o{ atom_embeddings : embeds

    namespaces {
        text id PK
        text name
        text metadata
    }
    agents {
        text id PK
        text namespace_id FK
        text name
        text token_hash
        int token_expires_at
        int disabled
    }
    source_events {
        text id PK
        text namespace_id FK
        text agent_id FK
        text type
        text content
        text content_hash
        text idempotency_key
        text trust
    }
    memory_atoms {
        text id PK
        text root_id
        int version
        text namespace_id FK
        text owner_agent FK
        text visibility
        text kind
        text text
        text subject_entity_id FK
        text predicate
        text object_entity_id FK
        text object_literal
        text qualifiers
        text source_event_id FK
        text evidence_span
        text trust
        real confidence
        real importance
        text status
        int valid_from
        int valid_to
        int recorded_at
        int expires_at
        int last_accessed
        int access_count
        text single_slot
    }
    entities {
        text id PK
        text namespace_id FK
        text name
        text canonical_name
        text type
        text aliases
        text metadata
    }
    edges {
        text id PK
        text namespace_id FK
        text from_entity_id FK
        text to_entity_id FK
        text predicate
        text fact
        real confidence
        int valid_from
        int valid_to
    }
    memory_events {
        int seq PK
        text atom_id FK
        text namespace_id FK
        text type
        text actor_agent FK
        text data
    }
    atom_links {
        text from_atom_id FK
        text to_atom_id FK
        text type
    }
    atom_entities {
        text atom_id FK
        text entity_id FK
        text role
    }
    shares {
        text id PK
        text namespace_id FK
        text atom_id FK
        text granted_by_agent FK
        text granted_to_agent FK
        text permission
    }
    jobs {
        text id PK
        text namespace_id FK
        text kind
        text status
        text payload
        int attempts
        int max_attempts
        int run_after
    }
```

`memory_fts` is a rebuildable FTS5 projection over active atom text.
`atom_embeddings` is a plain table with raw float32 BLOBs; there is no vector
extension in the current schema.

---

## 8. Feature inventory

| Domain | Implemented features | Notes |
|---|---|---|
| Memory model | atoms, claims, evidence, trust, confidence, importance, polarity, qualifiers | self-developed |
| Versions | root/version chains, supersede, single-slot predicates | DB-enforced unique indexes |
| LLM extraction | entity/edge/atom extraction, source-span validation, entity resolution | OpenAI-compatible; Graphiti-style prompt |
| Auto extraction | prompt capture, async worker, atom commit | in-memory queue; no retry yet |
| Context injection | session.context, query fallback, core fallback, budget, fence | plugin + daemon |
| Retrieval | FTS5 BM25, entity/alias lane, RRF, recency decay | gse for Chinese |
| Lifecycle | delete, expire, restore, history, prune | soft status; events retained |
| Tenancy | namespaces, agents, token-derived identity, shares | no body/query identity |
| Security | redaction, spoof rejection, loopback/TLS, untrusted fence | plaintext at rest warning |
| Archive | `.mem` export/import | SQLite snapshot + manifest |
| Status | doctor / integrity / counts | no cloud |
| Client surfaces | CLI, REST, MCP stdio, OpenCode plugin, UI | one binary + plugin |
| UI | Memory Inspector via `/api` proxy | read-only UI |

---

## 9. Implementation provenance

| Area | Source |
|---|---|
| Atom/claim/evidence model, versions, single-slot, evidence spans | self-developed |
| SQLite schema, migrations, FTS projection, writer queue | self-developed |
| Admission, redaction, idempotency, commit/conflict handling | self-developed |
| FTS + entity lanes, RRF, decay, context builder | self-developed composition of standard IR algorithms |
| Chinese segmentation | `go-ego/gse` |
| LLM entity/edge/atom schema and prompt | Graphiti-style, custom Go implementation |
| Async capture and extraction worker | self-developed, Graphiti/Cognee-inspired |
| Automatic context injection | self-developed, Supermemory-inspired |
| Core-memory concept | Letta-inspired, not yet a first-class core-memory block |
| OpenCode hooks/tools | self-developed against `@opencode-ai/plugin` |
| UI | self-developed Memory Inspector; ECharts/D3 are bundled frontend libraries |

---

## 10. Known gaps and boundaries

- `atom_links` exists, but the LLM path does not build semantic memory-to-memory links; only commit-time contradictions are linked.
- `access_count`/`last_accessed` are not updated by `/v1/context`; do not use them to verify injection.
- Query retrieval is still primarily lexical/entity based, not semantic embedding based.
- Auto extraction errors are not yet surfaced with retry/status.
- `reextract` is intentionally unsupported in V2 (`501`).
- `docs/ARCHITECTURE_DIAGRAM.md` and root `AGENTS.md` still contain older atomizer/reextract/50ms descriptions; this document is the current view.
- `configKey: unknown` in `plugin-probe.json` only means the host does not expose the resolved config key; it is not an injection/auth failure.
