package responses

import (
	"testing"

	"billioncontext/internal/core"
)

func responsesTestPtr(s string) *string { return &s }

func TestSplitToolCallRendersEmptyReasoningItem(t *testing.T) {
	empty := func() BiliMessage {
		m := BiliMessage{ID: "empty-thinking", Role: core.RoleAssistant, ContentType: core.ContentReasoning, Text: responsesTestPtr("")}
		m.ReasoningPresent = true
		return m
	}
	call := func(id string) BiliMessage {
		m := BiliMessage{Role: core.RoleAssistant, ContentType: core.ContentToolCall, Text: responsesTestPtr("{}"), ToolName: responsesTestPtr("bash"), ToolCallID: responsesTestPtr(id)}
		m.ReasoningPresent = true
		return m
	}
	result := func(id string) BiliMessage {
		return BiliMessage{Role: core.RoleTool, ContentType: core.ContentToolResult, Text: responsesTestPtr("ok"), ToolCallID: responsesTestPtr(id)}
	}
	reasoning := BiliMessage{ID: "reason", Role: core.RoleAssistant, ContentType: core.ContentReasoning, Text: responsesTestPtr("think")}
	reasoning.RawResponsesItem = []byte(`{"type":"reasoning","summary":[{"type":"summary_text","text":"think"}]}`)
	messages := []BiliMessage{
		reasoning,
		empty(),
		call("a"),
		result("a"),
		empty(),
		call("b"),
		result("b"),
	}
	out := CoreToResponses(messages, nil)
	if len(out) != 6 {
		t.Fatalf("got %d items, want reasoning/function_call/output/reasoning/function_call/output: %#v", len(out), out)
	}
	if out[0].Type != "reasoning" || out[3].Type != "reasoning" {
		t.Fatalf("reasoning items misplaced: %#v", out)
	}
	if out[1].Type != "function_call" || out[4].Type != "function_call" || out[2].Type != "function_call_output" || out[5].Type != "function_call_output" {
		t.Fatalf("tool items misplaced: %#v", out)
	}
	encoded, err := out[3].MarshalJSON()
	if err != nil {
		t.Fatal(err)
	}
	if string(encoded) != `{"type":"reasoning","summary":[]}` {
		t.Fatalf("empty reasoning item = %s", encoded)
	}
}

func TestResponsesDecodeMarksSplitFunctionCalls(t *testing.T) {
	body := []byte(`{"model":"gpt","input":[
		{"type":"reasoning","summary":[{"type":"summary_text","text":"think"}]},
		{"type":"function_call","call_id":"a","name":"bash","arguments":"{}"},
		{"type":"function_call","call_id":"b","name":"bash","arguments":"{}"},
		{"type":"function_call_output","call_id":"a","output":"ok"},
		{"type":"function_call_output","call_id":"b","output":"ok"}
	]}`)
	request, _, err := DecodeRequest(body)
	if err != nil {
		t.Fatal(err)
	}
	projection := ResponsesToCore(request)
	calls := 0
	for _, message := range projection.Msgs {
		if message.ContentType != core.ContentToolCall {
			continue
		}
		calls++
		if !message.ReasoningPresent {
			t.Fatalf("function call %q lost its reasoning marker", message.ID)
		}
	}
	if calls != 2 {
		t.Fatalf("decoded %d function calls, want 2", calls)
	}
}
