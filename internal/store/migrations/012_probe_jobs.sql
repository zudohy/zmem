-- 012_probe_jobs.sql admits the "probe" job kind (V5.1 S3 observation
-- channel) by rebuilding jobs with the extended CHECK. The migration guard
-- in migrate.go skips this script when the stored table DDL already carries
-- the probe kind — fresh installs read the updated 001_init.sql and never
-- pay this rebuild.

CREATE TABLE jobs_v12 (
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

INSERT INTO jobs_v12 (id, namespace_id, kind, status, idempotency_key, payload, attempts, max_attempts, run_after, lease_until, last_error, created_at, updated_at)
    SELECT id, namespace_id, kind, status, idempotency_key, payload, attempts, max_attempts, run_after, lease_until, last_error, created_at, updated_at FROM jobs;

DROP TABLE jobs;

ALTER TABLE jobs_v12 RENAME TO jobs;
