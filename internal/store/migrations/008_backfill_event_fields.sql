-- 008_backfill_event_fields.sql backfills association fields that early
-- captures only stored inside the metadata JSON.

UPDATE source_events
SET session_id = json_extract(metadata, '$.session_id')
WHERE (session_id IS NULL OR session_id = '')
  AND json_extract(metadata, '$.session_id') IS NOT NULL
  AND json_extract(metadata, '$.session_id') <> '';

UPDATE source_events
SET occurred_at = recorded_at
WHERE occurred_at IS NULL;
