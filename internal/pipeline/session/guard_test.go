package session

import (
	"context"
	"errors"
	"testing"

	"billioncontext/internal/pipeline/protocol/openai"
	"billioncontext/internal/pipeline/rematch"
	"billioncontext/internal/pipeline/store"
)

func TestSessionPreQueryRematchGuard(t *testing.T) {
	body := []byte(`{"model":"x","messages":[{"role":"user","content":"one"},{"role":"assistant","content":"two"},{"role":"user","content":"three"},{"role":"assistant","content":"four"},{"role":"user","content":"five"}]}`)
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
	if _, err := s1.Compress(context.Background(), "m0", "m1", "child"); err != nil {
		t.Fatal(err)
	}
	if !s2.Rematch() {
		t.Fatal("second request did not receive rematch notification")
	}
	if _, err := s2.Compress(context.Background(), "m2", "m3", "stale"); !errors.Is(err, ErrRematchRequired) {
		t.Fatalf("Compress before rematch error = %v, want ErrRematchRequired", err)
	}
	if _, err := s2.Delete(context.Background(), 0); !errors.Is(err, ErrRematchRequired) {
		t.Fatalf("Delete before rematch error = %v, want ErrRematchRequired", err)
	}
	if _, err := s2.Decompress(0); !errors.Is(err, ErrRematchRequired) {
		t.Fatalf("Decompress before rematch error = %v, want ErrRematchRequired", err)
	}
	if !s2.Rematch() {
		t.Fatal("read-only decompress cleared rematch flag")
	}
	if err := s2.Match(); err != nil {
		t.Fatal(err)
	}
	if s2.Rematch() {
		t.Fatal("Match did not reset rematch")
	}
	if _, err := s2.Compress(context.Background(), "m2", "m3", "fresh"); err != nil {
		t.Fatalf("Compress after rematch: %v", err)
	}
	s1.Cleanup()
	s2.Cleanup()
}

func TestSessionDecompressGuardedBeforeBlockRead(t *testing.T) {
	body := []byte(`{"model":"x","messages":[{"role":"user","content":"one"},{"role":"assistant","content":"two"},{"role":"user","content":"three"},{"role":"assistant","content":"four"},{"role":"user","content":"five"}]}`)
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
	if _, err := s1.Compress(context.Background(), "m0", "m1", "child"); err != nil {
		t.Fatal(err)
	}
	if err := s1.Match(); err != nil {
		t.Fatal(err)
	}
	if err := s2.Match(); err != nil {
		t.Fatal(err)
	}
	if len(s2.View.Blocks) != 1 || s2.View.Blocks[0].Number != 0 {
		t.Fatalf("s2 blocks = %#v, want b0", s2.View.Blocks)
	}
	if s2.Rematch() {
		t.Fatal("fresh s2 match unexpectedly has rematch set")
	}
	if _, err := s1.Compress(context.Background(), "m2", "m3", "sibling"); err != nil {
		t.Fatal(err)
	}
	if !s2.Rematch() {
		t.Fatal("sibling compress did not mark s2 for rematch")
	}
	if _, err := s2.Decompress(0); !errors.Is(err, ErrRematchRequired) {
		t.Fatalf("Decompress with stale visible block error = %v, want ErrRematchRequired", err)
	}
	if len(s2.Appendix) != 0 {
		t.Fatalf("guarded decompress appended appendix: %#v", s2.Appendix)
	}
	if !s2.Rematch() {
		t.Fatal("guarded decompress cleared rematch flag")
	}
	if err := s2.Match(); err != nil {
		t.Fatal(err)
	}
	if s2.Rematch() {
		t.Fatal("Match did not reset rematch")
	}
	if _, err := s2.Decompress(0); err != nil {
		t.Fatalf("Decompress after rematch: %v", err)
	}
	s1.Cleanup()
	s2.Cleanup()
}
