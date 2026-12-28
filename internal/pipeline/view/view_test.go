package view

import (
	"fmt"
	"strings"
	"testing"

	"billioncontext/internal/pipeline"
	"billioncontext/internal/pipeline/ledger"
)

func testHunit(role, text string, h ledger.Hash) pipeline.Hunit {
	body := &pipeline.CoreMessage{Role: role, Type: pipeline.MessageTypeMessage, Parts: []pipeline.ContentPart{{Raw: []byte(text)}}}
	return pipeline.Hunit{Unit: &pipeline.Unit{Body: body}, Hash: h}
}

func testHash(b byte) ledger.Hash {
	var x ledger.Hash
	x[31] = b
	return x
}

func mustBuild(t *testing.T, hunits []pipeline.Hunit, tail []pipeline.CoreMessage, blocks []ledger.Block, numbering *Numbering, opts ...Option) View {
	t.Helper()
	led, err := ledger.New(blocks)
	if err != nil {
		t.Fatal(err)
	}
	v, err := Build(hunits, tail, led, numbering, opts...)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

func TestViewSplitsAroundNewestUser(t *testing.T) {
	h := testHash
	hunits := []pipeline.Hunit{
		testHunit("user", "one", h(1)),
		testHunit("assistant", "two", h(2)),
		testHunit("user", "three", h(3)),
		testHunit("assistant", "four", h(4)),
	}
	prefix := ledger.NewBlock([]ledger.Hash{h(1)}, h(2), "prefix")
	suffix := ledger.NewBlock(nil, h(4), "suffix")
	v := mustBuild(t, hunits, nil, []ledger.Block{prefix, suffix}, NewNumbering())
	if v.LastUserUnit != 2 {
		t.Fatalf("last user unit = %d", v.LastUserUnit)
	}
	if len(v.Blocks) != 2 {
		t.Fatalf("blocks = %#v", v.Blocks)
	}
	if v.Blocks[0].Number != 0 || v.Blocks[0].Element != 0 || len(v.Blocks[0].Units) != 2 || v.Blocks[0].Units[0] != 0 || v.Blocks[0].Units[1] != 1 {
		t.Fatalf("prefix block = %#v", v.Blocks[0])
	}
	if v.Blocks[1].Number != 1 || v.Blocks[1].Element != 2 || len(v.Blocks[1].Units) != 1 || v.Blocks[1].Units[0] != 3 {
		t.Fatalf("suffix block = %#v", v.Blocks[1])
	}
	if len(v.Elements) != 3 || v.Elements[1].Unit != 2 || v.UnitElementAt[2] != 1 {
		t.Fatalf("elements = %#v unitElementAt=%v", v.Elements, v.UnitElementAt)
	}
	if len(v.Messages) != 3 {
		t.Fatalf("messages = %#v", v.Messages)
	}
	if !strings.Contains(v.Messages[0].Render.Tag, "b0</acp>") {
		t.Fatalf("prefix tag = %q", v.Messages[0].Render.Tag)
	}
	if !strings.Contains(v.Messages[1].Render.Tag, "m2</acp>") {
		t.Fatalf("newest user tag = %q", v.Messages[1].Render.Tag)
	}
	if !strings.Contains(v.Messages[2].Render.Tag, "b1</acp>") {
		t.Fatalf("suffix tag = %q", v.Messages[2].Render.Tag)
	}
	if el, ok := v.ElementOfRef("b0"); !ok || el != 0 {
		t.Fatalf("b0 = %d,%v", el, ok)
	}
	if el, ok := v.ElementOfRef("b1"); !ok || el != 2 {
		t.Fatalf("b1 = %d,%v", el, ok)
	}
	if el, ok := v.ElementOfRef("m2"); !ok || el != 1 {
		t.Fatalf("m2 = %d,%v", el, ok)
	}
	if _, ok := v.ElementOfRef("m0"); ok {
		t.Fatal("hidden prefix unit resolved")
	}
}

func TestViewBlockCrossingNewestUserDoesNotMatch(t *testing.T) {
	h := testHash
	hunits := []pipeline.Hunit{
		testHunit("user", "one", h(1)),
		testHunit("assistant", "two", h(2)),
		testHunit("user", "three", h(3)),
		testHunit("assistant", "four", h(4)),
	}
	for _, block := range []ledger.Block{
		ledger.NewBlock([]ledger.Hash{h(1), h(2), h(3)}, h(4), "crossing"),
		ledger.NewBlock([]ledger.Hash{h(1), h(2)}, h(3), "ending at newest user"),
	} {
		v := mustBuild(t, hunits, nil, []ledger.Block{block}, NewNumbering())
		if len(v.Blocks) != 0 {
			t.Fatalf("block %q matched across newest user: %#v", block.Summary, v.Blocks)
		}
		if v.LastUserUnit != 2 || v.UnitElementAt[2] < 0 {
			t.Fatalf("newest user hidden: last=%d at=%v", v.LastUserUnit, v.UnitElementAt)
		}
		if len(v.VisibleUnits) != len(hunits) {
			t.Fatalf("visible units = %v", v.VisibleUnits)
		}
		if !strings.Contains(v.Messages[2].Render.Tag, "m2</acp>") {
			t.Fatalf("newest user tag = %q", v.Messages[2].Render.Tag)
		}
	}
}

func TestViewNestedHitsReserveNumbers(t *testing.T) {
	h := testHash
	hunits := []pipeline.Hunit{
		testHunit("user", "one", h(1)),
		testHunit("assistant", "two", h(2)),
		testHunit("user", "three", h(3)),
		testHunit("user", "newest", h(4)),
	}
	child := ledger.NewBlock([]ledger.Hash{h(1)}, h(2), "child")
	parent := ledger.NewBlock([]ledger.Hash{child.ID()}, h(3), "parent")
	v := mustBuild(t, hunits, nil, []ledger.Block{child, parent}, NewNumbering())
	if len(v.Blocks) != 1 {
		t.Fatalf("blocks = %#v", v.Blocks)
	}
	if v.Blocks[0].Number != 1 || v.Blocks[0].Element != 0 || v.Blocks[0].Block.ID() != parent.ID() {
		t.Fatalf("parent block = %#v", v.Blocks[0])
	}
	if v.MatchedBlocks != 1 || v.CoveredUnits != 3 {
		t.Fatalf("matched=%d covered=%d", v.MatchedBlocks, v.CoveredUnits)
	}
	if _, ok := v.ElementOfRef("b0"); ok {
		t.Fatal("hidden child block number resolved")
	}
	if el, ok := v.ElementOfRef("b1"); !ok || el != 0 {
		t.Fatalf("b1 = %d,%v", el, ok)
	}
	if len(v.Messages) != 2 || !strings.Contains(v.Messages[0].Render.Tag, "b1</acp>") || !strings.Contains(v.Messages[1].Render.Tag, "m3</acp>") {
		t.Fatalf("messages = %#v", v.Messages)
	}
}

func TestViewRepeatedBlockOccurrenceGetsDistinctNumbers(t *testing.T) {
	h := testHash
	hunits := []pipeline.Hunit{
		testHunit("assistant", "one", h(1)),
		testHunit("assistant", "two", h(2)),
		testHunit("assistant", "one", h(1)),
		testHunit("assistant", "two", h(2)),
	}
	block := ledger.NewBlock([]ledger.Hash{h(1)}, h(2), "pair")
	numbering := NewNumbering()
	v := mustBuild(t, hunits, nil, []ledger.Block{block}, numbering)
	if v.LastUserUnit != -1 {
		t.Fatalf("last user unit = %d", v.LastUserUnit)
	}
	if len(v.Blocks) != 2 || v.Blocks[0].Block.ID() != block.ID() || v.Blocks[1].Block.ID() != block.ID() {
		t.Fatalf("blocks = %#v", v.Blocks)
	}
	if v.Blocks[0].Number != 0 || v.Blocks[1].Number != 1 {
		t.Fatalf("numbers = %d,%d", v.Blocks[0].Number, v.Blocks[1].Number)
	}
	if len(v.Blocks[0].Units) != 2 || v.Blocks[0].Units[0] != 0 || v.Blocks[0].Units[1] != 1 {
		t.Fatalf("first occurrence units = %v", v.Blocks[0].Units)
	}
	if len(v.Blocks[1].Units) != 2 || v.Blocks[1].Units[0] != 2 || v.Blocks[1].Units[1] != 3 {
		t.Fatalf("second occurrence units = %v", v.Blocks[1].Units)
	}
	if el, ok := v.ElementOfRef("b0"); !ok || el != 0 {
		t.Fatalf("b0 = %d,%v", el, ok)
	}
	if el, ok := v.ElementOfRef("b1"); !ok || el != 1 {
		t.Fatalf("b1 = %d,%v", el, ok)
	}
	if len(v.Messages) != 2 || !strings.Contains(v.Messages[0].Render.Tag, "b0</acp>") || !strings.Contains(v.Messages[1].Render.Tag, "b1</acp>") {
		t.Fatalf("messages = %#v", v.Messages)
	}
	// Re-matching the same request keeps each occurrence's number.
	v2 := mustBuild(t, hunits, nil, []ledger.Block{block}, numbering)
	if len(v2.Blocks) != 2 || v2.Blocks[0].Number != 0 || v2.Blocks[1].Number != 1 {
		t.Fatalf("rematch blocks = %#v", v2.Blocks)
	}
}

func TestViewSameBlockAcrossPrefixAndSuffixGetsDistinctNumbers(t *testing.T) {
	h := testHash
	hunits := []pipeline.Hunit{
		testHunit("assistant", "one", h(1)),
		testHunit("assistant", "two", h(2)),
		testHunit("user", "newest", h(3)),
		testHunit("assistant", "one", h(1)),
		testHunit("assistant", "two", h(2)),
	}
	block := ledger.NewBlock([]ledger.Hash{h(1)}, h(2), "pair")
	v := mustBuild(t, hunits, nil, []ledger.Block{block}, NewNumbering())
	if len(v.Blocks) != 2 || v.Blocks[0].Number != 0 || v.Blocks[1].Number != 1 {
		t.Fatalf("blocks = %#v", v.Blocks)
	}
	if len(v.Blocks[0].Units) != 2 || v.Blocks[0].Units[0] != 0 || len(v.Blocks[1].Units) != 2 || v.Blocks[1].Units[0] != 3 {
		t.Fatalf("occurrence units = %v / %v", v.Blocks[0].Units, v.Blocks[1].Units)
	}
	if len(v.Elements) != 3 || v.Elements[1].Unit != 2 {
		t.Fatalf("elements = %#v", v.Elements)
	}
}

func TestElementOfRefRejectsNonStrictRefs(t *testing.T) {
	h := testHash
	hunits := []pipeline.Hunit{
		testHunit("user", "one", h(1)),
		testHunit("user", "newest", h(2)),
	}
	v := mustBuild(t, hunits, nil, nil, NewNumbering())
	if el, ok := v.ElementOfRef("m0"); !ok || el != 0 {
		t.Fatalf("m0 = %d,%v", el, ok)
	}
	if el, ok := v.ElementOfRef("m1"); !ok || el != 1 {
		t.Fatalf("m1 = %d,%v", el, ok)
	}
	bad := []string{
		"", "m", "b", "m-1", "m+1", "m 0", " m0", "m0 ", "M0", "B0",
		"m0x", "m1x", "m0.0", "0", "1", "x0", "mm0", "m--1", "m0\n",
		"b-1", "b1x", "b 1", "M", "m184467440737095516160", "b999999999999999999999999",
	}
	for _, ref := range bad {
		if el, ok := v.ElementOfRef(ref); ok {
			t.Fatalf("ElementOfRef(%q) = %d, true; want false", ref, el)
		}
	}
	if _, ok := v.ElementOfRef("m2"); ok {
		t.Fatal("out-of-range m2 resolved")
	}
	if _, ok := v.ElementOfRef("b0"); ok {
		t.Fatal("missing block b0 resolved")
	}
}

func TestViewMatchCallbackOrderAndNested(t *testing.T) {
	h := testHash
	hunits := []pipeline.Hunit{
		testHunit("user", "one", h(1)),
		testHunit("assistant", "two", h(2)),
		testHunit("user", "three", h(3)),
		testHunit("user", "newest", h(4)),
	}
	child := ledger.NewBlock([]ledger.Hash{h(1)}, h(2), "child")
	parent := ledger.NewBlock([]ledger.Hash{child.ID()}, h(3), "parent")
	var events []string
	childID := child.ID()
	_ = mustBuild(t, hunits, nil, []ledger.Block{child, parent}, NewNumbering(), WithOnMatch(func(block ledger.Block, nested []ledger.Hash) {
		entry := block.Summary
		for _, id := range nested {
			entry += "+" + fmt.Sprintf("%x", id[:2])
		}
		events = append(events, entry)
	}))
	if len(events) != 2 {
		t.Fatalf("events = %v", events)
	}
	if events[0] != "child" {
		t.Fatalf("first event = %q", events[0])
	}
	wantParent := "parent+" + fmt.Sprintf("%x", childID[:2])
	if events[1] != wantParent {
		t.Fatalf("second event = %q, want %q", events[1], wantParent)
	}
}

func TestViewVisibleUnitTagsAndTailReasoning(t *testing.T) {
	h := testHash
	hunits := []pipeline.Hunit{testHunit("user", "hi", h(1)), testHunit("assistant", "yo", h(2))}
	tail := []pipeline.CoreMessage{{Role: "assistant", Type: pipeline.MessageTypeReasoning, Parts: []pipeline.ContentPart{{Raw: []byte("{\"type\":\"reasoning\"}")}}}}
	v := mustBuild(t, hunits, tail, nil, NewNumbering())
	if len(v.Messages) != 3 {
		t.Fatalf("messages = %d: %#v", len(v.Messages), v.Messages)
	}
	if !strings.Contains(v.Messages[0].Render.Tag, "m0</acp>") {
		t.Fatalf("user tag = %q", v.Messages[0].Render.Tag)
	}
	if v.Messages[1].Render.Tag != "" {
		t.Fatalf("assistant tag = %q", v.Messages[1].Render.Tag)
	}
	if v.Messages[2].UnitOf != -1 || v.Messages[2].Render.Type != pipeline.MessageTypeReasoning {
		t.Fatalf("tail = %#v", v.Messages[2])
	}
}
