-- The trailing element of a block is an identity (a unit hash or a child
-- block token), not necessarily a hash of a unit, so the column is named
-- last_id. Matching still keys on it; block ids are opaque random tokens.
ALTER TABLE summary_blocks RENAME COLUMN last_hash TO last_id;
ALTER INDEX IF EXISTS idx_summary_blocks_last RENAME TO idx_summary_blocks_last_id;
