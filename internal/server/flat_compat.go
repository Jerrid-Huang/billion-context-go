package server

import (
	"bytes"
	"sort"

	"billioncontext/internal/flatledger"
	"billioncontext/internal/unit"
)

// ledgerBlocksForTable translates persisted blocks whose unit hashes were
// written with the pre-content-part hash format into the current identity
// namespace. Without this, changing the unit hash algorithm drops every old
// block on the next request. Existing block tokens are preserved so nested
// parent rows stay connected. Blocks unrelated to the current request are left
// untouched and simply cannot match it. The output is sorted by block id so the
// candidate order is deterministic even if old and new rows share an ending.
func ledgerBlocksForTable(blocks []flatledger.Block, table unit.Table) []flatledger.Block {
	if len(table.LegacyIDs) != len(table.IDs) {
		return blocks
	}
	mapping := make(map[flatledger.Hash]flatledger.Hash, len(table.LegacyIDs))
	for i := range table.LegacyIDs {
		if table.LegacyIDs[i] == table.IDs[i] {
			continue
		}
		oldID, oldOK := flatledger.FromIdentity(table.LegacyIDs[i])
		newID, newOK := flatledger.FromIdentity(table.IDs[i])
		if oldOK && newOK {
			mapping[oldID] = newID
		}
	}
	drop := make(map[flatledger.Hash]bool, len(table.DroppedLegacyIDs))
	for _, id := range table.DroppedLegacyIDs {
		if hash, ok := flatledger.FromIdentity(id); ok {
			drop[hash] = true
		}
	}
	if len(mapping) == 0 && len(drop) == 0 {
		return blocks
	}
	out := make([]flatledger.Block, len(blocks))
	changedAny := false
	for i, block := range blocks {
		oldBlockID := block.ID()
		units := make([]flatledger.Hash, 0, len(block.Units))
		changed := false
		for _, current := range block.Units {
			if drop[current] {
				changed = true
				continue
			}
			if mapped, ok := mapping[current]; ok {
				units = append(units, mapped)
				changed = true
				continue
			}
			units = append(units, current)
		}
		last := block.LastID
		if drop[last] {
			changed = true
		} else if mapped, ok := mapping[last]; ok {
			last = mapped
			changed = true
		}
		if changed {
			block.Units = units
			block.LastID = last
			block.IDValue = oldBlockID
			changedAny = true
		}
		out[i] = block
	}
	if !changedAny {
		return blocks
	}
	sort.Slice(out, func(i, j int) bool {
		left, right := out[i].ID(), out[j].ID()
		return bytes.Compare(left[:], right[:]) < 0
	})
	return out
}
