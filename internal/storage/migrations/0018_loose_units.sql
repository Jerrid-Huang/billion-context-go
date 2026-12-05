-- A block records the loose identity of every unit beside the exact one: the
-- same turn rendered by another wire protocol differs only in tool-call markup
-- and blank lines, and a wire switch must not invalidate a fold both renderings
-- produced. Rows written before this column existed leave it NULL and keep
-- matching exactly as they did.
ALTER TABLE summary_blocks ADD COLUMN IF NOT EXISTS loose_units bytea[];
ALTER TABLE summary_blocks ADD COLUMN IF NOT EXISTS loose_last bytea;
UPDATE summary_blocks SET loose_units = units WHERE loose_units IS NULL;
UPDATE summary_blocks SET loose_last = last_id WHERE loose_last IS NULL;
CREATE INDEX IF NOT EXISTS idx_summary_blocks_loose_last ON summary_blocks (loose_last);
