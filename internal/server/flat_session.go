package server

import (
	"context"
	"crypto/sha256"
	"fmt"
	"strings"
	"sync"
	"time"

	"billioncontext/internal/core"
	"billioncontext/internal/flatledger"
	"billioncontext/internal/unit"
)

// flatSession is one downstream request's view over the unit ledger. It owns the
// per-request block numbering: a match event keeps its bNN for the whole request
// (a repeated block occurrence is a separate event), and compress/delete re-match without forgetting
// numbers already handed out. Decompress only appends a section for the next
// upstream round; the ledger is not touched.
type flatSession struct {
	mu             sync.Mutex
	source         []core.CoreMessage
	sig            [32]byte
	store          *flatStore
	table          unit.Table
	unitTokens     []int
	sourceTokens   int
	numbering      *flatNumbering
	view           flatView
	appendix       []core.CoreMessage
	appendixTokens int
	// decompressed records the blocks the model already expanded by hand: their
	// content is already at the end of the view, so the last-user message must
	// not be appended a second time.
	decompressed map[int]bool
}

// flatSourceSignature identifies the input a session was built for. A request
// keeps one session (and therefore one set of m/b numbers) across the whole
// downstream request; the next request has a new source and gets a fresh one.
func flatSourceSignature(table unit.Table) [32]byte {
	digest := sha256.New()
	for _, id := range table.IDs {
		digest.Write([]byte(id))
		digest.Write([]byte{0})
	}
	var out [32]byte
	copy(out[:], digest.Sum(nil))
	return out
}

func newFlatSession(source []core.CoreMessage, store *flatStore, billing string, imageCap int) (*flatSession, error) {
	return newFlatSessionProfiled(source, store, billing, imageCap, nil)
}

func newFlatSessionProfiled(source []core.CoreMessage, store *flatStore, billing string, imageCap int, profile *prepareStages) (*flatSession, error) {
	table, buildTiming, err := unit.BuildTableTimed(source)
	if err != nil {
		return nil, err
	}
	if profile != nil {
		profile.split = buildTiming.Split
		profile.hash = buildTiming.Hash
		profile.canonicalize = buildTiming.Canonicalize
		profile.canonicalText = buildTiming.CanonicalText
		profile.normText = buildTiming.NormText
		profile.stripMarkup = buildTiming.StripMarkup
		profile.canonImage = buildTiming.CanonImage
		profile.stripSpace = buildTiming.StripSpace
		profile.segmentHash = buildTiming.SegmentHash
		profile.outerHash = buildTiming.OuterHash
	}
	unitTokens := unitTokensForSource(source, table, billing, imageCap)
	sourceTokens := 0
	for _, count := range unitTokens {
		sourceTokens += count
	}
	session := &flatSession{
		source:       source,
		sig:          flatSourceSignature(table),
		store:        store,
		table:        table,
		unitTokens:   unitTokens,
		sourceTokens: sourceTokens,
		numbering:    newFlatNumbering(),
		decompressed: make(map[int]bool),
	}
	if err := session.renderLockedProfiled(profile); err != nil {
		return nil, err
	}
	return session, nil
}

func (s *flatSession) signature() [32]byte {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.sig
}

// flatBlockCoversUnit reports whether a visible block owns one source unit.
func flatBlockCoversUnit(entry flatViewBlock, unit int) bool {
	for _, covered := range entry.Units {
		if covered == unit {
			return true
		}
	}
	return false
}

// coversLastUser reports that the element span [first, last] would commit the
// newest real user message into a block. That message is the current turn's
// input: the proxy never compresses it, in the model-driven path and in the
// emergency fold alike.
func (v flatView) coversLastUser(first, last int) bool {
	if v.LastUserUnit < 0 || v.LastUserUnit >= v.Units.Len() {
		return false
	}
	for _, at := range v.Units.Messages(v.LastUserUnit) {
		if at < 0 || at >= len(v.SourceElementAt) {
			continue
		}
		element := v.SourceElementAt[at]
		if element >= 0 && first <= element && element <= last {
			return true
		}
	}
	return false
}

func (s *flatSession) renderLocked() error {
	return s.renderLockedProfiled(nil)
}

func (s *flatSession) renderLockedProfiled(profile *prepareStages) error {
	if s.store == nil {
		return fmt.Errorf("flat session: no ledger store")
	}
	var matchStart time.Time
	if profile != nil {
		matchStart = time.Now()
	}
	ledger := flatledger.New(s.store.snapshot())
	view, err := buildFlatViewCleanTableProfiled(s.source, ledger, s.numbering, s.table, s.unitTokens, profile, matchStart)
	if err != nil {
		return err
	}
	var renderStart time.Time
	if profile != nil {
		renderStart = time.Now()
	}
	for _, message := range s.appendix {
		message.ACPPrefix = ""
		view.Messages = append(view.Messages, message)
		view.UnitOf = append(view.UnitOf, -1)
		view.ElementAt = append(view.ElementAt, -1)
	}
	if len(s.appendix) > 0 {
		view.ExtraTokens += s.appendixTokens
	}
	// A visible block that covers the last real user message would hide the
	// current turn. Append that one message after the decompress sections so it
	// stays visible; the copy is unnumbered (UnitOf and ElementAt are -1), so it
	// can neither be folded nor decompressed again. A block the model expanded
	// by hand already replays the message, so it is skipped.
	if view.LastUserUnit >= 0 {
		for _, entry := range view.Blocks {
			if !flatBlockCoversUnit(entry, view.LastUserUnit) || s.decompressed[entry.Number] {
				continue
			}
			for _, at := range view.Units.Messages(view.LastUserUnit) {
				message := view.Clean[at]
				message.ACPPrefix = ""
				view.Messages = append(view.Messages, message)
				view.UnitOf = append(view.UnitOf, -1)
				view.ElementAt = append(view.ElementAt, -1)
			}
			if view.LastUserUnit >= 0 && view.LastUserUnit < len(view.UnitTokens) {
				view.ExtraTokens += view.UnitTokens[view.LastUserUnit]
			}
			break
		}
	}
	if profile != nil {
		profile.render += time.Since(renderStart)
	}
	s.view = view
	return nil
}

// Refresh re-matches the view against the current ledger while keeping the
// request's numbering and appendix. A background job can commit new blocks
// between two rounds of the same request; the refresh picks them up.
func (s *flatSession) Refresh() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.renderLocked()
}

// Detached is an independent copy for a background job: same source and ledger,
// fresh numbering, no appendix. The job's probes must not renumber or expand the
// live request's view.
func (s *flatSession) Detached() *flatSession {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	source := append([]core.CoreMessage{}, s.source...)
	sig := s.sig
	store := s.store
	table := s.table
	unitTokens := s.unitTokens
	sourceTokens := s.sourceTokens
	s.mu.Unlock()
	clone := &flatSession{source: source, sig: sig, store: store, table: table, unitTokens: unitTokens, sourceTokens: sourceTokens, numbering: newFlatNumbering(), decompressed: make(map[int]bool)}
	if err := clone.renderLocked(); err != nil {
		return nil
	}
	return clone
}

// View is the rendered view of the last match pass. Slices are replaced, never
// mutated, so the returned value stays a consistent snapshot.
func (s *flatSession) View() flatView {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.view
}

// Compress folds one visible range addressed by refs and re-renders. Either end
// may be a unit (mNNNNN) or a summary block (bNN), so a fold can swallow a block.
// The new block keeps the next free bNN; a block swallowed by a live parent is
// reported with number -1.
func (s *flatSession) Compress(ctx context.Context, startRef, endRef, summaryText string) (int, flatledger.Block, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	first, ok := flatRefElement(s.view, startRef)
	if !ok {
		return 0, flatledger.Block{}, fmt.Errorf("range %s: not a visible mNNNNN unit or bN block", startRef)
	}
	last := first
	if strings.TrimSpace(endRef) != "" {
		parsed, ok := flatRefElement(s.view, endRef)
		if !ok {
			return 0, flatledger.Block{}, fmt.Errorf("range end %s: not a visible mNNNNN unit or bN block", endRef)
		}
		last = parsed
	}
	if last < first {
		return 0, flatledger.Block{}, fmt.Errorf("range %s\u2013%s ends before it starts", startRef, endRef)
	}
	if s.view.coversLastUser(first, last) {
		return 0, flatledger.Block{}, fmt.Errorf("range %s\u2013%s includes the newest user message; the proxy never compresses it", startRef, endRef)
	}
	block, err := flatCompressBlock(s.view, first, last, summaryText)
	if err != nil {
		return 0, flatledger.Block{}, fmt.Errorf("range %s\u2013%s: %w", startRef, endRef, err)
	}
	if err := s.store.add(ctx, block); err != nil {
		return 0, block, err
	}
	if err := s.renderLocked(); err != nil {
		return 0, block, err
	}
	for _, entry := range s.view.Blocks {
		if entry.Block.ID() == block.ID() {
			return entry.Number, block, nil
		}
	}
	// -1 means the new block is nested inside a visible parent: b0 is a valid
	// number, so it cannot double as the "no number" sentinel.
	return -1, block, nil
}

// flatRange is one compress range ready to be committed against a snapshot. Both
// endpoints are refs: mNNNNN for a unit, bNN for a summary block.
type flatRange struct {
	StartRef string
	EndRef   string
	Summary  string
}

// flatOp is one mutation a tool call asked for, already parsed but not yet
// resolved against a view.
type flatOp struct {
	Kind     string // "compress", "delete" or "decompress"
	StartRef string // compress: first endpoint (mNNNNN unit or bNN summary)
	EndRef   string // compress: last endpoint; empty means the start element
	Summary  string // compress: summary text
	Number   int    // delete/decompress: bN
	Label    string // human label for receipts and logs
}

// flatOpResult reports one resolved op. Committed is false when Err explains why
// (the model sees these as a short tail note, not as a tool result).
type flatOpResult struct {
	Op          flatOp
	Committed   bool
	Err         error
	BlockNumber int             // compress: bNN after re-render, -1 when nested
	BlockID     flatledger.Hash // compress: the committed row id
	Tokens      int             // compress: tokens the range cost before folding
	Saved       int             // compress: tokens the summary replaces
}

// CompressRanges commits several ranges against ONE view snapshot and renders
// once. It exists for parallel probing: each probe's refs refer to the view it
// was built from, so re-rendering between ranges would renumber the rest and
// make every later ref wrong.
func (s *flatSession) CompressRanges(ctx context.Context, ranges []flatRange) (int, []error) {
	ops := make([]flatOp, 0, len(ranges))
	for _, r := range ranges {
		ops = append(ops, flatOp{Kind: "compress", StartRef: r.StartRef, EndRef: r.EndRef, Summary: r.Summary})
	}
	results := s.ApplyOps(ctx, ops)
	committed := 0
	var errs []error
	for _, result := range results {
		if result.Committed {
			committed++
		} else if result.Err != nil {
			errs = append(errs, result.Err)
		}
	}
	return committed, errs
}

// ApplyOps commits a round's tool calls against ONE snapshot of the view. Every
// m ref and bN is resolved against the same render the model saw, so a compress
// cannot renumber the ranges that follow it; the session re-renders once at the
// end. Compress runs first (a range may cover a block deleted in the same
// round, which then sits inside the new block as a nested id), then deletes,
// then decompress sections are taken from the same snapshot.
func (s *flatSession) ApplyOps(ctx context.Context, ops []flatOp) []flatOpResult {
	s.mu.Lock()
	defer s.mu.Unlock()
	view := s.view
	results := make([]flatOpResult, len(ops))
	type span struct{ first, last int }
	occupied := make([]span, 0, len(ops))
	committedIDs := make([]flatledger.Hash, len(ops))
	committed := 0
	for i, op := range ops {
		results[i].Op = op
		if op.Kind != "compress" {
			continue
		}
		startRef := strings.TrimSpace(op.StartRef)
		endRef := strings.TrimSpace(op.EndRef)
		if endRef == "" {
			endRef = startRef
		}
		firstElement, ok := flatRefElement(view, startRef)
		if !ok {
			results[i].Err = fmt.Errorf("range %s: not a visible mNNNNN unit or bN block", startRef)
			continue
		}
		lastElement, ok := flatRefElement(view, endRef)
		if !ok {
			results[i].Err = fmt.Errorf("range end %s: not a visible mNNNNN unit or bN block", endRef)
			continue
		}
		if lastElement < firstElement {
			results[i].Err = fmt.Errorf("range %s\u2013%s ends before it starts", startRef, endRef)
			continue
		}
		if view.coversLastUser(firstElement, lastElement) {
			results[i].Err = fmt.Errorf("range %s\u2013%s includes the newest user message; the proxy never compresses it", startRef, endRef)
			continue
		}
		block, err := flatCompressBlock(view, firstElement, lastElement, op.Summary)
		if err != nil {
			results[i].Err = fmt.Errorf("range %s\u2013%s: %w", startRef, endRef, err)
			continue
		}
		overlap := false
		for _, used := range occupied {
			if firstElement <= used.last && used.first <= lastElement {
				overlap = true
				break
			}
		}
		if overlap {
			results[i].Err = fmt.Errorf("range %s\u2013%s overlaps another range in this batch", startRef, endRef)
			continue
		}
		results[i].Tokens = flatRangeTokens(view, firstElement, lastElement)
		results[i].Saved = results[i].Tokens - block.SummaryTokens
		if results[i].Saved < 0 {
			results[i].Saved = 0
		}
		if err := s.store.add(ctx, block); err != nil {
			results[i].Err = err
			continue
		}
		occupied = append(occupied, span{first: firstElement, last: lastElement})
		committedIDs[i] = block.ID()
		results[i].BlockID = committedIDs[i]
		results[i].Committed = true
		committed++
	}
	killed := make(map[flatledger.Hash]bool, len(ops))
	for i, op := range ops {
		if op.Kind != "delete" {
			continue
		}
		block, ok := flatVisibleBlock(view, op.Number)
		if !ok {
			results[i].Err = fmt.Errorf("b%d is not a visible block in this round", op.Number)
			continue
		}
		if killed[block.ID()] {
			results[i].Committed = true
			continue
		}
		if err := s.store.setAlive(ctx, block.ID(), false); err != nil {
			results[i].Err = fmt.Errorf("delete b%d: %w", op.Number, err)
			continue
		}
		killed[block.ID()] = true
		results[i].Committed = true
		committed++
	}
	for i, op := range ops {
		if op.Kind != "decompress" {
			continue
		}
		section, tokens, err := flatDecompressSection(view, op.Number)
		if err != nil {
			results[i].Err = err
			continue
		}
		s.decompressed[op.Number] = true
		s.appendix = append(s.appendix, section...)
		s.appendixTokens += tokens
		results[i].Committed = true
		committed++
	}
	if committed > 0 {
		if err := s.renderLocked(); err != nil {
			for i := range results {
				if results[i].Committed {
					results[i].Err = err
					results[i].Committed = false
				}
			}
			return results
		}
	}
	for i := range results {
		if !results[i].Committed || results[i].Op.Kind != "compress" {
			continue
		}
		results[i].BlockNumber = -1
		for _, entry := range s.view.Blocks {
			if entry.Block.ID() == committedIDs[i] {
				results[i].BlockNumber = entry.Number
				break
			}
		}
	}
	return results
}

// Decompress appends the block's expanded content to the end of this request's
// view. It affects the next upstream round only; the ledger keeps the block.
func (s *flatSession) Decompress(number int) (string, int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	section, tokens, err := flatDecompressSection(s.view, number)
	if err != nil {
		return "", 0, err
	}
	s.decompressed[number] = true
	s.appendix = append(s.appendix, section...)
	s.appendixTokens += tokens
	if err := s.renderLocked(); err != nil {
		return "", 0, err
	}
	messages := len(section) - 1
	return fmt.Sprintf("Decompressed b%d (%d messages). Its content is appended to the end of this request; the ledger is unchanged.", number, messages), messages, nil
}

// Delete marks a visible block dead and re-matches. Matching ignores alive, so
// a dead block still lets a stored parent match through its id; the render pass
// expands it, which is why its units reappear inline. Stored parents are never
// rewritten: a parent that keeps matching keeps folding, and one that does not
// simply stays unrendered. The block keeps its bNN for the rest of the request.
func (s *flatSession) Delete(ctx context.Context, number int) (int, flatledger.Block, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	block, ok := flatVisibleBlock(s.view, number)
	if !ok {
		return 0, flatledger.Block{}, fmt.Errorf("b%d is not a visible block in this round", number)
	}
	if err := s.store.setAlive(ctx, block.ID(), false); err != nil {
		return 0, block, fmt.Errorf("mark block dead: %w", err)
	}
	if err := s.renderLocked(); err != nil {
		return 0, block, err
	}
	return len(block.Sequence()), block, nil
}

// summaryCount reports the visible blocks and the appendix length for status.
func (s *flatSession) summaryCount() (blocks int, appendix int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.view.Blocks), len(s.appendix)
}
