package openai

import (
	"testing"

	"billioncontext/internal/core"
)

func openaiTestPtr(s string) *string { return &s }

func TestSplitToolCallRendersEmptyReasoning(t *testing.T) {
	empty := func() BiliMessage {
		m := BiliMessage{ID: "empty-thinking", Role: core.RoleAssistant, ContentType: core.ContentReasoning, Text: openaiTestPtr("")}
		m.ReasoningPresent = true
		return m
	}
	call := func(id string) BiliMessage {
		m := BiliMessage{Role: core.RoleAssistant, ContentType: core.ContentToolCall, Text: openaiTestPtr("{}"), ToolName: openaiTestPtr("bash"), ToolCallID: openaiTestPtr(id)}
		m.ReasoningPresent = true
		return m
	}
	result := func(id string) BiliMessage {
		return BiliMessage{Role: core.RoleTool, ContentType: core.ContentToolResult, Text: openaiTestPtr("ok"), ToolCallID: openaiTestPtr(id)}
	}
	messages := []BiliMessage{
		{ID: "reason", Role: core.RoleAssistant, ContentType: core.ContentReasoning, Text: openaiTestPtr("think")},
		empty(),
		call("a"),
		result("a"),
		empty(),
		call("b"),
		result("b"),
	}
	out := CoreToOpenAI(messages)
	if len(out) != 4 {
		t.Fatalf("got %d messages, want assistant/tool/assistant/tool: %#v", len(out), out)
	}
	if out[0].ReasoningContent == nil || *out[0].ReasoningContent != "think" {
		t.Fatalf("first assistant reasoning = %v, want think", out[0].ReasoningContent)
	}
	if out[2].ReasoningContent == nil || *out[2].ReasoningContent != "" {
		t.Fatalf("second assistant reasoning = %v, want empty string present", out[2].ReasoningContent)
	}
	if len(out[0].ToolCalls) != 1 || len(out[2].ToolCalls) != 1 {
		t.Fatalf("tool calls split incorrectly: %#v", out)
	}
}

func TestOpenAIDecodeMarksSplitToolCalls(t *testing.T) {
	body := []byte(`{"model":"deepseek","messages":[
		{"role":"assistant","reasoning_content":"think","tool_calls":[
			{"id":"a","type":"function","function":{"name":"bash","arguments":"{}"}},
			{"id":"b","type":"function","function":{"name":"bash","arguments":"{}"}}
		]},
		{"role":"tool","tool_call_id":"a","content":"ok"},
		{"role":"tool","tool_call_id":"b","content":"ok"}
	]}`)
	request, _, err := DecodeRequest(body)
	if err != nil {
		t.Fatal(err)
	}
	flat := OpenAIToCore(request)
	calls := 0
	for _, message := range flat.Msgs {
		if message.ContentType != core.ContentToolCall {
			continue
		}
		calls++
		if !message.ReasoningPresent {
			t.Fatalf("tool call %q lost its reasoning marker", message.ID)
		}
	}
	if calls != 2 {
		t.Fatalf("decoded %d tool calls, want 2", calls)
	}
}
