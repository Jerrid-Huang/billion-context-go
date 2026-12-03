ALTER TABLE summary_blocks
    ADD COLUMN IF NOT EXISTS direct_occurrences integer[] NOT NULL DEFAULT '{}',
    ADD COLUMN IF NOT EXISTS extra_occurrences integer[] NOT NULL DEFAULT '{}';
