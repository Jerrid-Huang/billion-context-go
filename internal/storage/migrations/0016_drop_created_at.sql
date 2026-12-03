-- The flat table is the whole ledger: no bookkeeping columns beyond the
-- mapping itself. created_at was never read by the engine.
ALTER TABLE summary_blocks DROP COLUMN IF EXISTS created_at;
