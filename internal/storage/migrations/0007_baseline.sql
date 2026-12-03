-- Sessionless baseline: the transcript is never stored. The only durable
-- state is the identity-sequence -> summary mapping and one global counter row.

CREATE TABLE IF NOT EXISTS summary_segments (
    segment_id text PRIMARY KEY,
    identities text[] NOT NULL,
    summary    text NOT NULL,
    topic      text NOT NULL DEFAULT '',
    tokens     integer NOT NULL DEFAULT 0,
    created_at timestamptz NOT NULL DEFAULT now()
);

CREATE INDEX IF NOT EXISTS idx_summary_segments_created
    ON summary_segments (created_at);

CREATE TABLE IF NOT EXISTS stats (
    id smallint PRIMARY KEY DEFAULT 1 CHECK (id = 1),
    requests          bigint NOT NULL DEFAULT 0,
    input_tokens      bigint NOT NULL DEFAULT 0,
    cached_tokens     bigint NOT NULL DEFAULT 0,
    output_tokens     bigint NOT NULL DEFAULT 0,
    folds             bigint NOT NULL DEFAULT 0,
    compressed_tokens bigint NOT NULL DEFAULT 0,
    updated_at        timestamptz NOT NULL DEFAULT now()
);

INSERT INTO stats (id) VALUES (1) ON CONFLICT (id) DO NOTHING;
