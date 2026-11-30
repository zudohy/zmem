-- Migration 001: initial zmem schema.
--
-- Conventions used by every table:
--   * IDs and hashes are opaque TEXT values.
--   * Timestamps are INTEGER Unix microseconds in UTC. Convert with
--     time.UnixMicro / time.Time.UnixMicro at the Go boundary. Numeric storage
--     keeps ordering, validity, and TTL comparisons exact and index-friendly.
--   * JSON columns hold JSON text: '{}' for an empty object, '[]' for an empty
--     array.
--   * Foreign keys are declared here but enforced only when the connection sets
--     PRAGMA foreign_keys = ON (owned by the store open path).
--
-- The migration runner sets PRAGMA user_version = 1 after this script commits.

CREATE TABLE namespaces (
    id         TEXT PRIMARY KEY,
    name       TEXT NOT NULL CHECK (length(trim(name)) > 0),
    created_at INTEGER NOT NULL,
    metadata   TEXT NOT NULL DEFAULT '{}'
);

CREATE UNIQUE INDEX ux_namespaces_name ON namespaces(name);

CREATE TABLE agents (
    id               TEXT PRIMARY KEY,
    namespace_id     TEXT NOT NULL REFERENCES namespaces(id) ON DELETE CASCADE,
    name             TEXT NOT NULL CHECK (length(trim(name)) > 0),
    token_hash       TEXT NOT NULL DEFAULT '',
    token_expires_at INTEGER,
    disabled         INTEGER NOT NULL DEFAULT 0 CHECK (disabled IN (0, 1)),
    created_at       INTEGER NOT NULL,
    updated_at       INTEGER,
    UNIQUE (namespace_id, name)
);

CREATE UNIQUE INDEX ux_agents_token_hash ON agents(token_hash) WHERE token_hash <> '';

CREATE TABLE source_events (
    id               TEXT PRIMARY KEY,
    namespace_id     TEXT NOT NULL REFERENCES namespaces(id) ON DELETE CASCADE,
    agent_id         TEXT REFERENCES agents(id) ON DELETE SET NULL,
    type             TEXT NOT NULL CHECK (type IN ('message', 'tool', 'file', 'import', 'api')),
    content          TEXT NOT NULL CHECK (length(trim(content)) > 0),
    content_hash     TEXT NOT NULL CHECK (length(content_hash) > 0),
    idempotency_key  TEXT,
    trust            TEXT NOT NULL DEFAULT 'user' CHECK (trust IN ('user', 'tool', 'external', 'derived')),
    occurred_at      INTEGER,
    recorded_at      INTEGER NOT NULL,
    metadata         TEXT NOT NULL DEFAULT '{}',
    redaction_report TEXT NOT NULL DEFAULT '{}',
    UNIQUE (namespace_id, idempotency_key)
);

CREATE INDEX idx_source_events_namespace_recorded ON source_events(namespace_id, recorded_at);
CREATE INDEX idx_source_events_content_hash ON source_events(namespace_id, content_hash);

CREATE TABLE entities (
    id             TEXT PRIMARY KEY,
    namespace_id   TEXT NOT NULL REFERENCES namespaces(id) ON DELETE CASCADE,
    name           TEXT NOT NULL CHECK (length(trim(name)) > 0),
    canonical_name TEXT NOT NULL CHECK (length(trim(canonical_name)) > 0),
    type           TEXT NOT NULL CHECK (type IN ('person', 'place', 'organization', 'project', 'concept', 'other')),
    aliases        TEXT NOT NULL DEFAULT '[]',
    metadata       TEXT NOT NULL DEFAULT '{}',
    created_at     INTEGER NOT NULL,
    updated_at     INTEGER NOT NULL,
    UNIQUE (namespace_id, canonical_name)
);

CREATE INDEX idx_entities_namespace_type ON entities(namespace_id, type);

CREATE TABLE edges (
    id             TEXT PRIMARY KEY,
    namespace_id   TEXT NOT NULL REFERENCES namespaces(id) ON DELETE CASCADE,
    from_entity_id TEXT NOT NULL REFERENCES entities(id) ON DELETE CASCADE,
    to_entity_id   TEXT NOT NULL REFERENCES entities(id) ON DELETE CASCADE,
    predicate      TEXT NOT NULL CHECK (length(trim(predicate)) > 0),
    fact           TEXT NOT NULL DEFAULT '',
    confidence     REAL NOT NULL DEFAULT 0.5 CHECK (confidence >= 0.0 AND confidence <= 1.0),
    valid_from     INTEGER,
    valid_to       INTEGER,
    recorded_at    INTEGER NOT NULL,
    superseded_by  TEXT REFERENCES edges(id) ON DELETE SET NULL,
    metadata       TEXT NOT NULL DEFAULT '{}'
);

CREATE INDEX idx_edges_from ON edges(from_entity_id, predicate);
CREATE INDEX idx_edges_to ON edges(to_entity_id, predicate);
CREATE INDEX idx_edges_namespace ON edges(namespace_id, predicate);

CREATE TABLE memory_atoms (
    id                  TEXT PRIMARY KEY,
    root_id             TEXT NOT NULL,
    version             INTEGER NOT NULL DEFAULT 1 CHECK (version >= 1),
    namespace_id        TEXT NOT NULL REFERENCES namespaces(id) ON DELETE CASCADE,
    owner_agent         TEXT REFERENCES agents(id) ON DELETE SET NULL,
    visibility          TEXT NOT NULL DEFAULT 'private' CHECK (visibility IN ('private', 'namespace', 'global')),
    kind                TEXT NOT NULL CHECK (kind IN ('fact', 'preference', 'decision', 'task', 'event', 'note')),
    text                TEXT NOT NULL CHECK (length(trim(text)) > 0 AND length(text) <= 8000),
    subject_entity_id   TEXT REFERENCES entities(id) ON DELETE SET NULL,
    subject_name        TEXT NOT NULL DEFAULT '',
    predicate           TEXT NOT NULL CHECK (length(trim(predicate)) > 0),
    object_entity_id    TEXT REFERENCES entities(id) ON DELETE SET NULL,
    object_literal      TEXT,
    object_literal_type TEXT CHECK (object_literal_type IN ('text', 'number', 'date', 'boolean')),
    qualifiers          TEXT NOT NULL DEFAULT '{}',
    polarity            TEXT NOT NULL DEFAULT 'positive' CHECK (polarity IN ('positive', 'negative')),
    source_event_id     TEXT REFERENCES source_events(id) ON DELETE SET NULL,
    evidence_span       TEXT NOT NULL CHECK (length(trim(evidence_span)) > 0),
    evidence_start      INTEGER NOT NULL DEFAULT 0 CHECK (evidence_start >= 0),
    evidence_end        INTEGER NOT NULL DEFAULT 0 CHECK (evidence_end >= 0),
    trust               TEXT NOT NULL DEFAULT 'user' CHECK (trust IN ('user', 'tool', 'external', 'derived')),
    confidence          REAL NOT NULL DEFAULT 0.5 CHECK (confidence >= 0.0 AND confidence <= 1.0),
    importance          REAL NOT NULL DEFAULT 0.5 CHECK (importance >= 0.0 AND importance <= 1.0),
    status              TEXT NOT NULL DEFAULT 'active' CHECK (status IN ('active', 'superseded', 'deleted', 'expired', 'candidate')),
    event_time          INTEGER,
    valid_from          INTEGER,
    valid_to            INTEGER,
    recorded_at         INTEGER NOT NULL,
    expires_at          INTEGER,
    supersedes_id       TEXT REFERENCES memory_atoms(id) ON DELETE SET NULL,
    superseded_by       TEXT REFERENCES memory_atoms(id) ON DELETE SET NULL,
    last_accessed       INTEGER,
    access_count        INTEGER NOT NULL DEFAULT 0 CHECK (access_count >= 0),
    content_hash        TEXT NOT NULL CHECK (length(content_hash) > 0),
    -- single_slot is subject_entity_id || '|' || predicate for predicates whose
    -- cardinality is 'single'; it stays NULL for multi-value predicates and is
    -- cleared when an atom stops being active.
    single_slot         TEXT,
    updated_at          INTEGER,
    CHECK (object_entity_id IS NULL OR object_literal IS NULL)
);

CREATE INDEX idx_memory_atoms_namespace_status ON memory_atoms(namespace_id, status);
CREATE INDEX idx_memory_atoms_root ON memory_atoms(root_id, version);
CREATE INDEX idx_memory_atoms_subject ON memory_atoms(subject_entity_id, predicate);
CREATE INDEX idx_memory_atoms_source_event ON memory_atoms(source_event_id);
CREATE INDEX idx_memory_atoms_status_valid ON memory_atoms(status, valid_to, expires_at);

-- An active atom is unique per namespace by content hash: exact duplicates
-- collapse. Superseded, deleted, expired, and candidate rows do not collide.
CREATE UNIQUE INDEX ux_memory_atoms_active_content_hash
    ON memory_atoms(namespace_id, content_hash)
    WHERE status = 'active';

-- At most one active value per subject+predicate slot in a namespace. This is
-- the DB-enforced half of single-cardinality conflict handling.
CREATE UNIQUE INDEX ux_memory_atoms_active_single_slot
    ON memory_atoms(namespace_id, single_slot)
    WHERE status = 'active' AND single_slot IS NOT NULL;

CREATE TABLE memory_events (
    seq          INTEGER PRIMARY KEY AUTOINCREMENT,
    atom_id      TEXT NOT NULL REFERENCES memory_atoms(id) ON DELETE CASCADE,
    namespace_id TEXT NOT NULL REFERENCES namespaces(id) ON DELETE CASCADE,
    type         TEXT NOT NULL CHECK (type IN ('created', 'updated', 'superseded', 'deleted', 'expired', 'accessed', 'restored', 'verified')),
    actor_agent  TEXT REFERENCES agents(id) ON DELETE SET NULL,
    data         TEXT NOT NULL DEFAULT '{}',
    recorded_at  INTEGER NOT NULL
);

CREATE INDEX idx_memory_events_atom ON memory_events(atom_id, seq);
CREATE INDEX idx_memory_events_namespace ON memory_events(namespace_id, seq);
CREATE INDEX idx_memory_events_type ON memory_events(type, seq);

CREATE TABLE atom_links (
    from_atom_id TEXT NOT NULL REFERENCES memory_atoms(id) ON DELETE CASCADE,
    to_atom_id   TEXT NOT NULL REFERENCES memory_atoms(id) ON DELETE CASCADE,
    type         TEXT NOT NULL CHECK (type IN ('supports', 'contradicts', 'refines', 'derived_from', 'mentions')),
    created_at   INTEGER NOT NULL,
    PRIMARY KEY (from_atom_id, to_atom_id, type),
    CHECK (from_atom_id <> to_atom_id)
);

CREATE INDEX idx_atom_links_to ON atom_links(to_atom_id, type);

CREATE TABLE atom_entities (
    atom_id    TEXT NOT NULL REFERENCES memory_atoms(id) ON DELETE CASCADE,
    entity_id  TEXT NOT NULL REFERENCES entities(id) ON DELETE CASCADE,
    role       TEXT NOT NULL DEFAULT 'mention' CHECK (role IN ('subject', 'object', 'mention')),
    created_at INTEGER NOT NULL,
    PRIMARY KEY (atom_id, entity_id, role)
);

CREATE INDEX idx_atom_entities_entity ON atom_entities(entity_id);

CREATE TABLE shares (
    id               TEXT PRIMARY KEY,
    namespace_id     TEXT NOT NULL REFERENCES namespaces(id) ON DELETE CASCADE,
    atom_id          TEXT NOT NULL REFERENCES memory_atoms(id) ON DELETE CASCADE,
    granted_by_agent TEXT NOT NULL REFERENCES agents(id) ON DELETE CASCADE,
    granted_to_agent TEXT NOT NULL REFERENCES agents(id) ON DELETE CASCADE,
    permission       TEXT NOT NULL CHECK (permission IN ('read', 'write')),
    created_at       INTEGER NOT NULL,
    expires_at       INTEGER,
    UNIQUE (atom_id, granted_to_agent)
);

CREATE INDEX idx_shares_granted_to ON shares(granted_to_agent);

CREATE TABLE jobs (
    id              TEXT PRIMARY KEY,
    namespace_id    TEXT NOT NULL REFERENCES namespaces(id) ON DELETE CASCADE,
    kind            TEXT NOT NULL CHECK (kind IN ('extract', 'dedupe', 'consolidate', 'expire', 'reextract', 'backfill', 'probe')),
    status          TEXT NOT NULL DEFAULT 'pending' CHECK (status IN ('pending', 'running', 'done', 'failed', 'canceled')),
    idempotency_key TEXT,
    payload         TEXT NOT NULL DEFAULT '{}',
    attempts        INTEGER NOT NULL DEFAULT 0 CHECK (attempts >= 0),
    max_attempts    INTEGER NOT NULL DEFAULT 3 CHECK (max_attempts >= 1),
    run_after       INTEGER,
    lease_until     INTEGER,
    last_error      TEXT NOT NULL DEFAULT '',
    created_at      INTEGER NOT NULL,
    updated_at      INTEGER NOT NULL,
    UNIQUE (namespace_id, idempotency_key)
);

CREATE INDEX idx_jobs_claim ON jobs(status, run_after, lease_until);

-- Registered relation names drive conflict policy and single_slot derivation.
CREATE TABLE predicates (
    name        TEXT PRIMARY KEY,
    cardinality TEXT NOT NULL CHECK (cardinality IN ('single', 'multi')),
    description TEXT NOT NULL DEFAULT ''
);

INSERT OR IGNORE INTO predicates (name, cardinality, description) VALUES
    ('lives_in', 'single', 'Where the subject lives'),
    ('works_at', 'single', 'Where the subject works'),
    ('prefers', 'multi', 'Things the subject prefers'),
    ('likes', 'multi', 'Things the subject likes'),
    ('uses', 'multi', 'Tools, libraries, or services the subject uses');

CREATE TABLE embedding_models (
    id         TEXT PRIMARY KEY,
    name       TEXT NOT NULL CHECK (length(trim(name)) > 0),
    provider   TEXT NOT NULL DEFAULT '',
    dim        INTEGER NOT NULL CHECK (dim > 0),
    created_at INTEGER NOT NULL,
    UNIQUE (name, provider)
);

-- Plain table in v1: no vec0 extension. The vector is a raw little-endian
-- float32 BLOB whose length must equal dim * 4 (validated by the writer).
CREATE TABLE atom_embeddings (
    atom_id    TEXT NOT NULL REFERENCES memory_atoms(id) ON DELETE CASCADE,
    model_id   TEXT NOT NULL REFERENCES embedding_models(id) ON DELETE CASCADE,
    dim        INTEGER NOT NULL CHECK (dim > 0),
    vector     BLOB NOT NULL,
    created_at INTEGER NOT NULL,
    PRIMARY KEY (atom_id, model_id)
);

CREATE INDEX idx_atom_embeddings_model ON atom_embeddings(model_id);

-- Full-text projection. text_tokens is the segmenter-ready token stream;
-- todo 6 owns trigger/rebuild maintenance.
CREATE VIRTUAL TABLE memory_fts USING fts5(
    memory_id UNINDEXED,
    text_tokens,
    tokenize = 'unicode61'
);
