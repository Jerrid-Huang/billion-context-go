package ledger

import (
	"strings"
	"testing"
)

func h(b byte) Hash {
	var out Hash
	out[31] = b
	return out
}

func newTestLedger(t *testing.T, blocks []Block) *Ledger {
	t.Helper()
	led, err := New(blocks)
	if err != nil {
		t.Fatal(err)
	}
	return led
}

func TestMatchNestedAndDeleteExpansion(t *testing.T) {
	child := NewBlock([]Hash{h(1)}, h(2), "child")
	parent := NewBlock([]Hash{child.ID()}, h(3), "parent")
	led := newTestLedger(t, []Block{child, parent})
	res := led.Match([]Hash{h(1), h(2), h(3)})
	if len(res.Output) != 1 || res.Output[0] != parent.ID() {
		t.Fatalf("output = %#v", res.Output)
	}
	if len(res.Hits) != 2 || res.Spans[0] != 3 {
		t.Fatalf("hits=%d spans=%v", len(res.Hits), res.Spans)
	}
	remaining, deleted, ok := ExpandDelete([]Block{child, parent}, child.ID())
	if !ok || deleted.ID() != child.ID() || len(remaining) != 1 {
		t.Fatalf("delete ok=%v remaining=%d", ok, len(remaining))
	}
	p := remaining[0]
	if p.ID() != parent.ID() || p.Summary != "parent" || len(p.Units) != 2 || p.Units[0] != h(1) || p.Units[1] != h(2) || p.LastID != h(3) {
		t.Fatalf("expanded parent = %#v", p)
	}

	tailChild := NewBlock([]Hash{h(4)}, h(5), "tail child")
	tailParent := NewBlock([]Hash{h(6)}, tailChild.ID(), "tail parent")
	remaining, _, ok = ExpandDelete([]Block{tailChild, tailParent}, tailChild.ID())
	if !ok || len(remaining) != 1 {
		t.Fatalf("tail delete ok=%v remaining=%d", ok, len(remaining))
	}
	tp := remaining[0]
	if len(tp.Units) != 2 || tp.Units[0] != h(6) || tp.Units[1] != h(4) || tp.LastID != h(5) {
		t.Fatalf("tail expanded parent = %#v", tp)
	}

	repeatParent := NewBlock([]Hash{child.ID(), h(7), child.ID()}, h(8), "repeat parent")
	remaining, _, ok = ExpandDelete([]Block{child, repeatParent}, child.ID())
	if !ok || len(remaining) != 1 {
		t.Fatalf("repeat delete ok=%v remaining=%d", ok, len(remaining))
	}
	rp := remaining[0]
	want := []Hash{h(1), h(2), h(7), h(1), h(2)}
	if len(rp.Units) != len(want) || rp.LastID != h(8) {
		t.Fatalf("repeat expanded = %#v", rp)
	}
	for i := range want {
		if rp.Units[i] != want[i] {
			t.Fatalf("repeat unit %d = %v", i, rp.Units[i])
		}
	}
}

func TestNewRejectsDuplicateLastIDAndBlockID(t *testing.T) {
	a := Block{Units: nil, LastID: h(9), Summary: "a", IDValue: h(20)}
	b := Block{Units: nil, LastID: h(9), Summary: "b", IDValue: h(21)}
	if _, err := New([]Block{a, b}); err == nil || !strings.Contains(err.Error(), "duplicate last_id") {
		t.Fatalf("duplicate last id error = %v", err)
	}
	c := Block{Units: nil, LastID: h(10), Summary: "c", IDValue: h(20)}
	if _, err := New([]Block{a, c}); err == nil || !strings.Contains(err.Error(), "duplicate block id") {
		t.Fatalf("duplicate block id error = %v", err)
	}
	led := newTestLedger(t, []Block{a})
	if got, ok, err := led.LastIDOwner(h(9)); err != nil || !ok || got.ID() != a.ID() {
		t.Fatalf("owner = %v, %v, %v", got.ID(), ok, err)
	}
	if _, ok, err := led.LastIDOwner(h(99)); err != nil || ok {
		t.Fatalf("missing owner ok=%v err=%v", ok, err)
	}
}

func TestLastIDOwnerReportsDuplicateAmbiguity(t *testing.T) {
	a := Block{LastID: h(9), IDValue: h(20)}
	b := Block{LastID: h(9), IDValue: h(21)}
	led := &Ledger{
		byLastID: map[Hash][]Block{h(9): {a, b}},
		byID:     map[Hash]Block{a.ID(): a, b.ID(): b},
	}
	if _, ok, err := led.LastIDOwner(h(9)); err == nil || ok || !strings.Contains(err.Error(), "duplicate last_id") {
		t.Fatalf("owner ok=%v err=%v", ok, err)
	}
}

func TestMatchCallbackOrderAndNestedBlocks(t *testing.T) {
	child := NewBlock([]Hash{h(1)}, h(2), "child")
	parent := NewBlock([]Hash{child.ID()}, h(3), "parent")
	led := newTestLedger(t, []Block{child, parent})
	var events []MatchEvent
	res := led.Match([]Hash{h(1), h(2), h(3)}, WithOnMatch(func(ev MatchEvent) {
		events = append(events, ev)
	}))
	if len(res.Hits) != 2 || len(events) != 2 {
		t.Fatalf("hits=%d events=%d", len(res.Hits), len(events))
	}
	if events[0].Block.ID() != child.ID() || len(events[0].Nested) != 0 {
		t.Fatalf("first event = %#v", events[0])
	}
	if events[1].Block.ID() != parent.ID() || len(events[1].Nested) != 1 || events[1].Nested[0] != child.ID() {
		t.Fatalf("second event = %#v", events[1])
	}
}

func TestMatchCallbackRepeatedBlockOccurrence(t *testing.T) {
	block := NewBlock([]Hash{h(1)}, h(2), "pair")
	led := newTestLedger(t, []Block{block})
	var events []MatchEvent
	res := led.Match([]Hash{h(1), h(2), h(1), h(2)}, WithOnMatch(func(ev MatchEvent) {
		events = append(events, ev)
	}))
	if len(res.Output) != 2 || res.Output[0] != block.ID() || res.Output[1] != block.ID() {
		t.Fatalf("output = %#v", res.Output)
	}
	if len(res.Origins) != 2 || res.Origins[0] != 0 || res.Origins[1] != 1 {
		t.Fatalf("origins = %v", res.Origins)
	}
	if len(events) != 2 || events[0].Block.ID() != block.ID() || events[1].Block.ID() != block.ID() {
		t.Fatalf("events = %#v", events)
	}
}

func TestMatchDeepNestingHasNoSilentDepthCap(t *testing.T) {
	const depth = 100
	blocks := make([]Block, 0, depth+1)
	chain := NewBlock(nil, h(1), "b0")
	blocks = append(blocks, chain)
	for i := 1; i < depth; i++ {
		next := NewBlock([]Hash{chain.ID()}, h(byte(i+1)), "chain")
		blocks = append(blocks, next)
		chain = next
	}
	bigUnits := make([]Hash, 0, depth)
	for i := 0; i < depth; i++ {
		bigUnits = append(bigUnits, h(byte(i+1)))
	}
	big := NewBlock(bigUnits, h(byte(depth+1)), "big")
	blocks = append(blocks, big)
	led := newTestLedger(t, blocks)
	input := make([]Hash, 0, depth+1)
	for i := 0; i <= depth; i++ {
		input = append(input, h(byte(i+1)))
	}
	res := led.Match(input)
	if len(res.Output) != 1 || res.Output[0] != big.ID() {
		t.Fatalf("deep match output = %d elements, got %x want %x", len(res.Output), res.Output, big.ID())
	}
	if len(res.Spans) != 1 || res.Spans[0] != depth+1 {
		t.Fatalf("deep match spans = %v", res.Spans)
	}
	if len(res.Hits) == 0 || res.Hits[len(res.Hits)-1].Block.ID() != big.ID() {
		t.Fatalf("deep match hits = %d, last = %x", len(res.Hits), res.Hits[len(res.Hits)-1].Block.ID())
	}
}
