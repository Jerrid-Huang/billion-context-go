package server

import (
	"testing"

	"billioncontext/internal/core"
	"billioncontext/internal/flatledger"
	"billioncontext/internal/imgtokens"
	"billioncontext/internal/unit"
)

func TestLegacyBlocksStillMatchAfterContentPartHashChange(t *testing.T) {
	messages := []core.CoreMessage{
		{ID: "u1", Role: core.RoleUser, ContentType: core.ContentText, Text: flatViewStrPtr("first")},
		{ID: "a1", Role: core.RoleAssistant, ContentType: core.ContentText, Text: flatViewStrPtr("reply")},
		{ID: "u2", Role: core.RoleUser, ContentType: core.ContentText, Text: flatViewStrPtr("current")},
	}
	table, err := unit.BuildTable(messages)
	if err != nil {
		t.Fatal(err)
	}
	if table.Len() < 2 {
		t.Fatalf("units = %d, want at least 2", table.Len())
	}
	if table.IDs[0] == table.LegacyIDs[0] {
		t.Fatal("test requires the new identity format to differ from the legacy format")
	}
	legacy := make([]flatledger.Hash, table.Len())
	for i, id := range table.LegacyIDs {
		hash, ok := flatledger.FromIdentity(id)
		if !ok {
			t.Fatalf("legacy identity %q is not a hash", id)
		}
		legacy[i] = hash
	}
	oldBlock := flatledger.NewBlock([]flatledger.Hash{legacy[0]}, legacy[1], "old summary", 1)
	store := newFlatStore(nil, nil)
	store.load([]flatledger.Block{oldBlock})
	session, err := newFlatSession(messages, store, imgtokens.BillingPixels, 0)
	if err != nil {
		t.Fatal(err)
	}
	view := session.View()
	if len(view.Blocks) != 1 {
		t.Fatalf("matched blocks = %d, want 1", len(view.Blocks))
	}
	if got := view.Blocks[0].Block.ID(); got != oldBlock.ID() {
		t.Fatalf("matched block id = %x, want legacy id %x", got, oldBlock.ID())
	}
}
