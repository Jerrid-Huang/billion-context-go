package summary

import (
	"fmt"

	"billioncontext/internal/core"
)

// wireUnits groups core messages that came from the SAME wire message. The
// kernel ledger numbers core parts, not request messages, so this grouping is
// NOT used for ref numbering; it exists so a payload lookup (an image part, a
// tool call) can be widened from the part a ref resolved to the request message
// it came from. Messages the decoder invented (no wire index) each form their
// own unit.
func wireUnits(clean []core.CoreMessage) []int {
	units := make([]int, len(clean))
	unit := -1
	var previous *int
	for i := range clean {
		wire := clean[i].WireIndex
		if wire == nil || previous == nil || *wire != *previous {
			unit++
		}
		units[i] = unit
		previous = wire
	}
	return units
}

// refTable numbers COMPRESSION UNITS, not core parts: one input wire message
// (an assistant message with several tool calls, a user message with text and
// images, a tool message with several result blocks all share one ref), or a
// tool-call message together with the result message(s) that answer it. The
// call and its results are one unit, so a ref can never name one half of a
// pair and a range can never split it.
//
// Numbering is zero-based over the input order; system messages and pinned
// carriers get refs too, and the injected system prompt is not an input message
// and is never numbered.
type refTable struct {
	refs  []string
	index map[string]int
}

// unitSpan is one compression unit on the half-open range [start, end).
type unitSpan struct {
	start int
	end   int
}

// unitSpans groups one request into compression units: an input wire message,
// or a tool-call message together with the result message(s) that answer it.
// The halves of a pair are one message for refs, tags, tokens and fold
// boundaries, so no range can ever name or fold one of them alone.
func unitSpans(messages []core.CoreMessage) []unitSpan {
	units := wireUnits(messages)
	spans := make([]unitSpan, 0, len(messages))
	for i := 0; i < len(messages); {
		start, end := wireBounds(units, i)
		pending := toolCallIDs(messages, start, end)
		for at := end + 1; len(pending) > 0 && at < len(messages); {
			resultStart, resultEnd := wireBounds(units, at)
			ids := toolResultIDs(messages, resultStart, resultEnd)
			if !intersectsToolIDs(ids, pending) {
				break
			}
			for id := range ids {
				delete(pending, id)
			}
			end = resultEnd
			at = resultEnd + 1
		}
		spans = append(spans, unitSpan{start: start, end: end + 1})
		i = end + 1
	}
	return spans
}

func buildRefTable(clean []core.CoreMessage) refTable {
	table := refTable{
		refs:  make([]string, len(clean)),
		index: make(map[string]int, len(clean)),
	}
	for next, span := range unitSpans(clean) {
		ref := formatRef(next)
		for at := span.start; at < span.end; at++ {
			table.refs[at] = ref
		}
		table.index[ref] = span.start
	}
	return table
}

// UnitBounds widens an index to the compression unit that holds it, so a probe
// window or cursor never starts or ends inside a tool call/result pair.
func UnitBounds(messages []core.CoreMessage, index int) (int, int) {
	if index < 0 {
		return 0, 0
	}
	if index >= len(messages) {
		return len(messages), len(messages)
	}
	for _, span := range unitSpans(messages) {
		if index >= span.start && index < span.end {
			return span.start, span.end
		}
	}
	return index, index + 1
}

// toolCallIDs collects the tool-call ids of one wire message.
func toolCallIDs(messages []core.CoreMessage, start, end int) map[string]bool {
	ids := make(map[string]bool, end-start+1)
	for at := start; at <= end; at++ {
		if messages[at].ContentType == core.ContentToolCall && messages[at].ToolCallID != nil {
			ids[*messages[at].ToolCallID] = true
		}
	}
	return ids
}

// toolResultIDs collects the result ids of one wire message. Text that rides
// along in the same message (a host note, or a remark appended to the receipt)
// does not stop pairing: leaving the halves in different units would let a fold
// hide the result while the call survives, which the provider rejects.
func toolResultIDs(messages []core.CoreMessage, start, end int) map[string]bool {
	ids := make(map[string]bool, end-start+1)
	for at := start; at <= end; at++ {
		if messages[at].ContentType == core.ContentToolResult && messages[at].ToolCallID != nil {
			ids[*messages[at].ToolCallID] = true
		}
	}
	return ids
}

func intersectsToolIDs(ids, pending map[string]bool) bool {
	for id := range ids {
		if pending[id] {
			return true
		}
	}
	return false
}

// at returns the ref of one message, or "" when the message has none (pinned
// or out of range).
func (t refTable) at(index int) string {
	if index < 0 || index >= len(t.refs) {
		return ""
	}
	return t.refs[index]
}

// lookup resolves a ref to the message index it numbers.
func (t refTable) lookup(ref string) (int, bool) {
	n, ok := parseRef(ref)
	if !ok {
		return 0, false
	}
	index, ok := t.index[formatRef(n)]
	return index, ok
}

// wireBounds returns the first and last core part of the request message that
// holds index, so a payload lookup can widen from one part to its siblings.
func wireBounds(units []int, index int) (int, int) {
	if index < 0 || index >= len(units) {
		return index, index
	}
	start, end := index, index
	for start > 0 && units[start-1] == units[index] {
		start--
	}
	for end+1 < len(units) && units[end+1] == units[index] {
		end++
	}
	return start, end
}

// rangeRef resolves one end of a range to a ref. An edge can land on a pinned
// message (no ref of its own); the edge then reports the nearest numbered
// neighbour inside the range so the suggestion stays usable.
func (t refTable) rangeRef(start, end int, tail bool) string {
	if tail {
		for i := end; i >= start; i-- {
			if ref := t.at(i); ref != "" {
				return ref
			}
		}
		return refLabel(t.at(end))
	}
	for i := start; i <= end; i++ {
		if ref := t.at(i); ref != "" {
			return ref
		}
	}
	return refLabel(t.at(start))
}

func formatRef(index int) string { return fmt.Sprintf("m%05d", index) }

// requestRefTable builds the ref ledger of one request.
func requestRefTable(clean []core.CoreMessage, lane string) refTable {
	return buildRefTable(clean)
}

// RefMap resolves the mNNNNN refs of one request back to message indexes. The
// refs it yields are the ones the model saw: zero-based, one per input wire
// message, including system and pinned messages. Server-side tools that accept
// a ref from the model must resolve it here rather than treating it as an index.
type RefMap struct {
	table refTable
	units []int
}

// BuildRefMap resolves the ref ledger of one request for a plugin lane.
func BuildRefMap(source []core.CoreMessage, lane string) RefMap {
	clean := cleanMessages(source)
	return RefMap{table: requestRefTable(clean, lane), units: wireUnits(clean)}
}

// Lookup resolves a ref to the first message index of its wire message.
func (m RefMap) Lookup(ref string) (int, bool) { return m.table.lookup(ref) }

// Bounds returns the core-part range of the request message that holds index,
// so a caller can find the member carrying the payload it needs (an image part
// of the same message).
func (m RefMap) Bounds(index int) (int, int) { return wireBounds(m.units, index) }

// At returns the ref of one message index, or "" when it has none.
func (m RefMap) At(index int) string { return m.table.at(index) }
