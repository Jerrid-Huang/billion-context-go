package server

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"billioncontext/internal/core"
	"billioncontext/internal/imgtokens"
)

func TestImageLimitCountAndGuard(t *testing.T) {
	messages := []core.CoreMessage{
		{ID: "parts", Role: core.RoleTool, ContentType: core.ContentToolResult, ContentParts: []core.ContentPart{
			{Kind: core.ContentPartText, Text: "text"},
			{Kind: core.ContentPartImage, ImageSeed: "sha256:a"},
			{Kind: core.ContentPartImage, ImageSeed: "sha256:b"},
		}},
		{ID: "image", Role: core.RoleUser, ContentType: core.ContentText, ImagePart: true},
		{ID: "has", Role: core.RoleUser, ContentType: core.ContentText, HasImage: true, MediaSeeds: []string{"a", "b", "c"}},
		{ID: "text", Role: core.RoleUser, ContentType: core.ContentText, Text: flatViewStrPtr("plain")},
	}
	if got, want := countImages(messages), 6; got != want {
		t.Fatalf("countImages = %d, want %d", got, want)
	}
	if (&preparedTurn{Messages: messages}).overImageLimit() {
		t.Fatal("six images must not be over the ten-image limit")
	}
	heavy := make([]core.CoreMessage, maxRequestImages+1)
	for i := range heavy {
		heavy[i] = core.CoreMessage{ID: fmt.Sprintf("img-%d", i), Role: core.RoleUser, ContentType: core.ContentText, ImagePart: true}
	}
	if !(&preparedTurn{Messages: heavy}).overImageLimit() {
		t.Fatal("eleven images did not report overImageLimit")
	}
}

func TestFoldEmergencyStopsWhenImagesAtLimit(t *testing.T) {
	messages := make([]core.CoreMessage, 0, 25)
	for i := 0; i < 12; i++ {
		messages = append(messages,
			core.CoreMessage{ID: fmt.Sprintf("img%d", i), Role: core.RoleUser, ContentType: core.ContentText, Text: flatViewStrPtr("[image]"), ImagePart: true, ImageBase64: "aGVsbG8="},
			core.CoreMessage{ID: fmt.Sprintf("a%d", i), Role: core.RoleAssistant, ContentType: core.ContentText, Text: flatViewStrPtr(fmt.Sprintf("reply %d", i))},
		)
	}
	messages = append(messages, core.CoreMessage{ID: "cur", Role: core.RoleUser, ContentType: core.ContentText, Text: flatViewStrPtr("current")})

	store := newFlatStore(nil, nil)
	session, err := newFlatSession(messages, store, imgtokens.BillingPixels, 0)
	if err != nil {
		t.Fatal(err)
	}
	s := &Server{flatStore: store, logf: func(string, ...any) {}}
	turn := s.flatTurnFromSession("scope", "lane", messages, 0, session, nil)
	if got := turn.imageCount(); got != 12 {
		t.Fatalf("initial images = %d, want 12", got)
	}
	if !turn.overImageLimit() {
		t.Fatal("initial view should be over the image limit")
	}

	windows := splitOverflowWindows(turn.Messages, turn.Compressible, 0, turn.ProtectedAt, overflowChunkBudget(2048), 0)
	if len(windows) < 2 {
		t.Fatalf("windows = %d, want multiple windows after image cap", len(windows))
	}
	for _, w := range windows {
		if got := countImages(turn.Messages[w.start:w.count]); got > maxRequestImages {
			t.Fatalf("window %d..%d carries %d images, want <= %d", w.start, w.count, got, maxRequestImages)
		}
	}

	fullCalled := false
	lane := foldLane{
		name: "fake",
		full: func(*preparedTurn, int, int, string) ([]byte, error) {
			fullCalled = true
			return nil, fmt.Errorf("full-context probe should not run after image-limit stop")
		},
		window: func(turn *preparedTurn, start, maxCount, budget int, feedback string) (int, []byte, error) {
			return maxCount, []byte(fmt.Sprintf("%d", start)), nil
		},
		post: func(_ *http.Request, body []byte) (int, []byte, error) {
			if string(body) == "0" {
				return 200, []byte("m00000–m00018\ncompact summary"), nil
			}
			return 200, []byte("NONE"), nil
		},
		answer: func(body []byte) (string, error) { return string(body), nil },
	}

	req := httptest.NewRequest("POST", "http://example.com", nil)
	committed, err := s.foldEmergency(req, turn, lane, 4096)
	if err != nil {
		t.Fatalf("foldEmergency: %v", err)
	}
	if committed == 0 {
		t.Fatal("foldEmergency committed no ranges")
	}
	if got := turn.imageCount(); got > maxRequestImages {
		t.Fatalf("images after fold = %d, want <= %d", got, maxRequestImages)
	}
	if fullCalled {
		t.Fatal("full-context probe ran after the image-limit end condition was met")
	}
}
