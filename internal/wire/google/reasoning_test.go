package google

import (
	"testing"

	"billioncontext/internal/core"
)

func googleTestPtr(s string) *string { return &s }

func TestSplitToolCallRendersEmptyThought(t *testing.T) {
	empty := func() BiliMessage {
		m := BiliMessage{ID: "empty-thinking", Role: core.RoleAssistant, ContentType: core.ContentReasoning, Text: googleTestPtr("")}
		m.ReasoningPresent = true
		return m
	}
	call := func(id string) BiliMessage {
		m := BiliMessage{Role: core.RoleAssistant, ContentType: core.ContentToolCall, Text: googleTestPtr("{}"), ToolName: googleTestPtr("bash"), ToolCallID: googleTestPtr(id)}
		m.ReasoningPresent = true
		return m
	}
	result := func(id string) BiliMessage {
		return BiliMessage{Role: core.RoleTool, ContentType: core.ContentToolResult, Text: googleTestPtr("ok"), ToolCallID: googleTestPtr(id)}
	}
	messages := []BiliMessage{
		{ID: "reason", Role: core.RoleAssistant, ContentType: core.ContentReasoning, Text: googleTestPtr("think")},
		empty(),
		call("a"),
		result("a"),
		empty(),
		call("b"),
		result("b"),
	}
	out := CoreToGoogle(messages, "gemini")
	if len(out) != 4 {
		t.Fatalf("got %d contents, want model/user/model/user: %#v", len(out), out)
	}
	first := out[0].Parts
	if len(first) != 2 || first[0].Thought == nil || !*first[0].Thought || first[0].Text == nil || *first[0].Text != "think" {
		t.Fatalf("first model parts = %#v, want real thought + functionCall", first)
	}
	second := out[2].Parts
	if len(second) != 2 || second[0].Thought == nil || !*second[0].Thought || second[0].Text == nil || *second[0].Text != "" {
		t.Fatalf("second model parts = %#v, want empty thought + functionCall", second)
	}
	if second[1].FunctionCall == nil {
		t.Fatalf("second model missing functionCall: %#v", second)
	}
}

func TestGoogleDecodeMarksSplitFunctionCalls(t *testing.T) {
	body := []byte(`{"contents":[{"role":"model","parts":[
		{"text":"think","thought":true},
		{"functionCall":{"name":"bash","args":{}}},
		{"functionCall":{"name":"bash","args":{}}}
	]}]}`)
	request, _, err := DecodeRequest(body)
	if err != nil {
		t.Fatal(err)
	}
	flat := GoogleToCore(request)
	calls := 0
	for _, message := range flat.Msgs {
		if message.ContentType != core.ContentToolCall {
			continue
		}
		calls++
		if !message.ReasoningPresent {
			t.Fatalf("function call %q lost its thought marker", message.ID)
		}
	}
	if calls != 2 {
		t.Fatalf("decoded %d function calls, want 2", calls)
	}
}
