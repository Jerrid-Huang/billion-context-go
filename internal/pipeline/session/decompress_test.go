package session

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"billioncontext/internal/pipeline/protocol"
	newanthropic "billioncontext/internal/pipeline/protocol/anthropic"
	newgoogle "billioncontext/internal/pipeline/protocol/google"
	newopenai "billioncontext/internal/pipeline/protocol/openai"
	newresponses "billioncontext/internal/pipeline/protocol/responses"
	"billioncontext/internal/pipeline/rematch"
	"billioncontext/internal/pipeline/store"
)

type decompressProtocolCase struct {
	name   string
	body   string
	parse  func([]byte) (protocol.Request, error)
	images []string
}

func decompressProtocolCases() []decompressProtocolCase {
	return []decompressProtocolCase{
		{
			name:   "openai",
			body:   `{"model":"x","messages":[{"role":"user","content":[{"type":"text","text":"look"},{"type":"image_url","image_url":{"url":"data:image/png;base64,aGVsbG8="}},{"type":"image_url","image_url":{"url":"https://example.test/a.png"}}]},{"role":"assistant","content":"reply"},{"role":"user","content":"next"}]}`,
			parse:  func(b []byte) (protocol.Request, error) { return newopenai.Parse(b) },
			images: []string{`"image_url"`, "data:image/png;base64,aGVsbG8=", "https://example.test/a.png"},
		},
		{
			name:   "anthropic",
			body:   `{"model":"x","max_tokens":16,"messages":[{"role":"user","content":[{"type":"text","text":"look"},{"type":"image","source":{"type":"base64","media_type":"image/png","data":"aGVsbG8="}},{"type":"image","source":{"type":"url","url":"https://example.test/a.png"}}]},{"role":"assistant","content":"reply"},{"role":"user","content":"next"}]}`,
			parse:  func(b []byte) (protocol.Request, error) { return newanthropic.Parse(b) },
			images: []string{`"type":"image"`, `"source"`, "aGVsbG8=", "https://example.test/a.png"},
		},
		{
			name:   "google",
			body:   `{"contents":[{"role":"user","parts":[{"text":"look"},{"inlineData":{"mimeType":"image/png","data":"aGVsbG8="}},{"fileData":{"mimeType":"image/png","fileUri":"https://example.test/a.png"}}]},{"role":"model","parts":[{"text":"reply"}]},{"role":"user","parts":[{"text":"next"}]}]}`,
			parse:  func(b []byte) (protocol.Request, error) { return newgoogle.Parse(b) },
			images: []string{`"inlineData"`, "aGVsbG8=", "https://example.test/a.png"},
		},
		{
			name:   "responses",
			body:   `{"model":"x","input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"look"},{"type":"input_image","image_url":"data:image/png;base64,aGVsbG8="},{"type":"input_image","image_url":"https://example.test/a.png"}]},{"type":"message","role":"assistant","content":[{"type":"output_text","text":"reply"}]},{"type":"message","role":"user","content":"next"}]}`,
			parse:  func(b []byte) (protocol.Request, error) { return newresponses.Parse(b) },
			images: []string{`"input_image"`, "data:image/png;base64,aGVsbG8=", "https://example.test/a.png"},
		},
	}
}

func decodedRawStrings(t *testing.T, messages []protocol.RenderMessage) []string {
	t.Helper()
	var out []string
	for _, message := range messages {
		for _, part := range message.Parts {
			if len(part.Raw) == 0 {
				continue
			}
			raw := string(part.Raw)
			if strings.HasPrefix(raw, `"content":`) {
				raw = strings.TrimPrefix(raw, `"content":`)
			}
			var text string
			if err := json.Unmarshal([]byte(raw), &text); err == nil {
				out = append(out, text)
			}
		}
	}
	return out
}

func TestSessionDecompressUsesProtocolRenderFormat(t *testing.T) {
	for _, tc := range decompressProtocolCases() {
		t.Run(tc.name, func(t *testing.T) {
			proto, err := tc.parse([]byte(tc.body))
			if err != nil {
				t.Fatalf("parse: %v", err)
			}
			s := New(proto, store.New(nil, nil), rematch.New(), "sys")
			if err := s.Match(); err != nil {
				t.Fatal(err)
			}
			if len(s.View.Hunits) < 3 {
				t.Fatalf("hunits = %d, want at least 3", len(s.View.Hunits))
			}
			if _, err := s.Compress(context.Background(), "m0", "m1", "summary text"); err != nil {
				t.Fatalf("compress: %v", err)
			}
			if err := s.Match(); err != nil {
				t.Fatal(err)
			}
			section, err := s.Decompress(0)
			if err != nil {
				t.Fatalf("decompress: %v", err)
			}
			if s.Rematch() {
				t.Fatal("decompress must not request rematch")
			}
			if got := len(s.Store.Snapshot()); got != 1 {
				t.Fatalf("decompress changed the ledger: %d blocks", got)
			}
			if len(section) < 2 || len(section[0].Parts) != 1 || section[0].Parts[0].Text != "b0 content:" {
				t.Fatalf("decompress section = %#v", section)
			}
			out, err := s.Render()
			if err != nil {
				t.Fatalf("render: %v", err)
			}
			text := string(out)
			for _, want := range append([]string{"[Compressed conversation section]", "summary text"}, tc.images...) {
				if !strings.Contains(text, want) {
					t.Fatalf("rendered %s body lost %q: %s", tc.name, want, text)
				}
			}
			if _, err := tc.parse(out); err != nil {
				t.Fatalf("decompressed render is not valid %s protocol: %v\n%s", tc.name, err, text)
			}
			s.Cleanup()
		})
	}
}

func TestSessionDecompressAccumulatesAndResetsNextRequest(t *testing.T) {
	body := []byte(`{"model":"x","messages":[{"role":"user","content":[{"type":"text","text":"look"},{"type":"image_url","image_url":{"url":"data:image/png;base64,aGVsbG8="}}]},{"role":"assistant","content":"reply"},{"role":"user","content":"next"}]}`)
	proto, err := newopenai.Parse(body)
	if err != nil {
		t.Fatal(err)
	}
	st := store.New(nil, nil)
	mgr := rematch.New()
	s := New(proto, st, mgr, "sys")
	if err := s.Match(); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Compress(context.Background(), "m0", "m1", "summary"); err != nil {
		t.Fatal(err)
	}
	if err := s.Match(); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Decompress(0); err != nil {
		t.Fatal(err)
	}
	first := len(s.Appendix)
	if _, err := s.Decompress(0); err != nil {
		t.Fatal(err)
	}
	if len(s.Appendix) <= first {
		t.Fatalf("repeated decompress did not accumulate: %d -> %d", first, len(s.Appendix))
	}
	out, err := s.Render()
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Count(string(out), "b0 content:"); got != 2 {
		t.Fatalf("repeated decompress headers = %d, want 2: %s", got, out)
	}
	if got := strings.Count(string(out), "aGVsbG8="); got != 2 {
		t.Fatalf("repeated decompressed images = %d, want 2: %s", got, out)
	}
	fresh, err := newopenai.Parse(body)
	if err != nil {
		t.Fatal(err)
	}
	next := New(fresh, st, mgr, "sys")
	if len(next.Appendix) != 0 {
		t.Fatalf("new request inherited appendix: %#v", next.Appendix)
	}
	if err := next.Match(); err != nil {
		t.Fatal(err)
	}
	nextOut, err := next.Render()
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(nextOut), "b0 content:") || strings.Contains(string(nextOut), "aGVsbG8=") {
		t.Fatalf("next request still has decompressed content: %s", nextOut)
	}
	if !strings.Contains(string(nextOut), "summary") {
		t.Fatalf("next request lost the compressed block: %s", nextOut)
	}
	if _, err := next.Delete(context.Background(), 0); err == nil || !strings.Contains(err.Error(), "not been decompressed") {
		t.Fatalf("new request delete without decompress error = %v", err)
	}
	s.Cleanup()
	next.Cleanup()
}

func TestSessionDecompressNestedBlocksKeepsSourceOrder(t *testing.T) {
	body := []byte(`{"model":"x","messages":[{"role":"user","content":"one"},{"role":"assistant","content":"two"},{"role":"user","content":"three"},{"role":"assistant","content":"four"},{"role":"user","content":"five"}]}`)
	proto, err := newopenai.Parse(body)
	if err != nil {
		t.Fatal(err)
	}
	s := New(proto, store.New(nil, nil), rematch.New(), "sys")
	if err := s.Match(); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Compress(context.Background(), "m0", "m1", "child summary"); err != nil {
		t.Fatal(err)
	}
	if err := s.Match(); err != nil {
		t.Fatal(err)
	}
	if len(s.View.Blocks) != 1 {
		t.Fatalf("blocks after child = %#v", s.View.Blocks)
	}
	childID := s.View.Blocks[0].Block.ID()
	if _, err := s.Compress(context.Background(), "b0", "m3", "parent summary"); err != nil {
		t.Fatal(err)
	}
	if err := s.Match(); err != nil {
		t.Fatal(err)
	}
	if len(s.View.Blocks) != 1 {
		t.Fatalf("blocks after parent = %#v", s.View.Blocks)
	}
	parent := s.View.Blocks[0]
	if parent.Block.ID() == childID {
		t.Fatal("parent block did not replace child occurrence")
	}
	section, err := s.Decompress(parent.Number)
	if err != nil {
		t.Fatal(err)
	}
	got := decodedRawStrings(t, section[1:])
	want := []string{"one", "two", "three", "four"}
	if len(got) != len(want) {
		t.Fatalf("decompressed source texts = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("decompressed source order = %v, want %v", got, want)
		}
	}
	if strings.Contains(strings.Join(got, "|"), "summary") {
		t.Fatalf("decompress leaked summary text: %v", got)
	}
	s.Cleanup()
}

func TestSessionDecompressKeepsToolCallAndImageResult(t *testing.T) {
	body := []byte(`{"model":"x","messages":[{"role":"user","content":"start"},{"role":"assistant","content":null,"tool_calls":[{"id":"call_1","type":"function","function":{"name":"bash","arguments":"{\"cmd\":\"ls\"}"}}]},{"role":"tool","tool_call_id":"call_1","content":[{"type":"text","text":"out"},{"type":"image_url","image_url":{"url":"data:image/png;base64,aGVsbG8="}}]},{"role":"user","content":"latest"}]}`)
	proto, err := newopenai.Parse(body)
	if err != nil {
		t.Fatal(err)
	}
	s := New(proto, store.New(nil, nil), rematch.New(), "sys")
	if err := s.Match(); err != nil {
		t.Fatal(err)
	}
	if len(s.View.Hunits) != 4 {
		t.Fatalf("hunits = %d, want 4 (content:null message + toolcall)", len(s.View.Hunits))
	}
	if _, err := s.Compress(context.Background(), "m0", "m2", "folded"); err != nil {
		t.Fatal(err)
	}
	if err := s.Match(); err != nil {
		t.Fatal(err)
	}
	section, err := s.Decompress(0)
	if err != nil {
		t.Fatal(err)
	}
	hasCall, hasImage := false, false
	for _, message := range section {
		if message.ToolCall != nil && len(message.ToolCall.Raw) > 0 && strings.Contains(string(message.ToolCall.Raw), "call_1") {
			hasCall = true
		}
		for _, part := range message.Parts {
			raw := string(part.Raw)
			if strings.Contains(raw, "image_url") && strings.Contains(raw, "aGVsbG8=") {
				hasImage = true
			}
		}
	}
	if !hasCall || !hasImage {
		t.Fatalf("decompress lost toolcall/image: call=%v image=%v section=%#v", hasCall, hasImage, section)
	}
	out, err := s.Render()
	if err != nil {
		t.Fatal(err)
	}
	text := string(out)
	for _, want := range []string{`"call_1"`, `"tool_call_id":"call_1"`, "data:image/png;base64,aGVsbG8="} {
		if !strings.Contains(text, want) {
			t.Fatalf("rendered body lost %q: %s", want, text)
		}
	}
	if _, err := newopenai.Parse(out); err != nil {
		t.Fatalf("decompress render is not a valid openai body: %v\n%s", err, text)
	}
	s.Cleanup()
}

func TestSessionDeleteValiditySurvivesRematch(t *testing.T) {
	body := []byte(`{"model":"x","messages":[{"role":"user","content":"A"},{"role":"assistant","content":"B"},{"role":"user","content":"C"}]}`)
	proto, err := newopenai.Parse(body)
	if err != nil {
		t.Fatal(err)
	}
	st := store.New(nil, nil)
	s := New(proto, st, rematch.New(), "sys")
	if err := s.Match(); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Compress(context.Background(), "m0", "m1", "ab"); err != nil {
		t.Fatal(err)
	}
	if err := s.Match(); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Decompress(0); err != nil {
		t.Fatal(err)
	}
	if err := s.Match(); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Delete(context.Background(), 0); err != nil {
		t.Fatalf("delete after rematch: %v", err)
	}
	s.Cleanup()
}
