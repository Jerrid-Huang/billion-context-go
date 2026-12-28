package server

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

func TestPipelineOpenAILegacyFunctionCallOutbound(t *testing.T) {
	transport := &scriptTransport{responses: []string{
		`{"id":"chatcmpl-test","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":"done"},"finish_reason":"stop"}]}`,
	}}
	s := newPipelineTestServer(t, transport)
	body := `{"model":"test-model","messages":[
		{"role":"user","content":"old"},
		{"role":"assistant","content":"calling","function_call":{"name":"get_weather","arguments":"{\"city\":\"Paris\"}"}},
		{"role":"function","name":"get_weather","content":"sunny\nrain"},
		{"role":"user","content":"latest"}
	]}`
	w := pipelinePost(t, s, "/v1/chat/completions", body)
	if w.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
	}
	if transport.rounds != 1 {
		t.Fatalf("rounds=%d want 1", transport.rounds)
	}
	outbound := transport.bodies[0]
	if !strings.Contains(outbound, `"function_call"`) || !strings.Contains(outbound, `"role":"function"`) {
		t.Fatalf("outbound lost legacy function_call shape: %s", outbound)
	}
	if strings.Contains(outbound, `"tool_calls"`) || strings.Contains(outbound, `"tool_call_id"`) {
		t.Fatalf("outbound rewrote legacy call as modern tool call: %s", outbound)
	}
	if !strings.Contains(outbound, `"calling"`) {
		t.Fatalf("outbound lost assistant content or exact function result: %s", outbound)
	}
	var parsed struct {
		Messages []map[string]json.RawMessage `json:"messages"`
	}
	if err := json.Unmarshal([]byte(outbound), &parsed); err != nil {
		t.Fatalf("outbound is not JSON: %v", err)
	}
	foundCall, foundResult := false, false
	for _, msg := range parsed.Messages {
		var role string
		_ = json.Unmarshal(msg["role"], &role)
		if role == "assistant" {
			if raw, ok := msg["function_call"]; ok && strings.Contains(string(raw), `"get_weather"`) {
				foundCall = true
			}
		}
		if role == "function" {
			var name, content string
			_ = json.Unmarshal(msg["name"], &name)
			_ = json.Unmarshal(msg["content"], &content)
			if name == "get_weather" && content == "sunny\nrain" {
				foundResult = true
			}
		}
	}
	if !foundCall || !foundResult {
		t.Fatalf("outbound legacy call/result not preserved: call=%v result=%v body=%s", foundCall, foundResult, outbound)
	}
}

func TestPipelineOpenAILegacyFunctionCallInvalidPairing(t *testing.T) {
	transport := &scriptTransport{responses: []string{`{}`}}
	s := newPipelineTestServer(t, transport)
	body := `{"model":"test-model","messages":[{"role":"function","name":"get_weather","content":"sunny"}]}`
	w := pipelinePost(t, s, "/v1/chat/completions", body)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
	}
	if transport.rounds != 0 {
		t.Fatalf("invalid legacy pairing went upstream %d times", transport.rounds)
	}
}
