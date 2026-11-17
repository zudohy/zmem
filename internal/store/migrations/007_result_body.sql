-- 007_result_body.sql adds the bounded tool-result body columns.

ALTER TABLE source_events ADD COLUMN body TEXT NOT NULL DEFAULT '';
ALTER TABLE source_events ADD COLUMN body_bytes INTEGER NOT NULL DEFAULT 0;
ALTER TABLE source_events ADD COLUMN body_truncated INTEGER NOT NULL DEFAULT 0;
ALTER TABLE source_events ADD COLUMN body_sha256 TEXT NOT NULL DEFAULT '';
ALTER TABLE source_events ADD COLUMN body_expired INTEGER NOT NULL DEFAULT 0;
