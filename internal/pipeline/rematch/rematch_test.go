package rematch

import "testing"

func h(b byte) [32]byte { var out [32]byte; out[31] = b; return out }

func TestRematchLifecycle(t *testing.T) {
	m := New()
	a, b := &Request{}, &Request{}
	m.StartMatch(a)
	m.MapUnitHashes(a, [][32]byte{h(1), h(2)})
	m.RegisterMatch(a, h(10), [][32]byte{h(11)})
	m.StartMatch(b)
	m.MapUnitHashes(b, [][32]byte{h(3)})
	m.RegisterMatch(b, h(20), nil)
	m.Compress([][32]byte{h(1)}, [][32]byte{h(11)})
	if !a.Rematch() || b.Rematch() {
		t.Fatalf("after compress a=%v b=%v", a.Rematch(), b.Rematch())
	}
	m.StartMatch(a)
	if a.Rematch() {
		t.Fatal("StartMatch must reset rematch")
	}
	m.Delete(h(10))
	if a.Rematch() {
		t.Fatal("StartMatch must clear old block mappings")
	}
	m.StartMatch(a)
	m.RegisterMatch(a, h(30), [][32]byte{h(31)})
	m.Delete(h(31))
	if !a.Rematch() {
		t.Fatal("nested block delete must notify parent match")
	}
	m.StartMatch(a)
	m.RegisterMatch(a, h(30), nil)
	m.Compress(nil, [][32]byte{h(30)})
	if !a.Rematch() {
		t.Fatal("direct block compress must notify")
	}
	m.StartMatch(a)
	m.Cleanup(a)
	m.Delete(h(30))
	if a.Rematch() {
		t.Fatal("cleaned request must not be notified")
	}
}
