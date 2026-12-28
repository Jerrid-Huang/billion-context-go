// Package ledger implements the new raw-32-byte-hash block ledger: no alive
// flag, physical delete with one-level parent expansion, and the greedy matcher.
package ledger

import (
	"crypto/rand"
	"fmt"
	mrand "math/rand/v2"
)

// Hash is a raw 32-byte unit or block identity.
type Hash = [32]byte

// Block is one ledger row. Units holds the sequence without its last element.
type Block struct {
	Units   []Hash
	LastID  Hash
	Summary string
	IDValue Hash
}

// Sequence returns the full hash sequence.
func (b Block) Sequence() []Hash {
	out := make([]Hash, 0, len(b.Units)+1)
	out = append(out, b.Units...)
	out = append(out, b.LastID)
	return out
}

// ID returns the stored opaque block token.
func (b Block) ID() Hash { return b.IDValue }

func newBlockID() Hash {
	var id Hash
	if _, err := rand.Read(id[:]); err != nil {
		for i := range id {
			id[i] = byte(mrand.UintN(256))
		}
	}
	return id
}

// NewBlock builds a block with an opaque random 32-byte id.
func NewBlock(units []Hash, last Hash, summary string) Block {
	return Block{Units: units, LastID: last, Summary: summary, IDValue: newBlockID()}
}

// Ledger indexes blocks by last id and by block id.
type Ledger struct {
	byLastID map[Hash][]Block
	byID     map[Hash]Block
}

// New builds a Ledger index. Block ids and last ids must be unique: a duplicate
// last id is ambiguous (two blocks claiming the same tail) and is rejected
// instead of silently picking one.
func New(blocks []Block) (*Ledger, error) {
	l := &Ledger{byLastID: make(map[Hash][]Block, len(blocks)), byID: make(map[Hash]Block, len(blocks))}
	for _, b := range blocks {
		if _, exists := l.byID[b.ID()]; exists {
			return nil, fmt.Errorf("ledger: duplicate block id %x", b.ID())
		}
		l.byID[b.ID()] = b
		l.byLastID[b.LastID] = append(l.byLastID[b.LastID], b)
		if len(l.byLastID[b.LastID]) > 1 {
			return nil, fmt.Errorf("ledger: duplicate last_id %x owned by %d blocks", b.LastID, len(l.byLastID[b.LastID]))
		}
	}
	return l, nil
}

func (l *Ledger) Lookup(id Hash) (Block, bool) { b, ok := l.byID[id]; return b, ok }

// LastIDOwner returns the single block whose last id is last. A missing tail
// returns false with no error; an ambiguous tail returns an error.
func (l *Ledger) LastIDOwner(last Hash) (Block, bool, error) {
	if l == nil {
		return Block{}, false, nil
	}
	c := l.byLastID[last]
	switch len(c) {
	case 0:
		return Block{}, false, nil
	case 1:
		return c[0], true, nil
	default:
		return Block{}, false, fmt.Errorf("ledger: duplicate last_id %x owned by %d blocks", last, len(c))
	}
}

// Hit is one matched block in discovery order.
type Hit struct {
	Block Block
}

// Result is the matched hash view.
type Result struct {
	Output  []Hash
	Spans   []int
	Origins []int
	Hits    []Hit
}

// MatchEvent reports one successfully matched block occurrence during Match.
type MatchEvent struct {
	Block  Block
	Nested []Hash
}

type matchConfig struct {
	onMatch func(MatchEvent)
}

// MatchOption configures one Match call.
type MatchOption func(*matchConfig)

// WithOnMatch invokes fn immediately when a block match succeeds, before the
// rest of the input is processed. Nested holds every recursively contained
// block id.
func WithOnMatch(fn func(MatchEvent)) MatchOption {
	return func(c *matchConfig) { c.onMatch = fn }
}

// Match folds blocks greedily as their complete sequence becomes available.
func (l *Ledger) Match(input []Hash, opts ...MatchOption) Result {
	cfg := matchConfig{}
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}
	res := Result{Output: make([]Hash, 0, len(input)), Spans: make([]int, 0, len(input)), Origins: make([]int, 0, len(input))}
	for _, h := range input {
		res.Output = append(res.Output, h)
		res.Spans = append(res.Spans, 1)
		res.Origins = append(res.Origins, -1)
		l.foldTail(&res, cfg.onMatch)
	}
	return res
}

func (l *Ledger) foldTail(res *Result, onMatch func(MatchEvent)) {
	chain := make(map[Hash]bool)
	for len(res.Output) > 0 {
		tail := res.Output[len(res.Output)-1]
		cands := l.byLastID[tail]
		if len(cands) != 1 {
			return
		}
		cand := cands[0]
		if chain[cand.ID()] {
			return
		}
		if !l.fold(res, cand) {
			return
		}
		chain[cand.ID()] = true
		if onMatch != nil {
			onMatch(MatchEvent{Block: cand, Nested: l.nestedBlockIDs(cand)})
		}
	}
}

func (l *Ledger) nestedBlockIDs(block Block) []Hash {
	seen := map[Hash]bool{block.ID(): true}
	var out []Hash
	var walk func(seq []Hash)
	walk = func(seq []Hash) {
		for _, h := range seq {
			child, ok := l.byID[h]
			if !ok || seen[h] {
				continue
			}
			seen[h] = true
			out = append(out, h)
			walk(child.Sequence())
		}
	}
	walk(block.Sequence())
	return out
}

func (l *Ledger) fold(res *Result, cand Block) bool {
	seq := cand.Sequence()
	span := l.matchSpan(seq, len(seq)-1, res.Output, len(res.Output)-1, map[Hash]bool{})
	if !span.ok || span.used != len(seq) {
		return false
	}
	covered := 0
	for _, size := range res.Spans[len(res.Spans)-span.elems:] {
		covered += size
	}
	hitIndex := len(res.Hits)
	res.Hits = append(res.Hits, Hit{Block: cand})
	res.Output = append(res.Output[:len(res.Output)-span.elems], cand.ID())
	res.Spans = append(res.Spans[:len(res.Spans)-span.elems], covered)
	res.Origins = append(res.Origins[:len(res.Origins)-span.elems], hitIndex)
	return true
}

type spanResult struct {
	used, elems int
	ok          bool
}

func (l *Ledger) matchSpan(units []Hash, u int, elems []Hash, pos int, expanded map[Hash]bool) spanResult {
	if u < 0 || pos < 0 {
		return spanResult{ok: true}
	}
	if elems[pos] == units[u] {
		inner := l.matchSpan(units, u-1, elems, pos-1, expanded)
		if inner.ok {
			return spanResult{used: inner.used + 1, elems: inner.elems + 1, ok: true}
		}
		return spanResult{}
	}
	block, ok := l.byID[elems[pos]]
	if !ok || expanded[elems[pos]] {
		return spanResult{}
	}
	expanded[elems[pos]] = true
	defer delete(expanded, elems[pos])
	seq := block.Sequence()
	inner := l.matchSpan(units, u, seq, len(seq)-1, expanded)
	if !inner.ok || inner.elems != len(seq) {
		return spanResult{}
	}
	outer := l.matchSpan(units, u-inner.used, elems, pos-1, expanded)
	if !outer.ok {
		return spanResult{}
	}
	return spanResult{used: inner.used + outer.used, elems: 1 + outer.elems, ok: true}
}

// ExpandDelete removes deleteID from the table and expands every occurrence of
// it in parent blocks one level. Parent summaries and IDs are preserved.
func ExpandDelete(blocks []Block, deleteID Hash) (remaining []Block, deleted Block, found bool) {
	for _, b := range blocks {
		if b.ID() == deleteID {
			deleted = b
			found = true
			break
		}
	}
	if !found {
		return blocks, Block{}, false
	}
	seq := deleted.Sequence()
	out := make([]Block, 0, len(blocks)-1)
	for _, b := range blocks {
		if b.ID() == deleteID {
			continue
		}
		// Expand occurrences in Units, preserving order and repeated occurrences.
		changed := false
		newUnits := make([]Hash, 0, len(b.Units))
		for _, h := range b.Units {
			if h == deleteID {
				newUnits = append(newUnits, seq...)
				changed = true
			} else {
				newUnits = append(newUnits, h)
			}
		}
		if b.LastID == deleteID {
			// Tail replacement: the parent's sequence keeps all old units plus the
			// deleted block's sequence; the final element becomes LastID.
			newUnits = append(newUnits, seq[:len(seq)-1]...)
			b.LastID = seq[len(seq)-1]
			changed = true
		}
		if changed {
			b.Units = newUnits
		}
		out = append(out, b)
	}
	return out, deleted, true
}
