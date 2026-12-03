-- Cutover to the single-table ledger. The legacy forest tables (scopes, blocks,
-- edges, segments, timestamps) are dropped: the flat runtime keeps one global
-- table of (unit-hash sequence -> summary) plus stats and schema_version.
-- The flat table is created as unit_blocks by 0014 so the two never collide;
-- it takes the canonical name here.
DROP TABLE IF EXISTS summary_block_edges CASCADE;
DROP TABLE IF EXISTS summary_blocks CASCADE;
DROP TABLE IF EXISTS summary_segments CASCADE;
DROP TABLE IF EXISTS summary_timestamps CASCADE;
DROP TABLE IF EXISTS summary_scopes CASCADE;
ALTER TABLE unit_blocks RENAME TO summary_blocks;
ALTER INDEX IF EXISTS idx_unit_blocks_last RENAME TO idx_summary_blocks_last;
