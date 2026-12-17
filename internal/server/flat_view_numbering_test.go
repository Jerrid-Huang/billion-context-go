package server

import (
	"fmt"
	"strings"
	"testing"

	"billioncontext/internal/core"
	"billioncontext/internal/flatledger"
	"billioncontext/internal/unit"
)

func numberingTextMessage(id, text string) core.CoreMessage {
	return core.CoreMessage{ID: id, Role: core.RoleUser, ContentType: core.ContentText, Text: &text}
}

func TestFlatViewNumbersMatchEventsNotVisibleBlocks(t *testing.T) {
	messages := []core.CoreMessage{
		numberingTextMessage("m1", "one"),
		numberingTextMessage("m2", "two"),
		numberingTextMessage("m3", "three"),
	}
	messages[1].Role = core.RoleAssistant
	messages[2].Role = core.RoleUser
	table, err := unit.BuildTable(messages)
	if err != nil {
		t.Fatal(err)
	}
	hashes := make([]flatledger.Hash, table.Len())
	for i, id := range table.IDs {
		hash, ok := flatledger.FromIdentity(id)
		if !ok {
			t.Fatalf("bad identity %q", id)
		}
		hashes[i] = hash
	}
	child := flatledger.NewBlock([]flatledger.Hash{hashes[0]}, hashes[1], nil, flatledger.Hash{}, "child", 1)
	parent := flatledger.NewBlock([]flatledger.Hash{child.ID()}, hashes[2], nil, flatledger.Hash{}, "parent", 1)
	view, err := buildFlatViewClean(messages, flatledger.New([]flatledger.Block{child, parent}), newFlatNumbering())
	if err != nil {
		t.Fatal(err)
	}
	if len(view.Blocks) != 1 {
		t.Fatalf("visible blocks = %d, want only parent", len(view.Blocks))
	}
	if view.Blocks[0].Number != 1 {
		t.Fatalf("parent number = %d, want b1 after nested child reserved b0", view.Blocks[0].Number)
	}
	if len(view.Messages) != 1 || !strings.Contains(view.Messages[0].ACPPrefix, fmt.Sprintf("b%d</acp>", 1)) {
		t.Fatalf("summary tag does not carry reserved number: %#v", view.Messages)
	}
}

func TestFlatViewDeadParentShowsChildMatchNumber(t *testing.T) {
	messages := []core.CoreMessage{
		numberingTextMessage("m1", "one"),
		numberingTextMessage("m2", "two"),
		numberingTextMessage("m3", "three"),
	}
	messages[1].Role = core.RoleAssistant
	messages[2].Role = core.RoleUser
	table, err := unit.BuildTable(messages)
	if err != nil {
		t.Fatal(err)
	}
	hashes := make([]flatledger.Hash, table.Len())
	for i, id := range table.IDs {
		hash, ok := flatledger.FromIdentity(id)
		if !ok {
			t.Fatalf("bad identity %q", id)
		}
		hashes[i] = hash
	}
	child := flatledger.NewBlock([]flatledger.Hash{hashes[0]}, hashes[1], nil, flatledger.Hash{}, "child", 1)
	parent := flatledger.NewBlock([]flatledger.Hash{child.ID()}, hashes[2], nil, flatledger.Hash{}, "parent", 1)
	parent.Alive = false
	view, err := buildFlatViewClean(messages, flatledger.New([]flatledger.Block{child, parent}), newFlatNumbering())
	if err != nil {
		t.Fatal(err)
	}
	if len(view.Blocks) != 1 {
		t.Fatalf("visible blocks = %d, want child only", len(view.Blocks))
	}
	if view.Blocks[0].Number != 0 {
		t.Fatalf("child number = %d, want b0 from its own match event", view.Blocks[0].Number)
	}
}
