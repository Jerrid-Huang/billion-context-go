package session

import (
	"context"
	"strings"
	"testing"

	"billioncontext/internal/pipeline/protocol/openai"
	"billioncontext/internal/pipeline/rematch"
	"billioncontext/internal/pipeline/store"
)

func TestSessionEmergencyRangesUseOneSnapshotWithoutRematch(t *testing.T) {
	body := []byte(`{"model":"x","messages":[{"role":"user","content":"one"},{"role":"assistant","content":"two"},{"role":"user","content":"three"},{"role":"assistant","content":"four"},{"role":"user","content":"five"}]}`)
	proto, err := openai.Parse(body)
	if err != nil {
		t.Fatal(err)
	}
	st := store.New(nil, nil)
	mgr := rematch.New()
	s := New(proto, st, mgr, "sys")
	if err := s.Match(); err != nil {
		t.Fatal(err)
	}
	if s.Rematch() {
		t.Fatal("fresh session must not request rematch")
	}
	committed, err := s.CompressEmergencyRanges(context.Background(), []EmergencyRange{
		{StartRef: "m0", EndRef: "m1", Summary: "first pair"},
		{StartRef: "m2", EndRef: "m3", Summary: "second pair"},
	})
	if err != nil || committed != 2 {
		t.Fatalf("committed=%d err=%v want 2/nil", committed, err)
	}
	if s.Rematch() {
		t.Fatal("emergency compression must not notify rematch")
	}
	if len(s.View.Blocks) != 2 || len(s.View.Elements) != 3 {
		t.Fatalf("view blocks=%d elements=%d want 2/3", len(s.View.Blocks), len(s.View.Elements))
	}
	for _, unit := range []int{0, 1, 2, 3} {
		if s.View.UnitElementAt[unit] != -1 {
			t.Fatalf("unit %d still visible at element %d", unit, s.View.UnitElementAt[unit])
		}
	}
	if el, ok := s.View.ElementOfRef("m4"); !ok || el != 2 {
		t.Fatalf("m4 element = %d,%v want 2,true", el, ok)
	}
	if _, ok := s.View.ElementOfRef("m3"); ok {
		t.Fatal("folded unit m3 still resolves as visible")
	}
	if len(st.Snapshot()) != 2 {
		t.Fatalf("stored blocks=%d want 2", len(st.Snapshot()))
	}
	out, err := s.Render()
	if err != nil {
		t.Fatal(err)
	}
	text := string(out)
	if !strings.Contains(text, "first pair") || !strings.Contains(text, "second pair") || !strings.Contains(text, "five") {
		t.Fatalf("render lost summaries or protected user: %s", text)
	}

	committed, err = s.CompressEmergencyRanges(context.Background(), []EmergencyRange{
		{StartRef: "b0", Summary: "nested"},
	})
	if err != nil || committed != 1 {
		t.Fatalf("nested committed=%d err=%v want 1/nil", committed, err)
	}
	if s.Rematch() {
		t.Fatal("nested emergency compression must not notify rematch")
	}
	if len(s.View.Blocks) != 2 || len(s.View.Blocks[0].Units) != 2 {
		t.Fatalf("nested view blocks=%d first units=%v", len(s.View.Blocks), s.View.Blocks[0].Units)
	}
	if s.View.Blocks[0].Block.LastID == s.View.Blocks[1].Block.LastID {
		t.Fatal("nested block reused the sibling tail")
	}
}

func TestSessionEmergencyRangesRejectLastUserAndOverlap(t *testing.T) {
	body := []byte(`{"model":"x","messages":[{"role":"user","content":"one"},{"role":"assistant","content":"two"},{"role":"user","content":"three"},{"role":"assistant","content":"four"},{"role":"user","content":"five"}]}`)
	proto, err := openai.Parse(body)
	if err != nil {
		t.Fatal(err)
	}
	s := New(proto, store.New(nil, nil), rematch.New(), "sys")
	if err := s.Match(); err != nil {
		t.Fatal(err)
	}
	committed, err := s.CompressEmergencyRanges(context.Background(), []EmergencyRange{
		{StartRef: "m0", EndRef: "m1", Summary: "ok"},
		{StartRef: "m1", EndRef: "m2", Summary: "overlap"},
		{StartRef: "m2", EndRef: "m4", Summary: "includes newest user"},
	})
	if committed != 1 {
		t.Fatalf("committed=%d want 1", committed)
	}
	if err == nil || !strings.Contains(err.Error(), "overlaps") {
		t.Fatalf("err=%v want overlap error", err)
	}
}

func TestSessionEmergencyRangesRematchAndReuseExistingTail(t *testing.T) {
	body := []byte(`{"model":"x","messages":[{"role":"user","content":"one"},{"role":"assistant","content":"two"},{"role":"user","content":"three"}]}`)
	proto, err := openai.Parse(body)
	if err != nil {
		t.Fatal(err)
	}
	st := store.New(nil, nil)
	mgr := rematch.New()
	first := New(proto, st, mgr, "sys")
	if err := first.Match(); err != nil {
		t.Fatal(err)
	}
	stale := New(proto, st, mgr, "sys")
	if err := stale.Match(); err != nil {
		t.Fatal(err)
	}
	rangeSpec := []EmergencyRange{{StartRef: "m0", EndRef: "m1", Summary: "pair"}}
	if committed, err := first.CompressEmergencyRanges(context.Background(), rangeSpec); err != nil || committed != 1 {
		t.Fatalf("first committed=%d err=%v want 1/nil", committed, err)
	}
	if len(st.Snapshot()) != 1 {
		t.Fatalf("stored blocks=%d want 1", len(st.Snapshot()))
	}
	// The second session still has its pre-compression view. Re-applying the
	// same range must recognize the existing block instead of attempting a
	// duplicate tail, then rebuild its view from the ledger.
	committed, err := stale.CompressEmergencyRanges(context.Background(), rangeSpec)
	if err != nil || committed != 1 {
		t.Fatalf("stale committed=%d err=%v want 1/nil", committed, err)
	}
	if len(st.Snapshot()) != 1 {
		t.Fatalf("stored blocks=%d want 1 after stale apply", len(st.Snapshot()))
	}
	if _, ok := stale.View.ElementOfRef("m0"); ok {
		t.Fatal("m0 remained visible after rematch")
	}
	if el, ok := stale.View.ElementOfRef("m2"); !ok || el != 1 {
		t.Fatalf("m2 element=%d,%v want 1,true", el, ok)
	}
	out, err := stale.Render()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(out), "pair") {
		t.Fatalf("rematched render missing summary: %s", out)
	}
}
