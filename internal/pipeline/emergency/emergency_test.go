package emergency

import "testing"

func TestPrefixMarkAndCheck(t *testing.T) {
	m := New()
	h := make([][32]byte, 9)
	for i := range h {
		h[i][0] = byte(i + 1)
	}
	if m.Check(h) {
		t.Fatal("empty marker set reported marked")
	}
	tok := m.Mark(h)
	if len(tok.hashes) != 4 {
		t.Fatalf("marked hashes = %d, want powers 1,2,4,8", len(tok.hashes))
	}
	if !m.Check(h) {
		t.Fatal("check did not find marked prefix for 9 hunits")
	}
	if got, want := m.Check(h[:1]), true; got != want {
		t.Fatalf("single-hunit check = %v, want %v", got, want)
	}
	m.Clear(tok)
	if m.Check(h) {
		t.Fatal("cleared marker still reported marked")
	}
}

func TestCheckUsesStrictTwoThirdsPrefix(t *testing.T) {
	m := New()
	h := make([][32]byte, 6)
	for i := range h {
		h[i][0] = byte(i + 1)
	}
	// Only the prefix of 4 is marked; for 6 hunits the largest power strictly
	// below 2/3*6=4 is 2, so Check must be false.
	m.mu.Lock()
	m.marks[PrefixHash(h, 4)] = 1
	m.mu.Unlock()
	if m.Check(h) {
		t.Fatal("check matched prefix 4 for 6 hunits, want largest power < 4 = 2")
	}
	// For 7 hunits (2/3*7=4.66) the probed prefix is 4.
	h7 := append(h, [32]byte{99})
	if !m.Check(h7) {
		t.Fatal("check did not match prefix 4 for 7 hunits")
	}
}

func TestNestedMarkRefCount(t *testing.T) {
	m := New()
	h := make([][32]byte, 2)
	t1 := m.Mark(h)
	t2 := m.Mark(h)
	m.Clear(t1)
	if !m.Check(h) {
		t.Fatal("clear of first owner cleared shared marker")
	}
	m.Clear(t2)
	if m.Check(h) {
		t.Fatal("marker still present after all owners cleared")
	}
}
