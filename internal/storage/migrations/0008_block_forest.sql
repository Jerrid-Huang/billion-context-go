-- Block forest: scoped summaries with explicit parent/child edges. The old
-- summary_segments table is retained for compatibility but is no longer read by
-- the proxy.

CREATE TABLE IF NOT EXISTS summary_scopes (
    scope_id   text PRIMARY KEY,
    next_ord   bigint NOT NULL DEFAULT 1,
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE IF NOT EXISTS summary_blocks (
    scope_id          text NOT NULL REFERENCES summary_scopes (scope_id) ON DELETE CASCADE,
    block_id          text NOT NULL,
    ord               bigint NOT NULL,
    tier              smallint NOT NULL DEFAULT 1 CHECK (tier BETWEEN 1 AND 3),
    summary           text NOT NULL,
    topic             text NOT NULL DEFAULT '',
    direct_identities text[] NOT NULL DEFAULT '{}',
    extra_identities  text[] NOT NULL DEFAULT '{}',
    direct_tokens     integer NOT NULL DEFAULT 0,
    summary_tokens    integer NOT NULL DEFAULT 0,
    compressed_tokens integer NOT NULL DEFAULT 0,
    active            boolean NOT NULL DEFAULT true,
    retired           boolean NOT NULL DEFAULT false,
    fold_key          text NOT NULL DEFAULT '',
    created_at        timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (scope_id, block_id),
    UNIQUE (scope_id, ord)
);

CREATE UNIQUE INDEX IF NOT EXISTS idx_summary_blocks_fold
    ON summary_blocks (scope_id, fold_key) WHERE fold_key <> '';

CREATE TABLE IF NOT EXISTS summary_block_edges (
    scope_id  text NOT NULL,
    parent_id text NOT NULL,
    child_id  text NOT NULL,
    ord       integer NOT NULL,
    PRIMARY KEY (scope_id, parent_id, ord),
    UNIQUE (scope_id, child_id),
    FOREIGN KEY (scope_id, parent_id) REFERENCES summary_blocks (scope_id, block_id) ON DELETE CASCADE,
    FOREIGN KEY (scope_id, child_id) REFERENCES summary_blocks (scope_id, block_id) ON DELETE CASCADE
);
