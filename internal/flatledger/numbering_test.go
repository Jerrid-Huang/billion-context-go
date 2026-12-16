package flatledger

import "testing"

func numberingHash(b byte) Hash {
	var h Hash
	h[0] = b
	return h
}

func TestMatchRecordsNestedEventsInDiscoveryOrder(t *testing.T) {
	h1, h2, h3 := numberingHash(1), numberingHash(2), numberingHash(3)
	child := NewBlock([]Hash{h1}, h2, nil, Hash{}, "child", 1)
	parent := NewBlock([]Hash{child.ID()}, h3, nil, Hash{}, "parent", 1)
	ledger := New([]Block{child, parent})

	result := ledger.Render([]Hash{h1, h2, h3}, nil)
	if len(result.Hits) != 2 {
		t.Fatalf("hits = %d, want child then parent", len(result.Hits))
	}
	if result.Hits[0].Block.ID() != child.ID() || result.Hits[1].Block.ID() != parent.ID() {
		first, second := result.Hits[0].Block.ID(), result.Hits[1].Block.ID()
		t.Fatalf("hits order = %x, %x; want child, parent", first[:2], second[:2])
	}
	if len(result.Output) != 1 || result.Output[0] != parent.ID() {
		t.Fatalf("visible output = %v, want only parent", result.Output)
	}
	if len(result.Origins) != 1 || result.Origins[0] != 1 {
		t.Fatalf("origins = %v, want parent hit 1", result.Origins)
	}
}

func TestRenderDeadParentKeepsChildMatchOrigin(t *testing.T) {
	h1, h2, h3 := numberingHash(11), numberingHash(12), numberingHash(13)
	child := NewBlock([]Hash{h1}, h2, nil, Hash{}, "child", 1)
	parent := NewBlock([]Hash{child.ID()}, h3, nil, Hash{}, "parent", 1)
	parent.Alive = false
	ledger := New([]Block{child, parent})

	result := ledger.Render([]Hash{h1, h2, h3}, nil)
	if len(result.Hits) != 2 || result.Hits[0].Block.ID() != child.ID() || result.Hits[1].Block.ID() != parent.ID() {
		t.Fatalf("hits = %#v, want child then dead parent", result.Hits)
	}
	if len(result.Output) != 2 || result.Output[0] != child.ID() || result.Output[1] != h3 {
		t.Fatalf("visible output = %v, want expanded child and raw unit", result.Output)
	}
	wantOrigins := []int{0, -1}
	for i := range wantOrigins {
		if result.Origins[i] != wantOrigins[i] {
			t.Fatalf("origins = %v, want %v", result.Origins, wantOrigins)
		}
	}
}

func TestRepeatedBlockMatchHasDistinctEvents(t *testing.T) {
	h1, h2 := numberingHash(21), numberingHash(22)
	block := NewBlock([]Hash{h1}, h2, nil, Hash{}, "repeat", 1)
	ledger := New([]Block{block})

	result := ledger.Match([]Hash{h1, h2, h1, h2}, nil)
	if len(result.Hits) != 2 || result.Hits[0].Block.ID() != block.ID() || result.Hits[1].Block.ID() != block.ID() {
		t.Fatalf("hits = %#v, want two match events", result.Hits)
	}
	if len(result.Origins) != 2 || result.Origins[0] != 0 || result.Origins[1] != 1 {
		t.Fatalf("origins = %v, want [0 1]", result.Origins)
	}
}
