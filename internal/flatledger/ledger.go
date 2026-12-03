// Package flatledger is the unit-hash ledger: one table of (hash sequence ->
// summary) and the greedy matcher that turns one downstream request into the
// compressed view. Unit hashes and block tokens share one 32-byte namespace.
// Matching keys a block on its last id, which is unique; the block token is
// only an opaque name, so it is random rather than a hash of the content.
package flatledger

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	mrand "math/rand/v2"
	"strings"
)

// Hash is a full 32-byte content hash (never truncated).
type Hash [32]byte

// Block is one ledger row. Units holds the sequence WITHOUT its last element;
// LastID is stored separately so a lookup can key on it.
type Block struct {
	Units         []Hash
	LastID        Hash
	SummaryHash   Hash
	Summary       string
	SummaryTokens int
	Alive         bool
	// IDValue is the stored opaque block token; zero means "derive the legacy
	// H(units || last)" for a row loaded from an older build.
	IDValue Hash
}

// Sequence is the full hash sequence the block stands for.
func (b Block) Sequence() []Hash {
	out := make([]Hash, 0, len(b.Units)+1)
	out = append(out, b.Units...)
	out = append(out, b.LastID)
	return out
}

// ID is the stored block token. New rows store a random token; rows without a
// stored id fall back to H(units || last), which is how older releases derived
// it.
//
// A parent block stores this value where the child used to be.
func (b Block) ID() Hash {
	if b.IDValue != (Hash{}) {
		return b.IDValue
	}
	digest := sha256.New()
	for _, unit := range b.Units {
		digest.Write(unit[:])
	}
	digest.Write(b.LastID[:])
	var out Hash
	copy(out[:], digest.Sum(nil))
	return out
}

// Ledger is the in-memory index over the table. Dead blocks stay addressable by
// ID so a view can expand them, but they are never a match target.
type Ledger struct {
	byLastID map[Hash][]Block
	byID     map[Hash]Block
}

// Render is the full pass the proxy uses: match, then expand every dead block
// that is still visible, then number the blocks that remain visible.
func (l *Ledger) Render(input []Hash) Result {
	matched := l.Match(input)
	view := l.expandDead(matched.Output, map[Hash]bool{}, 0)
	result := Result{Output: view}
	seen := make(map[Hash]bool, len(view))
	for _, hash := range view {
		block, ok := l.byID[hash]
		if !ok || !block.Alive || seen[hash] {
			continue
		}
		seen[hash] = true
		result.Hits = append(result.Hits, Hit{Block: block})
	}
	return result
}

// expandDead replaces a dead block's id by its sequence, recursively: the view a
// provider sees never contains a block the ledger no longer stands behind.
func (l *Ledger) expandDead(output []Hash, seen map[Hash]bool, depth int) []Hash {
	if depth > 64 {
		return output
	}
	expanded := make([]Hash, 0, len(output))
	for _, hash := range output {
		block, ok := l.byID[hash]
		if !ok || block.Alive || seen[hash] {
			expanded = append(expanded, hash)
			continue
		}
		seen[hash] = true
		expanded = append(expanded, l.expandDead(block.Sequence(), seen, depth+1)...)
	}
	return expanded
}

// New indexes the rows. Every row is a match candidate; alive only decides
// whether a matched block is shown as a summary or expanded.
func New(blocks []Block) *Ledger {
	ledger := &Ledger{byLastID: make(map[Hash][]Block, len(blocks)), byID: make(map[Hash]Block, len(blocks))}
	for _, block := range blocks {
		ledger.byID[block.ID()] = block
		// Matching ignores alive: a dead block is still a candidate, so a parent
		// that references it keeps matching. Dead blocks are expanded afterwards.
		ledger.byLastID[block.LastID] = append(ledger.byLastID[block.LastID], block)
	}
	return ledger
}

// LastIDOwner returns the block that already ends at this hash, if any. Matching
// keeps last ides unique, so a compress range ending here cannot be stored.
func (l *Ledger) LastIDOwner(last Hash) (Block, bool) {
	if candidates := l.byLastID[last]; len(candidates) > 0 {
		return candidates[0], true
	}
	return Block{}, false
}

// Lookup returns the block that owns this id (alive or dead).
func (l *Ledger) Lookup(id Hash) (Block, bool) {
	block, ok := l.byID[id]
	return block, ok
}

// NewBlock builds a row. Its id is an opaque random token: the ledger keys a
// block by its unique last id, so the token only has to be unique and stable
// once stored. Deriving it from the summary would spend a SHA-256 per fold and
// buy nothing.
func NewBlock(units []Hash, last Hash, summary string, summaryTokens int) Block {
	return Block{
		Units:         units,
		LastID:        last,
		SummaryHash:   SummaryHash(summary),
		Summary:       summary,
		SummaryTokens: summaryTokens,
		Alive:         true,
		IDValue:       newBlockID(),
	}
}

// newBlockID returns a random 32-byte block token. crypto/rand is the normal
// source; the math/rand fallback still yields a random token if the system
// entropy source ever fails.
func newBlockID() Hash {
	var id Hash
	if _, err := rand.Read(id[:]); err != nil {
		for i := range id {
			id[i] = byte(mrand.UintN(256))
		}
	}
	return id
}

// SummaryHash is the content identity of the summary text a block maps to.
func SummaryHash(text string) Hash {
	return sha256.Sum256([]byte(text))
}

// FromIdentity converts a wire identity string ("h_" or "u_" + hex) into a
// Hash. The two prefixes are the same 32-byte namespace: a unit and a block id
// are told apart by the table, not by the bytes.
func FromIdentity(id string) (Hash, bool) {
	trimmed := id
	if strings.HasPrefix(trimmed, "h_") || strings.HasPrefix(trimmed, "u_") {
		trimmed = trimmed[2:]
	}
	raw, err := hex.DecodeString(trimmed)
	if err != nil || len(raw) != len(Hash{}) {
		return Hash{}, false
	}
	var out Hash
	copy(out[:], raw)
	return out, true
}

// Hit is one block the matcher folded, with the number it gets in this request.
type Hit struct {
	Block Block
}

// Result is the rendered hash view plus the blocks it references, in order.
type Result struct {
	Output []Hash
	Hits   []Hit
}

// Match walks the input left to right and folds a row as soon as its whole
// sequence is available. The tail of a row is either the unit just appended or a
// block id produced by an earlier fold, so a parent may end on a child summary
// and the cascade folds every ancestor in the same pass. A failure leaves the
// element as-is; matching is strict and never guesses.
func (l *Ledger) Match(input []Hash) Result {
	result := Result{Output: make([]Hash, 0, len(input))}
	for _, hash := range input {
		result.Output = append(result.Output, hash)
		result.Output = l.foldTail(result.Output, 0)
	}
	// Visible blocks are the ones whose ID survives in the view; a block folded
	// into its parent is nested and never numbered on its own.
	seen := make(map[Hash]bool, len(result.Output))
	for _, hash := range result.Output {
		block, ok := l.byID[hash]
		if !ok || seen[hash] {
			continue
		}
		seen[hash] = true
		result.Hits = append(result.Hits, Hit{Block: block})
	}
	return result
}

// maxFoldDepth bounds the nesting cascade; every fold consumes at least one
// element, so only a cyclic table could ever reach it.
const maxFoldDepth = 64

// foldTail replaces the newest output element with a block id when a row ends
// exactly there. The row's units are matched backwards over the elements in
// front of the tail; a nested block id among them is expanded by matchSpan, so
// a parent can span earlier summaries. The fold repeats because a block id is
// itself a legal tail for a parent.
func (l *Ledger) foldTail(output []Hash, depth int) []Hash {
	if depth > maxFoldDepth || len(output) == 0 {
		return output
	}
	tail := output[len(output)-1]
	for _, candidate := range l.byLastID[tail] {
		used, elems, ok := l.matchSpan(candidate.Units, len(candidate.Units)-1, output, len(output)-2, map[Hash]bool{}, 0)
		if !ok || used != len(candidate.Units) {
			continue
		}
		output = output[:len(output)-1-elems]
		output = append(output, candidate.ID())
		return l.foldTail(output, depth+1)
	}
	return output
}

// matchSpan matches units[u] and earlier against output[0..pos], walking
// backwards. It reports how many candidate units and how many output elements
// were consumed.
//
// A position that disagrees is only recoverable when the output element is a
// nested block: that block is expanded and its whole sequence must be consumed
// by the candidate before the walk continues in front of it. Expanding an
// output element is therefore counted as ONE consumed element, never as the
// number of units inside it.
func (l *Ledger) matchSpan(units []Hash, u int, output []Hash, pos int, expanded map[Hash]bool, depth int) (int, int, bool) {
	if u < 0 {
		return 0, 0, true
	}
	if pos < 0 {
		// The caller decides whether stopping here is enough: the top level
		// requires every unit, a nested block requires its whole sequence.
		return 0, 0, true
	}
	if depth > 64 {
		return 0, 0, false
	}
	if output[pos] == units[u] {
		used, elems, ok := l.matchSpan(units, u-1, output, pos-1, expanded, depth)
		if ok {
			return used + 1, elems + 1, true
		}
		return 0, 0, false
	}
	block, ok := l.byID[output[pos]]
	if !ok || expanded[output[pos]] {
		return 0, 0, false
	}
	expanded[output[pos]] = true
	defer delete(expanded, output[pos])
	sequence := block.Sequence()
	innerUsed, innerElems, innerOK := l.matchSpan(units, u, sequence, len(sequence)-1, expanded, depth+1)
	if !innerOK || innerElems != len(sequence) {
		return 0, 0, false
	}
	outerUsed, outerElems, outerOK := l.matchSpan(units, u-innerUsed, output, pos-1, expanded, depth)
	if !outerOK {
		return 0, 0, false
	}
	return innerUsed + outerUsed, 1 + outerElems, true
}
