package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"billioncontext/internal/jsonkit"
	"billioncontext/internal/pipeline"
	"billioncontext/internal/pipeline/protocol"
	"billioncontext/internal/pipeline/session"
)

func TestPipelineDecompressSchemaRejectsOldParameters(t *testing.T) {
	valid := []struct {
		input string
		want  int
	}{
		{`{"blockId":"b0"}`, 0},
		{`{"blockId":"B3"}`, 3},
	}
	for _, tc := range valid {
		number, err := pipelineDecompressBlock(jsonkit.RawMessage(tc.input))
		if err != nil || number != tc.want {
			t.Fatalf("pipelineDecompressBlock(%s) = %d, %v; want %d, nil", tc.input, number, err, tc.want)
		}
	}
	invalid := []string{
		`{"blockId":"b0","toFile":"/tmp/x"}`,
		`{"blockId":"b0","full":true}`,
		`{"blockId":"b0","imageRef":"b1"}`,
		`{"blockId":0}`,
		`{"blockId":""}`,
		`{}`,
		`[]`,
	}
	for _, input := range invalid {
		if number, err := pipelineDecompressBlock(jsonkit.RawMessage(input)); err == nil {
			t.Fatalf("pipelineDecompressBlock(%s) = %d, nil; want rejection", input, number)
		}
	}
}

func TestPipelineAppendixTextPreservesProtocolImageShapes(t *testing.T) {
	cases := []struct {
		name string
		raw  string
		want string
	}{
		{"openai image_url url", `{"type":"image_url","image_url":{"url":"https://example.test/a.png"}}`, "https://example.test/a.png"},
		{"openai image_url data", `{"type":"image_url","image_url":{"url":"data:image/png;base64,aGVsbG8="}}`, "data:image/png;base64"},
		{"anthropic base64", `{"type":"image","source":{"type":"base64","media_type":"image/png","data":"aGVsbG8="}}`, "aGVsbG8="},
		{"anthropic url", `{"type":"image","source":{"type":"url","url":"https://example.test/u.png"}}`, "https://example.test/u.png"},
		{"google inlineData", `{"inlineData":{"mimeType":"image/png","data":"aGVsbG8="}}`, "aGVsbG8="},
		{"google fileData", `{"fileData":{"mimeType":"image/png","fileUri":"https://example.test/f.png"}}`, "https://example.test/f.png"},
		{"responses input_image", `{"type":"input_image","image_url":"data:image/png;base64,aGVsbG8="}`, "data:image/png;base64"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sess := &session.Session{Appendix: []protocol.RenderMessage{{
				Role: "user",
				Type: pipeline.MessageTypeMessage,
				Parts: []protocol.RenderPart{
					{Raw: []byte(tc.raw)},
				},
			}}}
			text := pipelineAppendixText(sess, 0, 1000)
			if !strings.Contains(text, tc.want) || !strings.Contains(text, "[image") {
				t.Fatalf("appendix text %q lost image shape %s (want %q)", text, tc.raw, tc.want)
			}
		})
	}
}

func TestPipelineSearchContextDoesNotTouchLedger(t *testing.T) {
	transport := &scriptTransport{responses: []string{
		openAIToolResponse(t, "compress", map[string]any{"content": "m0\u2013m1 topic\nsummary text"}),
		openAIToolResponse(t, "search_context", map[string]any{"query": "summary"}),
		openAIFinalResponse,
	}}
	s := newPipelineTestServer(t, transport)
	body := `{"model":"test-model","messages":[{"role":"user","content":"first"},{"role":"assistant","content":"reply"},{"role":"user","content":"second"}]}`
	w := pipelinePost(t, s, "/v1/chat/completions", body)
	if w.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
	}
	if transport.rounds != 3 {
		t.Fatalf("rounds=%d want 3; bodies=%v", transport.rounds, transport.bodies)
	}
	if blocks := s.pipelineStore.Snapshot(); len(blocks) != 1 {
		t.Fatalf("search_context changed ledger: %d blocks", len(blocks))
	}
	final := transport.bodies[2]
	if !strings.Contains(final, "[Compressed conversation section]") {
		t.Fatalf("search_context lost the compressed view: %s", final)
	}
	if !strings.Contains(final, "match(es) for") || !strings.Contains(final, "- b0:") {
		t.Fatalf("search_context result missing from appendix: %s", final)
	}
}

func TestPipelineProxyDecompressPreservesImageAndAccumulates(t *testing.T) {
	transport := &scriptTransport{responses: []string{
		openAIToolResponse(t, "compress", map[string]any{"content": "m0\u2013m1 topic\nsummary text"}),
		openAIToolResponse(t, "decompress", map[string]any{"blockId": "b0"}),
		openAIToolResponse(t, "decompress", map[string]any{"blockId": "b0"}),
		openAIFinalResponse,
		openAIFinalResponse,
	}}
	s := newPipelineTestServer(t, transport)
	body := `{"model":"test-model","messages":[{"role":"user","content":[{"type":"text","text":"look"},{"type":"image_url","image_url":{"url":"data:image/png;base64,aGVsbG8="}}]},{"role":"assistant","content":"reply"},{"role":"user","content":"second"}]}`
	w := pipelinePost(t, s, "/v1/chat/completions", body)
	if w.Code != http.StatusOK {
		t.Fatalf("first status=%d body=%s", w.Code, w.Body.String())
	}
	if transport.rounds != 4 {
		t.Fatalf("first request rounds=%d want 4; bodies=%v", transport.rounds, transport.bodies)
	}
	afterFirst := transport.bodies[2]
	if got := strings.Count(afterFirst, "b0 content:"); got != 1 {
		t.Fatalf("first decompress headers=%d want 1: %s", got, afterFirst)
	}
	if got := strings.Count(afterFirst, "aGVsbG8="); got != 1 {
		t.Fatalf("first decompress images=%d want 1: %s", got, afterFirst)
	}
	for _, want := range []string{"[Compressed conversation section]", "summary text", `"image_url"`, "data:image/png;base64,aGVsbG8="} {
		if !strings.Contains(afterFirst, want) {
			t.Fatalf("first decompress outbound body lost %q: %s", want, afterFirst)
		}
	}
	afterSecond := transport.bodies[3]
	if got := strings.Count(afterSecond, "b0 content:"); got != 2 {
		t.Fatalf("repeated decompress headers=%d want 2: %s", got, afterSecond)
	}
	if got := strings.Count(afterSecond, "aGVsbG8="); got != 2 {
		t.Fatalf("repeated decompress images=%d want 2: %s", got, afterSecond)
	}
	if got := strings.Count(afterSecond, "[Compressed conversation section]"); got != 1 {
		t.Fatalf("repeated decompress summary headers=%d want 1: %s", got, afterSecond)
	}
	if blocks := s.pipelineStore.Snapshot(); len(blocks) != 1 {
		t.Fatalf("proxy decompress changed ledger: %d blocks", len(blocks))
	}
	w2 := pipelinePost(t, s, "/v1/chat/completions", body)
	if w2.Code != http.StatusOK {
		t.Fatalf("second request status=%d body=%s", w2.Code, w2.Body.String())
	}
	if transport.rounds != 5 {
		t.Fatalf("total rounds=%d want 5; bodies=%v", transport.rounds, transport.bodies)
	}
	next := transport.bodies[4]
	if strings.Contains(next, "b0 content:") || strings.Contains(next, "aGVsbG8=") {
		t.Fatalf("next downstream request leaked decompressed appendix: %s", next)
	}
	if !strings.Contains(next, "[Compressed conversation section]") || !strings.Contains(next, "summary text") {
		t.Fatalf("next downstream request lost compressed block: %s", next)
	}
	if !strings.Contains(next, "second") {
		t.Fatalf("next downstream request lost newest user: %s", next)
	}
}

func pluginToolResult(t *testing.T, s *Server, body string) (string, string) {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "http://example.com/__bili/plugin/tool", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	s.ServeManagement(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("plugin tool status=%d body=%s", w.Code, w.Body.String())
	}
	var payload struct {
		Result  string `json:"result"`
		Outcome string `json:"outcome"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &payload); err != nil {
		t.Fatalf("decode plugin tool response: %v: %s", err, w.Body.String())
	}
	return payload.Result, payload.Outcome
}

func TestPipelinePluginDecompressWithImageReceiptNotDuplicated(t *testing.T) {
	transport := &scriptTransport{responses: []string{
		openAIToolResponse(t, "compress", map[string]any{"content": "m0\u2013m1 topic\nsummary text"}),
		openAIFinalResponse,
	}}
	s := newAgentPipelineTestServer(t, transport)
	body := `{"model":"test-model","messages":[{"role":"user","content":[{"type":"text","text":"look"},{"type":"image_url","image_url":{"url":"data:image/png;base64,aGVsbG8="}}]},{"role":"assistant","content":"reply"},{"role":"user","content":"second"}]}`
	w := pipelinePostWithHeaders(t, s, "/v1/chat/completions", body, pluginTestHeaders)
	if w.Code != http.StatusOK {
		t.Fatalf("first status=%d body=%s", w.Code, w.Body.String())
	}
	if s.retainedCount() != 1 {
		t.Fatalf("retained=%d want 1", s.retainedCount())
	}
	result, outcome := pluginToolResult(t, s, `{"conversationId":"conv-1","tool":"compress","args":{"content":"m0\u2013m1 topic\nsummary text"}}`)
	if outcome != "committed" || !strings.Contains(result, "Compressed") {
		t.Fatalf("plugin compress outcome=%q result=%q", outcome, result)
	}
	if blocks := s.pipelineStore.Snapshot(); len(blocks) != 1 {
		t.Fatalf("blocks after plugin compress=%d want 1", len(blocks))
	}
	if w := pipelinePostWithHeaders(t, s, "/v1/chat/completions", body, pluginTestHeaders); w.Code != http.StatusOK {
		t.Fatalf("second request status=%d body=%s", w.Code, w.Body.String())
	}
	p := retainedPipeline(t, s, "conv-1")
	if len(p.View.Blocks) != 1 || p.View.Blocks[0].Number != 0 {
		t.Fatalf("retained view blocks=%#v, want b0", p.View.Blocks)
	}
	result, outcome = pluginToolResult(t, s, `{"conversationId":"conv-1","tool":"decompress","args":{"blockId":"b0"}}`)
	if outcome != "committed" {
		t.Fatalf("plugin decompress outcome=%q result=%q", outcome, result)
	}
	if got := strings.Count(result, "[Decompressed b0:"); got != 1 {
		t.Fatalf("decompress receipt count=%d want 1: %q", got, result)
	}
	if got := strings.Count(result, "b0 content:"); got != 1 {
		t.Fatalf("decompress header count=%d want 1: %q", got, result)
	}
	if got := strings.Count(result, "aGVsbG8="); got != 1 {
		t.Fatalf("decompress image reference count=%d want 1: %q", got, result)
	}
	if !strings.Contains(result, "data:image/png;base64,aGVsbG8=") {
		t.Fatalf("plugin decompress silently dropped the image: %q", result)
	}
	result, outcome = pluginToolResult(t, s, `{"conversationId":"conv-1","tool":"delete","args":{"blockId":"b0"}}`)
	if outcome != "committed" {
		t.Fatalf("plugin delete after decompress outcome=%q result=%q", outcome, result)
	}
	if blocks := s.pipelineStore.Snapshot(); len(blocks) != 0 {
		t.Fatalf("blocks after plugin delete=%d want 0", len(blocks))
	}
}
