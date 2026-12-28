package server

import (
	"testing"

	"billioncontext/internal/pipeline"
	"billioncontext/internal/pipeline/protocol/anthropic"
	"billioncontext/internal/pipeline/protocol/google"
	"billioncontext/internal/pipeline/protocol/openai"
	"billioncontext/internal/pipeline/protocol/responses"
	"billioncontext/internal/pipeline/view"
)

func TestUnitImagesParsedPerProtocol(t *testing.T) {
	t.Run("openai", func(t *testing.T) {
		req, err := openai.Parse([]byte(`{"messages":[
			{"role":"user","content":[{"type":"text","text":"a"},{"type":"image_url","image_url":{"url":"https://example.test/a.png"}},{"type":"image_url","image_url":"https://example.test/b.png"}]},
			{"role":"assistant","content":"ok"},
			{"role":"user","content":"next"}
		]}`))
		if err != nil {
			t.Fatal(err)
		}
		if got := req.Hunits()[0].Unit.Images; got != 2 {
			t.Fatalf("openai images = %d, want 2", got)
		}
	})
	t.Run("anthropic", func(t *testing.T) {
		req, err := anthropic.Parse([]byte(`{"messages":[
			{"role":"user","content":[{"type":"text","text":"a"},{"type":"image","source":{"type":"url","url":"https://example.test/a.png"}},{"type":"image","source":{"type":"url","url":"https://example.test/b.png"}}]},
			{"role":"assistant","content":"ok"},
			{"role":"user","content":"next"}
		]}`))
		if err != nil {
			t.Fatal(err)
		}
		if got := req.Hunits()[0].Unit.Images; got != 2 {
			t.Fatalf("anthropic images = %d, want 2", got)
		}
	})
	t.Run("google", func(t *testing.T) {
		req, err := google.Parse([]byte(`{"contents":[
			{"role":"user","parts":[{"text":"a"},{"inlineData":{"mimeType":"image/png","data":"aGVsbG8="}},{"fileData":{"fileUri":"https://example.test/b.png"}}]},
			{"role":"model","parts":[{"text":"ok"}]},
			{"role":"user","parts":[{"text":"next"}]}
		]}`))
		if err != nil {
			t.Fatal(err)
		}
		if got := req.Hunits()[0].Unit.Images; got != 2 {
			t.Fatalf("google images = %d, want 2", got)
		}
	})
	t.Run("responses", func(t *testing.T) {
		req, err := responses.Parse([]byte(`{"input":[
			{"type":"message","role":"user","content":[{"type":"input_text","text":"a"},{"type":"input_image","image_url":"https://example.test/a.png"},{"type":"input_image","image_url":"https://example.test/b.png"}]},
			{"type":"message","role":"assistant","content":"ok"},
			{"type":"message","role":"user","content":"next"}
		]}`))
		if err != nil {
			t.Fatal(err)
		}
		if got := req.Hunits()[0].Unit.Images; got != 2 {
			t.Fatalf("responses images = %d, want 2", got)
		}
	})
}

func TestSplitPipelineWindowsRespectsUnitImageCount(t *testing.T) {
	v := view.View{
		Hunits: []pipeline.Hunit{
			{Unit: &pipeline.Unit{Body: &pipeline.CoreMessage{Role: "user"}, Images: 2}},
			{Unit: &pipeline.Unit{Body: &pipeline.CoreMessage{Role: "assistant"}, Images: 1}},
			{Unit: &pipeline.Unit{Body: &pipeline.CoreMessage{Role: "user"}, Images: 3}},
		},
		Elements: []view.Element{{Unit: 0}, {Unit: 1}, {Unit: 2}},
	}
	windows := splitPipelineOverflowWindows(v, 0, len(v.Elements), 100000, 2, 0, "openai")
	if len(windows) != 3 {
		t.Fatalf("windows = %d, want 3", len(windows))
	}
	for i, want := range []pipelineOverflowWindow{{start: 0, count: 1}, {start: 1, count: 2}, {start: 2, count: 3}} {
		if windows[i].start != want.start || windows[i].count != want.count {
			t.Fatalf("window %d = %d..%d, want %d..%d", i, windows[i].start, windows[i].count, want.start, want.count)
		}
	}
	v.Elements = append(v.Elements, view.Element{Unit: -1, Block: 0})
	v.Blocks = []view.BlockView{{Element: 3, Units: []int{0, 1, 2}}}
	if got := pipelineElementImages(v, 3); got != 0 {
		t.Fatalf("compressed block images = %d, want 0", got)
	}
}
