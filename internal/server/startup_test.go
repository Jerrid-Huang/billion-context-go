package server

import (
	"context"
	"errors"
	"sync"
	"testing"

	"billioncontext/internal/pipeline/ledger"
	"billioncontext/internal/storage"
)

type startupStatsStore struct {
	mu       sync.Mutex
	failures int
	attempts int
	saved    []storage.Stats
}

func (s *startupStatsStore) LoadStats(context.Context) (storage.Stats, error) {
	return storage.Stats{}, nil
}

func (s *startupStatsStore) SaveStats(_ context.Context, stats storage.Stats) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.attempts++
	if s.attempts <= s.failures {
		return errors.New("transient stats save failure")
	}
	s.saved = append(s.saved, stats)
	return nil
}

func TestNewServerSeedsLoadedPipelineBlocksAndStats(t *testing.T) {
	block := ledger.NewBlock([]ledger.Hash{{1}}, ledger.Hash{2}, "summary")
	loaded := storage.Stats{InputTokens: 100, CachedTokens: 40, OutputTokens: 9}
	store := &startupStatsStore{failures: 1}
	s, err := New(Options{
		Logf:           t.Logf,
		PipelineBlocks: []ledger.Block{block},
		Stats:          loaded,
		StatsStore:     store,
	})
	if err != nil {
		t.Fatal(err)
	}
	blocks := s.pipelineStore.Snapshot()
	if len(blocks) != 1 || blocks[0].ID() != block.ID() || blocks[0].Summary != block.Summary {
		t.Fatalf("seeded pipeline store = %#v, want block %s", blocks, block.Summary)
	}
	if got := s.stats.snapshot(); got != loaded {
		t.Fatalf("seeded stats = %#v, want %#v", got, loaded)
	}
	s.markStatsDirty()
	s.Close()

	store.mu.Lock()
	attempts := store.attempts
	saved := append([]storage.Stats(nil), store.saved...)
	store.mu.Unlock()
	if attempts < 2 {
		t.Fatalf("stats save attempts = %d, want failed attempt plus retry", attempts)
	}
	if len(saved) == 0 || saved[len(saved)-1] != loaded {
		t.Fatalf("persisted stats = %#v, want %#v", saved, loaded)
	}

	s.Close()
	store.mu.Lock()
	afterSecondClose := store.attempts
	store.mu.Unlock()
	if afterSecondClose != attempts {
		t.Fatalf("second Close saved again: attempts %d -> %d", attempts, afterSecondClose)
	}
}
