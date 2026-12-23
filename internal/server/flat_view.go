package server

import (
	"fmt"
	"strings"
	"time"

	"billioncontext/internal/core"
	"billioncontext/internal/flatledger"
	"billioncontext/internal/imgtokens"
	"billioncontext/internal/marker"
	"billioncontext/internal/summary"
	"billioncontext/internal/unit"
)

// flatNumbering assigns bNN to match events in match-discovery order for one
// downstream request. A match event keeps its number across all upstream rounds
// of that request; a repeated block occurrence is a separate event.
type flatNumberingKey struct {
	id         flatledger.Hash
	occurrence int
}

type flatNumbering struct {
	next int
	ids  map[flatNumberingKey]int
}

func newFlatNumbering() *flatNumbering {
	return &flatNumbering{ids: make(map[flatNumberingKey]int)}
}

func (n *flatNumbering) number(id flatledger.Hash, occurrence int) int {
	key := flatNumberingKey{id: id, occurrence: occurrence}
	if existing, ok := n.ids[key]; ok {
		return existing
	}
	number := n.next
	n.next++
	n.ids[key] = number
	return number
}

// flatView is one upstream round's view: the client's messages with each folded
// range replaced by its summary, plus the visible blocks and their bNN.
type flatView struct {
	Messages []core.CoreMessage
	Blocks   []flatViewBlock
	// UnitOf is parallel to Messages: the view unit index each message came from.
	UnitOf []int
	// Clean is the cleaned source, Units the unit table it was grouped into.
	Clean []core.CoreMessage
	Units unit.Table
	// UnitTokens is parallel to Units: the token count estimated once for each
	// unit while the inbound request was parsed.
	UnitTokens []int
	// Hashes is parallel to Units: the ledger hash of each unit.
	Hashes []flatledger.Hash
	// ElementTokens is parallel to Elements: a unit's cached token count or a
	// block's stored summary token count.
	ElementTokens []int
	// ExtraTokens counts visible copies appended outside Elements (the rescued
	// newest user message and decompressed text).
	ExtraTokens int
	// VisibleUnits lists the source unit index of each visible unit, in view order;
	// a compress range addresses this list through mNNNNN.
	VisibleUnits []int
	Ledger       *flatledger.Ledger
	// Elements is the ONLY hash sequence in the view: exactly one hash per
	// rendered element - the unit hash for a unit, the block id for a summary.
	// A tool pair is several messages but one element and therefore one hash;
	// nothing in the engine may derive a sequence per wire message.
	Elements []flatledger.Hash
	// ElementAt is parallel to Messages: the Elements index of the element the
	// message belongs to (a summary message owns its own element).
	ElementAt []int
	// SourceElementAt is parallel to Clean: the Elements index of the element
	// each source message renders into. Use this for source-index lookups;
	// ElementAt is indexed by rendered message position, not source position.
	SourceElementAt []int
	// RefAt[i] is the view position of the i-th visible unit (mNNNNN).
	RefAt []int
	// LastUserUnit is the source unit that carries the last real user message
	// (a tool result is wire-role user but belongs to the tool loop). -1 when
	// the source has none.
	LastUserUnit int
}

type flatViewBlock struct {
	Number int
	Block  flatledger.Block
	// Units are the source unit indexes this block covers, in order. Decompress
	// replays exactly these messages, so a repeated hash never picks the wrong
	// occurrence.
	Units []int
	// Element is the Elements index this summary occupies. A compress range may
	// end or start on it exactly like a unit, addressed by its bNN.
	Element int
}

// buildFlatView matches the request against the flat ledger and renders the
// compressed view. Matching ignores alive; a dead block that remains visible is
// expanded by the matcher, so only live summaries appear here.
func buildFlatView(source []core.CoreMessage, ledger *flatledger.Ledger, numbering *flatNumbering) (flatView, error) {
	return buildFlatViewClean(source, ledger, numbering)
}

// joinHead and joinTail compact a coverage trace for a diagnostic message.
func joinHead(shapes []string, n int) string {
	if len(shapes) > n {
		shapes = shapes[:n]
	}
	return strings.Join(shapes, " ")
}

func joinTail(shapes []string, n int) string {
	if len(shapes) <= n {
		return "-"
	}
	return strings.Join(shapes[len(shapes)-n:], " ")
}

// buildFlatViewClean renders a source that is already inbound-clean. A flat
// session stores exactly that form, so refreshing a request must not clean it a
// second time: the copy is tens of megabytes for a large transcript and buys
// nothing.
func buildFlatViewClean(clean []core.CoreMessage, ledger *flatledger.Ledger, numbering *flatNumbering) (flatView, error) {
	if ledger == nil {
		return flatView{}, fmt.Errorf("flat view: no ledger")
	}
	table, err := unit.BuildTable(clean)
	if err != nil {
		return flatView{}, fmt.Errorf("flat view: %w", err)
	}
	unitTokens := unitTokensForSource(clean, table, imgtokens.BillingAuto, 0)
	return buildFlatViewCleanTable(clean, ledger, numbering, table, unitTokens)
}

func buildFlatViewCleanTable(clean []core.CoreMessage, ledger *flatledger.Ledger, numbering *flatNumbering, table unit.Table, unitTokens []int) (flatView, error) {
	return buildFlatViewCleanTableProfiled(clean, ledger, numbering, table, unitTokens, nil, time.Time{})
}

func buildFlatViewCleanTableProfiled(clean []core.CoreMessage, ledger *flatledger.Ledger, numbering *flatNumbering, table unit.Table, unitTokens []int, profile *prepareStages, matchStart time.Time) (flatView, error) {
	hashes := make([]flatledger.Hash, 0, table.Len())
	for _, id := range table.IDs {
		hash, ok := flatledger.FromIdentity(id)
		if !ok {
			return flatView{}, fmt.Errorf("flat view: identity %q is not a hash", id)
		}
		hashes = append(hashes, hash)
	}
	result := ledger.Render(hashes)
	if profile != nil && !matchStart.IsZero() {
		profile.match = time.Since(matchStart)
	}
	var renderStart time.Time
	if profile != nil {
		renderStart = time.Now()
	}
	// Allocate bNN for every match event, in match-discovery order. A nested or
	// dead block already consumes a number even though it is not in the visible
	// output; the visible view.Blocks is only a numbered subset.
	hitNumbers := make([]int, len(result.Hits))
	occurrences := make(map[flatledger.Hash]int, len(result.Hits))
	for i, hit := range result.Hits {
		id := hit.Block.ID()
		occurrence := occurrences[id]
		occurrences[id] = occurrence + 1
		hitNumbers[i] = numbering.number(id, occurrence)
	}
	// The last real user message may be swallowed by a matched block (a forked
	// or replayed conversation, or a block another scope already owns). Remember
	// its unit so the session can append that one message at the end of the view.
	lastUserUnit := -1
	for u := table.Len() - 1; u >= 0 && lastUserUnit < 0; u-- {
		for _, at := range table.Messages(u) {
			// A tool result carries RoleUser on the wire but is not a message
			// the fold may hide: it belongs to the tool loop, not to the user.
			if clean[at].Role == core.RoleUser && clean[at].ContentType != core.ContentToolResult {
				lastUserUnit = u
				break
			}
		}
	}

	view := flatView{
		Messages:     make([]core.CoreMessage, 0, len(clean)),
		UnitOf:       make([]int, 0, len(clean)),
		RefAt:        make([]int, 0, table.Len()),
		Clean:        clean,
		Units:        table,
		UnitTokens:   unitTokens,
		Hashes:       hashes,
		Ledger:       ledger,
		LastUserUnit: lastUserUnit,
	}
	// Assign every source message to the element that renders it. Elements stay
	// in matcher order; a unit's call and result need not be adjacent in the
	// source (call A, call B, result A, result B), so rendering walks elements
	// and emits each unit as one atomic group.
	type elementInfo struct {
		unit   int // source unit for a visible unit; -1 for a summary
		number int // bNN for a summary
		block  flatledger.Block
	}
	elementOf := make([]int, len(clean))
	for i := range elementOf {
		elementOf[i] = -1
	}
	infos := make([]elementInfo, 0, len(result.Output))
	inputPos := 0
	// shapes records the coverage of every element (B<units>@<cumulative>,
	// U@<cumulative>) so an overrun names the element that ate the budget.
	shapes := make([]string, 0, len(result.Output))
	for j, hash := range result.Output {
		if block, ok := ledger.Lookup(hash); ok {
			number := numbering.number(hash, 0)
			if j < len(result.Origins) && result.Origins[j] >= 0 && result.Origins[j] < len(hitNumbers) {
				number = hitNumbers[result.Origins[j]]
			}
			want := result.Spans[j]
			covered := want
			mark := ""
			if inputPos+covered > len(hashes) {
				covered = len(hashes) - inputPos
				mark = "!"
			}
			element := len(infos)
			unitIndexes := make([]int, 0, covered)
			for i := 0; i < covered; i++ {
				u := inputPos + i
				unitIndexes = append(unitIndexes, u)
				for _, at := range table.Messages(u) {
					if elementOf[at] >= 0 {
						return flatView{}, fmt.Errorf("flat view: source message %d belongs to two units", at)
					}
					elementOf[at] = element
				}
			}
			inputPos += covered
			shapes = append(shapes, fmt.Sprintf("B%d@%d%s", want, inputPos, mark))
			view.Blocks = append(view.Blocks, flatViewBlock{Number: number, Block: block, Units: unitIndexes, Element: element})
			infos = append(infos, elementInfo{unit: -1, number: number, block: block})
			view.Elements = append(view.Elements, block.ID())
			view.ElementTokens = append(view.ElementTokens, block.SummaryTokens)
			continue
		}
		if inputPos >= len(hashes) {
			return flatView{}, fmt.Errorf("flat view: matcher produced more units than the input (units=%d elements=%d pos=%d first=[%s] last=[%s])", len(hashes), len(result.Output), inputPos, joinHead(shapes, 10), joinTail(shapes, 16))
		}
		u := inputPos
		step := result.Spans[j]
		if step < 1 {
			step = 1
		}
		inputPos += step
		shapes = append(shapes, fmt.Sprintf("U@%d", inputPos))
		element := len(infos)
		for _, at := range table.Messages(u) {
			if elementOf[at] >= 0 {
				return flatView{}, fmt.Errorf("flat view: source message %d belongs to two units", at)
			}
			elementOf[at] = element
		}
		infos = append(infos, elementInfo{unit: u})
		view.Elements = append(view.Elements, hashes[u])
		view.ElementTokens = append(view.ElementTokens, unitTokens[u])
	}
	if inputPos != len(hashes) {
		return flatView{}, fmt.Errorf("flat view: matcher consumed %d of %d units", inputPos, len(hashes))
	}

	// Render one element at a time in matcher order. A unit is atomic: its call
	// and result are emitted together even when another unit's messages sat
	// between them in the source (parallel calls). Splitting a visible pair
	// would put a summary between a tool_use and the tool_result that answers
	// it, which every provider rejects; folding B must move B's whole pair and
	// leave A's call and result adjacent.
	nextUnit := 0
	for element, info := range infos {
		if info.unit >= 0 {
			unit := nextUnit
			nextUnit++
			view.VisibleUnits = append(view.VisibleUnits, info.unit)
			sources := table.Messages(info.unit)
			// A tool unit that does not own a reasoning message is rendered with an
			// empty thinking placeholder when its call came from an assistant turn
			// that carried reasoning. The placeholder keeps every protocol's tool
			// call valid (DeepSeek requires reasoning_content on every assistant
			// tool-call message in a thinking loop).
			injectedThinking := false
			hasReasoning := false
			for _, at := range sources {
				if clean[at].ContentType == core.ContentReasoning {
					hasReasoning = true
					break
				}
			}
			if !hasReasoning && len(sources) > 0 && clean[sources[0]].ContentType == core.ContentToolCall && clean[sources[0]].ReasoningPresent {
				view.RefAt = append(view.RefAt, len(view.Messages))
				empty := ""
				thinking := core.CoreMessage{
					ID:          fmt.Sprintf("flat_thinking_%d", info.unit),
					Role:        core.RoleAssistant,
					ContentType: core.ContentReasoning,
					Text:        &empty,
				}
				thinking.ReasoningPresent = true
				view.Messages = append(view.Messages, thinking)
				view.UnitOf = append(view.UnitOf, unit)
				view.ElementAt = append(view.ElementAt, element)
				injectedThinking = true
			}
			for i, at := range sources {
				if i == 0 && !injectedThinking {
					view.RefAt = append(view.RefAt, len(view.Messages))
				}
				view.Messages = append(view.Messages, clean[at])
				view.UnitOf = append(view.UnitOf, unit)
				view.ElementAt = append(view.ElementAt, element)
			}
			continue
		}
		text := summary.SummaryHeader + "\n" + info.block.Summary
		message := core.CoreMessage{
			ID:          fmt.Sprintf("flat_summary_%d", info.number),
			Role:        core.RoleSystem,
			ContentType: core.ContentText,
			Text:        &text,
		}
		message.ACPPrefix = marker.TagLine(fmt.Sprintf("b%d", info.number), info.block.SummaryTokens, "text", nil)
		view.Messages = append(view.Messages, message)
		view.UnitOf = append(view.UnitOf, -1)
		view.ElementAt = append(view.ElementAt, element)
	}
	for at, element := range elementOf {
		if element < 0 {
			return flatView{}, fmt.Errorf("flat view: source message %d belongs to no element", at)
		}
	}
	view.SourceElementAt = elementOf
	tagFlatView(view.Messages, view.UnitOf)
	if profile != nil {
		profile.render = time.Since(renderStart)
	}
	return view, nil
}

// tagFlatView numbers the visible units m00000, m00001, ... and puts the ref on
// the first taggable part of each unit. Assistant parts stay untagged: the PTC
// model copies an assistant tag into its next output.
func tagFlatView(messages []core.CoreMessage, unitOf []int) {
	numbered := make(map[int]int, len(unitOf))
	next := 0
	for i := range messages {
		unit := unitOf[i]
		if unit < 0 {
			continue
		}
		ref, ok := numbered[unit]
		if !ok {
			ref = next
			next++
			numbered[unit] = ref
		}
		message := &messages[i]
		message.ACPPrefix = ""
		if message.Role == core.RoleAssistant || message.ContentType == core.ContentToolCall {
			continue
		}
		if message.ContentType != core.ContentText && message.ContentType != core.ContentToolResult {
			continue
		}
		message.ACPPrefix = marker.TagLine(fmt.Sprintf("m%05d", ref), 0, "text", nil)
	}
}
