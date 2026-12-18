package server

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"sort"
	"sync"

	"billioncontext/internal/flatledger"
	"billioncontext/internal/storage"
)

// UnitBlockStore is the persistence surface of the flat unit ledger.
type UnitBlockStore interface {
	SaveUnitBlock(ctx context.Context, block flatledger.Block) error
	SetUnitBlockAlive(ctx context.Context, id flatledger.Hash, alive bool) error
}

// flatStore is the process-wide view of the unit ledger. Every downstream
// request matches against it, so a block written by one conversation is
// immediately usable by every other conversation: the table is a global
// content-hash cache, not a per-scope ledger.
type flatStore struct {
	mu     sync.RWMutex
	blocks map[flatledger.Hash]flatledger.Block
	db     UnitBlockStore
	logf   func(format string, args ...any)
}

func newFlatStore(db UnitBlockStore, logf func(string, ...any)) *flatStore {
	if logf == nil {
		logf = func(string, ...any) {}
	}
	return &flatStore{blocks: make(map[flatledger.Hash]flatledger.Block), db: db, logf: logf}
}

func (f *flatStore) load(blocks []flatledger.Block) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, block := range blocks {
		f.blocks[block.ID()] = block
	}
}

// snapshot returns the rows the matcher indexes. The slice is a copy; the
// block values are immutable after they enter the map.
func (f *flatStore) snapshot() []flatledger.Block {
	f.mu.RLock()
	defer f.mu.RUnlock()
	type row struct {
		id    flatledger.Hash
		block flatledger.Block
	}
	rows := make([]row, 0, len(f.blocks))
	for _, block := range f.blocks {
		rows = append(rows, row{id: block.ID(), block: block})
	}
	// Map iteration order is randomized. Sorting by block id gives every
	// render the same candidate order (including when legacy rows share an
	// ending), so matching and TokenCount are deterministic across refreshes.
	sort.Slice(rows, func(i, j int) bool {
		return bytes.Compare(rows[i].id[:], rows[j].id[:]) < 0
	})
	out := make([]flatledger.Block, len(rows))
	for i := range rows {
		out[i] = rows[i].block
	}
	return out
}

func (f *flatStore) count() (total, alive int) {
	f.mu.RLock()
	defer f.mu.RUnlock()
	for _, block := range f.blocks {
		total++
		if block.Alive {
			alive++
		}
	}
	return total, alive
}

// lastOwner reports whether any row (dead or alive) already ends at this hash.
func (f *flatStore) lastOwner(last flatledger.Hash) (flatledger.Hash, bool) {
	f.mu.RLock()
	defer f.mu.RUnlock()
	for id, block := range f.blocks {
		if block.LastID == last {
			return id, true
		}
	}
	return flatledger.Hash{}, false
}

func (f *flatStore) lookup(id flatledger.Hash) (flatledger.Block, bool) {
	f.mu.RLock()
	defer f.mu.RUnlock()
	block, ok := f.blocks[id]
	return block, ok
}

// add persists a new row and only then indexes it, so the in-memory view never
// advertises a block the database rejected. The unique ending rule is checked
// again here because a concurrent compress can win the race between the
// caller's pre-check and the insert.
func (f *flatStore) add(ctx context.Context, block flatledger.Block) error {
	f.mu.RLock()
	for _, existing := range f.blocks {
		if existing.LastID == block.LastID && existing.ID() != block.ID() {
			f.mu.RUnlock()
			return storage.ErrUnitBlockLastIDTaken
		}
	}
	f.mu.RUnlock()
	if f.db != nil {
		if err := f.db.SaveUnitBlock(ctx, block); err != nil {
			if errors.Is(err, storage.ErrUnitBlockLastIDTaken) {
				return storage.ErrUnitBlockLastIDTaken
			}
			return err
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, existing := range f.blocks {
		if existing.LastID == block.LastID && existing.ID() != block.ID() {
			return storage.ErrUnitBlockLastIDTaken
		}
	}
	f.blocks[block.ID()] = block
	return nil
}

func (f *flatStore) setAlive(ctx context.Context, id flatledger.Hash, alive bool) error {
	f.mu.RLock()
	block, ok := f.blocks[id]
	f.mu.RUnlock()
	if !ok {
		return nil
	}
	if f.db != nil {
		if err := f.db.SetUnitBlockAlive(ctx, id, alive); err != nil {
			return err
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	block, ok = f.blocks[id]
	if !ok {
		return nil
	}
	block.Alive = alive
	if !alive {
		// A killed row keeps its units and ending (matching ignores alive, so a
		// stored parent still matches through the id) but loses the summary:
		// nothing can fold it again, so the text is dead weight.
		block.Summary = ""
		block.SummaryHash = flatledger.Hash{}
		block.SummaryTokens = 0
	}
	f.blocks[id] = block
	return nil
}

func shortHash(hash flatledger.Hash) string {
	return hex.EncodeToString(hash[:3])
}
