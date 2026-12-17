-- The unit identity is canonical and unique. Convert legacy rows whose
-- last id / unit sequence were stored under the old dual identity, resolve
-- conflicting endings (keeping one live row per canonical last id and parking
-- the rest on their opaque block token), then drop the old columns.
DO $mig$
BEGIN
  IF EXISTS (
    SELECT 1 FROM information_schema.columns
    WHERE table_schema = current_schema()
      AND table_name = 'summary_blocks'
      AND column_name = 'loose_last'
  ) THEN
    DROP INDEX IF EXISTS idx_summary_blocks_last_id;
    DROP INDEX IF EXISTS idx_summary_blocks_loose_last;

    EXECUTE $norm$
      WITH normalized AS (
        SELECT b.block_id,
               b.alive,
               CASE
                 WHEN b.loose_last IS NOT NULL
                  AND b.loose_last <> '\x0000000000000000000000000000000000000000000000000000000000000000'::bytea
                 THEN b.loose_last
                 ELSE b.last_id
               END AS new_last,
               CASE
                 WHEN b.loose_units IS NULL
                   OR array_length(b.loose_units, 1) IS DISTINCT FROM array_length(b.units, 1)
                 THEN b.units
                 ELSE COALESCE((
                   SELECT array_agg(
                     CASE
                       WHEN lu IS NULL
                         OR lu = '\x0000000000000000000000000000000000000000000000000000000000000000'::bytea
                       THEN u
                       ELSE lu
                     END ORDER BY ord)
                   FROM unnest(b.units, b.loose_units) WITH ORDINALITY AS t(u, lu, ord)
                 ), b.units)
               END AS new_units
        FROM summary_blocks b
      ), ranked AS (
        SELECT block_id, new_last, new_units,
               row_number() OVER (PARTITION BY new_last ORDER BY alive DESC, block_id) AS rn
        FROM normalized
      )
      UPDATE summary_blocks b
      SET units = CASE WHEN r.rn = 1 THEN r.new_units ELSE b.units END,
          last_id = CASE WHEN r.rn = 1 THEN r.new_last ELSE b.block_id END,
          alive = CASE WHEN r.rn = 1 THEN b.alive ELSE false END,
          summary = CASE WHEN r.rn = 1 THEN b.summary ELSE '' END,
          summary_hash = CASE WHEN r.rn = 1 THEN b.summary_hash
                              ELSE '\x0000000000000000000000000000000000000000000000000000000000000000'::bytea END,
          summary_tokens = CASE WHEN r.rn = 1 THEN b.summary_tokens ELSE 0 END
      FROM ranked r
      WHERE b.block_id = r.block_id;
    $norm$;

    ALTER TABLE summary_blocks DROP COLUMN IF EXISTS loose_units;
    ALTER TABLE summary_blocks DROP COLUMN IF EXISTS loose_last;
    CREATE UNIQUE INDEX IF NOT EXISTS idx_summary_blocks_last_id
      ON summary_blocks (last_id);
  END IF;
END
$mig$;
