package server

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	newopenai "billioncontext/internal/pipeline/protocol/openai"
)

type pipelineFakeTransport struct {
	rounds int
	bodies []string
}

func (f *pipelineFakeTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	body, _ := io.ReadAll(req.Body)
	f.bodies = append(f.bodies, string(body))
	f.rounds++
	round := f.rounds
	respBody := `{"id":"chatcmpl-test","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":"done"},"finish_reason":"stop"}]}`
	if round == 1 {
		respBody = `{"id":"chatcmpl-test","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":null,"tool_calls":[{"id":"call1","type":"function","function":{"name":"compress","arguments":"{\"content\":\"m0–m1 topic\\nsummary text\"}"}}]},"finish_reason":"tool_calls"}]}`
	}
	return &http.Response{
		StatusCode: 200,
		Header:     make(http.Header),
		Body:       io.NopCloser(strings.NewReader(respBody)),
		Request:    req,
	}, nil
}

func TestPipelineOpenAIChatCompressLoop(t *testing.T) {
	no := false
	transport := &pipelineFakeTransport{}
	s, err := New(Options{Client: &http.Client{Transport: transport}, Logf: t.Logf, AsyncEmergencyCompression: &no})
	if err != nil {
		t.Fatal(err)
	}
	body := `{"model":"test-model","messages":[{"role":"system","content":"sys"},{"role":"user","content":"first"},{"role":"assistant","content":"reply"},{"role":"user","content":"second"}]}`
	req := httptest.NewRequest(http.MethodPost, "http://example.com/v1/chat/completions", strings.NewReader(body))
	req = req.WithContext(WithUpstreamBase(req.Context(), &url.URL{Scheme: "https", Host: "upstream.test"}))
	w := httptest.NewRecorder()
	s.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
	}
	if transport.rounds != 2 {
		t.Fatalf("rounds=%d want 2; bodies=%v", transport.rounds, transport.bodies)
	}
	var final map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &final); err != nil {
		t.Fatalf("decode client response: %v", err)
	}
	if !strings.Contains(transport.bodies[0], `"compress"`) {
		t.Fatalf("first outbound body lacks injected ACP tools: %s", transport.bodies[0])
	}
	second := transport.bodies[1]
	if !strings.Contains(second, "[Compressed conversation section]") || !strings.Contains(second, "summary text") {
		t.Fatalf("second outbound body lacks summary: %s", second)
	}
	if strings.Contains(second, `"first"`) || strings.Contains(second, `"reply"`) {
		t.Fatalf("second outbound body still has folded messages: %s", second)
	}
	if !strings.Contains(second, "second") {
		t.Fatalf("second outbound body lost the protected newest user message: %s", second)
	}
	if !strings.Contains(second, "[Compressed") {
		t.Fatalf("second body lacks tool result appendix: %s", second)
	}
	if s.pipelineStore == nil || len(s.pipelineStore.Snapshot()) != 1 {
		t.Fatalf("pipeline blocks not persisted in memory")
	}
}

type scriptTransport struct {
	rounds    int
	bodies    []string
	responses []string
}

func (f *scriptTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	body, _ := io.ReadAll(req.Body)
	f.bodies = append(f.bodies, string(body))
	index := f.rounds
	if index >= len(f.responses) {
		index = len(f.responses) - 1
	}
	f.rounds++
	respBody := f.responses[index]
	contentType := "application/json"
	if strings.HasPrefix(strings.TrimSpace(respBody), "data:") || strings.HasPrefix(strings.TrimSpace(respBody), "event:") || strings.HasPrefix(strings.TrimSpace(respBody), "[") {
		contentType = "text/event-stream"
	}
	return &http.Response{
		StatusCode: 200,
		Header:     http.Header{"Content-Type": []string{contentType}},
		Body:       io.NopCloser(strings.NewReader(respBody)),
		Request:    req,
	}, nil
}

func newPipelineTestServer(t *testing.T, transport http.RoundTripper) *Server {
	t.Helper()
	no := false
	s, err := New(Options{Client: &http.Client{Transport: transport}, Logf: t.Logf, AsyncEmergencyCompression: &no})
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func pipelinePost(t *testing.T, s *Server, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "http://example.com"+path, strings.NewReader(body))
	req = req.WithContext(WithUpstreamBase(req.Context(), &url.URL{Scheme: "https", Host: "upstream.test"}))
	w := httptest.NewRecorder()
	s.ServeHTTP(w, req)
	return w
}

func TestPipelineAnthropicCompressLoop(t *testing.T) {
	transport := &scriptTransport{responses: []string{
		`{"id":"msg_1","type":"message","role":"assistant","content":[{"type":"tool_use","id":"toolu_1","name":"compress","input":{"content":"m0–m1 topic\nsummary text"}}],"stop_reason":"tool_use"}`,
		`{"id":"msg_2","type":"message","role":"assistant","content":[{"type":"text","text":"done"}],"stop_reason":"end_turn"}`,
	}}
	s := newPipelineTestServer(t, transport)
	body := `{"model":"claude-test","max_tokens":128,"messages":[{"role":"user","content":"first"},{"role":"assistant","content":"reply"},{"role":"user","content":"second"}]}`
	w := pipelinePost(t, s, "/v1/messages", body)
	if w.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
	}
	if transport.rounds != 2 {
		t.Fatalf("rounds=%d want 2", transport.rounds)
	}
	if !strings.Contains(transport.bodies[0], `"compress"`) {
		t.Fatalf("first body lacks ACP tools: %s", transport.bodies[0])
	}
	second := transport.bodies[1]
	if !strings.Contains(second, "[Compressed conversation section]") || !strings.Contains(second, "summary text") {
		t.Fatalf("second body lacks summary: %s", second)
	}
	if !strings.Contains(second, "second") {
		t.Fatalf("second body lost newest user message: %s", second)
	}
}

func TestPipelineResponsesCompressLoop(t *testing.T) {
	transport := &scriptTransport{responses: []string{
		`{"id":"resp_1","object":"response","status":"completed","output":[{"type":"function_call","call_id":"call_1","name":"compress","arguments":"{\"content\":\"m0–m1 topic\\nsummary text\"}"}]}`,
		`{"id":"resp_2","object":"response","status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"done"}]}]}`,
	}}
	s := newPipelineTestServer(t, transport)
	body := `{"model":"gpt-test","input":[{"role":"user","content":"first"},{"role":"assistant","content":"reply"},{"role":"user","content":"second"}]}`
	w := pipelinePost(t, s, "/v1/responses", body)
	if w.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
	}
	if transport.rounds != 2 {
		t.Fatalf("rounds=%d want 2; bodies=%v", transport.rounds, transport.bodies)
	}
	if !strings.Contains(transport.bodies[0], `"compress"`) {
		t.Fatalf("first body lacks ACP tools: %s", transport.bodies[0])
	}
	second := transport.bodies[1]
	if !strings.Contains(second, "[Compressed conversation section]") || !strings.Contains(second, "summary text") {
		t.Fatalf("second body lacks summary: %s", second)
	}
	if !strings.Contains(second, "second") {
		t.Fatalf("second body lost newest user message: %s", second)
	}
}

func TestPipelineResponsesStringInputPassthrough(t *testing.T) {
	const responseBody = `{"id":"resp_raw","object":"response","status":"completed","output":[]}`
	transport := &scriptTransport{responses: []string{responseBody}}
	s := newPipelineTestServer(t, transport)
	body := `{"model":"gpt-test","input":"raw input","previous_response_id":"ignored","stream":false}`
	w := pipelinePost(t, s, "/v1/responses", body)
	if w.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
	}
	if transport.rounds != 1 || len(transport.bodies) != 1 {
		t.Fatalf("passthrough rounds=%d bodies=%v", transport.rounds, transport.bodies)
	}
	if transport.bodies[0] != body {
		t.Fatalf("outbound body was rewritten: %s", transport.bodies[0])
	}
	if w.Body.String() != responseBody {
		t.Fatalf("response body was rewritten: %s", w.Body.String())
	}
	if w.Header().Get("Content-Type") != "application/json" {
		t.Fatalf("content type = %q", w.Header().Get("Content-Type"))
	}
}

func TestPipelineResponsesStringInputBypassSkipsBodyValidation(t *testing.T) {
	const responseBody = `{"id":"resp_raw","object":"response","status":"completed","output":[]}`
	cases := []struct {
		name string
		body string
	}{
		{"malformed_trailing", `{"model":"gpt-test","input":"raw input","broken":`},
		{"trailing_garbage", `{"input":"raw input"} trailing`},
		{"escaped_key", `{"\u0069nput":"raw input"}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			transport := &scriptTransport{responses: []string{responseBody}}
			s := newPipelineTestServer(t, transport)
			w := pipelinePost(t, s, "/v1/responses", tc.body)
			if w.Code != http.StatusOK {
				t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
			}
			if len(transport.bodies) != 1 || transport.bodies[0] != tc.body {
				t.Fatalf("outbound body was modified: %v", transport.bodies)
			}
			if w.Body.String() != responseBody {
				t.Fatalf("response body was rewritten: %s", w.Body.String())
			}
		})
	}
}

func TestPipelineResponsesInputIsStringTopLevelOnly(t *testing.T) {
	cases := []struct {
		body string
		want bool
	}{
		{`{"input":"x"}`, true},
		{`{"model":"m","input" : "x","other":[1,{"a":"}"}]}`, true},
		{`{"metadata":{"input":"x"},"input":["x"]}`, false},
		{`{"input":["x"]}`, false},
		{`{"input":{"text":"x"}}`, false},
		{`{"input":"x","input":["y"]}`, false},
		{`{"input":["y"],"input":"x"}`, true},
	}
	for _, tc := range cases {
		if got := pipelineResponsesInputIsString([]byte(tc.body)); got != tc.want {
			t.Fatalf("pipelineResponsesInputIsString(%s)=%v want %v", tc.body, got, tc.want)
		}
	}
}

func TestPipelineGoogleCompressLoop(t *testing.T) {
	transport := &scriptTransport{responses: []string{
		`{"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"name":"compress","args":{"content":"m0–m1 topic\nsummary text"}}}]},"finishReason":"STOP"}]}`,
		`{"candidates":[{"content":{"role":"model","parts":[{"text":"done"}]},"finishReason":"STOP"}]}`,
	}}
	s := newPipelineTestServer(t, transport)
	body := `{"contents":[{"role":"user","parts":[{"text":"first"}]},{"role":"model","parts":[{"text":"reply"}]},{"role":"user","parts":[{"text":"second"}]}]}`
	w := pipelinePost(t, s, "/v1beta/models/gemini-test:generateContent", body)
	if w.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
	}
	if transport.rounds != 2 {
		t.Fatalf("rounds=%d want 2; bodies=%v", transport.rounds, transport.bodies)
	}
	if !strings.Contains(transport.bodies[0], `"compress"`) {
		t.Fatalf("first body lacks ACP tools: %s", transport.bodies[0])
	}
	second := transport.bodies[1]
	if !strings.Contains(second, "[Compressed conversation section]") || !strings.Contains(second, "summary text") {
		t.Fatalf("second body lacks summary: %s", second)
	}
	if !strings.Contains(second, "second") {
		t.Fatalf("second body lost newest user message: %s", second)
	}
}

func TestPipelineOpenAIStreamCompressLoop(t *testing.T) {
	transport := &scriptTransport{responses: []string{
		"data: {\"id\":\"chatcmpl-stream\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"test-model\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"tool_calls\":[{\"index\":0,\"id\":\"call1\",\"type\":\"function\",\"function\":{\"name\":\"compress\",\"arguments\":\"{\\\"content\\\":\\\"m0–m1 topic\\\\nsummary text\\\"}\"}}]},\"finish_reason\":\"tool_calls\"}]}\n\ndata: [DONE]\n\n",
		"data: {\"id\":\"chatcmpl-stream\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"test-model\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"done\"},\"finish_reason\":null}]}\n\ndata: {\"id\":\"chatcmpl-stream\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"test-model\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n",
	}}
	s := newPipelineTestServer(t, transport)
	body := `{"model":"test-model","stream":true,"messages":[{"role":"user","content":"first"},{"role":"assistant","content":"reply"},{"role":"user","content":"second"}]}`
	w := pipelinePost(t, s, "/v1/chat/completions", body)
	if w.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
	}
	if transport.rounds != 2 {
		t.Fatalf("rounds=%d want 2; bodies=%v", transport.rounds, transport.bodies)
	}
	if !strings.Contains(w.Body.String(), "done") {
		t.Fatalf("client stream lacks final content: %s", w.Body.String())
	}
	if !strings.Contains(transport.bodies[1], "[Compressed conversation section]") || !strings.Contains(transport.bodies[1], "summary text") {
		t.Fatalf("second body lacks summary: %s", transport.bodies[1])
	}
}

func openAIToolResponse(t *testing.T, name string, args map[string]any) string {
	t.Helper()
	argBytes, err := json.Marshal(args)
	if err != nil {
		t.Fatal(err)
	}
	body, err := json.Marshal(map[string]any{
		"id": "chatcmpl-tool", "object": "chat.completion",
		"choices": []any{map[string]any{
			"index": 0,
			"message": map[string]any{
				"role": "assistant", "content": nil,
				"tool_calls": []any{map[string]any{
					"id": "call1", "type": "function",
					"function": map[string]any{"name": name, "arguments": string(argBytes)},
				}},
			},
			"finish_reason": "tool_calls",
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	return string(body)
}

func TestPipelineDeleteAndDecompress(t *testing.T) {
	final := `{"id":"chatcmpl-final","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":"done"},"finish_reason":"stop"}]}`
	requestBody := `{"model":"test-model","messages":[{"role":"user","content":"first"},{"role":"assistant","content":"reply"},{"role":"user","content":"second"}]}`
	compressArgs := map[string]any{"content": "m0–m1 topic\nsummary text"}

	t.Run("delete", func(t *testing.T) {
		transport := &scriptTransport{responses: []string{
			openAIToolResponse(t, "compress", compressArgs),
			openAIToolResponse(t, "decompress", map[string]any{"blockId": "b0"}),
			openAIToolResponse(t, "delete", map[string]any{"blockId": "b0"}),
			final,
		}}
		s := newPipelineTestServer(t, transport)
		w := pipelinePost(t, s, "/v1/chat/completions", requestBody)
		if w.Code != http.StatusOK {
			t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
		}
		if transport.rounds != 4 {
			t.Fatalf("rounds=%d want 4", transport.rounds)
		}
		third := transport.bodies[3]
		if strings.Contains(third, "[Compressed conversation section]") {
			t.Fatalf("summary still present after delete: %s", third)
		}
		if !strings.Contains(third, "first") || !strings.Contains(third, `"reply"`) {
			t.Fatalf("deleted block content was not expanded: %s", third)
		}
		if len(s.pipelineStore.Snapshot()) != 0 {
			t.Fatal("deleted block still present in store")
		}
	})

	t.Run("decompress", func(t *testing.T) {
		transport := &scriptTransport{responses: []string{
			openAIToolResponse(t, "compress", compressArgs),
			openAIToolResponse(t, "decompress", map[string]any{"blockId": "b0"}),
			final,
		}}
		s := newPipelineTestServer(t, transport)
		w := pipelinePost(t, s, "/v1/chat/completions", requestBody)
		if w.Code != http.StatusOK {
			t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
		}
		if transport.rounds != 3 {
			t.Fatalf("rounds=%d want 3", transport.rounds)
		}
		third := transport.bodies[2]
		if !strings.Contains(third, "[Compressed conversation section]") || !strings.Contains(third, "summary text") {
			t.Fatalf("compressed view missing after decompress: %s", third)
		}
		if !strings.Contains(third, "b0 content:") || !strings.Contains(third, "first") || !strings.Contains(third, `"reply"`) {
			t.Fatalf("decompressed appendix missing: %s", third)
		}
		if len(s.pipelineStore.Snapshot()) != 1 {
			t.Fatal("decompress must not modify the ledger")
		}
	})
}

func TestPipelinePluginModeRetainedTool(t *testing.T) {
	transport := &scriptTransport{responses: []string{
		openAIToolResponse(t, "compress", map[string]any{"content": "m0–m1 topic\nsummary text"}),
	}}
	no := false
	s, err := New(Options{Client: &http.Client{Transport: transport}, Logf: t.Logf, AgentMode: true, AsyncEmergencyCompression: &no})
	if err != nil {
		t.Fatal(err)
	}
	body := `{"model":"test-model","messages":[{"role":"user","content":"first"},{"role":"assistant","content":"reply"},{"role":"user","content":"second"}]}`
	req := httptest.NewRequest(http.MethodPost, "http://example.com/v1/chat/completions", strings.NewReader(body))
	req = req.WithContext(WithUpstreamBase(req.Context(), &url.URL{Scheme: "https", Host: "upstream.test"}))
	req.Header.Set("x-bili-plugin", "dsh")
	req.Header.Set("x-bili-plugin-conversation", "conv-1")
	w := httptest.NewRecorder()
	s.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "compress") {
		t.Fatalf("plugin mode response should carry the ACP tool call to the host: %s", w.Body.String())
	}
	if strings.Contains(transport.bodies[0], `"compress"`) && strings.Contains(transport.bodies[0], `"tools"`) && strings.Contains(transport.bodies[0], "Replace consumed") {
		t.Fatalf("plugin mode request must not inject ACP tools: %s", transport.bodies[0])
	}
	toolReq := httptest.NewRequest(http.MethodPost, "http://example.com/__bili/plugin/tool", strings.NewReader(`{"conversationId":"conv-1","tool":"compress","args":{"content":"m0–m1 topic\nsummary text"}}`))
	toolReq.Header.Set("Content-Type", "application/json")
	toolW := httptest.NewRecorder()
	s.ServeManagement(toolW, toolReq)
	if toolW.Code != http.StatusOK {
		t.Fatalf("plugin tool status=%d body=%s", toolW.Code, toolW.Body.String())
	}
	if !strings.Contains(toolW.Body.String(), "committed") {
		t.Fatalf("plugin tool response = %s", toolW.Body.String())
	}
	if len(s.pipelineStore.Snapshot()) != 1 {
		t.Fatal("plugin-mode compress did not persist a pipeline block")
	}
}

func TestPipelineEmergencyMarkerRejectsRequest(t *testing.T) {
	transport := &scriptTransport{responses: []string{`{}`}}
	s := newPipelineTestServer(t, transport)
	body := `{"model":"test-model","messages":[{"role":"user","content":"first"},{"role":"assistant","content":"reply"},{"role":"user","content":"second"}]}`
	req, err := newopenai.Parse([]byte(body))
	if err != nil {
		t.Fatal(err)
	}
	hunits := req.Hunits()
	hashes := make([][32]byte, len(hunits))
	for i := range hunits {
		hashes[i] = hunits[i].Hash
	}
	marker := s.pipelineEmergency.Mark(hashes)
	defer s.pipelineEmergency.Clear(marker)
	w := pipelinePost(t, s, "/v1/chat/completions", body)
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "beingCompressed") {
		t.Fatalf("missing beingCompressed error: %s", w.Body.String())
	}
	if transport.rounds != 0 {
		t.Fatalf("marked request went upstream %d times", transport.rounds)
	}
}

func TestPipelinePersistentCompressionAcrossRequests(t *testing.T) {
	transport := &scriptTransport{responses: []string{
		`{"id":"chatcmpl-test","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":null,"tool_calls":[{"id":"call1","type":"function","function":{"name":"compress","arguments":"{\"content\":\"m0–m1 topic\\nsummary text\"}"}}]},"finish_reason":"tool_calls"}]}`,
		`{"id":"chatcmpl-test","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":"done"},"finish_reason":"stop"}]}`,
		`{"id":"chatcmpl-test","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":"cached"},"finish_reason":"stop"}]}`,
	}}
	s := newPipelineTestServer(t, transport)
	body := `{"model":"test-model","messages":[{"role":"user","content":"first"},{"role":"assistant","content":"reply"},{"role":"user","content":"second"}]}`
	if w := pipelinePost(t, s, "/v1/chat/completions", body); w.Code != http.StatusOK {
		t.Fatalf("first status=%d body=%s", w.Code, w.Body.String())
	}
	if w := pipelinePost(t, s, "/v1/chat/completions", body); w.Code != http.StatusOK {
		t.Fatalf("second status=%d body=%s", w.Code, w.Body.String())
	}
	if transport.rounds != 3 {
		t.Fatalf("rounds=%d want 3 (2 for first request + 1 for matched second request); bodies=%v", transport.rounds, transport.bodies)
	}
	secondRequestOutbound := transport.bodies[2]
	if !strings.Contains(secondRequestOutbound, "[Compressed conversation section]") || !strings.Contains(secondRequestOutbound, "summary text") {
		t.Fatalf("second request did not reuse compressed block: %s", secondRequestOutbound)
	}
	if strings.Contains(secondRequestOutbound, `"first"`) || strings.Contains(secondRequestOutbound, `"reply"`) {
		t.Fatalf("second request still sent folded messages: %s", secondRequestOutbound)
	}
}
