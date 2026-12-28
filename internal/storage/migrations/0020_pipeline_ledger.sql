-- New pipeline ledger: raw 32-byte hashes, no alive flag, physical delete.
-- The legacy canonical summary_blocks table is renamed and kept untouched.
DO $mig$
BEGIN
  IF to_regclass('summary_blocks') IS NOT NULL AND to_regclass('summary_blocks_legacy') IS NULL THEN
    ALTER TABLE summary_blocks RENAME TO summary_blocks_legacy;
  END IF;
  IF to_regclass('idx_summary_blocks_last_id') IS NOT NULL AND to_regclass('idx_summary_blocks_legacy_last_id') IS NULL THEN
    ALTER INDEX idx_summary_blocks_last_id RENAME TO idx_summary_blocks_legacy_last_id;
  END IF;
END
$mig$;

CREATE TABLE IF NOT EXISTS pipeline_blocks (
    block_id   bytea PRIMARY KEY CHECK (octet_length(block_id) = 32),
    units      bytea[] NOT NULL DEFAULT '{}'::bytea[],
    last_id    bytea NOT NULL CHECK (octet_length(last_id) = 32),
    summary    text NOT NULL,
    updated_at timestamptz NOT NULL DEFAULT now()
);

-- Validate every units element as one raw 32-byte hash. A CHECK constraint
-- cannot contain a subquery directly, so the element check lives in an
-- immutable helper function; the constraint below enforces it for every write.
CREATE OR REPLACE FUNCTION pipeline_units_valid(units bytea[]) RETURNS boolean
LANGUAGE sql IMMUTABLE PARALLEL SAFE AS $fn$
  SELECT (array_ndims(units) IS NULL OR array_ndims(units) = 1)
     AND COALESCE(bool_and(u IS NOT NULL AND octet_length(u) = 32), true)
  FROM unnest(units) AS u
$fn$;

DO $mig$
BEGIN
  IF EXISTS (SELECT 1 FROM pipeline_blocks WHERE NOT pipeline_units_valid(units)) THEN
    RAISE EXCEPTION 'pipeline_blocks: existing row has a units element that is not 32 bytes';
  END IF;
  IF NOT EXISTS (
    SELECT 1
    FROM pg_constraint c
    JOIN pg_class t ON t.oid = c.conrelid
    JOIN pg_namespace n ON n.oid = t.relnamespace
    WHERE n.nspname = current_schema()
      AND t.relname = 'pipeline_blocks'
      AND c.conname = 'pipeline_blocks_units_hash_len'
  ) THEN
    ALTER TABLE pipeline_blocks
      ADD CONSTRAINT pipeline_blocks_units_hash_len CHECK (pipeline_units_valid(units));
  END IF;
END
$mig$;

-- One block may own a given tail; delete relies on this to expand at most one
-- parent tail safely. Drop the earlier non-unique index if present, reject
-- duplicate legacy rows loudly, and create the unique index idempotently.
DO $mig$
BEGIN
  IF EXISTS (SELECT 1 FROM pipeline_blocks GROUP BY last_id HAVING count(*) > 1) THEN
    RAISE EXCEPTION 'pipeline_blocks: duplicate last_id rows violate the unique tail constraint';
  END IF;
  DROP INDEX IF EXISTS idx_pipeline_blocks_last;
  IF NOT EXISTS (
    SELECT 1
    FROM pg_index i
    JOIN pg_class idx ON idx.oid = i.indexrelid
    JOIN pg_namespace ns ON ns.oid = idx.relnamespace
    WHERE ns.nspname = current_schema()
      AND idx.relname = 'idx_pipeline_blocks_last_id'
      AND i.indisunique
      AND i.indrelid = 'pipeline_blocks'::regclass
  ) THEN
    DROP INDEX IF EXISTS idx_pipeline_blocks_last_id;
    CREATE UNIQUE INDEX idx_pipeline_blocks_last_id ON pipeline_blocks (last_id);
  END IF;
END
$mig$;
