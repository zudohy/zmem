-- 006_run_steps_v2.sql rebuilds run_steps to add the unknown status and the
-- exit_code / cwd columns. SQLite cannot alter a CHECK constraint, so the table
-- is recreated; run_steps is a leaf table (nothing references it), which keeps
-- this safe without touching foreign_keys.

CREATE TABLE run_steps_v2 (
    run_id           TEXT NOT NULL REFERENCES runs(id) ON DELETE CASCADE,
    seq              INTEGER NOT NULL,
    started_at       INTEGER NOT NULL,
    call_id          TEXT NOT NULL DEFAULT '',
    batch_id         TEXT NOT NULL DEFAULT '',
    kind             TEXT NOT NULL CHECK (kind IN ('tool', 'decision', 'error', 'fix', 'permission', 'command')),
    tool             TEXT NOT NULL DEFAULT '',
    status           TEXT NOT NULL CHECK (status IN ('ok', 'error', 'denied', 'unknown')),
    exit_code        INTEGER,
    cwd              TEXT NOT NULL DEFAULT '',
    event_id         TEXT REFERENCES source_events(id) ON DELETE SET NULL,
    artifact_id      TEXT REFERENCES artifacts(id) ON DELETE SET NULL,
    artifact_expired INTEGER NOT NULL DEFAULT 0 CHECK (artifact_expired IN (0, 1)),
    attempt          INTEGER NOT NULL DEFAULT 1 CHECK (attempt >= 1),
    prev_step_seq    INTEGER,
    summary          TEXT NOT NULL CHECK (length(trim(summary)) > 0),
    PRIMARY KEY (run_id, seq)
);

INSERT INTO run_steps_v2 (
    run_id, seq, started_at, call_id, batch_id, kind, tool, status,
    exit_code, cwd, event_id, artifact_id, artifact_expired, attempt, prev_step_seq, summary
)
SELECT
    run_id, seq, started_at, call_id, batch_id, kind, tool, status,
    NULL, '', event_id, artifact_id, artifact_expired, attempt, prev_step_seq, summary
FROM run_steps;

DROP TABLE run_steps;
ALTER TABLE run_steps_v2 RENAME TO run_steps;

CREATE INDEX idx_run_steps_order ON run_steps(run_id, started_at, call_id);
CREATE INDEX idx_run_steps_status ON run_steps(status, started_at);
