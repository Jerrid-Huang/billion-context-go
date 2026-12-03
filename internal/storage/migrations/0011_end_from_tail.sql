ALTER TABLE summary_blocks ADD COLUMN IF NOT EXISTS end_from_tail integer NOT NULL DEFAULT -1;
