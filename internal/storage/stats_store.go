package storage

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"
)

// Stats is the single global counter row.
type Stats struct {
	Requests         int64 `json:"requests"`
	InputTokens      int64 `json:"inputTokens"`
	CachedTokens     int64 `json:"cachedTokens"`
	OutputTokens     int64 `json:"outputTokens"`
	Folds            int64 `json:"folds"`
	CompressedTokens int64 `json:"compressedTokens"`
}

// LoadStats reads the global counter row. A missing row reads as zeros.
func (s *Store) LoadStats(ctx context.Context) (Stats, error) {
	var st Stats
	if err := s.ready("load stats"); err != nil {
		return st, err
	}
	err := s.pool.QueryRow(ctx, `SELECT requests, input_tokens, cached_tokens, output_tokens, folds, compressed_tokens FROM stats WHERE id = 1`).
		Scan(&st.Requests, &st.InputTokens, &st.CachedTokens, &st.OutputTokens, &st.Folds, &st.CompressedTokens)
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
	_, err := s.pool.Exec(ctx, `INSERT INTO stats (id, requests, input_tokens, cached_tokens, output_tokens, folds, compressed_tokens, updated_at)
		VALUES (1, $1, $2, $3, $4, $5, $6, now())
		ON CONFLICT (id) DO UPDATE SET requests = EXCLUDED.requests, input_tokens = EXCLUDED.input_tokens,
		cached_tokens = EXCLUDED.cached_tokens, output_tokens = EXCLUDED.output_tokens,
		folds = EXCLUDED.folds, compressed_tokens = EXCLUDED.compressed_tokens, updated_at = now()`,
		st.Requests, st.InputTokens, st.CachedTokens, st.OutputTokens, st.Folds, st.CompressedTokens)
	return err
}
