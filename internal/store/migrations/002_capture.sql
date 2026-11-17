-- 002_capture.sql installs the capture-layer tables and the additive
-- source_events columns described in docs/CAPTURE_DESIGN.zh-CN.md.
--
-- Everything here is additive: no table is rebuilt, no column is dropped, and a
-- v1 database keeps every existing row. source_events.run_id intentionally has no
-- foreign key because SQLite cannot add one to an existing table; run integrity
-- is enforced by the writer instead.

ALTER TABLE source_events ADD COLUMN session_id TEXT NOT NULL DEFAULT '';
ALTER TABLE source_events ADD COLUMN run_id TEXT NOT NULL DEFAULT '';
ALTER TABLE source_events ADD COLUMN parent_event_id TEXT NOT NULL DEFAULT '';
ALTER TABLE source_events ADD COLUMN bytes INTEGER NOT NULL DEFAULT 0;

CREATE INDEX idx_source_events_session ON source_events(session_id, recorded_at);
CREATE INDEX idx_source_events_run ON source_events(run_id, recorded_at);

-- runs: one trajectory per prompt; closed_by records why it ended.
CREATE TABLE runs (
    id             TEXT PRIMARY KEY,
    session_id     TEXT NOT NULL CHECK (length(trim(session_id)) > 0),
    namespace_id   TEXT NOT NULL REFERENCES namespaces(id) ON DELETE CASCADE,
    owner_agent    TEXT NOT NULL REFERENCES agents(id),
    goal           TEXT NOT NULL DEFAULT '',
    status         TEXT NOT NULL CHECK (status IN ('open', 'done', 'failed', 'abandoned')),
    closed_by      TEXT CHECK (closed_by IS NULL OR closed_by IN ('stop', 'compaction', 'next_prompt', 'timeout', 'failure')),
    transcript_ref TEXT NOT NULL DEFAULT '',
    vcs_ref        TEXT NOT NULL DEFAULT '',
    started_at     INTEGER NOT NULL,
    ended_at       INTEGER,
    summary_atom   TEXT REFERENCES memory_atoms(id) ON DELETE SET NULL
);

CREATE INDEX idx_runs_session ON runs(session_id, started_at);
CREATE INDEX idx_runs_status ON runs(status, started_at);

-- artifacts: full text lives on disk; the row is metadata plus a hard TTL.
CREATE TABLE artifacts (
    id         TEXT PRIMARY KEY,
    run_id     TEXT REFERENCES runs(id) ON DELETE SET NULL,
    kind       TEXT NOT NULL CHECK (kind IN ('stdout', 'stderr', 'diff', 'file')),
    path       TEXT NOT NULL CHECK (length(trim(path)) > 0),
    sha256     TEXT NOT NULL CHECK (length(sha256) = 64),
    bytes      INTEGER NOT NULL CHECK (bytes >= 0),
    expires_at INTEGER NOT NULL,
    created_at INTEGER NOT NULL
);

CREATE INDEX idx_artifacts_expiry ON artifacts(expires_at);
CREATE INDEX idx_artifacts_run ON artifacts(run_id);

-- run_steps: the process layer. ordering is (started_at, call_id), never seq,
-- because parallel tool calls arrive out of order.
CREATE TABLE run_steps (
    run_id           TEXT NOT NULL REFERENCES runs(id) ON DELETE CASCADE,
    seq              INTEGER NOT NULL,
    started_at       INTEGER NOT NULL,
    call_id          TEXT NOT NULL DEFAULT '',
    batch_id         TEXT NOT NULL DEFAULT '',
    kind             TEXT NOT NULL CHECK (kind IN ('tool', 'decision', 'error', 'fix', 'permission', 'command')),
    tool             TEXT NOT NULL DEFAULT '',
    status           TEXT NOT NULL CHECK (status IN ('ok', 'error', 'denied')),
    event_id         TEXT REFERENCES source_events(id) ON DELETE SET NULL,
    artifact_id      TEXT REFERENCES artifacts(id) ON DELETE SET NULL,
    artifact_expired INTEGER NOT NULL DEFAULT 0 CHECK (artifact_expired IN (0, 1)),
    attempt          INTEGER NOT NULL DEFAULT 1 CHECK (attempt >= 1),
    prev_step_seq    INTEGER,
    summary          TEXT NOT NULL CHECK (length(trim(summary)) > 0),
    PRIMARY KEY (run_id, seq)
);

CREATE INDEX idx_run_steps_order ON run_steps(run_id, started_at, call_id);
CREATE INDEX idx_run_steps_status ON run_steps(status, started_at);

-- capture_stats: per hook, per day counters. This is operational telemetry, not
-- memory; it is never read by retrieval.
CREATE TABLE capture_stats (
    namespace_id TEXT NOT NULL,
    hook         TEXT NOT NULL,
    day          TEXT NOT NULL CHECK (length(day) = 10),
    received     INTEGER NOT NULL DEFAULT 0,
    accepted     INTEGER NOT NULL DEFAULT 0,
    rejected     INTEGER NOT NULL DEFAULT 0,
    dropped      INTEGER NOT NULL DEFAULT 0,
    avg_bytes    INTEGER NOT NULL DEFAULT 0,
    PRIMARY KEY (namespace_id, hook, day)
);
