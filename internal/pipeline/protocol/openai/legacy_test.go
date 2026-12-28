package openai

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	"billioncontext/internal/identity"
	"billioncontext/internal/pipeline"
	"billioncontext/internal/pipeline/protocol"
)

func TestParseLegacyFunctionCallAndResult(t *testing.T) {
	body := []byte(`{"model":"m","messages":[
		{"role":"user","content":"hi"},
		{"role":"assistant","content":"calling","function_call":{"name":"get_weather","arguments":"{\"city\":\"Paris\"}"}},
		{"role":"function","name":"get_weather","content":"sunny\nrain"},
		{"role":"user","content":"after"}
	]}`)
	req, err := Parse(body)
	if err != nil {
		t.Fatalf("Parse failed: %v", err)
	}
	var toolUnit *pipeline.Hunit
	hunits := req.Hunits()
	for i := range hunits {
		if hunits[i].Unit != nil && hunits[i].Unit.Body != nil && hunits[i].Unit.Body.Type == pipeline.MessageTypeToolCall {
			toolUnit = &hunits[i]
			break
		}
	}
	if toolUnit == nil {
		t.Fatalf("legacy function call was not parsed as toolcall: %#v", hunits)
	}
	callRaw := []byte(`"function_call":{"name":"get_weather","arguments":"{\"city\":\"Paris\"}"}`)
	if !bytes.Equal(toolUnit.Unit.Body.ToolCall.Raw, callRaw) {
		t.Fatalf("tool call raw = %s, want %s", toolUnit.Unit.Body.ToolCall.Raw, callRaw)
	}
	assertAliasesBody(t, body, toolUnit.Unit.Body.ToolCall.Raw)
	if len(toolUnit.Unit.Body.Parts) != 1 {
		t.Fatalf("tool result parts = %#v", toolUnit.Unit.Body.Parts)
	}
	resultRaw := []byte(`{"role":"function","name":"get_weather","content":"sunny\nrain"}`)
	if !bytes.Equal(toolUnit.Unit.Body.Parts[0].Raw, resultRaw) {
		t.Fatalf("tool result raw = %s, want %s", toolUnit.Unit.Body.Parts[0].Raw, resultRaw)
	}
	if toolUnit.Unit.Body.Parts[0].Kind != pipeline.ContentKindObject {
		t.Fatalf("tool result kind = %q", toolUnit.Unit.Body.Parts[0].Kind)
	}
	resultToken := []byte(`"sunny\nrain"`)
	assertAliasesBody(t, body, toolUnit.Unit.Body.Parts[0].Raw)
	argsHash, err := identity.ToolArgsHash([]byte(`{"city":"Paris"}`))
	if err != nil {
		t.Fatal(err)
	}
	toolHash := identity.ToolCallHash("get_weather", argsHash)
	resultHash, err := identity.ExactTextHash(resultToken)
	if err != nil {
		t.Fatal(err)
	}
	want := identity.UnitHash(pipeline.MessageTypeToolCall, "assistant", &toolHash, [][32]byte{resultHash})
	assertUnitHash(t, *toolUnit, want)
}

func TestParseLegacyFunctionCallStrictErrors(t *testing.T) {
	call := `{"role":"assistant","content":null,"function_call":{"name":"f","arguments":"{}"}}`
	result := `{"role":"function","name":"f","content":"ok"}`
	cases := []struct {
		name string
		body string
	}{
		{"orphan_result", `{"messages":[{"role":"function","name":"f","content":"ok"}]}`},
		{"missing_result", `{"messages":[` + call + `]}`},
		{"duplicate_result", `{"messages":[` + call + `,` + result + `,` + result + `]}`},
		{"mismatched_name", `{"messages":[` + call + `,{"role":"function","name":"g","content":"ok"}]}`},
		{"missing_result_name", `{"messages":[` + call + `,{"role":"function","content":"ok"}]}`},
		{"empty_result_name", `{"messages":[` + call + `,{"role":"function","name":"","content":"ok"}]}`},
		{"empty_call_name", `{"messages":[` + `{"role":"assistant","function_call":{"name":"","arguments":"{}"}}` + `,` + result + `]}`},
		{"missing_call_name", `{"messages":[` + `{"role":"assistant","function_call":{"arguments":"{}"}}` + `,` + result + `]}`},
		{"arguments_not_string", `{"messages":[` + `{"role":"assistant","function_call":{"name":"f","arguments":{}}}` + `,` + result + `]}`},
		{"invalid_arguments_json", `{"messages":[` + `{"role":"assistant","function_call":{"name":"f","arguments":"{bad"}}` + `,` + result + `]}`},
		{"mixed_tool_calls_and_function_call", `{"messages":[{"role":"assistant","tool_calls":[{"id":"a","type":"function","function":{"name":"f","arguments":"{}"}}],"function_call":{"name":"f","arguments":"{}"}},{"role":"tool","tool_call_id":"a","content":"ok"},` + result + `]}`},
		{"interrupted_by_user", `{"messages":[` + call + `,{"role":"user","content":"hi"},` + result + `]}`},
		{"interrupted_by_assistant", `{"messages":[` + call + `,{"role":"assistant","content":"again"},` + result + `]}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := Parse([]byte(tc.body)); err == nil {
				t.Fatalf("Parse accepted %s: %s", tc.name, tc.body)
			}
		})
	}
}

func TestRenderLegacyFunctionCallMergesAssistantContent(t *testing.T) {
	req := mustParse(t, `{"model":"m","messages":[]}`)
	callRaw := []byte(`"function_call":{"name":"get_weather","arguments":"{\"city\":\"Paris\"}"}`)
	resultRaw := []byte(`{"role":"function","name":"get_weather","content":"sunny\nrain"}`)
	body, err := req.Render([]protocol.RenderMessage{
		{Role: "user", Type: pipeline.MessageTypeMessage, Parts: []protocol.RenderPart{{Raw: []byte(`"content":"u"`), Kind: pipeline.ContentKindField}}},
		{Role: "assistant", Type: pipeline.MessageTypeMessage, Parts: []protocol.RenderPart{{Raw: []byte(`"content":"calling"`), Kind: pipeline.ContentKindField}}},
		{
			Role: "assistant", Type: pipeline.MessageTypeToolCall,
			ToolCall: &pipeline.ToolCall{Raw: callRaw, Kind: "function_call", Name: "get_weather"},
			Parts:    []protocol.RenderPart{{Raw: resultRaw, Kind: pipeline.ContentKindObject}},
			Tag:      "TAG\n",
		},
	}, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	msgs := decodeMessages(t, body)
	if len(msgs) != 4 {
		t.Fatalf("messages = %d, want user + assistant call + tag + raw result: %s", len(msgs), body)
	}
	if msgs[1].role != "assistant" || string(msgs[1].contentRaw) != `"calling"` {
		t.Fatalf("assistant = %s", msgs[1].raw)
	}
	var assistant map[string]json.RawMessage
	if err := json.Unmarshal(msgs[1].raw, &assistant); err != nil {
		t.Fatal(err)
	}
	if string(assistant["function_call"]) != string(callRaw[len(`"function_call":`):]) {
		t.Fatalf("function_call = %s, want %s", assistant["function_call"], callRaw)
	}
	if _, ok := assistant["tool_calls"]; ok {
		t.Fatalf("legacy call rendered modern tool_calls: %s", body)
	}
	if msgs[2].role != "assistant" || len(msgs[2].contentList) != 1 ||
		string(msgs[2].contentList[0]) != `{"type":"text","text":"TAG\n"}` {
		t.Fatalf("tag message = %s", msgs[2].raw)
	}
	if msgs[3].role != "function" || !bytes.Contains(msgs[3].raw, []byte(`"sunny\nrain"`)) {
		t.Fatalf("function result = %s", msgs[3].raw)
	}
	if strings.Contains(string(body), "tool_call_id") {
		t.Fatalf("legacy result rendered tool_call_id: %s", body)
	}
}

func TestRenderLegacyFunctionCallStandalone(t *testing.T) {
	req := mustParse(t, `{"model":"m","messages":[]}`)
	resultRaw := []byte(`{"role":"function","name":"f","content":"ok"}`)
	body, err := req.Render([]protocol.RenderMessage{{
		Role: "assistant", Type: pipeline.MessageTypeToolCall,
		ToolCall: &pipeline.ToolCall{Raw: []byte(`"function_call":{"name":"f","arguments":"{}"}`), Kind: "function_call", Name: "f"},
		Parts:    []protocol.RenderPart{{Raw: resultRaw, Kind: pipeline.ContentKindObject}},
	}}, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	msgs := decodeMessages(t, body)
	if len(msgs) != 2 {
		t.Fatalf("messages = %s", body)
	}
	if string(msgs[0].contentRaw) != "null" {
		t.Fatalf("standalone legacy assistant content = %s, want null", msgs[0].contentRaw)
	}
	if msgs[1].role != "function" {
		t.Fatalf("result role = %s", msgs[1].role)
	}
}
