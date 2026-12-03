-- Block coverage edges: TS stores start_seq/end_seq on every block and its
-- prune uses those intervals as a fallback for ids that left the transcript.
-- Identity-only coverage cannot see those gaps. Boundaries carry the
-- identity plus its occurrence index so duplicate content maps to the right
-- position.
ALTER TABLE summary_blocks ADD COLUMN IF NOT EXISTS start_identity text NOT NULL DEFAULT '';
ALTER TABLE summary_blocks ADD COLUMN IF NOT EXISTS end_identity text NOT NULL DEFAULT '';
ALTER TABLE summary_blocks ADD COLUMN IF NOT EXISTS start_occurrence integer NOT NULL DEFAULT 0;
ALTER TABLE summary_blocks ADD COLUMN IF NOT EXISTS end_occurrence integer NOT NULL DEFAULT 0;