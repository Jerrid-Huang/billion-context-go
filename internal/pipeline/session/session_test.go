package session

import (
	"context"
	"strings"
	"testing"

	"billioncontext/internal/pipeline/ledger"
	"billioncontext/internal/pipeline/protocol/openai"
	"billioncontext/internal/pipeline/rematch"
	"billioncontext/internal/pipeline/store"
)

func TestSessionCompressRematchDecompressDelete(t *testing.T) {
	body := []byte("{\"model\":\"x\",\"messages\":[{\"role\":\"user\",\"content\":\"hello\"},{\"role\":\"assistant\",\"content\":\"world\"},{\"role\":\"user\",\"content\":\"next\"}]}")
	proto, err := openai.Parse(body)
	if err != nil {
		t.Fatal(err)
	}
	st := store.New(nil, nil)
	mgr := rematch.New()
	s := New(proto, st, mgr, "system prompt")
	if err := s.Match(); err != nil {
		t.Fatal(err)
	}
	if s.Rematch() {
		t.Fatal("fresh session must not request rematch")
	}
	if _, err := s.Compress(context.Background(), "m0", "m1", "summary"); err != nil {
		t.Fatal(err)
	}
	if !s.Rematch() {
		t.Fatal("compress did not request rematch")
	}
	if err := s.Match(); err != nil {
		t.Fatal(err)
	}
	if len(s.View.Blocks) != 1 || s.View.Blocks[0].Number != 0 {
		t.Fatalf("view blocks = %#v", s.View.Blocks)
	}
	if _, err := s.Compress(context.Background(), "m2", "", "bad"); err == nil {
		t.Fatal("compressing newest user unit must fail")
	}
	if _, err := s.Decompress(0); err != nil {
		t.Fatal(err)
	}
	if len(s.Appendix) < 3 {
		t.Fatalf("appendix = %#v", s.Appendix)
	}
	out, err := s.Render()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(out), "summary") || !strings.Contains(string(out), "b0 content:") {
		t.Fatalf("render missing summary/appendix: %s", out)
	}
	if _, err := s.Delete(context.Background(), 0); err != nil {
		t.Fatal(err)
	}
	if !s.Rematch() {
		t.Fatal("delete did not request rematch")
	}
	if _, ok := st.Lookup(s.View.Blocks[0].Block.ID()); ok {
		t.Fatal("deleted block still stored")
	}
	if err := s.Match(); err != nil {
		t.Fatal(err)
	}
	if len(s.View.Blocks) != 0 || len(s.View.Hunits) != 3 {
		t.Fatalf("post-delete view blocks=%d hunits=%d", len(s.View.Blocks), len(s.View.Hunits))
	}
	s.Cleanup()
}

func TestSessionRepeatedBlockOccurrenceNumbersDecompressDelete(t *testing.T) {
	body := []byte("{\"model\":\"x\",\"messages\":[{\"role\":\"user\",\"content\":\"A\"},{\"role\":\"assistant\",\"content\":\"B\"},{\"role\":\"user\",\"content\":\"A\"},{\"role\":\"assistant\",\"content\":\"B\"},{\"role\":\"user\",\"content\":\"C\"}]}")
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
	if _, err := s.Compress(context.Background(), "m0", "m1", "pair"); err != nil {
		t.Fatal(err)
	}
	if err := s.Match(); err != nil {
		t.Fatal(err)
	}
	if len(s.View.Blocks) != 2 {
		t.Fatalf("view blocks = %#v", s.View.Blocks)
	}
	first, second := s.View.Blocks[0], s.View.Blocks[1]
	if first.Number != 0 || second.Number != 1 {
		t.Fatalf("numbers = %d, %d", first.Number, second.Number)
	}
	if first.Block.ID() != second.Block.ID() {
		firstID, secondID := first.Block.ID(), second.Block.ID()
		t.Fatalf("occurrences of same block have different ids: %x / %x", firstID[:4], secondID[:4])
	}
	if len(first.Units) != 2 || first.Units[0] != 0 || first.Units[1] != 1 || len(second.Units) != 2 || second.Units[0] != 2 || second.Units[1] != 3 {
		t.Fatalf("occurrence units = %v / %v", first.Units, second.Units)
	}
	if el, ok := s.View.ElementOfRef("b0"); !ok || el != 0 {
		t.Fatalf("b0 = %d,%v", el, ok)
	}
	if el, ok := s.View.ElementOfRef("b1"); !ok || el != 1 {
		t.Fatalf("b1 = %d,%v", el, ok)
	}
	if _, err := s.Compress(context.Background(), "b0", "m4", "bad"); err == nil {
		t.Fatal("range spanning newest user must be rejected")
	}
	section, err := s.Decompress(1)
	if err != nil {
		t.Fatal(err)
	}
	if len(section) != 3 || section[0].Parts[0].Text != "b1 content:" {
		t.Fatalf("decompressed section = %#v", section)
	}
	if _, ok := st.Lookup(second.Block.ID()); !ok {
		t.Fatal("block missing before delete")
	}
	if _, err := s.Delete(context.Background(), 1); err != nil {
		t.Fatal(err)
	}
	if !s.Rematch() {
		t.Fatal("delete did not request rematch")
	}
	if _, ok := st.Lookup(second.Block.ID()); ok {
		t.Fatal("deleted block still stored")
	}
	if err := s.Match(); err != nil {
		t.Fatal(err)
	}
	if len(s.View.Blocks) != 0 || len(s.View.VisibleUnits) != 5 || s.View.UnitElementAt[4] < 0 || s.View.LastUserUnit != 4 {
		t.Fatalf("post-delete view blocks=%d visible=%v unitAt4=%d lastUser=%d", len(s.View.Blocks), s.View.VisibleUnits, s.View.UnitElementAt[4], s.View.LastUserUnit)
	}
	s.Cleanup()
}

func TestSessionLatestUserSegmentedCompress(t *testing.T) {
	body := []byte("{\"model\":\"x\",\"messages\":[{\"role\":\"user\",\"content\":\"one\"},{\"role\":\"assistant\",\"content\":\"two\"},{\"role\":\"user\",\"content\":\"three\"},{\"role\":\"assistant\",\"content\":\"four\"}]}")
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
	if s.View.LastUserUnit != 2 || s.View.UnitElementAt[2] < 0 {
		t.Fatalf("newest user not visible: last=%d at=%v", s.View.LastUserUnit, s.View.UnitElementAt)
	}
	s.BeginBatch()
	if _, err := s.Compress(context.Background(), "m0", "m1", "prefix"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Compress(context.Background(), "m3", "", "suffix"); err != nil {
		t.Fatalf("suffix compress failed: %v", err)
	}
	s.EndBatch()
	if err := s.Match(); err != nil {
		t.Fatal(err)
	}
	if len(s.View.Blocks) != 2 {
		t.Fatalf("blocks = %#v", s.View.Blocks)
	}
	if s.View.UnitElementAt[2] < 0 || !strings.Contains(s.View.Messages[1].Render.Tag, "m2</acp>") {
		t.Fatalf("newest user hidden: at=%v messages=%#v", s.View.UnitElementAt[2], s.View.Messages)
	}
	if _, err := s.Compress(context.Background(), "b0", "b1", "span"); err == nil {
		t.Fatal("compress spanning newest user must fail")
	}
	s.Cleanup()
}

func TestSessionHiddenUnitHashRemapNotifies(t *testing.T) {
	mainBody := []byte("{\"model\":\"x\",\"messages\":[{\"role\":\"user\",\"content\":\"A\"},{\"role\":\"assistant\",\"content\":\"B\"},{\"role\":\"user\",\"content\":\"C\"}]}")
	p1, err := openai.Parse(mainBody)
	if err != nil {
		t.Fatal(err)
	}
	st := store.New(nil, nil)
	mgr := rematch.New()
	creator := New(p1, st, mgr, "sys")
	if err := creator.Match(); err != nil {
		t.Fatal(err)
	}
	if _, err := creator.Compress(context.Background(), "m0", "m1", "ab"); err != nil {
		t.Fatal(err)
	}
	p2, err := openai.Parse(mainBody)
	if err != nil {
		t.Fatal(err)
	}
	s2 := New(p2, st, mgr, "sys")
	if err := s2.Match(); err != nil {
		t.Fatal(err)
	}
	if len(s2.View.Blocks) != 1 {
		t.Fatalf("s2 blocks = %#v", s2.View.Blocks)
	}
	if s2.Rematch() {
		t.Fatal("fresh match unexpectedly has rematch set")
	}
	thirdBody := []byte("{\"model\":\"x\",\"messages\":[{\"role\":\"user\",\"content\":\"A\"},{\"role\":\"assistant\",\"content\":\"X\"},{\"role\":\"user\",\"content\":\"Y\"},{\"role\":\"assistant\",\"content\":\"B\"}]}")
	p3, err := openai.Parse(thirdBody)
	if err != nil {
		t.Fatal(err)
	}
	s3 := New(p3, st, mgr, "sys")
	if err := s3.Match(); err != nil {
		t.Fatal(err)
	}
	if _, err := s3.Compress(context.Background(), "m0", "m1", "ax"); err != nil {
		t.Fatal(err)
	}
	if !s2.Rematch() {
		t.Fatal("compress covering a hidden unit hash did not notify the block-matching request")
	}
	creator.Cleanup()
	s2.Cleanup()
	s3.Cleanup()
}

func TestSessionMatchPropagatesDuplicateTailError(t *testing.T) {
	var last ledger.Hash
	last[31] = 1
	blockA := ledger.NewBlock(nil, last, "a")
	blockB := ledger.NewBlock(nil, last, "b")
	st := store.New(nil, []ledger.Block{blockA, blockB})
	body := []byte("{\"model\":\"x\",\"messages\":[{\"role\":\"user\",\"content\":\"hello\"}]}")
	proto, err := openai.Parse(body)
	if err != nil {
		t.Fatal(err)
	}
	s := New(proto, st, rematch.New(), "sys")
	if err := s.Match(); err == nil || !strings.Contains(err.Error(), "duplicate last_id") {
		t.Fatalf("Match error = %v", err)
	}
}

func TestSessionCompressRejectsDuplicateTail(t *testing.T) {
	body := []byte("{\"model\":\"x\",\"messages\":[{\"role\":\"user\",\"content\":\"A\"},{\"role\":\"assistant\",\"content\":\"B\"},{\"role\":\"user\",\"content\":\"C\"},{\"role\":\"assistant\",\"content\":\"B\"},{\"role\":\"user\",\"content\":\"D\"}]}")
	proto, err := openai.Parse(body)
	if err != nil {
		t.Fatal(err)
	}
	st := store.New(nil, nil)
	s := New(proto, st, rematch.New(), "sys")
	if err := s.Match(); err != nil {
		t.Fatal(err)
	}
	s.BeginBatch()
	if _, err := s.Compress(context.Background(), "m0", "m1", "first"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Compress(context.Background(), "m2", "m3", "second"); err == nil || !strings.Contains(err.Error(), "duplicate last id") {
		t.Fatalf("duplicate tail compress error = %v", err)
	}
	s.EndBatch()
}

func TestSessionDeleteRequiresDecompress(t *testing.T) {
	body := []byte(`{"model":"x","messages":[{"role":"user","content":"A"},{"role":"assistant","content":"B"},{"role":"user","content":"C"},{"role":"assistant","content":"D"},{"role":"user","content":"E"}]}`)
	proto, err := openai.Parse(body)
	if err != nil {
		t.Fatal(err)
	}
	s := New(proto, store.New(nil, nil), rematch.New(), "sys")
	if err := s.Match(); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Compress(context.Background(), "m0", "m1", "child"); err != nil {
		t.Fatal(err)
	}
	if err := s.Match(); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Delete(context.Background(), 0); err == nil || !strings.Contains(err.Error(), "not been decompressed") {
		t.Fatalf("delete without decompress error = %v", err)
	}
	if _, err := s.Decompress(0); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Delete(context.Background(), 0); err != nil {
		t.Fatalf("delete after decompress: %v", err)
	}
}
