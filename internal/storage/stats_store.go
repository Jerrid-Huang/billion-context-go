package storage

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"
)

// Stats is the single global counter row. It stores only what the upstream
// protocol actually reports: InputTokens is total input (cached + uncached),
// CachedTokens is the cached-input subset, and OutputTokens is total output.
// Uncached input and the cache hit rate are derived from these columns; no
// local estimate or fold/request counter is persisted.
type Stats struct {
	InputTokens  int64 `json:"inputTokens"`
	CachedTokens int64 `json:"cachedTokens"`
	OutputTokens int64 `json:"outputTokens"`
}

// UncachedTokens returns the protocol-reported input outside the cache.
func (st Stats) UncachedTokens() int64 {
	if st.CachedTokens >= st.InputTokens {
		return 0
	}
	return st.InputTokens - st.CachedTokens
}

// LoadStats reads the global counter row. A missing row reads as zeros.
func (s *Store) LoadStats(ctx context.Context) (Stats, error) {
	var st Stats
	if err := s.ready("load stats"); err != nil {
		return st, err
	}
	err := s.pool.QueryRow(ctx, `SELECT input_tokens, cached_tokens, output_tokens FROM stats WHERE id = 1`).
		Scan(&st.InputTokens, &st.CachedTokens, &st.OutputTokens)
	if errors.Is(err, pgx.ErrNoRows) {
		return st, nil
	}
	return st, err
}

// SaveStats replaces the global counter row.
func (s *Store) SaveStats(ctx context.Context, st Stats) error {
	if err := s.ready("save stats"); err != nil {
		return err
	}
	_, err := s.pool.Exec(ctx, `INSERT INTO stats (id, input_tokens, cached_tokens, output_tokens, updated_at)
		VALUES (1, $1, $2, $3, now())
		ON CONFLICT (id) DO UPDATE SET input_tokens = EXCLUDED.input_tokens,
		cached_tokens = EXCLUDED.cached_tokens, output_tokens = EXCLUDED.output_tokens, updated_at = now()`,
		st.InputTokens, st.CachedTokens, st.OutputTokens)
	return err
}
