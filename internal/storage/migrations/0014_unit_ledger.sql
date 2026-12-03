-- The unit ledger: one table mapping a unit-hash sequence to one summary.
-- units excludes the last element; last_hash stores it separately so a lookup
-- can key on it. block_id is H(units || last_hash), the identity a parent block
-- stores where the child used to be. summary_hash names the summary text.
--
-- Every row keeps its last hash, dead or alive: matching ignores the alive flag,
-- so a dead block is still a candidate and must stay addressable by last_hash.
-- Uniqueness is therefore global; a parent rewrite whose moved last hash is
-- already taken is skipped (matching does not need the rewrite to be correct).
CREATE TABLE IF NOT EXISTS unit_blocks (
    block_id       bytea       NOT NULL PRIMARY KEY,
    units          bytea[]     NOT NULL DEFAULT '{}'::bytea[],
    last_hash      bytea       NOT NULL,
    summary_hash   bytea       NOT NULL,
    summary        text        NOT NULL,
    summary_tokens integer     NOT NULL DEFAULT 0,
    alive          boolean     NOT NULL DEFAULT true
);
CREATE UNIQUE INDEX IF NOT EXISTS idx_unit_blocks_last ON unit_blocks (last_hash);