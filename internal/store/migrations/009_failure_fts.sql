-- 009_failure_fts.sql adds the failure-note shadow index (V3.3 §4): a
-- vertical search facet that only explicit scope=failures queries touch.

CREATE VIRTUAL TABLE failure_fts USING fts5(
    note_id UNINDEXED,
    text_tokens,
    tokenize = 'unicode61'
);
