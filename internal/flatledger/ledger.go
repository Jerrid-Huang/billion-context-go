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
	Units  []Hash
	LastID Hash
	// Loose is parallel to Units: the render-tolerant identity of each unit, so
	// a fold survives a turn that arrived in another rendering. Rows stored
	// before loose identities existed leave it empty and keep matching strictly.
	Loose []Hash
	// LooseLast is the loose identity of LastID; zero means "the row has none",
	// and the strict ending stands in for it.
	LooseLast     Hash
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

// LooseSequence is Sequence in loose space, parallel to it. A row without
// stored loose identities reports its strict sequence, which matches exactly as
// it did before loose identities existed.
func (b Block) LooseSequence() []Hash {
	out := make([]Hash, 0, len(b.Units)+1)
	if len(b.Loose) != len(b.Units) {
		out = append(out, b.Units...)
		out = append(out, b.LastID)
		return out
	}
	out = append(out, b.Loose...)
	out = append(out, b.LooseLast)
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
	// byLooseLast indexes the same rows by the loose identity of their last
	// element. It is consulted only when no row ends at the exact hash, so the
	// strict table still decides every fold it can.
	byLooseLast map[Hash][]Block
	byID        map[Hash]Block
}

// splitSpan distributes a block's covered span over its sequence: a nested block
// takes its own leaf count and the last element absorbs the remainder, so the
// pieces always add up to the span the matcher consumed.
func (l *Ledger) splitSpan(sequence []Hash, span int) []int {
	spans := make([]int, len(sequence))
	total := 0
	for i, hash := range sequence {
		size := l.leafCount(hash, 0)
		if i == len(sequence)-1 {
			size = span - total
		}
		if size < 0 {
			size = 0
		}
		spans[i] = size
		total += size
	}
	return spans
}

// leafCount is how many source units a hash stands for: one for a unit, the sum
// of its children for a block.
func (l *Ledger) leafCount(hash Hash, depth int) int {
	block, ok := l.byID[hash]
	if !ok || depth > 64 {
		return 1
	}
	total := 0
	for _, child := range block.Sequence() {
		total += l.leafCount(child, depth+1)
	}
	return total
}

// Render is the full pass the proxy uses: match, then expand every dead block
// that is still visible. Hits keeps match-discovery order, including blocks
// that are later nested in a parent or expanded because they are dead.
func (l *Ledger) Render(input []Hash, loose []Hash) Result {
	matched := l.Match(input, loose)
	view, spans, origins := l.expandDead(matched.Output, matched.Spans, matched.Origins, matched.Hits, map[Hash]bool{}, 0)
	result := Result{Output: view, Spans: spans, Origins: origins, Hits: matched.Hits, Rescued: matched.Rescued}
	return result
}

// expandDead replaces a dead block's id by its sequence, recursively: the view a
// provider sees never contains a block the ledger no longer stands behind.
func (l *Ledger) expandDead(output []Hash, spans, origins []int, hits []Hit, seen map[Hash]bool, depth int) ([]Hash, []int, []int) {
	if depth > 64 {
		return output, spans, origins
	}
	expanded := make([]Hash, 0, len(output))
	expandedSpans := make([]int, 0, len(spans))
	expandedOrigins := make([]int, 0, len(origins))
	for i, hash := range output {
		block, ok := l.byID[hash]
		if !ok || block.Alive || seen[hash] {
			expanded = append(expanded, hash)
			expandedSpans = append(expandedSpans, spans[i])
			origin := -1
			if i < len(origins) {
				origin = origins[i]
			}
			expandedOrigins = append(expandedOrigins, origin)
			continue
		}
		seen[hash] = true
		sequence := block.Sequence()
		innerOrigins := make([]int, len(sequence))
		for j := range innerOrigins {
			innerOrigins[j] = -1
		}
		if i < len(origins) && origins[i] >= 0 && origins[i] < len(hits) && len(hits[origins[i]].Elements) == len(sequence) {
			copy(innerOrigins, hits[origins[i]].Elements)
		}
		inner, innerSpans, innerOriginsOut := l.expandDead(sequence, l.splitSpan(sequence, spans[i]), innerOrigins, hits, seen, depth+1)
		expanded = append(expanded, inner...)
		expandedSpans = append(expandedSpans, innerSpans...)
		expandedOrigins = append(expandedOrigins, innerOriginsOut...)
	}
	return expanded, expandedSpans, expandedOrigins
}

// New indexes the rows. Every row is a match candidate; alive only decides
// whether a matched block is shown as a summary or expanded.
func New(blocks []Block) *Ledger {
	ledger := &Ledger{
		byLastID:    make(map[Hash][]Block, len(blocks)),
		byLooseLast: make(map[Hash][]Block, len(blocks)),
		byID:        make(map[Hash]Block, len(blocks)),
	}
	for _, block := range blocks {
		ledger.byID[block.ID()] = block
		// Matching ignores alive: a dead block is still a candidate, so a parent
		// that references it keeps matching. Dead blocks are expanded afterwards.
		ledger.byLastID[block.LastID] = append(ledger.byLastID[block.LastID], block)
		looseLast := block.LooseLast
		if looseLast == (Hash{}) {
			looseLast = block.LastID
		}
		ledger.byLooseLast[looseLast] = append(ledger.byLooseLast[looseLast], block)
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
func NewBlock(units []Hash, last Hash, loose []Hash, looseLast Hash, summary string, summaryTokens int) Block {
	return Block{
		Units:         units,
		LastID:        last,
		Loose:         loose,
		LooseLast:     looseLast,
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

// Hit is one match event: a block the matcher folded, in discovery order. It
// includes blocks later nested inside a parent and dead blocks that Render
// expands, because their numbers are already allocated at the match event.
type Hit struct {
	Block Block
	// Elements holds the origin hit index for each element of Block.Sequence()
	// when the match was folded, so Render can expand a dead block without
	// losing the numbers of the child matches it absorbed.
	Elements []int
}

// Result is the rendered hash view plus the blocks it references, in order.
type Result struct {
	Output []Hash
	// Loose is parallel to Output: the loose identity of each element, zero for
	// a block token (a block is matched through its units when expanded).
	Loose []Hash
	// Spans is parallel to Output: how many source units each element covers.
	// A raw unit covers one; a block covers the units the matcher consumed to
	// fold it. The view walks input positions by these numbers, so the walk can
	// never drift from what the matcher actually matched.
	Spans []int
	// Origins is parallel to Output: -1 for a raw unit, otherwise the index in
	// Hits of the match event that produced this block element.
	Origins []int
	Hits    []Hit
	// Rescued counts the units that matched only in loose space: a block that
	// would have died on a re-rendering and did not.
	Rescued int
}

// matcher is one render's walk: the ledger it reads and how many units it had to
// compare in loose space.
type matcher struct {
	ledger  *Ledger
	rescued int
}

// spanResult reports what one backwards step consumed: candidate units, output
// elements, and how many of those comparisons only held on the loose identity.
type spanResult struct {
	used  int
	elems int
	loose int
	ok    bool
}

// Match walks the input left to right and folds a row as soon as its whole
// sequence is available. The tail of a row is either the unit just appended or a
// block id produced by an earlier fold, so a parent may end on a child summary
// and the cascade folds every ancestor in the same pass. A failure leaves the
// element as-is.
//
// A unit matches another by its exact identity or, when that fails, by its loose
// identity: the same turn rendered by another wire protocol differs only in
// tool-call markup and blank lines, and switching must not invalidate a block
// both renderings produced. Loose matches are counted, never silent.
func (l *Ledger) Match(input []Hash, loose []Hash) Result {
	if len(loose) != len(input) {
		loose = nil
	}
	run := &matcher{ledger: l}
	result := Result{
		Output:  make([]Hash, 0, len(input)),
		Loose:   make([]Hash, 0, len(input)),
		Spans:   make([]int, 0, len(input)),
		Origins: make([]int, 0, len(input)),
	}
	for i, hash := range input {
		var looseHash Hash
		if loose != nil {
			looseHash = loose[i]
		}
		result.Output = append(result.Output, hash)
		result.Loose = append(result.Loose, looseHash)
		result.Spans = append(result.Spans, 1)
		result.Origins = append(result.Origins, -1)
		run.foldTail(&result, 0)
	}
	result.Rescued = run.rescued
	return result
}

// maxFoldDepth bounds the nesting cascade; every fold consumes at least one
// element, so only a cyclic table could ever reach it.
const maxFoldDepth = 64

// foldTail replaces the matched suffix of the view with a block id. The exact
// ending is tried first; only when no row ends there are the loose endings
// consulted, so an exact hit always wins. The fold repeats because a block id is
// itself a legal tail for a parent.
func (m *matcher) foldTail(result *Result, depth int) {
	if depth > maxFoldDepth || len(result.Output) == 0 {
		return
	}
	tail := result.Output[len(result.Output)-1]
	for _, candidate := range m.ledger.byLastID[tail] {
		if m.fold(result, candidate, depth) {
			return
		}
	}
	looseTail := result.Loose[len(result.Loose)-1]
	if looseTail == (Hash{}) {
		return
	}
	for _, candidate := range m.ledger.byLooseLast[looseTail] {
		if m.fold(result, candidate, depth) {
			return
		}
	}
}

// fold commits one candidate row. Its whole sequence must be consumed, so a row
// that only half matched is refused.
func (m *matcher) fold(result *Result, candidate Block, depth int) bool {
	sequence := candidate.Sequence()
	span := m.matchSpan(sequence, candidate.LooseSequence(), len(sequence)-1, result.Output, result.Loose, len(result.Output)-1, map[Hash]bool{}, 0)
	if !span.ok || span.used != len(sequence) {
		return false
	}
	covered := 0
	for _, size := range result.Spans[len(result.Spans)-span.elems:] {
		covered += size
	}
	consumedOrigins := append([]int(nil), result.Origins[len(result.Origins)-span.elems:]...)
	elements := make([]int, len(sequence))
	for i := range elements {
		elements[i] = -1
	}
	if len(consumedOrigins) == len(sequence) {
		copy(elements, consumedOrigins)
	}
	hitIndex := len(result.Hits)
	result.Hits = append(result.Hits, Hit{Block: candidate, Elements: elements})
	result.Output = append(result.Output[:len(result.Output)-span.elems], candidate.ID())
	result.Loose = append(result.Loose[:len(result.Loose)-span.elems], Hash{})
	result.Spans = append(result.Spans[:len(result.Spans)-span.elems], covered)
	result.Origins = append(result.Origins[:len(result.Origins)-span.elems], hitIndex)
	m.rescued += span.loose
	m.foldTail(result, depth+1)
	return true
}

// matchSpan matches units[u] and earlier against elements[0..pos], walking
// backwards. It reports how many candidate units and how many elements were
// consumed.
//
// A position that disagrees is recoverable in two ways: the two units may be one
// turn in two renderings (loose identity), or the element may be a nested block,
// which is expanded and whose whole sequence must then be consumed by the
// candidate. Expanding an element is counted as ONE consumed element, never as
// the number of units inside it.
func (m *matcher) matchSpan(units, looseUnits []Hash, u int, elements, looseElements []Hash, pos int, expanded map[Hash]bool, depth int) spanResult {
	if u < 0 || pos < 0 {
		// The caller decides whether stopping here is enough: the top level
		// requires every unit, a nested block requires its whole sequence.
		return spanResult{ok: true}
	}
	if depth > 64 {
		return spanResult{}
	}
	if elements[pos] == units[u] {
		inner := m.matchSpan(units, looseUnits, u-1, elements, looseElements, pos-1, expanded, depth)
		if inner.ok {
			return spanResult{used: inner.used + 1, elems: inner.elems + 1, loose: inner.loose, ok: true}
		}
		return spanResult{}
	}
	if looseUnits != nil && u < len(looseUnits) && looseUnits[u] != (Hash{}) && pos < len(looseElements) && looseElements[pos] == looseUnits[u] {
		inner := m.matchSpan(units, looseUnits, u-1, elements, looseElements, pos-1, expanded, depth)
		if inner.ok {
			return spanResult{used: inner.used + 1, elems: inner.elems + 1, loose: inner.loose + 1, ok: true}
		}
		return spanResult{}
	}
	block, ok := m.ledger.byID[elements[pos]]
	if !ok || expanded[elements[pos]] {
		return spanResult{}
	}
	expanded[elements[pos]] = true
	defer delete(expanded, elements[pos])
	sequence := block.Sequence()
	inner := m.matchSpan(units, looseUnits, u, sequence, block.LooseSequence(), len(sequence)-1, expanded, depth+1)
	if !inner.ok || inner.elems != len(sequence) {
		return spanResult{}
	}
	outer := m.matchSpan(units, looseUnits, u-inner.used, elements, looseElements, pos-1, expanded, depth)
	if !outer.ok {
		return spanResult{}
	}
	return spanResult{used: inner.used + outer.used, elems: 1 + outer.elems, loose: inner.loose + outer.loose, ok: true}
}
