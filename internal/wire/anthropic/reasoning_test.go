package anthropic

import (
	"testing"

	"billioncontext/internal/core"
)

func anthropicTestPtr(s string) *string { return &s }

func TestSplitToolCallRendersEmptyThinking(t *testing.T) {
	empty := func() BiliMessage {
		m := BiliMessage{ID: "empty-thinking", Role: core.RoleAssistant, ContentType: core.ContentReasoning, Text: anthropicTestPtr("")}
		m.ReasoningPresent = true
		return m
	}
	call := func(id string) BiliMessage {
		m := BiliMessage{Role: core.RoleAssistant, ContentType: core.ContentToolCall, Text: anthropicTestPtr("{}"), ToolName: anthropicTestPtr("bash"), ToolCallID: anthropicTestPtr(id)}
		m.ReasoningPresent = true
		return m
	}
	result := func(id string) BiliMessage {
		return BiliMessage{Role: core.RoleTool, ContentType: core.ContentToolResult, Text: anthropicTestPtr("ok"), ToolCallID: anthropicTestPtr(id)}
	}
	reason := BiliMessage{ID: "reason", Role: core.RoleAssistant, ContentType: core.ContentReasoning, Text: anthropicTestPtr("think")}
	reason.ThinkingSignature = "sig"
	messages := []BiliMessage{
		reason,
		empty(),
		call("a"),
		result("a"),
		empty(),
		call("b"),
		result("b"),
	}
	out := CoreToAnthropic(messages, nil)
	if len(out) != 4 {
		t.Fatalf("got %d messages, want assistant/user/assistant/user: %#v", len(out), out)
	}
	first := out[0].Content.Blocks
	if len(first) != 2 || first[0].ThinkingBlock == nil || first[0].ThinkingBlock.Thinking != "think" {
		t.Fatalf("first assistant blocks = %#v, want real thinking + tool_use", first)
	}
	second := out[2].Content.Blocks
	if len(second) != 2 || second[0].ThinkingBlock == nil || second[0].ThinkingBlock.Thinking != "" {
		t.Fatalf("second assistant blocks = %#v, want empty thinking + tool_use", second)
	}
	if second[1].ToolUseBlock == nil {
		t.Fatalf("second assistant missing tool_use: %#v", second)
	}
}

func TestAnthropicDecodeMarksSplitToolUses(t *testing.T) {
	body := []byte(`{"model":"claude","max_tokens":100,"messages":[
		{"role":"assistant","content":[
			{"type":"thinking","thinking":"think","signature":"sig"},
			{"type":"tool_use","id":"a","name":"bash","input":{}},
			{"type":"tool_use","id":"b","name":"bash","input":{}}
		]},
		{"role":"user","content":[
			{"type":"tool_result","tool_use_id":"a","content":"ok"},
			{"type":"tool_result","tool_use_id":"b","content":"ok"}
		]}
	]}`)
	request, _, err := DecodeRequest(body)
	if err != nil {
		t.Fatal(err)
	}
	flat := AnthropicToCore(request)
	calls := 0
	for _, message := range flat.Msgs {
		if message.ContentType != core.ContentToolCall {
			continue
		}
		calls++
		if !message.ReasoningPresent {
			t.Fatalf("tool use %q lost its thinking marker", message.ID)
		}
	}
	if calls != 2 {
		t.Fatalf("decoded %d tool uses, want 2", calls)
	}
}
