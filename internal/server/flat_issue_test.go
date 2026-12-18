package server

import (
	"bytes"
	"context"
	"encoding/base64"
	"sort"
	"testing"

	"billioncontext/internal/core"
	"billioncontext/internal/flatledger"
	"billioncontext/internal/imgtokens"
)

func TestFlatStoreSnapshotOrderIsDeterministic(t *testing.T) {
	store := newFlatStore(nil, nil)
	blocks := make([]flatledger.Block, 0, 64)
	for i := 0; i < 64; i++ {
		blocks = append(blocks, flatledger.NewBlock(nil, flatledger.Hash{byte(i + 1)}, "summary", 1))
	}
	store.load(blocks)
	want := make([]flatledger.Hash, len(blocks))
	for i := range blocks {
		want[i] = blocks[i].ID()
	}
	sort.Slice(want, func(i, j int) bool {
		return bytes.Compare(want[i][:], want[j][:]) < 0
	})
	for attempt := 0; attempt < 20; attempt++ {
		got := store.snapshot()
		if len(got) != len(want) {
			t.Fatalf("snapshot len = %d, want %d", len(got), len(want))
		}
		for i := range got {
			if got[i].ID() != want[i] {
				t.Fatalf("snapshot[%d] id = %x, want %x", i, got[i].ID(), want[i])
			}
		}
	}
}

func TestFoldedImageLeavesNoFixedTokenOverhead(t *testing.T) {
	image := base64.StdEncoding.EncodeToString([]byte("image bytes"))
	messages := []core.CoreMessage{
		{ID: "img", Role: core.RoleUser, ContentType: core.ContentText, Text: flatViewStrPtr("[image]"), ImagePart: true, ImageBase64: image, ImageWidth: 2048, ImageHeight: 2048, ImageMediaType: "image/png"},
		{ID: "a1", Role: core.RoleAssistant, ContentType: core.ContentText, Text: flatViewStrPtr("reply one")},
		{ID: "u2", Role: core.RoleUser, ContentType: core.ContentText, Text: flatViewStrPtr("middle user")},
		{ID: "a2", Role: core.RoleAssistant, ContentType: core.ContentText, Text: flatViewStrPtr("reply two")},
		{ID: "u3", Role: core.RoleUser, ContentType: core.ContentText, Text: flatViewStrPtr("current user")},
	}
	store := newFlatStore(nil, nil)
	session, err := newFlatSession(messages, store, imgtokens.BillingPixels, 0)
	if err != nil {
		t.Fatal(err)
	}
	s := &Server{flatStore: store, logf: func(string, ...any) {}}
	s.contextTarget.Store(1000)
	before := s.flatTurnFromSession("scope", "lane", messages, 0, session, nil)
	if before.TokenCount < 1000 {
		t.Fatalf("initial tokens = %d, want >= 1000 with image", before.TokenCount)
	}
	if s.nudgeText(before) == "" {
		t.Fatal("expected a context nudge for the image-heavy view")
	}
	if _, _, err := session.Compress(context.Background(), "m00000", "m00001", "compact summary"); err != nil {
		t.Fatal(err)
	}
	after := s.flatTurnFromSession("scope", "lane", messages, 0, session, nil)
	if after.TokenCount >= 1000 {
		t.Fatalf("folded tokens = %d, want < 1000 once the image is folded", after.TokenCount)
	}
	if got := s.nudgeText(after); got != "" {
		t.Fatalf("nudge after folding the image = %q, want empty", got)
	}
	if after.overContext() {
		t.Fatal("folded small view triggered the request-length emergency guard")
	}
}
