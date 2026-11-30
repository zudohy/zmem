-- 011_verified_events.sql admits the "verified" audit event type (V5.1 S4)
-- by rebuilding memory_events with the extended CHECK. The migration guard
-- in migrate.go skips this script when the stored table DDL already carries
-- the verified CHECK — fresh installs read the updated 001_init.sql and never
-- pay this rebuild. seq is copied so audit order is preserved.

CREATE TABLE memory_events_v11 (
    seq          INTEGER PRIMARY KEY AUTOINCREMENT,
    atom_id      TEXT NOT NULL REFERENCES memory_atoms(id) ON DELETE CASCADE,
    namespace_id TEXT NOT NULL REFERENCES namespaces(id) ON DELETE CASCADE,
    type         TEXT NOT NULL CHECK (type IN ('created', 'updated', 'superseded', 'deleted', 'expired', 'accessed', 'restored', 'verified')),
    actor_agent  TEXT REFERENCES agents(id) ON DELETE SET NULL,
    data         TEXT NOT NULL DEFAULT '{}',
    recorded_at  INTEGER NOT NULL
);

INSERT INTO memory_events_v11 (seq, atom_id, namespace_id, type, actor_agent, data, recorded_at)
    SELECT seq, atom_id, namespace_id, type, actor_agent, data, recorded_at FROM memory_events;

DROP TABLE memory_events;

ALTER TABLE memory_events_v11 RENAME TO memory_events;

CREATE INDEX idx_memory_events_atom ON memory_events(atom_id, seq);
CREATE INDEX idx_memory_events_namespace ON memory_events(namespace_id, seq);
CREATE INDEX idx_memory_events_type ON memory_events(type, seq);
