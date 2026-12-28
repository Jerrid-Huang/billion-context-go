// Package session ties one parsed protocol request to the new unit ledger,
// rematch manager, view and protocol renderer.
package session

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"

	"billioncontext/internal/pipeline"
	"billioncontext/internal/pipeline/ledger"
	"billioncontext/internal/pipeline/protocol"
	"billioncontext/internal/pipeline/rematch"
	"billioncontext/internal/pipeline/store"
	"billioncontext/internal/pipeline/view"
)

// Session is one downstream request's pipeline state. Server serializes calls
// per session; the embedded sync.Mutex keeps direct library use safe.
type Session struct {
	mu sync.Mutex

	Protocol       protocol.Request
	Store          *store.Store
	Manager        *rematch.Manager
	Request        *rematch.Request
	Numbering      *view.Numbering
	View           view.View
	Appendix       []protocol.RenderMessage
	SystemText     string
	decompressed   map[ledger.Hash]bool
	batch          int
	pendingUnits   [][32]byte
	pendingBlocks  [][32]byte
	pendingDeletes [][32]byte
}

// ErrRematchRequired is returned before a ledger/DB query when another request
// marked this session for rematch. Callers must re-match and re-render instead
// of using the stale view.
var ErrRematchRequired = errors.New("session: rematch required before ledger query")

func New(proto protocol.Request, st *store.Store, mgr *rematch.Manager, systemText string) *Session {
	var req *rematch.Request
	if mgr != nil {
		req = &rematch.Request{}
	}
	return &Session{
		Protocol:     proto,
		Store:        st,
		Manager:      mgr,
		Request:      req,
		Numbering:    view.NewNumbering(),
		SystemText:   systemText,
		decompressed: make(map[ledger.Hash]bool),
	}
}

// CloneForEmergency copies the current local view and numbering for a
// background emergency-compression job. The clone carries no rematch request,
// because emergency compression must operate only on its local results.
func (s *Session) CloneForEmergency() *Session {
	if s == nil {
		return nil
	}
	out := &Session{
		Protocol:   s.Protocol,
		Store:      s.Store,
		Numbering:  s.Numbering.Clone(),
		View:       s.View,
		SystemText: s.SystemText,
	}
	out.decompressed = make(map[ledger.Hash]bool)
	return out
}

func sortedBlocks(blocks []ledger.Block) []ledger.Block {
	out := append([]ledger.Block(nil), blocks...)
	sort.Slice(out, func(i, j int) bool {
		a, b := out[i].ID(), out[j].ID()
		for k := 0; k < len(a); k++ {
			if a[k] != b[k] {
				return a[k] < b[k]
			}
		}
		return false
	})
	return out
}

// Match runs one full StartMatch -> map unit hashes -> ledger match -> view
// build -> register matched block ids cycle.
func (s *Session) Match() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.matchLocked()
}

func (s *Session) matchLocked() error {
	if s.Protocol == nil {
		return fmt.Errorf("session: no protocol request")
	}
	hunits := s.Protocol.Hunits()
	if s.Manager != nil && s.Request != nil {
		s.Manager.StartMatch(s.Request)
		hashes := make([][32]byte, len(hunits))
		for i := range hunits {
			hashes[i] = hunits[i].Hash
		}
		s.Manager.MapUnitHashes(s.Request, hashes)
	}
	var led *ledger.Ledger
	if s.Store != nil {
		var err error
		led, err = ledger.New(sortedBlocks(s.Store.Snapshot()))
		if err != nil {
			s.cleanupLocked()
			return err
		}
	} else {
		var err error
		led, err = ledger.New(nil)
		if err != nil {
			s.cleanupLocked()
			return err
		}
	}
	var v view.View
	var err error
	if s.Manager != nil && s.Request != nil {
		v, err = view.Build(hunits, s.Protocol.Tail(), led, s.Numbering, view.WithOnMatch(func(block ledger.Block, nested []ledger.Hash) {
			s.Manager.RegisterMatch(s.Request, block.ID(), nested)
		}))
	} else {
		v, err = view.Build(hunits, s.Protocol.Tail(), led, s.Numbering)
	}
	if err != nil {
		s.cleanupLocked()
		return err
	}
	s.View = v
	return nil
}

func (s *Session) cleanupLocked() {
	if s.Manager != nil && s.Request != nil {
		s.Manager.Cleanup(s.Request)
	}
}

// Rematch reports whether another request changed a directly covered block or
// unit hash, or whether this request's own compress/delete did so.
func (s *Session) Rematch() bool {
	if s.Request == nil {
		return false
	}
	return s.Request.Rematch()
}

// BeginBatch defers rematch notifications until EndBatch so multiple compress
// calls in one tool round all see the same view snapshot.
func (s *Session) BeginBatch() {
	s.mu.Lock()
	s.batch++
	s.mu.Unlock()
}

func (s *Session) EndBatch() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.batch > 0 {
		s.batch--
	}
	if s.batch > 0 || s.Manager == nil {
		if s.batch == 0 {
			s.pendingUnits = nil
			s.pendingBlocks = nil
			s.pendingDeletes = nil
		}
		return
	}
	units, blocks, deletes := s.pendingUnits, s.pendingBlocks, s.pendingDeletes
	s.pendingUnits, s.pendingBlocks, s.pendingDeletes = nil, nil, nil
	if len(units) > 0 || len(blocks) > 0 {
		s.Manager.Compress(units, blocks)
	}
	for _, id := range deletes {
		s.Manager.Delete(id)
	}
}

func (s *Session) guardRematchLocked() error {
	if s.Request != nil && s.Request.Rematch() {
		return ErrRematchRequired
	}
	return nil
}

// Render renders the current view plus request appendix through the protocol
// lane.
func (s *Session) Render() ([]byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.Protocol == nil {
		return nil, fmt.Errorf("session: no protocol request")
	}
	return s.Protocol.Render(s.View.RenderMessages(), s.Appendix, s.SystemText)
}

func (s *Session) coversLastUser(first, last int) bool {
	u := s.View.LastUserUnit
	if u < 0 {
		return false
	}
	if u < len(s.View.UnitElementAt) {
		e := s.View.UnitElementAt[u]
		if e >= 0 {
			return first <= e && e <= last
		}
	}
	for _, b := range s.View.Blocks {
		if b.Element < first || b.Element > last {
			continue
		}
		for _, covered := range b.Units {
			if covered == u {
				return true
			}
		}
	}
	return false
}

// Compress resolves two visible refs (mN/bN), builds the replacement block,
// persists it, and notifies rematch for directly covered hashes.
func (s *Session) Compress(ctx context.Context, startRef, endRef, summaryText string) (ledger.Block, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.guardRematchLocked(); err != nil {
		return ledger.Block{}, err
	}
	first, ok := s.View.ElementOfRef(startRef)
	if !ok {
		return ledger.Block{}, fmt.Errorf("range %s: not a visible mNNNNN unit or bN block", startRef)
	}
	last := first
	if endRef != "" {
		parsed, ok := s.View.ElementOfRef(endRef)
		if !ok {
			return ledger.Block{}, fmt.Errorf("range end %s: not a visible mNNNNN unit or bN block", endRef)
		}
		last = parsed
	}
	if last < first {
		return ledger.Block{}, fmt.Errorf("range %s\u2013%s: the range ends before it starts", startRef, endRef)
	}
	if s.coversLastUser(first, last) {
		return ledger.Block{}, fmt.Errorf("range %s\u2013%s includes the newest user message; the proxy never compresses it", startRef, endRef)
	}
	seq := make([][32]byte, 0, last-first+1)
	for i := first; i <= last && i < len(s.View.Elements); i++ {
		seq = append(seq, s.View.Elements[i].Hash)
	}
	if len(seq) == 0 {
		return ledger.Block{}, fmt.Errorf("range %s\u2013%s covers no element", startRef, endRef)
	}
	block := ledger.NewBlock(seq[:len(seq)-1], seq[len(seq)-1], summaryText)
	if s.Store != nil {
		for _, existing := range s.Store.Snapshot() {
			if existing.LastID == block.LastID {
				return ledger.Block{}, fmt.Errorf("compress: duplicate last id %x already owned by another block", block.LastID)
			}
		}
		if err := s.Store.Add(ctx, block); err != nil {
			return ledger.Block{}, err
		}
	}
	if s.Manager != nil {
		units, blocks := s.View.DirectBlockAndUnitHashes(first, last)
		if s.batch > 0 {
			s.pendingUnits = append(s.pendingUnits, units...)
			s.pendingBlocks = append(s.pendingBlocks, blocks...)
		} else {
			s.Manager.Compress(units, blocks)
		}
	}
	return block, nil
}

// EmergencyRange is one position range for emergency compression. Both refs
// are resolved against the current view before any range is committed, so all
// ranges in one batch share one snapshot.
type EmergencyRange struct {
	StartRef string
	EndRef   string
	Summary  string
}

// CompressEmergencyRanges persists one batch of position-only compressions,
// then re-matches the ledger so the local view is rebuilt from the ledger
// instead of being mutated in place. The refs are resolved from the pre-batch
// view. A block whose exact sequence is already present is treated as applied
// rather than as a tail collision.
func (s *Session) CompressEmergencyRanges(ctx context.Context, specs []EmergencyRange) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.Protocol == nil {
		return 0, fmt.Errorf("session: no protocol request")
	}
	if len(specs) == 0 {
		return 0, nil
	}
	type accepted struct {
		first, last int
		summary     string
	}
	plans := make([]accepted, 0, len(specs))
	var firstErr error
	acceptErr := func(err error) {
		if firstErr == nil {
			firstErr = err
		}
	}
	for _, spec := range specs {
		startRef := strings.TrimSpace(spec.StartRef)
		endRef := strings.TrimSpace(spec.EndRef)
		if startRef == "" {
			acceptErr(fmt.Errorf("emergency compress: empty start ref"))
			continue
		}
		first, ok := s.View.ElementOfRef(startRef)
		if !ok {
			acceptErr(fmt.Errorf("range %s: not a visible mNNNNN unit or bN block", startRef))
			continue
		}
		last := first
		if endRef != "" {
			parsed, ok := s.View.ElementOfRef(endRef)
			if !ok {
				acceptErr(fmt.Errorf("range end %s: not a visible mNNNNN unit or bN block", endRef))
				continue
			}
			last = parsed
		}
		if last < first {
			acceptErr(fmt.Errorf("range %s\u2013%s: the range ends before it starts", startRef, endRef))
			continue
		}
		if s.coversLastUser(first, last) {
			acceptErr(fmt.Errorf("range %s\u2013%s includes the newest user message; the proxy never compresses it", startRef, endRef))
			continue
		}
		overlap := false
		for _, prev := range plans {
			if !(last < prev.first || first > prev.last) {
				overlap = true
				break
			}
		}
		if overlap {
			acceptErr(fmt.Errorf("compress range %s\u2013%s overlaps another range in this batch", startRef, endRef))
			continue
		}
		plans = append(plans, accepted{first: first, last: last, summary: spec.Summary})
	}
	committed := 0
	for _, plan := range plans {
		if err := ctx.Err(); err != nil {
			acceptErr(err)
			break
		}
		seq := make([][32]byte, 0, plan.last-plan.first+1)
		for i := plan.first; i <= plan.last && i < len(s.View.Elements); i++ {
			seq = append(seq, s.View.Elements[i].Hash)
		}
		if len(seq) == 0 {
			acceptErr(fmt.Errorf("range %d\u2013%d covers no element", plan.first, plan.last))
			continue
		}
		block := ledger.NewBlock(seq[:len(seq)-1], seq[len(seq)-1], plan.summary)
		if s.Store == nil {
			acceptErr(fmt.Errorf("emergency compress: no ledger store"))
			continue
		}
		if existing, ok := s.blockByTailLocked(block.LastID); ok {
			if sameBlockSequence(existing, block) {
				committed++
			}
			// A ledger tail may have only one owner. If the existing owner has a
			// different sequence, skip this range instead of attempting a
			// duplicate tail; the following rematch exposes the real view.
			continue
		}
		if err := s.Store.Add(ctx, block); err != nil {
			if errors.Is(err, store.ErrDuplicatePipelineTail) {
				if existing, ok := s.blockByTailLocked(block.LastID); ok && sameBlockSequence(existing, block) {
					committed++
				}
				continue
			}
			acceptErr(err)
			continue
		}
		committed++
	}
	if s.Store != nil {
		if err := s.matchLocked(); err != nil {
			if firstErr == nil {
				firstErr = fmt.Errorf("emergency compress: rematch: %w", err)
			}
		}
	}
	return committed, firstErr
}

func sameBlockSequence(a, b ledger.Block) bool {
	if a.LastID != b.LastID || len(a.Units) != len(b.Units) {
		return false
	}
	for i := range a.Units {
		if a.Units[i] != b.Units[i] {
			return false
		}
	}
	return true
}

func (s *Session) blockByTailLocked(last ledger.Hash) (ledger.Block, bool) {
	if s == nil || s.Store == nil {
		return ledger.Block{}, false
	}
	for _, existing := range s.Store.Snapshot() {
		if existing.LastID == last {
			return existing, true
		}
	}
	return ledger.Block{}, false
}

// Delete physically deletes one visible bN block and notifies rematch.
func (s *Session) Delete(ctx context.Context, number int) (ledger.Block, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.guardRematchLocked(); err != nil {
		return ledger.Block{}, err
	}
	var target *view.BlockView
	for i := range s.View.Blocks {
		if s.View.Blocks[i].Number == number {
			target = &s.View.Blocks[i]
			break
		}
	}
	if target == nil {
		return ledger.Block{}, fmt.Errorf("b%d is not a visible block in this round", number)
	}
	id := target.Block.ID()
	if !s.decompressed[id] {
		return ledger.Block{}, fmt.Errorf("b%d has not been decompressed in this request appendix", number)
	}
	deleted := target.Block
	if s.Store != nil {
		var found bool
		var err error
		deleted, found, err = s.Store.Delete(ctx, id)
		if err != nil {
			return ledger.Block{}, err
		}
		if !found {
			return ledger.Block{}, fmt.Errorf("b%d block not found in ledger", number)
		}
	}
	if s.Manager != nil {
		if s.batch > 0 {
			s.pendingDeletes = append(s.pendingDeletes, id)
		} else {
			s.Manager.Delete(id)
		}
	}
	return deleted, nil
}

func renderParts(parts []pipeline.ContentPart) []protocol.RenderPart {
	out := make([]protocol.RenderPart, len(parts))
	for i := range parts {
		out[i] = protocol.RenderPart{Raw: parts[i].Raw, Kind: parts[i].Kind}
	}
	return out
}

func unitMessages(hunit pipeline.Hunit, tag string) []protocol.RenderMessage {
	if hunit.Unit == nil {
		return nil
	}
	u := hunit.Unit
	out := make([]protocol.RenderMessage, 0, len(u.Reasonings)+1)
	for i := range u.Reasonings {
		r := &u.Reasonings[i]
		out = append(out, protocol.RenderMessage{Role: r.Role, Type: r.Type, Parts: renderParts(r.Parts)})
	}
	if u.Body == nil {
		return out
	}
	msg := protocol.RenderMessage{Role: u.Body.Role, Type: u.Body.Type, Parts: renderParts(u.Body.Parts), Tag: tag}
	if u.Body.Type == pipeline.MessageTypeToolCall && u.Body.ToolCall != nil {
		msg.ToolCall = u.Body.ToolCall
	}
	out = append(out, msg)
	return out
}

// Decompress appends the covered source units of one visible block as this
// request's appendix. It never mutates the ledger, but it rejects a stale view
// with ErrRematchRequired before reading the block list.
func (s *Session) Decompress(number int) ([]protocol.RenderMessage, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.guardRematchLocked(); err != nil {
		return nil, err
	}
	var target *view.BlockView
	for i := range s.View.Blocks {
		if s.View.Blocks[i].Number == number {
			target = &s.View.Blocks[i]
			break
		}
	}
	if target == nil {
		return nil, fmt.Errorf("b%d is not a visible block in this round", number)
	}
	s.decompressed[target.Block.ID()] = true
	header := fmt.Sprintf("b%d content:", number)
	section := []protocol.RenderMessage{{Role: "user", Type: pipeline.MessageTypeMessage, Parts: []protocol.RenderPart{{Text: header}}}}
	indexes := append([]int(nil), target.Units...)
	sort.Ints(indexes)
	for _, at := range indexes {
		if at < 0 || at >= len(s.View.Hunits) {
			continue
		}
		section = append(section, unitMessages(s.View.Hunits[at], "")...)
	}
	s.Appendix = append(s.Appendix, section...)
	return section, nil
}

// Cleanup drops all mappings for this request on exit.
func (s *Session) Cleanup() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.Manager != nil && s.Request != nil {
		s.Manager.Cleanup(s.Request)
	}
}
