package server

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"

	"billioncontext/internal/jsonkit"
)

const streamGapCompressContent = "m0–m1 topic\nsummary text"

const (
	streamGapAnthropicPath = "/v1/messages"
	streamGapGooglePath    = "/v1beta/models/gemini-test:streamGenerateContent?alt=sse"
	streamGapResponsesPath = "/v1/responses"
	streamGapAnthropicBody = `{"model":"claude-test","max_tokens":16,"stream":true,"messages":[{"role":"user","content":"first"},{"role":"assistant","content":"reply"},{"role":"user","content":"second"}]}`
	streamGapGoogleBody    = `{"contents":[{"role":"user","parts":[{"text":"first"}]},{"role":"model","parts":[{"text":"reply"}]},{"role":"user","parts":[{"text":"second"}]}]}`
	streamGapResponsesBody = `{"model":"gpt-test","stream":true,"input":[{"role":"user","content":"first"},{"role":"assistant","content":"reply"},{"role":"user","content":"second"}]}`
)

type streamGapStep struct {
	status       int
	contentType  string
	body         string
	readErr      error
	transportErr error
}

type streamGapTransport struct {
	mu     sync.Mutex
	steps  []streamGapStep
	rounds int
	bodies []string
}

func (f *streamGapTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	reqBody, _ := io.ReadAll(req.Body)
	f.mu.Lock()
	index := f.rounds
	if index >= len(f.steps) {
		index = len(f.steps) - 1
	}
	step := f.steps[index]
	f.rounds++
	f.bodies = append(f.bodies, string(reqBody))
	f.mu.Unlock()
	if step.transportErr != nil {
		return nil, step.transportErr
	}
	status := step.status
	if status == 0 {
		status = http.StatusOK
	}
	header := make(http.Header)
	if step.contentType != "" {
		header.Set("Content-Type", step.contentType)
	}
	var body io.ReadCloser
	if step.readErr != nil {
		body = &streamGapBody{r: strings.NewReader(step.body), err: step.readErr}
	} else {
		body = io.NopCloser(strings.NewReader(step.body))
	}
	return &http.Response{
		StatusCode: status,
		Header:     header,
		Body:       body,
		Request:    req,
	}, nil
}

func (f *streamGapTransport) roundCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.rounds
}

func (f *streamGapTransport) bodyAt(index int) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	if index < 0 || index >= len(f.bodies) {
		return ""
	}
	return f.bodies[index]
}

type streamGapBody struct {
	r   io.Reader
	err error
}

func (b *streamGapBody) Read(p []byte) (int, error) {
	n, err := b.r.Read(p)
	if err == io.EOF && b.err != nil {
		return n, b.err
	}
	return n, err
}

func (b *streamGapBody) Close() error { return nil }

func streamGapACPFunctionCall(t *testing.T) map[string]any {
	t.Helper()
	args, err := json.Marshal(map[string]any{"content": streamGapCompressContent})
	if err != nil {
		t.Fatal(err)
	}
	return map[string]any{
		"type":      "function_call",
		"call_id":   "call_1",
		"name":      "compress",
		"arguments": string(args),
	}
}

func streamGapResponsesEnvelope(t *testing.T, output ...any) string {
	t.Helper()
	raw, err := json.Marshal(map[string]any{
		"id":     "resp_1",
		"object": "response",
		"status": "completed",
		"output": output,
	})
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func streamGapGoogleCompressSSE(t *testing.T) string {
	t.Helper()
	return streamSSEJSON(t, "", map[string]any{
		"candidates": []any{map[string]any{
			"content": map[string]any{
				"role": "model",
				"parts": []any{map[string]any{
					"functionCall": map[string]any{
						"name": "compress",
						"args": map[string]any{"content": streamGapCompressContent},
					},
				}},
			},
			"finishReason": "STOP",
		}},
	})
}

func streamGapResponsesCompressSSE(t *testing.T) string {
	t.Helper()
	return streamSSEJSON(t, "response.completed", map[string]any{
		"type": "response.completed",
		"response": map[string]any{
			"id":     "resp_1",
			"object": "response",
			"status": "completed",
			"output": []any{streamGapACPFunctionCall(t)},
		},
	})
}

func streamGapAnthropicStartOnly(t *testing.T) string {
	t.Helper()
	return streamSSEJSON(t, "message_start", map[string]any{
		"type": "message_start",
		"message": map[string]any{
			"id":          "msg_1",
			"type":        "message",
			"role":        "assistant",
			"model":       "claude-test",
			"content":     []any{},
			"stop_reason": nil,
			"usage":       map[string]any{"input_tokens": 1, "output_tokens": 0},
		},
	})
}

func TestResponsesACPCallsClassifiesClientToolItems(t *testing.T) {
	isACP := func(name string) bool { return name == "compress" }
	cases := []struct {
		name       string
		item       string
		wantClient bool
	}{
		{"computer_call", `{"type":"computer_call","call_id":"cc_1"}`, true},
		{"web_search_call", `{"type":"web_search_call","id":"ws_1"}`, true},
		{"file_search_call", `{"type":"file_search_call","id":"fs_1"}`, true},
		{"mcp_call", `{"type":"mcp_call","id":"mcp_1","name":"remote"}`, true},
		{"mcp_list_tools", `{"type":"mcp_list_tools","id":"mcp_2"}`, true},
		{"mcp_approval_request", `{"type":"mcp_approval_request","id":"mcp_3"}`, true},
		{"local_shell_call", `{"type":"local_shell_call","call_id":"sh_1"}`, true},
		{"image_generation_call", `{"type":"image_generation_call","id":"img_1"}`, true},
		{"code_interpreter_call", `{"type":"code_interpreter_call","id":"ci_1"}`, true},
		{"custom_tool_call", `{"type":"custom_tool_call","call_id":"ct_1","name":"custom"}`, true},
		{"message", `{"type":"message","role":"assistant","content":[]}`, false},
		{"reasoning", `{"type":"reasoning","id":"rs_1"}`, false},
	}
	acpRaw, err := json.Marshal(streamGapACPFunctionCall(t))
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			output := []jsonkit.RawMessage{jsonkit.RawMessage(acpRaw), jsonkit.RawMessage(tc.item)}
			calls, clientTool := (&Server{}).responsesACPCalls(output, isACP)
			if len(calls) != 1 || calls[0].Name != "compress" {
				t.Fatalf("calls = %#v, want one compress call", calls)
			}
			if clientTool != tc.wantClient {
				t.Fatalf("clientTool = %v, want %v", clientTool, tc.wantClient)
			}
		})
	}
}

func TestPipelineStreamMidFlightFailuresGoogleAndResponses(t *testing.T) {
	googlePartial := streamSSEJSON(t, "", map[string]any{
		"candidates": []any{map[string]any{
			"content": map[string]any{
				"role":  "model",
				"parts": []any{map[string]any{"text": "partial"}},
			},
		}},
	})
	responsesPartial := streamSSEJSON(t, "response.created", map[string]any{
		"type":     "response.created",
		"response": map[string]any{"id": "resp_1", "object": "response"},
	})
	cases := []struct {
		name   string
		path   string
		body   string
		steps  []streamGapStep
		want   []string
		forbid []string
	}{
		{
			name: "google second round transport error",
			path: streamGapGooglePath,
			body: streamGapGoogleBody,
			steps: []streamGapStep{
				{status: 200, contentType: "text/event-stream", body: streamGapGoogleCompressSSE(t)},
				{transportErr: errors.New("upstream socket closed")},
			},
			want:   []string{"upstream request failed", `"status":"INTERNAL"`},
			forbid: []string{`"type":"api_error"`},
		},
		{
			name: "google second round non-2xx",
			path: streamGapGooglePath,
			body: streamGapGoogleBody,
			steps: []streamGapStep{
				{status: 200, contentType: "text/event-stream", body: streamGapGoogleCompressSSE(t)},
				{status: 500, contentType: "application/json", body: `{"error":{"message":"provider internal failure"}}`},
			},
			want:   []string{"upstream request failed", `"status":"INTERNAL"`},
			forbid: []string{"provider internal failure"},
		},
		{
			name: "google second round mid-stream read error",
			path: streamGapGooglePath,
			body: streamGapGoogleBody,
			steps: []streamGapStep{
				{status: 200, contentType: "text/event-stream", body: streamGapGoogleCompressSSE(t)},
				{status: 200, contentType: "text/event-stream", body: googlePartial, readErr: errors.New("upstream connection reset")},
			},
			want:   []string{"partial", "failed to read upstream stream", `"status":"INTERNAL"`},
			forbid: []string{`"type":"api_error"`},
		},
		{
			name: "google second round empty stream",
			path: streamGapGooglePath,
			body: streamGapGoogleBody,
			steps: []streamGapStep{
				{status: 200, contentType: "text/event-stream", body: streamGapGoogleCompressSSE(t)},
				{status: 200, contentType: "text/event-stream", body: ""},
			},
			want:   []string{"upstream stream ended before any content", `"status":"INTERNAL"`},
			forbid: []string{`"type":"api_error"`},
		},
		{
			name: "responses second round transport error",
			path: streamGapResponsesPath,
			body: streamGapResponsesBody,
			steps: []streamGapStep{
				{status: 200, contentType: "text/event-stream", body: streamGapResponsesCompressSSE(t)},
				{transportErr: errors.New("upstream socket closed")},
			},
			want:   []string{"event: error", `"compression_loop_failed"`, "upstream request failed"},
			forbid: []string{`"type":"api_error"`},
		},
		{
			name: "responses second round non-2xx",
			path: streamGapResponsesPath,
			body: streamGapResponsesBody,
			steps: []streamGapStep{
				{status: 200, contentType: "text/event-stream", body: streamGapResponsesCompressSSE(t)},
				{status: 500, contentType: "application/json", body: `{"error":{"message":"provider internal failure"}}`},
			},
			want:   []string{"event: error", `"compression_loop_failed"`, "upstream request failed"},
			forbid: []string{"provider internal failure"},
		},
		{
			name: "responses second round mid-stream read error",
			path: streamGapResponsesPath,
			body: streamGapResponsesBody,
			steps: []streamGapStep{
				{status: 200, contentType: "text/event-stream", body: streamGapResponsesCompressSSE(t)},
				{status: 200, contentType: "text/event-stream", body: responsesPartial, readErr: errors.New("upstream connection reset")},
			},
			want:   []string{"event: error", `"compression_loop_failed"`, "failed to read upstream stream"},
			forbid: []string{`"type":"api_error"`},
		},
		{
			name: "responses second round empty stream",
			path: streamGapResponsesPath,
			body: streamGapResponsesBody,
			steps: []streamGapStep{
				{status: 200, contentType: "text/event-stream", body: streamGapResponsesCompressSSE(t)},
				{status: 200, contentType: "text/event-stream", body: ""},
			},
			want:   []string{"event: error", `"compression_loop_failed"`, "upstream stream ended before any content"},
			forbid: []string{`"type":"api_error"`},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			transport := &streamGapTransport{steps: tc.steps}
			s := newPipelineTestServer(t, transport)
			w := pipelinePost(t, s, tc.path, tc.body)
			if w.Code != http.StatusOK {
				t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
			}
			if ct := w.Header().Get("Content-Type"); !strings.Contains(ct, "text/event-stream") {
				t.Fatalf("Content-Type = %q, want SSE", ct)
			}
			text := w.Body.String()
			for _, want := range tc.want {
				if !strings.Contains(text, want) {
					t.Fatalf("failure stream lost %q: %s", want, text)
				}
			}
			for _, forbid := range tc.forbid {
				if strings.Contains(text, forbid) {
					t.Fatalf("failure stream carries forbidden %q: %s", forbid, text)
				}
			}
			if got := transport.roundCount(); got != 2 {
				t.Fatalf("rounds=%d want 2", got)
			}
			if blocks := s.pipelineStore.Snapshot(); len(blocks) != 1 {
				t.Fatalf("blocks=%d want 1 (first round ACP compress must commit)", len(blocks))
			}
		})
	}
}

func TestPipelineStreamEmptyAndReadFailurePaths(t *testing.T) {
	cases := []struct {
		name   string
		path   string
		body   string
		steps  []streamGapStep
		want   []string
		forbid []string
	}{
		{
			name: "anthropic partial stream without finish reason",
			path: streamGapAnthropicPath,
			body: streamGapAnthropicBody,
			steps: []streamGapStep{
				{status: 200, contentType: "text/event-stream", body: streamGapAnthropicStartOnly(t), readErr: errors.New("upstream connection reset")},
			},
			want:   []string{"event: error", `"compression_loop_failed"`, "upstream stream ended before a finish reason"},
			forbid: []string{`"type":"api_error"`},
		},
		{
			name: "anthropic empty stream response",
			path: streamGapAnthropicPath,
			body: streamGapAnthropicBody,
			steps: []streamGapStep{
				{status: 200, contentType: "text/event-stream", body: ""},
			},
			want:   []string{"event: error", `"compression_loop_failed"`, "upstream stream ended before any content"},
			forbid: []string{`"type":"api_error"`},
		},
		{
			name: "google empty stream response",
			path: streamGapGooglePath,
			body: streamGapGoogleBody,
			steps: []streamGapStep{
				{status: 200, contentType: "text/event-stream", body: ""},
			},
			want:   []string{"upstream stream ended before any content", `"status":"INTERNAL"`},
			forbid: []string{`"type":"api_error"`},
		},
		{
			name: "google immediate read error",
			path: streamGapGooglePath,
			body: streamGapGoogleBody,
			steps: []streamGapStep{
				{status: 200, contentType: "text/event-stream", readErr: errors.New("upstream connection reset")},
			},
			want:   []string{"failed to read upstream stream", `"status":"INTERNAL"`},
			forbid: []string{`"type":"api_error"`},
		},
		{
			name: "responses empty stream response",
			path: streamGapResponsesPath,
			body: streamGapResponsesBody,
			steps: []streamGapStep{
				{status: 200, contentType: "text/event-stream", body: ""},
			},
			want:   []string{"event: error", `"compression_loop_failed"`, "upstream stream ended before any content"},
			forbid: []string{`"type":"api_error"`},
		},
		{
			name: "responses immediate read error",
			path: streamGapResponsesPath,
			body: streamGapResponsesBody,
			steps: []streamGapStep{
				{status: 200, contentType: "text/event-stream", readErr: errors.New("upstream connection reset")},
			},
			want:   []string{"event: error", `"compression_loop_failed"`, "failed to read upstream stream"},
			forbid: []string{`"type":"api_error"`},
		},
		{
			name: "responses json fallback read error",
			path: streamGapResponsesPath,
			body: streamGapResponsesBody,
			steps: []streamGapStep{
				{status: 200, contentType: "application/json", body: `{"id":"resp_1"`, readErr: errors.New("upstream connection reset")},
			},
			want:   []string{"event: error", `"compression_loop_failed"`, "failed to read upstream response"},
			forbid: []string{`"type":"api_error"`},
		},
		{
			name: "responses json fallback decode error",
			path: streamGapResponsesPath,
			body: streamGapResponsesBody,
			steps: []streamGapStep{
				{status: 200, contentType: "application/json", body: `{`},
			},
			want:   []string{"event: error", `"compression_loop_failed"`, "invalid upstream response"},
			forbid: []string{`"type":"api_error"`},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			transport := &streamGapTransport{steps: tc.steps}
			s := newPipelineTestServer(t, transport)
			w := pipelinePost(t, s, tc.path, tc.body)
			if w.Code != http.StatusOK {
				t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
			}
			text := w.Body.String()
			for _, want := range tc.want {
				if !strings.Contains(text, want) {
					t.Fatalf("failure stream lost %q: %s", want, text)
				}
			}
			for _, forbid := range tc.forbid {
				if strings.Contains(text, forbid) {
					t.Fatalf("failure stream carries forbidden %q: %s", forbid, text)
				}
			}
			if got := transport.roundCount(); got != 1 {
				t.Fatalf("rounds=%d want 1", got)
			}
			if blocks := s.pipelineStore.Snapshot(); len(blocks) != 0 {
				t.Fatalf("blocks=%d want 0", len(blocks))
			}
		})
	}
}

func TestPipelineResponsesStreamJSONFallbackACPCompressLoops(t *testing.T) {
	transport := &streamGapTransport{steps: []streamGapStep{
		{status: 200, contentType: "application/json", body: streamGapResponsesEnvelope(t, streamGapACPFunctionCall(t))},
		{status: 200, contentType: "application/json", body: streamGapResponsesEnvelope(t, map[string]any{
			"type":    "message",
			"role":    "assistant",
			"content": []any{map[string]any{"type": "output_text", "text": "done"}},
		})},
	}}
	s := newPipelineTestServer(t, transport)
	w := pipelinePost(t, s, streamGapResponsesPath, streamGapResponsesBody)
	if w.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
	}
	if got := transport.roundCount(); got != 2 {
		t.Fatalf("rounds=%d want 2; bodies=%v", got, transport.bodies)
	}
	blocks := s.pipelineStore.Snapshot()
	if len(blocks) != 1 {
		t.Fatalf("blocks=%d want 1", len(blocks))
	}
	second := transport.bodyAt(1)
	if !strings.Contains(second, "[Compressed conversation section]") || !strings.Contains(second, "summary text") {
		t.Fatalf("second outbound body lacks summary: %s", second)
	}
	if strings.Contains(second, `"first"`) || strings.Contains(second, `"reply"`) {
		t.Fatalf("second outbound body still has folded messages: %s", second)
	}
	text := w.Body.String()
	if !strings.Contains(text, "response.completed") || !strings.Contains(text, "done") {
		t.Fatalf("client stream lacks final response: %s", text)
	}
	if strings.Contains(text, `"compress"`) || strings.Contains(text, "summary text") {
		t.Fatalf("proxy ACP call leaked to client stream: %s", text)
	}
}

func TestPipelineResponsesStreamJSONFallbackMixedClientToolEndsTurn(t *testing.T) {
	cases := []struct {
		name   string
		item   map[string]any
		marker string
	}{
		{
			name:   "function_call",
			item:   map[string]any{"type": "function_call", "call_id": "call_2", "name": "client_tool", "arguments": "{}"},
			marker: "client_tool",
		},
		{
			name:   "computer_call",
			item:   map[string]any{"type": "computer_call", "call_id": "call_2", "id": "cc_1"},
			marker: "computer_call",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			transport := &streamGapTransport{steps: []streamGapStep{
				{status: 200, contentType: "application/json", body: streamGapResponsesEnvelope(t, streamGapACPFunctionCall(t), tc.item)},
				{status: 200, contentType: "application/json", body: streamGapResponsesEnvelope(t, map[string]any{
					"type":    "message",
					"role":    "assistant",
					"content": []any{map[string]any{"type": "output_text", "text": "unexpected"}},
				})},
			}}
			s := newPipelineTestServer(t, transport)
			w := pipelinePost(t, s, streamGapResponsesPath, streamGapResponsesBody)
			if w.Code != http.StatusOK {
				t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
			}
			if got := transport.roundCount(); got != 1 {
				t.Fatalf("rounds=%d want 1 (mixed tool round must end the turn)", got)
			}
			if blocks := s.pipelineStore.Snapshot(); len(blocks) != 0 {
				t.Fatal("responses JSON fallback mixed tool round executed ACP compress")
			}
			text := w.Body.String()
			if !strings.Contains(text, tc.marker) {
				t.Fatalf("client tool item %q was not relayed: %s", tc.marker, text)
			}
			if !strings.Contains(text, "response.completed") {
				t.Fatalf("client stream did not complete: %s", text)
			}
			if strings.Contains(text, `"compress"`) || strings.Contains(text, "summary text") {
				t.Fatalf("proxy ACP call leaked to client stream: %s", text)
			}
		})
	}
}
