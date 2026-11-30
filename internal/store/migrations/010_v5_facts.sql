-- 010_v5_facts.sql adds the V5.1 fact lifecycle columns: fact_class splits
-- facts into mutable state and evergreen knowledge, verified_at anchors the
-- query-time staleness score. Both default to legacy behavior (evergreen,
-- unverified) so pre-V5 rows are unaffected.

ALTER TABLE memory_atoms ADD COLUMN fact_class TEXT NOT NULL DEFAULT '';

ALTER TABLE memory_atoms ADD COLUMN verified_at INTEGER;
