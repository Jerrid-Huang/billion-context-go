-- Tag timestamps minted by the proxy (#4313 parity): the epoch ms at which a
-- scope first saw a message identity. Re-reading the same identity must render
-- the same time attribute, or every turn would shift the cached prefix bytes.
CREATE TABLE IF NOT EXISTS summary_timestamps (
    scope_id text NOT NULL,
    identity text NOT NULL,
    ts_ms    bigint NOT NULL,
    PRIMARY KEY (scope_id, identity)
);
