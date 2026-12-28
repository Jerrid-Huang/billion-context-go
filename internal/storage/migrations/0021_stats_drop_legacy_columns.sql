-- Stats records only protocol-reported input (cached + uncached) and output.
-- The old request/fold local-estimate columns were never written by the
-- pipeline and must not remain stale; cache hit rate is computed at read time.
ALTER TABLE stats DROP COLUMN IF EXISTS requests;
ALTER TABLE stats DROP COLUMN IF EXISTS folds;
ALTER TABLE stats DROP COLUMN IF EXISTS compressed_tokens;
