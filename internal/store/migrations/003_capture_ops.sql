-- 003_capture_ops.sql adds the operational columns the capture design needs:
-- failure aggregation counters, a by-design FTS opt-out, and run nesting plus
-- session provenance. Additive only.

ALTER TABLE memory_atoms ADD COLUMN occurrence_count INTEGER NOT NULL DEFAULT 1;
ALTER TABLE memory_atoms ADD COLUMN last_seen_at INTEGER;
ALTER TABLE memory_atoms ADD COLUMN noindex INTEGER NOT NULL DEFAULT 0;

ALTER TABLE runs ADD COLUMN parent_run_id TEXT NOT NULL DEFAULT '';
ALTER TABLE runs ADD COLUMN session_source TEXT NOT NULL DEFAULT '';
