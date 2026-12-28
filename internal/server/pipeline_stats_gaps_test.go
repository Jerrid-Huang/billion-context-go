package server

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"billioncontext/internal/storage"
)

type retryingStatsStore struct {
	mu       sync.Mutex
	failures int
	attempts int
	saved    []storage.Stats
}

func (s *retryingStatsStore) LoadStats(context.Context) (storage.Stats, error) {
	return storage.Stats{}, nil
}

func (s *retryingStatsStore) SaveStats(_ context.Context, stats storage.Stats) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.attempts++
	if s.attempts <= s.failures {
		return errors.New("transient stats save failure")
	}
	s.saved = append(s.saved, stats)
	return nil
}

func TestStatsCloseRetriesTransientFailuresUntilSuccess(t *testing.T) {
	store := &retryingStatsStore{failures: 4}
	var mu sync.Mutex
	var logs []string
	want := storage.Stats{InputTokens: 123, CachedTokens: 45, OutputTokens: 6}
	s, err := New(Options{
		Logf: func(format string, args ...any) {
			mu.Lock()
			logs = append(logs, fmt.Sprintf(format, args...))
			mu.Unlock()
		},
		Stats:      want,
		StatsStore: store,
	})
	if err != nil {
		t.Fatal(err)
	}
	s.markStatsDirty()
	start := time.Now()
	s.Close()
	elapsed := time.Since(start)
	if elapsed > 3*time.Second {
		t.Fatalf("Close took %v with 4 transient failures, want prompt retry", elapsed)
	}
	store.mu.Lock()
	attempts := store.attempts
	saved := append([]storage.Stats(nil), store.saved...)
	store.mu.Unlock()
	if attempts != 5 {
		t.Fatalf("stats save attempts = %d, want 5 (4 failures + success)", attempts)
	}
	if len(saved) != 1 || saved[0] != want {
		t.Fatalf("persisted stats = %#v, want %#v", saved, want)
	}
	mu.Lock()
	failureLogs := 0
	for _, line := range logs {
		if strings.Contains(line, "persist stats") {
			failureLogs++
		}
	}
	mu.Unlock()
	if failureLogs != 4 {
		t.Fatalf("persist failure logs = %d, want 4; logs=%v", failureLogs, logs)
	}
	s.Close()
	store.mu.Lock()
	attemptsAfterSecondClose := store.attempts
	store.mu.Unlock()
	if attemptsAfterSecondClose != attempts {
		t.Fatalf("second Close saved again: attempts %d -> %d", attempts, attemptsAfterSecondClose)
	}
}
