package session

import (
	"context"
	"testing"

	"billioncontext/internal/pipeline/protocol/openai"
	"billioncontext/internal/pipeline/rematch"
	"billioncontext/internal/pipeline/store"
)

func TestSessionCrossRequestRematch(t *testing.T) {
	body := []byte(`{"model":"x","messages":[{"role":"user","content":"one"},{"role":"assistant","content":"two"},{"role":"user","content":"three"}]}`)
	p1, err := openai.Parse(body)
	if err != nil {
		t.Fatal(err)
	}
	p2, err := openai.Parse(body)
	if err != nil {
		t.Fatal(err)
	}
	st := store.New(nil, nil)
	mgr := rematch.New()
	s1 := New(p1, st, mgr, "sys")
	s2 := New(p2, st, mgr, "sys")
	if err := s1.Match(); err != nil {
		t.Fatal(err)
	}
	if err := s2.Match(); err != nil {
		t.Fatal(err)
	}
	if _, err := s1.Compress(context.Background(), "m0", "m1", "sum"); err != nil {
		t.Fatal(err)
	}
	if !s2.Rematch() {
		t.Fatal("compress did not rematch another request mapped to covered unit hashes")
	}
	if err := s2.Match(); err != nil {
		t.Fatal(err)
	}
	if len(s2.View.Blocks) != 1 || s2.View.Blocks[0].Number != 0 {
		t.Fatalf("s2 blocks = %#v", s2.View.Blocks)
	}
	if _, err := s2.Decompress(0); err != nil {
		t.Fatal(err)
	}
	if _, err := s2.Delete(context.Background(), 0); err != nil {
		t.Fatal(err)
	}
	if !s1.Rematch() {
		t.Fatal("delete did not rematch request mapped to matched block id")
	}
	if err := s1.Match(); err != nil {
		t.Fatal(err)
	}
	if len(s1.View.Blocks) != 0 {
		t.Fatalf("s1 blocks after delete = %#v", s1.View.Blocks)
	}
	s1.Cleanup()
	s2.Cleanup()
}

func TestSessionNestedBlockRematchMapping(t *testing.T) {
	body := []byte(`{"model":"x","messages":[{"role":"user","content":"one"},{"role":"assistant","content":"two"},{"role":"user","content":"three"},{"role":"assistant","content":"four"},{"role":"user","content":"five"}]}`)
	p1, err := openai.Parse(body)
	if err != nil {
		t.Fatal(err)
	}
	st := store.New(nil, nil)
	mgr := rematch.New()
	s1 := New(p1, st, mgr, "sys")
	if err := s1.Match(); err != nil {
		t.Fatal(err)
	}
	if _, err := s1.Compress(context.Background(), "m0", "m1", "child"); err != nil {
		t.Fatal(err)
	}
	if err := s1.Match(); err != nil {
		t.Fatal(err)
	}
	childID := s1.View.Blocks[0].Block.ID()
	if _, err := s1.Compress(context.Background(), "b0", "m3", "parent"); err != nil {
		t.Fatal(err)
	}
	if err := s1.Match(); err != nil {
		t.Fatal(err)
	}
	parentID := s1.View.Blocks[0].Block.ID()
	p2, err := openai.Parse(body)
	if err != nil {
		t.Fatal(err)
	}
	s2 := New(p2, st, mgr, "sys")
	if err := s2.Match(); err != nil {
		t.Fatal(err)
	}
	if len(s2.View.Blocks) != 1 || s2.View.Blocks[0].Block.ID() != parentID {
		t.Fatalf("s2 blocks = %#v, want parent %x", s2.View.Blocks, parentID[:4])
	}
	if s2.Rematch() {
		t.Fatal("fresh nested match unexpectedly set rematch")
	}
	mgr.Delete(childID)
	if !s2.Rematch() {
		t.Fatal("delete of nested child block did not mark parent-matching request for rematch")
	}
	s1.Cleanup()
	s2.Cleanup()
}
