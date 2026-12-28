package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"billioncontext/internal/pipeline/ledger"
)

type pipelineToolCall struct {
	Name string
	Args map[string]any
}

func openAIToolCallsResponse(t *testing.T, calls ...pipelineToolCall) string {
	t.Helper()
	toolCalls := make([]any, 0, len(calls))
	for i, call := range calls {
		argBytes, err := json.Marshal(call.Args)
		if err != nil {
			t.Fatal(err)
		}
		toolCalls = append(toolCalls, map[string]any{
			"id": fmt.Sprintf("call%d", i+1), "type": "function",
			"function": map[string]any{"name": call.Name, "arguments": string(argBytes)},
		})
	}
	body, err := json.Marshal(map[string]any{
		"id": "chatcmpl-tools", "object": "chat.completion",
		"choices": []any{map[string]any{
			"index": 0,
			"message": map[string]any{
				"role": "assistant", "content": nil, "tool_calls": toolCalls,
			},
			"finish_reason": "tool_calls",
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	return string(body)
}

const openAIFinalResponse = `{"id":"chatcmpl-final","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":"done"},"finish_reason":"stop"}]}`

func TestPipelineSameRoundMultipleCompressUsesOneSnapshot(t *testing.T) {
	transport := &scriptTransport{responses: []string{
		openAIToolCallsResponse(t,
			pipelineToolCall{Name: "compress", Args: map[string]any{"content": "m0\u2013m1 topic\nsummary A"}},
			pipelineToolCall{Name: "compress", Args: map[string]any{"content": "m2\u2013m3 topic\nsummary B"}},
		),
		openAIFinalResponse,
	}}
	s := newPipelineTestServer(t, transport)
	body := `{"model":"test-model","messages":[{"role":"user","content":"first"},{"role":"assistant","content":"reply"},{"role":"user","content":"third"},{"role":"assistant","content":"fourth"},{"role":"user","content":"last"}]}`
	w := pipelinePost(t, s, "/v1/chat/completions", body)
	if w.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
	}
	if transport.rounds != 2 {
		t.Fatalf("rounds=%d want 2 (one round for both compress calls + final); bodies=%v", transport.rounds, transport.bodies)
	}
	second := transport.bodies[1]
	if got := strings.Count(second, "[Compressed conversation section]"); got != 2 {
		t.Fatalf("summary headers = %d, want 2: %s", got, second)
	}
	for _, want := range []string{"summary A", "summary B", "last"} {
		if !strings.Contains(second, want) {
			t.Fatalf("second outbound body lost %q: %s", want, second)
		}
	}
	for _, gone := range []string{`"first"`, `"reply"`, `"third"`, `"fourth"`} {
		if strings.Contains(second, gone) {
			t.Fatalf("second outbound body still has folded %s: %s", gone, second)
		}
	}
	blocks := s.pipelineStore.Snapshot()
	if len(blocks) != 2 {
		t.Fatalf("blocks = %d, want 2", len(blocks))
	}
	seen := map[string]bool{}
	for _, block := range blocks {
		seen[block.Summary] = true
		if len(block.Units) != 1 {
			t.Fatalf("block %q units = %d, want 1 (two folded units keep LastID separate)", block.Summary, len(block.Units))
		}
	}
	if !seen["summary A"] || !seen["summary B"] {
		t.Fatalf("stored summaries = %v, want both snapshot ranges", seen)
	}
}

func TestPipelineSameRoundOverlappingCompressRejected(t *testing.T) {
	cases := []struct {
		name  string
		calls []pipelineToolCall
	}{
		{
			name: "two tool calls",
			calls: []pipelineToolCall{
				{Name: "compress", Args: map[string]any{"content": "m0\u2013m1 topic\nsummary A"}},
				{Name: "compress", Args: map[string]any{"content": "m1\u2013m2 topic\nsummary B"}},
			},
		},
		{
			name: "one call with two ranges",
			calls: []pipelineToolCall{
				{Name: "compress", Args: map[string]any{"content": "m0\u2013m1 topic\nsummary A\nm1\u2013m2 topic\nsummary B"}},
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			transport := &scriptTransport{responses: []string{
				openAIToolCallsResponse(t, tc.calls...),
				openAIFinalResponse,
			}}
			s := newPipelineTestServer(t, transport)
			body := `{"model":"test-model","messages":[{"role":"user","content":"first"},{"role":"assistant","content":"reply"},{"role":"user","content":"third"},{"role":"assistant","content":"fourth"},{"role":"user","content":"last"}]}`
			w := pipelinePost(t, s, "/v1/chat/completions", body)
			if w.Code != http.StatusOK {
				t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
			}
			if transport.rounds != 2 {
				t.Fatalf("rounds=%d want 2; bodies=%v", transport.rounds, transport.bodies)
			}
			second := transport.bodies[1]
			if !strings.Contains(second, "overlaps another compress range in this round") {
				t.Fatalf("overlap rejection missing: %s", second)
			}
			if !strings.Contains(second, "summary A") || strings.Contains(second, "summary B") {
				t.Fatalf("overlap handling kept the wrong summaries: %s", second)
			}
			if strings.Contains(second, `"first"`) || strings.Contains(second, `"reply"`) {
				t.Fatalf("accepted range did not fold: %s", second)
			}
			if !strings.Contains(second, "third") {
				t.Fatalf("rejected overlapping range still folded its start unit: %s", second)
			}
			if blocks := s.pipelineStore.Snapshot(); len(blocks) != 1 {
				t.Fatalf("blocks = %d, want 1 after overlap rejection", len(blocks))
			}
		})
	}
}

func TestPipelineDeleteRequiresDecompressInToolOrder(t *testing.T) {
	transport := &scriptTransport{responses: []string{
		openAIToolCallsResponse(t, pipelineToolCall{Name: "compress", Args: map[string]any{"content": "m0\u2013m1 topic\nsummary text"}}),
		openAIToolCallsResponse(t,
			pipelineToolCall{Name: "delete", Args: map[string]any{"blockId": "b0"}},
			pipelineToolCall{Name: "decompress", Args: map[string]any{"blockId": "b0"}},
			pipelineToolCall{Name: "delete", Args: map[string]any{"blockId": "b0"}},
		),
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
	if blocks := s.pipelineStore.Snapshot(); len(blocks) != 0 {
		t.Fatalf("blocks = %d, want 0 after delete", len(blocks))
	}
	final := transport.bodies[2]
	if !strings.Contains(final, "not been decompressed") {
		t.Fatalf("delete before decompress was not rejected: %s", final)
	}
	if got := strings.Count(final, "[Deleted b0"); got != 1 {
		t.Fatalf("delete receipts = %d, want 1: %s", got, final)
	}
	if !strings.Contains(final, "b0 content:") || !strings.Contains(final, `"first"`) || !strings.Contains(final, `"reply"`) {
		t.Fatalf("decompressed content missing after ordered tools: %s", final)
	}
	if strings.Contains(final, "[Compressed conversation section]") {
		t.Fatalf("deleted summary still rendered: %s", final)
	}
}

func TestPipelineSameRoundCompressAndDeleteAreBothApplied(t *testing.T) {
	transport := &scriptTransport{responses: []string{
		openAIToolCallsResponse(t, pipelineToolCall{Name: "compress", Args: map[string]any{"content": "m0\u2013m1 topic\nsummary A"}}),
		openAIToolCallsResponse(t, pipelineToolCall{Name: "decompress", Args: map[string]any{"blockId": "b0"}}),
		openAIToolCallsResponse(t,
			pipelineToolCall{Name: "compress", Args: map[string]any{"content": "m2\u2013m3 topic\nsummary B"}},
			pipelineToolCall{Name: "delete", Args: map[string]any{"blockId": "b0"}},
		),
		openAIFinalResponse,
	}}
	s := newPipelineTestServer(t, transport)
	body := `{"model":"test-model","messages":[{"role":"user","content":"first"},{"role":"assistant","content":"reply"},{"role":"user","content":"third"},{"role":"assistant","content":"fourth"},{"role":"user","content":"last"}]}`
	w := pipelinePost(t, s, "/v1/chat/completions", body)
	if w.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
	}
	if transport.rounds != 4 {
		t.Fatalf("rounds=%d want 4; bodies=%v", transport.rounds, transport.bodies)
	}
	blocks := s.pipelineStore.Snapshot()
	if len(blocks) != 1 || blocks[0].Summary != "summary B" {
		t.Fatalf("stored blocks = %#v, want only summary B", blocks)
	}
	final := transport.bodies[3]
	if !strings.Contains(final, "summary B") || strings.Contains(final, "summary A") {
		t.Fatalf("same-round compress/delete kept wrong summary: %s", final)
	}
	if !strings.Contains(final, "b0 content:") || !strings.Contains(final, `"first"`) || !strings.Contains(final, `"reply"`) {
		t.Fatalf("deleted block content/decompressed appendix missing: %s", final)
	}
	if strings.Contains(final, "[Compressed conversation section]\nsummary A") {
		t.Fatalf("deleted summary still rendered: %s", final)
	}
}

func TestPipelineAppendixIsNotCompressible(t *testing.T) {
	transport := &scriptTransport{responses: []string{
		openAIToolCallsResponse(t, pipelineToolCall{Name: "compress", Args: map[string]any{"content": "m0\u2013m1 topic\nsummary A"}}),
		openAIToolCallsResponse(t,
			pipelineToolCall{Name: "decompress", Args: map[string]any{"blockId": "b0"}},
			pipelineToolCall{Name: "compress", Args: map[string]any{"content": "m2\u2013m3 topic\nsummary B"}},
			pipelineToolCall{Name: "compress", Args: map[string]any{"content": "m999\nsummary C"}},
		),
		openAIFinalResponse,
	}}
	s := newPipelineTestServer(t, transport)
	body := `{"model":"test-model","messages":[{"role":"user","content":"first"},{"role":"assistant","content":"reply"},{"role":"user","content":"third"},{"role":"assistant","content":"fourth"},{"role":"user","content":"last"}]}`
	w := pipelinePost(t, s, "/v1/chat/completions", body)
	if w.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
	}
	if transport.rounds != 3 {
		t.Fatalf("rounds=%d want 3; bodies=%v", transport.rounds, transport.bodies)
	}
	final := transport.bodies[2]
	if got := strings.Count(final, "[Compressed conversation section]"); got != 2 {
		t.Fatalf("summary headers = %d, want 2: %s", got, final)
	}
	for _, want := range []string{"summary A", "summary B", "b0 content:", `"first"`, `"reply"`, "last", "not a visible"} {
		if !strings.Contains(final, want) {
			t.Fatalf("final body lost %q: %s", want, final)
		}
	}
	if got := strings.Count(final, "b0 content:"); got != 1 {
		t.Fatalf("decompressed header count = %d, want 1: %s", got, final)
	}
	if strings.Contains(final, "summary C") {
		t.Fatalf("invalid compress of appendix-like ref was accepted: %s", final)
	}
	if blocks := s.pipelineStore.Snapshot(); len(blocks) != 2 {
		t.Fatalf("blocks = %d, want 2", len(blocks))
	}
}

type pipelineStep struct {
	status      int
	contentType string
	body        string
	err         error
}

type pipelineStepTransport struct {
	mu     sync.Mutex
	steps  []pipelineStep
	rounds int
	bodies []string
}

func (f *pipelineStepTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	body, _ := io.ReadAll(req.Body)
	f.mu.Lock()
	f.bodies = append(f.bodies, string(body))
	index := f.rounds
	if index >= len(f.steps) {
		index = len(f.steps) - 1
	}
	step := f.steps[index]
	f.rounds++
	f.mu.Unlock()
	if step.err != nil {
		return nil, step.err
	}
	status := step.status
	if status == 0 {
		status = http.StatusOK
	}
	contentType := step.contentType
	if contentType == "" {
		if status == http.StatusOK {
			contentType = "text/event-stream"
		} else {
			contentType = "application/json"
		}
	}
	return &http.Response{
		StatusCode: status,
		Header:     http.Header{"Content-Type": []string{contentType}},
		Body:       io.NopCloser(strings.NewReader(step.body)),
		Request:    req,
	}, nil
}

func (f *pipelineStepTransport) roundCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.rounds
}

func (f *pipelineStepTransport) bodyAt(index int) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	if index < 0 || index >= len(f.bodies) {
		return ""
	}
	return f.bodies[index]
}

const openAIStreamCompressResponse = "data: {\"id\":\"chatcmpl-stream\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"test-model\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"tool_calls\":[{\"index\":0,\"id\":\"call1\",\"type\":\"function\",\"function\":{\"name\":\"compress\",\"arguments\":\"{\\\"content\\\":\\\"m0\u2013m1 topic\\\\nsummary text\\\"}\"}}]},\"finish_reason\":\"tool_calls\"}]}\n\ndata: [DONE]\n\n"

const anthropicStreamCompressResponse = "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_1\",\"type\":\"message\",\"role\":\"assistant\",\"model\":\"claude-test\",\"content\":[],\"stop_reason\":null,\"usage\":{\"input_tokens\":1,\"output_tokens\":0}}}\n\nevent: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"tool_use\",\"id\":\"toolu_1\",\"name\":\"compress\",\"input\":{}}}\n\nevent: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"input_json_delta\",\"partial_json\":\"{\\\"content\\\":\\\"m0\u2013m1 topic\\\\nsummary text\\\"}\"}}\n\nevent: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\nevent: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"tool_use\"},\"usage\":{\"output_tokens\":5}}\n\nevent: message_stop\ndata: {\"type\":\"message_stop\"}\n\n"

func TestPipelineStreamMidFlightErrorsUseSSEFail(t *testing.T) {
	openAIBody := `{"model":"test-model","stream":true,"messages":[{"role":"user","content":"first"},{"role":"assistant","content":"reply"},{"role":"user","content":"second"}]}`
	anthropicBody := `{"model":"claude-test","max_tokens":16,"stream":true,"messages":[{"role":"user","content":"first"},{"role":"assistant","content":"reply"},{"role":"user","content":"second"}]}`
	cases := []struct {
		name   string
		path   string
		body   string
		steps  []pipelineStep
		want   []string
		forbid []string
	}{
		{
			name: "openai second round transport error",
			path: "/v1/chat/completions",
			body: openAIBody,
			steps: []pipelineStep{
				{status: 200, contentType: "text/event-stream", body: openAIStreamCompressResponse},
				{err: errors.New("upstream socket closed")},
			},
			want:   []string{"compression_loop_failed", "upstream request failed", "data: [DONE]"},
			forbid: []string{`"type":"error","error":{"type":"api_error"`},
		},
		{
			name: "openai second round non-2xx",
			path: "/v1/chat/completions",
			body: openAIBody,
			steps: []pipelineStep{
				{status: 200, contentType: "text/event-stream", body: openAIStreamCompressResponse},
				{status: 500, contentType: "application/json", body: `{"error":{"message":"provider internal failure"}}`},
			},
			want:   []string{"compression_loop_failed", "upstream request failed", "data: [DONE]"},
			forbid: []string{"provider internal failure"},
		},
		{
			name: "anthropic second round transport error",
			path: "/v1/messages",
			body: anthropicBody,
			steps: []pipelineStep{
				{status: 200, contentType: "text/event-stream", body: anthropicStreamCompressResponse},
				{err: errors.New("upstream socket closed")},
			},
			want:   []string{"event: error", `"compression_loop_failed"`, "upstream request failed"},
			forbid: []string{`"type":"error","error":{"type":"api_error"`},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			transport := &pipelineStepTransport{steps: tc.steps}
			s := newPipelineTestServer(t, transport)
			w := pipelinePost(t, s, tc.path, tc.body)
			if w.Code != http.StatusOK {
				t.Fatalf("status=%d want 200 SSE; body=%s", w.Code, w.Body.String())
			}
			if ct := w.Header().Get("Content-Type"); !strings.Contains(ct, "text/event-stream") {
				t.Fatalf("Content-Type = %q, want SSE", ct)
			}
			text := w.Body.String()
			for _, want := range tc.want {
				if !strings.Contains(text, want) {
					t.Fatalf("SSE failure lost %q: %s", want, text)
				}
			}
			for _, forbid := range tc.forbid {
				if strings.Contains(text, forbid) {
					t.Fatalf("streamed error wrote non-SSE body %q: %s", forbid, text)
				}
			}
			if transport.roundCount() != 2 {
				t.Fatalf("rounds=%d want 2", transport.roundCount())
			}
		})
	}
}

func TestPipelineResponsesStreamMixedToolCallDoesNotExecuteACP(t *testing.T) {
	upstream := "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_1\",\"object\":\"response\",\"status\":\"completed\",\"output\":[{\"type\":\"function_call\",\"id\":\"fc_1\",\"call_id\":\"call_1\",\"name\":\"compress\",\"arguments\":\"{\\\"content\\\":\\\"m0\u2013m1 topic\\\\nsummary text\\\"}\"},{\"type\":\"function_call\",\"id\":\"fc_2\",\"call_id\":\"call_2\",\"name\":\"client_tool\",\"arguments\":\"{}\"}]}}\n\n"
	transport := &pipelineStepTransport{steps: []pipelineStep{{status: 200, contentType: "text/event-stream", body: upstream}}}
	s := newPipelineTestServer(t, transport)
	body := `{"model":"gpt-test","stream":true,"input":[{"role":"user","content":"first"},{"role":"assistant","content":"reply"},{"role":"user","content":"second"}]}`
	w := pipelinePost(t, s, "/v1/responses", body)
	if w.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
	}
	if transport.roundCount() != 1 {
		t.Fatalf("rounds=%d want 1 (mixed tool round must end the turn); bodies=%v", transport.roundCount(), transport.bodies)
	}
	if blocks := s.pipelineStore.Snapshot(); len(blocks) != 0 {
		t.Fatal("responses stream mixed tool round executed the ACP compress call")
	}
	text := w.Body.String()
	if !strings.Contains(text, "client_tool") {
		t.Fatalf("client tool call was not relayed: %s", text)
	}
	if strings.Contains(text, `"compress"`) {
		t.Fatalf("proxy ACP call leaked to the client stream: %s", text)
	}
}

func TestPipelineMixedToolCallsAllNonStreamLanesDoNotExecuteACP(t *testing.T) {
	cases := []struct {
		name     string
		path     string
		request  string
		response string
	}{
		{
			name: "openai", path: "/v1/chat/completions",
			request: `{"model":"test-model","messages":[{"role":"user","content":"first"},{"role":"assistant","content":"reply"},{"role":"user","content":"second"}]}`,
			response: openAIToolCallsResponse(t,
				pipelineToolCall{Name: "compress", Args: map[string]any{"content": "m0\u2013m1 topic\nsummary text"}},
				pipelineToolCall{Name: "client_tool", Args: map[string]any{}},
			),
		},
		{
			name: "anthropic", path: "/v1/messages",
			request:  `{"model":"claude-test","max_tokens":16,"messages":[{"role":"user","content":"first"},{"role":"assistant","content":"reply"},{"role":"user","content":"second"}]}`,
			response: `{"id":"msg_1","type":"message","role":"assistant","content":[{"type":"tool_use","id":"toolu_1","name":"compress","input":{"content":"m0\u2013m1 topic\nsummary text"}},{"type":"tool_use","id":"toolu_2","name":"client_tool","input":{}}],"stop_reason":"tool_use"}`,
		},
		{
			name: "google", path: "/v1beta/models/gemini-test:generateContent",
			request:  `{"contents":[{"role":"user","parts":[{"text":"first"}]},{"role":"model","parts":[{"text":"reply"}]},{"role":"user","parts":[{"text":"second"}]}]}`,
			response: `{"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"name":"compress","args":{"content":"m0\u2013m1 topic\nsummary text"}}},{"functionCall":{"name":"client_tool","args":{}}}]},"finishReason":"STOP"}]}`,
		},
		{
			name: "responses", path: "/v1/responses",
			request:  `{"model":"gpt-test","input":[{"role":"user","content":"first"},{"role":"assistant","content":"reply"},{"role":"user","content":"second"}]}`,
			response: `{"id":"resp_1","object":"response","status":"completed","output":[{"type":"function_call","call_id":"call_1","name":"compress","arguments":"{\"content\":\"m0\u2013m1 topic\\nsummary text\"}"},{"type":"function_call","call_id":"call_2","name":"client_tool","arguments":"{}"}]}`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			transport := &scriptTransport{responses: []string{tc.response, openAIFinalResponse}}
			s := newPipelineTestServer(t, transport)
			w := pipelinePost(t, s, tc.path, tc.request)
			if w.Code != http.StatusOK {
				t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
			}
			if transport.rounds != 1 {
				t.Fatalf("rounds=%d want 1 (mixed tool round ends the turn); bodies=%v", transport.rounds, transport.bodies)
			}
			if blocks := s.pipelineStore.Snapshot(); len(blocks) != 0 {
				t.Fatalf("%s mixed tool round executed ACP compress", tc.name)
			}
			text := w.Body.String()
			if !strings.Contains(text, "client_tool") {
				t.Fatalf("%s client tool call was lost: %s", tc.name, text)
			}
			if strings.Contains(text, `"compress"`) || strings.Contains(text, "summary text") {
				t.Fatalf("%s proxy ACP call leaked to the client: %s", tc.name, text)
			}
		})
	}
}

func responseErrorTypeAndMessage(t *testing.T, w *httptest.ResponseRecorder) (string, string) {
	t.Helper()
	var payload struct {
		Type  string `json:"type"`
		Error struct {
			Type    string `json:"type"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &payload); err != nil {
		t.Fatalf("decode error response: %v\n%s", err, w.Body.String())
	}
	return payload.Error.Type, payload.Error.Message
}

func TestPipelinePrepareErrorStatusClassification(t *testing.T) {
	no := false
	cases := []struct {
		name    string
		path    string
		invalid string
		body    string
	}{
		{
			name: "openai", path: "/v1/chat/completions", invalid: `{`,
			body: `{"model":"m","messages":[{"role":"user","content":"first"},{"role":"assistant","content":"reply"},{"role":"user","content":"second"}]}`,
		},
		{
			name: "anthropic", path: "/v1/messages", invalid: `{`,
			body: `{"model":"m","max_tokens":16,"messages":[{"role":"user","content":"first"},{"role":"assistant","content":"reply"},{"role":"user","content":"second"}]}`,
		},
		{
			name: "responses", path: "/v1/responses", invalid: `{`,
			body: `{"model":"m","input":[{"role":"user","content":"first"},{"role":"assistant","content":"reply"},{"role":"user","content":"second"}]}`,
		},
		{
			name: "google", path: "/v1beta/models/gemini-test:generateContent", invalid: `{`,
			body: `{"contents":[{"role":"user","parts":[{"text":"first"}]},{"role":"model","parts":[{"text":"reply"}]},{"role":"user","parts":[{"text":"second"}]}]}`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name+"/parse_400", func(t *testing.T) {
			transport := &scriptTransport{responses: []string{openAIFinalResponse}}
			s := newPipelineTestServer(t, transport)
			w := pipelinePost(t, s, tc.path, tc.invalid)
			if w.Code != http.StatusBadRequest {
				t.Fatalf("status=%d want 400; body=%s", w.Code, w.Body.String())
			}
			kind, _ := responseErrorTypeAndMessage(t, w)
			if kind != "invalid_request_error" {
				t.Fatalf("error kind = %q, want invalid_request_error: %s", kind, w.Body.String())
			}
			if transport.rounds != 0 {
				t.Fatalf("parse error went upstream %d times", transport.rounds)
			}
		})
		t.Run(tc.name+"/match_500", func(t *testing.T) {
			var last ledger.Hash
			last[31] = 7
			blocks := []ledger.Block{ledger.NewBlock(nil, last, "dup a"), ledger.NewBlock(nil, last, "dup b")}
			transport := &scriptTransport{responses: []string{openAIFinalResponse}}
			s, err := New(Options{Client: &http.Client{Transport: transport}, Logf: t.Logf, PipelineBlocks: blocks, AsyncEmergencyCompression: &no})
			if err != nil {
				t.Fatal(err)
			}
			w := pipelinePost(t, s, tc.path, tc.body)
			if w.Code != http.StatusInternalServerError {
				t.Fatalf("status=%d want 500; body=%s", w.Code, w.Body.String())
			}
			kind, message := responseErrorTypeAndMessage(t, w)
			if kind != "api_error" || !strings.Contains(message, "failed to match pipeline request") {
				t.Fatalf("error = %q/%q, want api_error match failure", kind, message)
			}
			if transport.rounds != 0 {
				t.Fatalf("match error went upstream %d times", transport.rounds)
			}
		})
	}
}
