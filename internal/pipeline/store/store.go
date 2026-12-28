// Package store keeps the process-wide new pipeline block table in memory and
// synchronizes physical deletes/expansions with the database.
package store

import (
	"context"
	"errors"
	"fmt"
	"sync"

	"billioncontext/internal/pipeline/ledger"
	"billioncontext/internal/storage"
)

// DB is the persistence surface for pipeline_blocks.
type DB interface {
	SavePipelineBlock(ctx context.Context, block ledger.Block) error
	ApplyPipelineDelete(ctx context.Context, deleteID ledger.Hash) (deleted ledger.Block, updatedParents []ledger.Block, err error)
}

var (
	// ErrDuplicatePipelineTail reports a block whose last_id is already owned.
	ErrDuplicatePipelineTail = errors.New("pipeline store: duplicate block tail")
	// ErrPipelineBlockExists reports a duplicate block id insert.
	ErrPipelineBlockExists = errors.New("pipeline store: block already exists")
	// ErrMultipleTailParents reports violation of the one-tail-parent assumption.
	ErrMultipleTailParents = errors.New("pipeline store: multiple parent blocks share the deleted tail")
)

// Store is safe for concurrent readers and writers.
type Store struct {
	mu     sync.RWMutex
	blocks map[ledger.Hash]ledger.Block
	db     DB
}

func New(db DB, initial []ledger.Block) *Store {
	s := &Store{blocks: make(map[ledger.Hash]ledger.Block, len(initial)), db: db}
	for _, b := range initial {
		s.blocks[b.ID()] = b
	}
	return s
}

// Snapshot returns all rows in current map order; callers should sort by id
// when deterministic candidate order is required.
func (s *Store) Snapshot() []ledger.Block {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]ledger.Block, 0, len(s.blocks))
	for _, b := range s.blocks {
		out = append(out, b)
	}
	return out
}

func (s *Store) Lookup(id ledger.Hash) (ledger.Block, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	b, ok := s.blocks[id]
	return b, ok
}

// Add inserts a new block. Duplicate ids and duplicate tails are rejected
// before any database write; the database write happens before it becomes
// visible in memory.
func (s *Store) Add(ctx context.Context, block ledger.Block) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	id := block.ID()
	if _, ok := s.blocks[id]; ok {
		return fmt.Errorf("%w: %x", ErrPipelineBlockExists, id[:6])
	}
	for _, existing := range s.blocks {
		if existing.LastID == block.LastID {
			owner := existing.ID()
			return fmt.Errorf("%w: tail %x owned by %x", ErrDuplicatePipelineTail, block.LastID[:6], owner[:6])
		}
	}
	if s.db != nil {
		if err := s.db.SavePipelineBlock(ctx, block); err != nil {
			if errors.Is(err, storage.ErrPipelineDuplicateLastID) {
				return fmt.Errorf("%w: %v", ErrDuplicatePipelineTail, err)
			}
			if errors.Is(err, storage.ErrPipelineBlockExists) {
				return fmt.Errorf("%w: %v", ErrPipelineBlockExists, err)
			}
			return err
		}
	}
	s.blocks[id] = block
	return nil
}

// Delete physically removes id and expands it one level in every parent.
// With a database it delegates the atomic transaction to the database and
// mirrors the committed database result into memory; it never sends
// precomputed parent rows. The in-memory swap happens only after success.
func (s *Store) Delete(ctx context.Context, id ledger.Hash) (ledger.Block, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.db != nil {
		deleted, parents, err := s.db.ApplyPipelineDelete(ctx, id)
		if err != nil {
			if errors.Is(err, storage.ErrPipelineBlockNotFound) {
				delete(s.blocks, id)
				return ledger.Block{}, false, nil
			}
			return ledger.Block{}, false, err
		}
		delete(s.blocks, id)
		for _, parent := range parents {
			s.blocks[parent.ID()] = parent
		}
		return deleted, true, nil
	}
	return s.deleteLocalLocked(id)
}

func (s *Store) deleteLocalLocked(id ledger.Hash) (ledger.Block, bool, error) {
	deleted, ok := s.blocks[id]
	if !ok {
		return ledger.Block{}, false, nil
	}
	tailParents := 0
	for _, b := range s.blocks {
		if b.ID() == id {
			continue
		}
		if b.LastID == id {
			tailParents++
		}
	}
	if tailParents > 1 {
		return ledger.Block{}, false, fmt.Errorf("%w: %x", ErrMultipleTailParents, id[:6])
	}
	seq := deleted.Sequence()
	updated := make([]ledger.Block, 0)
	for blockID, b := range s.blocks {
		if blockID == id {
			continue
		}
		expanded, changed := expandParent(b, id, seq)
		if changed {
			updated = append(updated, expanded)
		}
	}
	delete(s.blocks, id)
	for _, b := range updated {
		s.blocks[b.ID()] = b
	}
	return deleted, true, nil
}

func expandParent(parent ledger.Block, deleteID ledger.Hash, seq []ledger.Hash) (ledger.Block, bool) {
	changed := false
	newUnits := make([]ledger.Hash, 0, len(parent.Units)+len(seq))
	for _, h := range parent.Units {
		if h == deleteID {
			newUnits = append(newUnits, seq...)
			changed = true
		} else {
			newUnits = append(newUnits, h)
		}
	}
	if parent.LastID == deleteID {
		newUnits = append(newUnits, seq[:len(seq)-1]...)
		parent.LastID = seq[len(seq)-1]
		changed = true
	}
	if changed {
		parent.Units = newUnits
	}
	return parent, changed
}
