-- 004_run_status_fix.sql normalises runs that were closed by a newer prompt.
--
-- A run closed because the user typed again did work if it has steps; calling
-- that "abandoned" was wrong. Runs with no steps stay abandoned.

UPDATE runs
SET status = 'done'
WHERE closed_by = 'next_prompt'
  AND status = 'abandoned'
  AND EXISTS (SELECT 1 FROM run_steps WHERE run_steps.run_id = runs.id);
