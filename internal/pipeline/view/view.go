// Package view turns parsed hunits and a ledger match into render messages and
// per-request ref/element metadata.
package view

import (
	"fmt"
	"strconv"

	"billioncontext/internal/marker"
	"billioncontext/internal/pipeline"
	"billioncontext/internal/pipeline/ledger"
	"billioncontext/internal/pipeline/protocol"
)

// SummaryHeader is the first line of every rendered summary.
const SummaryHeader = "[Compressed conversation section]"

// BlockView is one visible summary block.
type BlockView struct {
	Number  int
	Block   ledger.Block
	Units   []int
	Element int
}

// Element is one visible view element: either a source unit or a block.
type Element struct {
	Hash  ledger.Hash
	Unit  int
	Block int
}

// Message carries a render message plus its source positioning.
type Message struct {
	Render    protocol.RenderMessage
	UnitOf    int
	ElementAt int
}

// View is the rendered request view. Slices are immutable after Build.
type View struct {
	Hunits        []pipeline.Hunit
	Tail          []pipeline.CoreMessage
	Blocks        []BlockView
	Elements      []Element
	Messages      []Message
	VisibleUnits  []int
	UnitElementAt []int
	LastUserUnit  int
	MatchedBlocks int
	CoveredUnits  int
	Matched       []ledger.Hit
}

type numberKey struct {
	id         ledger.Hash
	occurrence int
}

// Numbering assigns bNN numbers to match events in discovery order for one
// request. A repeated block occurrence is a separate match event; the number
// for one event stays stable across upstream rounds of that request.
type Numbering struct {
	next    int
	numbers map[numberKey]int
}

func NewNumbering() *Numbering {
	return &Numbering{numbers: make(map[numberKey]int)}
}

// Clone copies the numbering state so an emergency-compression session can
// assign fresh block numbers without racing the live request.
func (n *Numbering) Clone() *Numbering {
	if n == nil {
		return NewNumbering()
	}
	out := &Numbering{next: n.next, numbers: make(map[numberKey]int, len(n.numbers))}
	for key, number := range n.numbers {
		out.numbers[key] = number
	}
	return out
}

// Number returns the bNN number for the occurrence-th match event of id.
func (n *Numbering) Number(id ledger.Hash, occurrence int) int {
	if n == nil {
		return 0
	}
	if n.numbers == nil {
		n.numbers = make(map[numberKey]int)
	}
	key := numberKey{id: id, occurrence: occurrence}
	if number, ok := n.numbers[key]; ok {
		return number
	}
	number := n.next
	n.next++
	n.numbers[key] = number
	return number
}

// MatchCallback is invoked immediately for every successful block match during
// Build, including nested matches. Nested lists every recursively contained
// block id.
type MatchCallback func(block ledger.Block, nested []ledger.Hash)

type buildConfig struct {
	onMatch MatchCallback
}

// Option configures one Build call.
type Option func(*buildConfig)

// WithOnMatch installs a callback for successful block matches during Build.
func WithOnMatch(fn MatchCallback) Option {
	return func(c *buildConfig) { c.onMatch = fn }
}

func rawParts(parts []pipeline.ContentPart) []protocol.RenderPart {
	if len(parts) == 0 {
		return nil
	}
	out := make([]protocol.RenderPart, len(parts))
	for i := range parts {
		out[i] = protocol.RenderPart{Raw: parts[i].Raw, Kind: parts[i].Kind}
	}
	return out
}

func isAssistant(role string) bool {
	return role == "assistant" || role == "model"
}

type segmentMatch struct {
	offset     int
	hunits     []pipeline.Hunit
	result     ledger.Result
	hitNumbers []int
}

// Build matches hunits against led, renders visible units/blocks/tail, and
// records ref/element metadata. The newest user unit is excluded from matching
// and always stays visible; the units before and after it are matched as two
// independent segments so no block can cross the newest user.
func Build(hunits []pipeline.Hunit, tail []pipeline.CoreMessage, led *ledger.Ledger, numbering *Numbering, opts ...Option) (View, error) {
	if led == nil {
		return View{}, fmt.Errorf("view: nil ledger")
	}
	if numbering == nil {
		numbering = NewNumbering()
	}
	cfg := buildConfig{}
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}
	v := View{
		Hunits:        hunits,
		Tail:          tail,
		LastUserUnit:  -1,
		UnitElementAt: make([]int, len(hunits)),
	}
	for i := range v.UnitElementAt {
		v.UnitElementAt[i] = -1
	}
	for u := range hunits {
		if hunits[u].Unit == nil || hunits[u].Unit.Body == nil {
			continue
		}
		body := hunits[u].Unit.Body
		if body.Role == "user" && body.Type == pipeline.MessageTypeMessage {
			v.LastUserUnit = u
		}
	}
	occurrences := make(map[ledger.Hash]int)
	matchSegment := func(offset int, units []pipeline.Hunit) (segmentMatch, error) {
		input := make([]ledger.Hash, len(units))
		for i := range units {
			input[i] = units[i].Hash
		}
		var hitNumbers []int
		result := led.Match(input, ledger.WithOnMatch(func(ev ledger.MatchEvent) {
			id := ev.Block.ID()
			occurrence := occurrences[id]
			occurrences[id] = occurrence + 1
			hitNumbers = append(hitNumbers, numbering.Number(id, occurrence))
			if cfg.onMatch != nil {
				cfg.onMatch(ev.Block, ev.Nested)
			}
		}))
		if len(hitNumbers) != len(result.Hits) {
			return segmentMatch{}, fmt.Errorf("view: match callback count %d does not match hits %d", len(hitNumbers), len(result.Hits))
		}
		return segmentMatch{offset: offset, hunits: units, result: result, hitNumbers: hitNumbers}, nil
	}
	var segments []segmentMatch
	lastUser := v.LastUserUnit
	if lastUser >= 0 {
		prefix, err := matchSegment(0, hunits[:lastUser])
		if err != nil {
			return View{}, err
		}
		suffix, err := matchSegment(lastUser+1, hunits[lastUser+1:])
		if err != nil {
			return View{}, err
		}
		segments = append(segments, prefix, suffix)
	} else {
		whole, err := matchSegment(0, hunits)
		if err != nil {
			return View{}, err
		}
		segments = append(segments, whole)
	}
	appendSegment := func(seg segmentMatch) error {
		v.Matched = append(v.Matched, seg.result.Hits...)
		inputPos := 0
		for j, outHash := range seg.result.Output {
			span := 1
			if j < len(seg.result.Spans) && seg.result.Spans[j] > 0 {
				span = seg.result.Spans[j]
			}
			if block, ok := led.Lookup(outHash); ok {
				if inputPos+span > len(seg.hunits) {
					return fmt.Errorf("view: block span exceeds input")
				}
				covered := make([]int, 0, span)
				for u := inputPos; u < inputPos+span; u++ {
					covered = append(covered, seg.offset+u)
				}
				origin := -1
				if j < len(seg.result.Origins) {
					origin = seg.result.Origins[j]
				}
				if origin < 0 || origin >= len(seg.hitNumbers) {
					return fmt.Errorf("view: block match event missing origin")
				}
				inputPos += span
				v.MatchedBlocks++
				v.CoveredUnits += span
				v.Blocks = append(v.Blocks, BlockView{Number: seg.hitNumbers[origin], Block: block, Units: covered, Element: len(v.Elements)})
				v.Elements = append(v.Elements, Element{Hash: block.ID(), Unit: -1, Block: len(v.Blocks) - 1})
				continue
			}
			if inputPos >= len(seg.hunits) {
				return fmt.Errorf("view: matcher produced more elements than input")
			}
			global := seg.offset + inputPos
			if outHash != hunits[global].Hash {
				return fmt.Errorf("view: matcher unit hash mismatch")
			}
			v.UnitElementAt[global] = len(v.Elements)
			v.VisibleUnits = append(v.VisibleUnits, global)
			v.Elements = append(v.Elements, Element{Hash: outHash, Unit: global, Block: -1})
			inputPos += span
		}
		if inputPos != len(seg.hunits) {
			return fmt.Errorf("view: matcher consumed %d of %d units", inputPos, len(seg.hunits))
		}
		return nil
	}
	if lastUser >= 0 {
		if err := appendSegment(segments[0]); err != nil {
			return View{}, err
		}
		v.UnitElementAt[lastUser] = len(v.Elements)
		v.VisibleUnits = append(v.VisibleUnits, lastUser)
		v.Elements = append(v.Elements, Element{Hash: hunits[lastUser].Hash, Unit: lastUser, Block: -1})
		if err := appendSegment(segments[1]); err != nil {
			return View{}, err
		}
	} else if err := appendSegment(segments[0]); err != nil {
		return View{}, err
	}
	v.buildMessages()
	return v, nil
}

// buildMessages renders the current element list and tail into protocol
// messages. It never queries the ledger.
func (v *View) buildMessages() {
	v.Messages = v.Messages[:0]
	for element, entry := range v.Elements {
		if entry.Block >= 0 {
			bv := v.Blocks[entry.Block]
			tag := marker.TagLine(fmt.Sprintf("b%d", bv.Number), "text", nil)
			v.Messages = append(v.Messages, Message{
				Render: protocol.RenderMessage{
					Role:  "system",
					Type:  pipeline.MessageTypeMessage,
					Parts: []protocol.RenderPart{{Text: SummaryHeader + "\n" + bv.Block.Summary}},
					Tag:   tag,
				},
				UnitOf:    -1,
				ElementAt: element,
			})
			continue
		}
		u := entry.Unit
		unit := v.Hunits[u].Unit
		for _, reasoning := range unit.Reasonings {
			v.Messages = append(v.Messages, Message{
				Render:    protocol.RenderMessage{Role: reasoning.Role, Type: reasoning.Type, Parts: rawParts(reasoning.Parts)},
				UnitOf:    u,
				ElementAt: element,
			})
		}
		body := unit.Body
		if body == nil {
			continue
		}
		tag := ""
		if !isAssistant(body.Role) && body.Type == pipeline.MessageTypeMessage {
			tag = marker.TagLine(fmt.Sprintf("m%d", u), "text", nil)
		}
		render := protocol.RenderMessage{Role: body.Role, Type: body.Type, Parts: rawParts(body.Parts), Tag: tag}
		if body.ToolCall != nil {
			render.ToolCall = body.ToolCall
		}
		v.Messages = append(v.Messages, Message{Render: render, UnitOf: u, ElementAt: element})
	}
	for _, reasoning := range v.Tail {
		v.Messages = append(v.Messages, Message{
			Render: protocol.RenderMessage{Role: reasoning.Role, Type: reasoning.Type, Parts: rawParts(reasoning.Parts)},
			UnitOf: -1, ElementAt: -1,
		})
	}
}

// parseRef parses a strict mN or bN reference: lowercase prefix followed by
// one or more ASCII digits, with no whitespace, sign, or trailing characters.
func parseRef(ref string) (byte, int, bool) {
	if len(ref) < 2 {
		return 0, 0, false
	}
	prefix := ref[0]
	if prefix != 'm' && prefix != 'b' {
		return 0, 0, false
	}
	for i := 1; i < len(ref); i++ {
		if ref[i] < '0' || ref[i] > '9' {
			return 0, 0, false
		}
	}
	index, err := strconv.Atoi(ref[1:])
	if err != nil || index < 0 {
		return 0, 0, false
	}
	return prefix, index, true
}

// ElementOfRef resolves mN (visible source unit) or bN (visible block) to an
// element index.
func (v View) ElementOfRef(ref string) (int, bool) {
	prefix, index, ok := parseRef(ref)
	if !ok {
		return 0, false
	}
	switch prefix {
	case 'm':
		if index < 0 || index >= len(v.UnitElementAt) || v.UnitElementAt[index] < 0 {
			return 0, false
		}
		return v.UnitElementAt[index], true
	case 'b':
		for _, block := range v.Blocks {
			if block.Number == index {
				return block.Element, true
			}
		}
	}
	return 0, false
}

// RenderMessages projects the view messages for a protocol renderer.
func (v View) RenderMessages() []protocol.RenderMessage {
	out := make([]protocol.RenderMessage, len(v.Messages))
	for i := range v.Messages {
		out[i] = v.Messages[i].Render
	}
	return out
}

// DirectBlockAndUnitHashes returns hashes directly covered by elements
// [first,last] for rematch notification (nested blocks are covered through
// their parent id; unit hashes are source-unit hashes).
func (v View) DirectBlockAndUnitHashes(first, last int) (units [][32]byte, blocks [][32]byte) {
	for i := first; i <= last && i < len(v.Elements); i++ {
		e := v.Elements[i]
		if e.Unit >= 0 {
			units = append(units, e.Hash)
		} else if e.Block >= 0 {
			blocks = append(blocks, v.Blocks[e.Block].Block.ID())
		}
	}
	return units, blocks
}
