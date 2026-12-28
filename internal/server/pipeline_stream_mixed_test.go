package server

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

func streamSSEJSON(t *testing.T, event string, payload any) string {
	t.Helper()
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	if event != "" {
		return "event: " + event + "\ndata: " + string(raw) + "\n\n"
	}
	return "data: " + string(raw) + "\n\n"
}

func TestPipelineStreamMixedToolCallsAllLanesDoNotExecuteACP(t *testing.T) {
	openAI := streamSSEJSON(t, "", map[string]any{
		"id": "chatcmpl-stream", "object": "chat.completion.chunk", "created": 1, "model": "test-model",
		"choices": []any{map[string]any{
			"index": 0,
			"delta": map[string]any{"role": "assistant", "tool_calls": []any{
				map[string]any{"index": 0, "id": "call1", "type": "function", "function": map[string]any{"name": "compress", "arguments": `{"content":"m0–m1 topic\nsummary text"}`}},
				map[string]any{"index": 1, "id": "call2", "type": "function", "function": map[string]any{"name": "client_tool", "arguments": "{}"}},
			}},
			"finish_reason": "tool_calls",
		}},
	}) + "data: [DONE]\n\n"
	anthropic := strings.Join([]string{
		streamSSEJSON(t, "message_start", map[string]any{"type": "message_start", "message": map[string]any{"id": "msg_1", "type": "message", "role": "assistant", "model": "claude-test", "content": []any{}, "stop_reason": nil, "usage": map[string]any{"input_tokens": 1, "output_tokens": 0}}}),
		streamSSEJSON(t, "content_block_start", map[string]any{"type": "content_block_start", "index": 0, "content_block": map[string]any{"type": "tool_use", "id": "toolu_1", "name": "compress", "input": map[string]any{}}}),
		streamSSEJSON(t, "content_block_delta", map[string]any{"type": "content_block_delta", "index": 0, "delta": map[string]any{"type": "input_json_delta", "partial_json": `{"content":"m0–m1 topic\nsummary text"}`}}),
		streamSSEJSON(t, "content_block_stop", map[string]any{"type": "content_block_stop", "index": 0}),
		streamSSEJSON(t, "content_block_start", map[string]any{"type": "content_block_start", "index": 1, "content_block": map[string]any{"type": "tool_use", "id": "toolu_2", "name": "client_tool", "input": map[string]any{}}}),
		streamSSEJSON(t, "content_block_stop", map[string]any{"type": "content_block_stop", "index": 1}),
		streamSSEJSON(t, "message_delta", map[string]any{"type": "message_delta", "delta": map[string]any{"stop_reason": "tool_use"}, "usage": map[string]any{"output_tokens": 5}}),
		streamSSEJSON(t, "message_stop", map[string]any{"type": "message_stop"}),
	}, "")
	google := streamSSEJSON(t, "", map[string]any{"candidates": []any{map[string]any{"content": map[string]any{"role": "model", "parts": []any{
		map[string]any{"functionCall": map[string]any{"name": "compress", "args": map[string]any{"content": "m0–m1 topic\nsummary text"}}},
		map[string]any{"functionCall": map[string]any{"name": "client_tool", "args": map[string]any{}}},
	}}, "finishReason": "STOP"}}})
	cases := []struct {
		name     string
		path     string
		request  string
		upstream string
	}{
		{"openai", "/v1/chat/completions", `{"model":"test-model","stream":true,"messages":[{"role":"user","content":"first"},{"role":"assistant","content":"reply"},{"role":"user","content":"second"}]}`, openAI},
		{"anthropic", "/v1/messages", `{"model":"claude-test","max_tokens":16,"stream":true,"messages":[{"role":"user","content":"first"},{"role":"assistant","content":"reply"},{"role":"user","content":"second"}]}`, anthropic},
		{"google", "/v1beta/models/gemini-test:streamGenerateContent?alt=sse", `{"contents":[{"role":"user","parts":[{"text":"first"}]},{"role":"model","parts":[{"text":"reply"}]},{"role":"user","parts":[{"text":"second"}]}]}`, google},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			transport := &pipelineStepTransport{steps: []pipelineStep{{status: 200, contentType: "text/event-stream", body: tc.upstream}}}
			s := newPipelineTestServer(t, transport)
			w := pipelinePost(t, s, tc.path, tc.request)
			if w.Code != http.StatusOK {
				t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
			}
			if transport.roundCount() != 1 {
				t.Fatalf("rounds=%d want 1 (mixed tool round must end the turn); bodies=%v", transport.roundCount(), transport.bodies)
			}
			if blocks := s.pipelineStore.Snapshot(); len(blocks) != 0 {
				t.Fatal("stream mixed tool round executed ACP compress")
			}
			text := w.Body.String()
			if !strings.Contains(text, "client_tool") {
				t.Fatalf("client tool call was lost: %s", text)
			}
			if strings.Contains(text, `"compress"`) || strings.Contains(text, "summary text") {
				t.Fatalf("proxy ACP call leaked to client stream: %s", text)
			}
		})
	}
}
