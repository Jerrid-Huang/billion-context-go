package main

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"billioncontext/internal/pipeline/ledger"
	"billioncontext/internal/server"
	"billioncontext/internal/storage"
)

type fakeStartupStore struct {
	blocks   []ledger.Block
	stats    storage.Stats
	blockErr error
	statsErr error
	calls    []string
}

func (f *fakeStartupStore) LoadPipelineBlocks(context.Context) ([]ledger.Block, error) {
	f.calls = append(f.calls, "loadPipelineBlocks")
	if f.blockErr != nil {
		return nil, f.blockErr
	}
	return f.blocks, nil
}

func (f *fakeStartupStore) LoadStats(context.Context) (storage.Stats, error) {
	f.calls = append(f.calls, "loadStats")
	if f.statsErr != nil {
		return storage.Stats{}, f.statsErr
	}
	return f.stats, nil
}

func (f *fakeStartupStore) SaveStats(context.Context, storage.Stats) error { return nil }

func (f *fakeStartupStore) SavePipelineBlock(context.Context, ledger.Block) error { return nil }

func (f *fakeStartupStore) ApplyPipelineDelete(context.Context, ledger.Hash) (ledger.Block, []ledger.Block, error) {
	return ledger.Block{}, nil, nil
}

func TestLoadStartupOptionsWiresLoadedState(t *testing.T) {
	block := ledger.Block{
		Units:   []ledger.Hash{{1}},
		LastID:  ledger.Hash{2},
		Summary: "summary",
		IDValue: ledger.Hash{3},
	}
	stats := storage.Stats{InputTokens: 100, CachedTokens: 25, OutputTokens: 7}
	store := &fakeStartupStore{blocks: []ledger.Block{block}, stats: stats}
	var logs []string
	opts, err := loadStartupOptions(context.Background(), store, server.Options{}, func(format string, args ...any) {
		logs = append(logs, fmt.Sprintf(format, args...))
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(store.calls) != 2 || store.calls[0] != "loadPipelineBlocks" || store.calls[1] != "loadStats" {
		t.Fatalf("startup load order = %v", store.calls)
	}
	if len(logs) != 1 || logs[0] != "[pipeline] loaded blocks=1" {
		t.Fatalf("startup logs = %v", logs)
	}
	if len(opts.PipelineBlocks) != 1 || opts.PipelineBlocks[0].ID() != block.ID() || opts.PipelineBlocks[0].Summary != block.Summary {
		t.Fatalf("PipelineBlocks = %#v", opts.PipelineBlocks)
	}
	if opts.Stats != stats {
		t.Fatalf("Stats = %#v, want %#v", opts.Stats, stats)
	}
	if got, ok := opts.StatsStore.(*fakeStartupStore); !ok || got != store {
		t.Fatalf("StatsStore = %#v, want fake store", opts.StatsStore)
	}
	if got, ok := opts.PipelineStore.(*fakeStartupStore); !ok || got != store {
		t.Fatalf("PipelineStore = %#v, want fake store", opts.PipelineStore)
	}
	// Server construction must accept the loaded options without opening any
	// network connection or contacting a real service.
	opts.Logf = t.Logf
	srv, err := server.New(opts)
	if err != nil {
		t.Fatal(err)
	}
	srv.Close()
}

func TestLoadStartupOptionsPropagatesLoadErrors(t *testing.T) {
	blockErr := errors.New("block load failed")
	store := &fakeStartupStore{blockErr: blockErr}
	_, err := loadStartupOptions(context.Background(), store, server.Options{}, func(string, ...any) {
		t.Fatal("logf must not run after a failed pipeline load")
	})
	if !errors.Is(err, blockErr) || err.Error() != "load pipeline ledger: block load failed" {
		t.Fatalf("pipeline load error = %v", err)
	}
	if len(store.calls) != 1 || store.calls[0] != "loadPipelineBlocks" {
		t.Fatalf("calls after pipeline load error = %v", store.calls)
	}

	statsErr := errors.New("stats load failed")
	store = &fakeStartupStore{statsErr: statsErr}
	_, err = loadStartupOptions(context.Background(), store, server.Options{}, func(string, ...any) {})
	if !errors.Is(err, statsErr) || err.Error() != "load stats: stats load failed" {
		t.Fatalf("stats load error = %v", err)
	}
	if len(store.calls) != 2 || store.calls[0] != "loadPipelineBlocks" || store.calls[1] != "loadStats" {
		t.Fatalf("calls after stats load error = %v", store.calls)
	}
}
