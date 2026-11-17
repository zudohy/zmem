-- 005_next_prompt_done.sql: a newer prompt is a normal turn boundary.
--
-- 004 only corrected runs that had steps. A turn with no tool calls still ends
-- normally, so every next_prompt closure becomes done; abandoned now means only
-- an idle timeout.

UPDATE runs
SET status = 'done'
WHERE closed_by = 'next_prompt' AND status = 'abandoned';
