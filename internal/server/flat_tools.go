package server

import (
	"fmt"
	"sort"
	"strconv"
	"strings"

	"billioncontext/internal/core"
	"billioncontext/internal/flatledger"
	"billioncontext/internal/marker"
)

// flatCompressBlock turns a visible element range (inclusive) into a ledger row.
// A range is a contiguous slice of the view: a rendered summary inside it, or at
// either end, contributes its block id (that is the nesting). The newest visible
// element may never be folded, and an ending already owned by another row is
// reported instead of guessed.
func flatCompressBlock(view flatView, firstElement, lastElement int, summaryText string) (flatledger.Block, error) {
	if firstElement < 0 || lastElement < firstElement || lastElement >= len(view.Elements) {
		return flatledger.Block{}, fmt.Errorf("range is outside this view")
	}
	if lastElement == len(view.Elements)-1 {
		return flatledger.Block{}, fmt.Errorf("range includes the newest visible element; fold consumed history, never the current turn")
	}
	hashes := append([]flatledger.Hash{}, view.Elements[firstElement:lastElement+1]...)
	loose := append([]flatledger.Hash{}, view.Loose[firstElement:lastElement+1]...)
	last := hashes[len(hashes)-1]
	if owner, ok := view.Ledger.LastIDOwner(last); ok {
		return flatledger.Block{}, fmt.Errorf("the last unit of this range already ends %s; fold a range that ends elsewhere", flatBlockLabel(view, owner))
	}
	summaryText = strings.TrimSpace(summaryText)
	if summaryText == "" {
		return flatledger.Block{}, fmt.Errorf("the summary is empty; every fold needs a self-contained summary")
	}
	// The row records the loose identity beside the exact one, so a later request
	// that renders this range differently still folds it.
	return flatledger.NewBlock(hashes[:len(hashes)-1], last, loose[:len(loose)-1], loose[len(loose)-1], summaryText, len([]byte(summaryText))/4+1), nil
}

// flatBlockLabel names a block the way this view does (bN), falling back to a
// short id when it is not visible.
func flatBlockLabel(view flatView, block flatledger.Block) string {
	for _, entry := range view.Blocks {
		if entry.Block.ID() == block.ID() {
			return fmt.Sprintf("b%d", entry.Number)
		}
	}
	return "block " + shortHash(block.ID())
}

// flatRangeTokens counts what an element range currently costs in the view, so
// the receipt can report the saving. A summary element costs its summary.
func flatRangeTokens(view flatView, firstElement, lastElement int) int {
	if firstElement < 0 || lastElement < firstElement || lastElement >= len(view.Elements) {
		return 0
	}
	total := 0
	for i := range view.Messages {
		element := view.ElementAt[i]
		if element < firstElement || element > lastElement {
			continue
		}
		if view.UnitOf[i] >= 0 {
			total += countMessageTokens(view.Messages[i])
			continue
		}
		if block, ok := view.Ledger.Lookup(view.Elements[element]); ok {
			total += block.SummaryTokens
		}
	}
	return total
}

// flatDecompressSection renders the bN appendix for one downstream round: the
// exact source units the block covers, in order. The ledger is never touched.
func flatDecompressSection(view flatView, number int) ([]core.CoreMessage, error) {
	for _, entry := range view.Blocks {
		if entry.Number != number {
			continue
		}
		header := fmt.Sprintf("b%d content:", number)
		out := []core.CoreMessage{{ID: fmt.Sprintf("flat_decompress_%d", number), Role: core.RoleUser, ContentType: core.ContentText, Text: &header}}
		// A block's units need not render contiguously: parallel tool calls are
		// separate units whose messages interleave in the source (call A, call B,
		// result A, result B). Merge their indexes ascending so the replay keeps
		// the source order the model originally saw.
		indexes := make([]int, 0, len(entry.Units))
		for _, unitIndex := range entry.Units {
			indexes = append(indexes, view.Units.Messages(unitIndex)...)
		}
		sort.Ints(indexes)
		for _, at := range indexes {
			out = append(out, view.Clean[at])
		}
		return out, nil
	}
	return nil, fmt.Errorf("b%d is not a visible block in this round", number)
}

// flatVisibleBlock resolves a visible block number in one view.
func flatVisibleBlock(view flatView, number int) (flatledger.Block, bool) {
	for _, entry := range view.Blocks {
		if entry.Number == number {
			return entry.Block, true
		}
	}
	return flatledger.Block{}, false
}

// flatDeleteBlock resolves a visible block number to its ledger id; the caller
// flips alive and re-matches.
func flatDeleteBlock(view flatView, number int) (flatledger.Hash, error) {
	for _, entry := range view.Blocks {
		if entry.Number == number {
			return entry.Block.ID(), nil
		}
	}
	return flatledger.Hash{}, fmt.Errorf("b%d is not a visible block in this round", number)
}

// flatRefIndex parses an mNNNNN ref into its request-local unit position.
func flatRefIndex(ref string) (int, bool) {
	return marker.RefToIndex(strings.TrimSpace(ref))
}

// flatRefElement resolves one compress endpoint to its element position. mNNNNN
// is a visible unit, bNN a visible summary block; both are elements of the view,
// so either kind may bound a range.
func flatRefElement(view flatView, ref string) (int, bool) {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return 0, false
	}
	if ref[0] == 'b' || ref[0] == 'B' {
		number, err := flatBlockNumber(ref)
		if err != nil {
			return 0, false
		}
		for _, entry := range view.Blocks {
			if entry.Number == number {
				return entry.Element, true
			}
		}
		return 0, false
	}
	index, ok := flatRefIndex(ref)
	if !ok || index < 0 || index >= len(view.RefAt) {
		return 0, false
	}
	return view.ElementAt[view.RefAt[index]], true
}

// flatBlockNumber parses a bN reference from a tool argument.
func flatBlockNumber(value string) (int, error) {
	trimmed := strings.TrimSpace(value)
	if len(trimmed) > 1 && (trimmed[0] == 'b' || trimmed[0] == 'B') {
		trimmed = trimmed[1:]
	}
	number, err := strconv.Atoi(trimmed)
	if err != nil || number < 0 {
		return 0, fmt.Errorf("block id %q is not a bN reference", value)
	}
	return number, nil
}
