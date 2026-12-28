package openai

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	"billioncontext/internal/pipeline"
	"billioncontext/internal/pipeline/protocol"
)

type renderedMessage struct {
	raw         json.RawMessage
	role        string
	contentRaw  json.RawMessage
	contentText *string
	contentList []json.RawMessage
	reasoning   *string
	toolCalls   []json.RawMessage
	toolCallID  *string
}

func decodeMessages(t *testing.T, body []byte) []renderedMessage {
	t.Helper()
	var top struct {
		Messages []map[string]json.RawMessage `json:"messages"`
	}
	if err := json.Unmarshal(body, &top); err != nil {
		t.Fatalf("rendered body is not valid JSON: %v\n%s", err, body)
	}
	out := make([]renderedMessage, 0, len(top.Messages))
	for _, m := range top.Messages {
		var rm renderedMessage
		if rawRole, ok := m["role"]; ok {
			if err := json.Unmarshal(rawRole, &rm.role); err != nil {
				t.Fatalf("invalid role: %v", err)
			}
		}
		if rawContent, ok := m["content"]; ok {
			rm.contentRaw = append(json.RawMessage(nil), rawContent...)
			if len(rawContent) > 0 && rawContent[0] == '"' {
				var s string
				if err := json.Unmarshal(rawContent, &s); err != nil {
					t.Fatalf("invalid content string: %v", err)
				}
				rm.contentText = &s
			} else if len(rawContent) > 0 && rawContent[0] == '[' {
				var list []json.RawMessage
				if err := json.Unmarshal(rawContent, &list); err != nil {
					t.Fatalf("invalid content array: %v", err)
				}
				rm.contentList = list
			}
		}
		if raw, ok := m["reasoning_content"]; ok {
			var s string
			if err := json.Unmarshal(raw, &s); err != nil {
				t.Fatalf("invalid reasoning_content: %v", err)
			}
			rm.reasoning = &s
		}
		if raw, ok := m["tool_calls"]; ok {
			var list []json.RawMessage
			if err := json.Unmarshal(raw, &list); err != nil {
				t.Fatalf("invalid tool_calls: %v", err)
			}
			rm.toolCalls = list
		}
		if raw, ok := m["tool_call_id"]; ok {
			var s string
			if err := json.Unmarshal(raw, &s); err != nil {
				t.Fatalf("invalid tool_call_id: %v", err)
			}
			rm.toolCallID = &s
		}
		encoded, _ := json.Marshal(m)
		rm.raw = encoded
		out = append(out, rm)
	}
	return out
}

func TestRenderPreservesFieldsAndOrder(t *testing.T) {
	const body = `{"model":"gpt","temperature":0.25,"stream":true,"tools":[{"type":"function","function":{"name":"bash"}}],"custom":{"z":1},"messages":[{"role":"system","content":"orig"},{"role":"user","content":"old"}]}`
	original := append([]byte(nil), []byte(body)...)
	req := mustParse(t, body)
	messages := []protocol.RenderMessage{
		{Role: "user", Type: pipeline.MessageTypeMessage, Parts: []protocol.RenderPart{{Raw: []byte(`"content":"hello"`), Kind: pipeline.ContentKindField}}},
		{Role: "assistant", Type: pipeline.MessageTypeReasoning, Parts: []protocol.RenderPart{{Raw: []byte(`"reasoning_content":"think"`), Kind: pipeline.ContentKindField}}},
		{Role: "assistant", Type: pipeline.MessageTypeMessage, Parts: []protocol.RenderPart{{Raw: []byte(`"content":"answer"`), Kind: pipeline.ContentKindField}}},
		{Role: "user", Type: pipeline.MessageTypeMessage, Parts: []protocol.RenderPart{{Text: "synthetic"}}},
	}
	appendix := []protocol.RenderMessage{
		{Role: "user", Type: pipeline.MessageTypeMessage, Parts: []protocol.RenderPart{{Text: "extra"}}, Tag: "TAG\n"},
	}
	rendered, err := req.Render(messages, appendix, "proxy")
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal([]byte(body), original) {
		t.Fatal("Render mutated the original body")
	}
	renderedAgain, err := req.Render(messages, appendix, "proxy")
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(rendered, renderedAgain) {
		t.Fatal("Render is not deterministic")
	}
	var top map[string]json.RawMessage
	if err := json.Unmarshal(rendered, &top); err != nil {
		t.Fatalf("invalid rendered JSON: %v", err)
	}
	var origTop map[string]json.RawMessage
	if err := json.Unmarshal([]byte(body), &origTop); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"model", "temperature", "stream", "tools", "custom"} {
		if string(top[key]) != string(origTop[key]) {
			t.Fatalf("field %s = %s, want %s", key, top[key], origTop[key])
		}
	}
	if _, ok := top["messages"]; !ok {
		t.Fatal("messages field missing")
	}
	msgs := decodeMessages(t, rendered)
	if len(msgs) != 6 {
		t.Fatalf("messages = %d, want 6\n%s", len(msgs), rendered)
	}
	if msgs[0].role != "system" || len(msgs[0].contentList) != 1 ||
		string(msgs[0].contentList[0]) != `{"type":"text","text":"proxy"}` {
		t.Fatalf("synthetic system = %s", msgs[0].raw)
	}
	if msgs[1].role != "system" || string(msgs[1].contentRaw) != `"orig"` {
		t.Fatalf("hoisted system = %s", msgs[1].raw)
	}
	if msgs[2].role != "user" || string(msgs[2].contentRaw) != `"hello"` {
		t.Fatalf("user message = %s", msgs[2].raw)
	}
	if msgs[3].role != "assistant" || string(msgs[3].contentRaw) != `"answer"` || msgs[3].reasoning == nil || *msgs[3].reasoning != "think" {
		t.Fatalf("assistant message = %s", msgs[3].raw)
	}
	if msgs[4].role != "user" || len(msgs[4].contentList) != 1 || string(msgs[4].contentList[0]) != `{"type":"text","text":"synthetic"}` {
		t.Fatalf("synthetic message = %s", msgs[4].raw)
	}
	if msgs[5].role != "user" || len(msgs[5].contentList) != 2 ||
		string(msgs[5].contentList[0]) != `{"type":"text","text":"TAG\n"}` ||
		string(msgs[5].contentList[1]) != `{"type":"text","text":"extra"}` {
		t.Fatalf("appendix message = %s", msgs[5].raw)
	}
	if strings.Contains(string(rendered), `"old"`) {
		t.Fatal("old messages leaked into render")
	}
}

func TestRenderContentFieldsEmitIndependentMessages(t *testing.T) {
	req := mustParse(t, `{"model":"m","messages":[]}`)
	rendered, err := req.Render([]protocol.RenderMessage{{
		Role: "user", Type: pipeline.MessageTypeMessage,
		Parts: []protocol.RenderPart{
			{Raw: []byte(`"content":"a"`), Kind: pipeline.ContentKindField},
			{Raw: []byte(`"content":[{"type":"image_url","image_url":{"url":"https://e/x.png"}}]`), Kind: pipeline.ContentKindField},
		},
		Tag: "T",
	}}, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(rendered, []byte(`{"role":"user","content":[{"type":"text","text":"T"}]}`)) {
		t.Fatalf("tag not emitted as independent synthetic message: %s", rendered)
	}
	msgs := decodeMessages(t, rendered)
	if len(msgs) != 3 {
		t.Fatalf("messages = %d, want tag + two content messages: %s", len(msgs), rendered)
	}
	if string(msgs[1].contentRaw) != `"a"` || !bytes.Contains(msgs[2].contentRaw, []byte(`"image_url"`)) {
		t.Fatalf("content fields = %s / %s", msgs[1].raw, msgs[2].raw)
	}
}

func TestRenderToolCallReasoningGroupingAndTag(t *testing.T) {
	req := mustParse(t, `{"model":"m","messages":[]}`)
	call1 := `{"id":"c1","type":"function","function":{"name":"f","arguments":"{}"}}`
	call2 := `{"id":"c2","type":"function","function":{"name":"f","arguments":"{}"}}`
	res1 := `{"role":"tool","tool_call_id":"c1","content":"r1"}`
	res2 := `{"role":"tool","tool_call_id":"c2","content":"r2"}`
	rendered, err := req.Render([]protocol.RenderMessage{
		{Role: "assistant", Type: pipeline.MessageTypeReasoning, Parts: []protocol.RenderPart{{Raw: []byte(`"reasoning_content":"think"`), Kind: pipeline.ContentKindField}}},
		{Role: "assistant", Type: pipeline.MessageTypeToolCall,
			ToolCall: &pipeline.ToolCall{Raw: []byte(call1), Kind: "tool_calls", ID: "c1", Name: "f"},
			Parts:    []protocol.RenderPart{{Raw: []byte(res1), Kind: pipeline.ContentKindObject}}, Tag: "R\n"},
		{Role: "assistant", Type: pipeline.MessageTypeToolCall,
			ToolCall: &pipeline.ToolCall{Raw: []byte(call2), Kind: "tool_calls", ID: "c2", Name: "f"},
			Parts:    []protocol.RenderPart{{Raw: []byte(res2), Kind: pipeline.ContentKindObject}}},
		{Role: "assistant", Type: pipeline.MessageTypeMessage, Parts: []protocol.RenderPart{{Raw: []byte(`"content":"answer"`), Kind: pipeline.ContentKindField}}},
		{Role: "user", Type: pipeline.MessageTypeMessage, Parts: []protocol.RenderPart{{Text: "txt"}}},
	}, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	msgs := decodeMessages(t, rendered)
	if len(msgs) != 6 {
		t.Fatalf("messages = %d, want 6: %s", len(msgs), rendered)
	}
	if msgs[0].role != "assistant" || len(msgs[0].toolCalls) != 2 ||
		string(msgs[0].toolCalls[0]) != call1 || string(msgs[0].toolCalls[1]) != call2 ||
		msgs[0].reasoning == nil || *msgs[0].reasoning != "think" ||
		string(msgs[0].contentRaw) != "null" {
		t.Fatalf("grouped assistant call = %s", msgs[0].raw)
	}
	if msgs[1].role != "assistant" || len(msgs[1].contentList) != 1 || string(msgs[1].contentList[0]) != `{"type":"text","text":"R\n"}` {
		t.Fatalf("tag message = %s", msgs[1].raw)
	}
	if msgs[2].role != "tool" || msgs[2].toolCallID == nil || *msgs[2].toolCallID != "c1" || !bytes.Contains(msgs[2].raw, []byte(`"r1"`)) {
		t.Fatalf("result 1 = %s", msgs[2].raw)
	}
	if msgs[3].role != "tool" || msgs[3].toolCallID == nil || *msgs[3].toolCallID != "c2" || !bytes.Contains(msgs[3].raw, []byte(`"r2"`)) {
		t.Fatalf("result 2 = %s", msgs[3].raw)
	}
	if msgs[4].role != "assistant" || string(msgs[4].contentRaw) != `"answer"` {
		t.Fatalf("answer message = %s", msgs[4].raw)
	}
	if msgs[5].role != "user" || len(msgs[5].contentList) != 1 || string(msgs[5].contentList[0]) != `{"type":"text","text":"txt"}` {
		t.Fatalf("synthetic user message = %s", msgs[5].raw)
	}
}

func TestRenderAssistantContentAndFollowingToolCallsMerge(t *testing.T) {
	req := mustParse(t, `{"model":"m","messages":[]}`)
	call := `{"id":"c1","type":"function","function":{"name":"f","arguments":"{}"}}`
	res := `{"role":"tool","tool_call_id":"c1","content":"ok"}`
	rendered, err := req.Render([]protocol.RenderMessage{
		{Role: "assistant", Type: pipeline.MessageTypeMessage, Parts: []protocol.RenderPart{{Raw: []byte(`"content":"answer"`), Kind: pipeline.ContentKindField}}},
		{Role: "assistant", Type: pipeline.MessageTypeToolCall,
			ToolCall: &pipeline.ToolCall{Raw: []byte(call), Kind: "tool_calls", ID: "c1", Name: "f"},
			Parts:    []protocol.RenderPart{{Raw: []byte(res), Kind: pipeline.ContentKindObject}}},
	}, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	msgs := decodeMessages(t, rendered)
	if len(msgs) != 2 || string(msgs[0].contentRaw) != `"answer"` || len(msgs[0].toolCalls) != 1 ||
		msgs[1].role != "tool" || !bytes.Contains(msgs[1].raw, []byte(`"ok"`)) {
		t.Fatalf("merged output = %s", rendered)
	}
}

func TestRenderSystemVariants(t *testing.T) {
	t.Run("system_text_prepended_separate_from_hoisted_string", func(t *testing.T) {
		req := mustParse(t, `{"messages":[{"role":"system","content":"orig"},{"role":"user","content":"u"}]}`)
		rendered, err := req.Render(nil, nil, "sys")
		if err != nil {
			t.Fatal(err)
		}
		msgs := decodeMessages(t, rendered)
		if len(msgs) != 2 || msgs[0].role != "system" || len(msgs[0].contentList) != 1 ||
			string(msgs[0].contentList[0]) != `{"type":"text","text":"sys"}` ||
			msgs[1].role != "system" || string(msgs[1].contentRaw) != `"orig"` {
			t.Fatalf("msgs = %s", rendered)
		}
	})
	t.Run("hoisted_string_raw_preserved", func(t *testing.T) {
		req := mustParse(t, `{"messages":[{"role":"system","content":"orig"},{"role":"user","content":"u"}]}`)
		rendered, err := req.Render(nil, nil, "")
		if err != nil {
			t.Fatal(err)
		}
		msgs := decodeMessages(t, rendered)
		if len(msgs) != 1 || msgs[0].role != "system" || string(msgs[0].contentRaw) != `"orig"` {
			t.Fatalf("msgs = %s", rendered)
		}
	})
	t.Run("developer_blocks_preserved", func(t *testing.T) {
		req := mustParse(t, `{"messages":[{"role":"developer","content":[{"type":"text","text":"dev"}]},{"role":"user","content":"u"}]}`)
		rendered, err := req.Render(nil, nil, "")
		if err != nil {
			t.Fatal(err)
		}
		msgs := decodeMessages(t, rendered)
		if len(msgs) != 1 || msgs[0].role != "developer" || len(msgs[0].contentList) != 1 ||
			string(msgs[0].contentList[0]) != `{"type":"text","text":"dev"}` {
			t.Fatalf("msgs = %s", rendered)
		}
	})
	t.Run("system_text_with_blocks", func(t *testing.T) {
		req := mustParse(t, `{"messages":[{"role":"developer","content":[{"type":"text","text":"dev"}]},{"role":"user","content":"u"}]}`)
		rendered, err := req.Render(nil, nil, "proxy")
		if err != nil {
			t.Fatal(err)
		}
		msgs := decodeMessages(t, rendered)
		if len(msgs) != 2 || msgs[0].role != "developer" || len(msgs[0].contentList) != 1 ||
			string(msgs[0].contentList[0]) != `{"type":"text","text":"proxy"}` ||
			msgs[1].role != "developer" || len(msgs[1].contentList) != 1 ||
			string(msgs[1].contentList[0]) != `{"type":"text","text":"dev"}` {
			t.Fatalf("msgs = %s", rendered)
		}
	})
	t.Run("system_text_only", func(t *testing.T) {
		req := mustParse(t, `{"model":"m","messages":[]}`)
		messages := []protocol.RenderMessage{{Role: "user", Type: pipeline.MessageTypeMessage, Parts: []protocol.RenderPart{{Raw: []byte(`"content":"hi"`), Kind: pipeline.ContentKindField}}}}
		rendered, err := req.Render(messages, nil, "only")
		if err != nil {
			t.Fatal(err)
		}
		msgs := decodeMessages(t, rendered)
		if len(msgs) != 2 || msgs[0].role != "system" || len(msgs[0].contentList) != 1 ||
			string(msgs[0].contentList[0]) != `{"type":"text","text":"only"}` || msgs[1].role != "user" {
			t.Fatalf("msgs = %s", rendered)
		}
	})
	t.Run("no_system_no_leading_message", func(t *testing.T) {
		req := mustParse(t, `{"model":"m","messages":[]}`)
		messages := []protocol.RenderMessage{{Role: "user", Type: pipeline.MessageTypeMessage, Parts: []protocol.RenderPart{{Raw: []byte(`"content":"hi"`), Kind: pipeline.ContentKindField}}}}
		rendered, err := req.Render(messages, nil, "")
		if err != nil {
			t.Fatal(err)
		}
		msgs := decodeMessages(t, rendered)
		if len(msgs) != 1 || msgs[0].role != "user" || string(msgs[0].contentRaw) != `"hi"` {
			t.Fatalf("msgs = %s", rendered)
		}
	})
}

func TestRenderErrors(t *testing.T) {
	req := mustParse(t, `{"model":"m","messages":[]}`)
	cases := []struct {
		name string
		msg  protocol.RenderMessage
	}{
		{"toolcall_missing_raw", protocol.RenderMessage{Role: "assistant", Type: pipeline.MessageTypeToolCall}},
		{"toolcall_missing_id", protocol.RenderMessage{Role: "assistant", Type: pipeline.MessageTypeToolCall, ToolCall: &pipeline.ToolCall{Raw: []byte(`{"type":"function"}`), Kind: "tool_calls"}}},
		{"toolcall_unsupported_kind", protocol.RenderMessage{Role: "assistant", Type: pipeline.MessageTypeToolCall, ToolCall: &pipeline.ToolCall{Raw: []byte(`{"id":1}`), Kind: "bogus", ID: "1"}}},
		{"message_unknown_kind", protocol.RenderMessage{Role: "user", Type: pipeline.MessageTypeMessage, Parts: []protocol.RenderPart{{Raw: []byte(`"content":"hi"`)}}}},
		{"message_bad_raw_kind", protocol.RenderMessage{Role: "user", Type: pipeline.MessageTypeMessage, Parts: []protocol.RenderPart{{Raw: []byte(`x`), Kind: "bogus"}}}},
		{"tool_result_not_object", protocol.RenderMessage{Role: "assistant", Type: pipeline.MessageTypeToolCall, ToolCall: &pipeline.ToolCall{Raw: []byte(`{"id":"c","type":"function","function":{"name":"f","arguments":"{}"}}`), Kind: "tool_calls", ID: "c", Name: "f"}, Parts: []protocol.RenderPart{{Raw: []byte(`"ok"`), Kind: pipeline.ContentKindString}}}},
		{"reasoning_bad_kind", protocol.RenderMessage{Role: "assistant", Type: pipeline.MessageTypeReasoning, Parts: []protocol.RenderPart{{Raw: []byte(`"x"`), Kind: pipeline.ContentKindString}}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := req.Render([]protocol.RenderMessage{tc.msg}, nil, ""); err == nil {
				t.Fatal("Render succeeded, want error")
			}
		})
	}
}

func TestRenderFullPipelineOutputIsParseable(t *testing.T) {
	const body = `{"model":"gpt","messages":[
		{"role":"system","content":"sys"},
		{"role":"user","content":"hello"},
		{"role":"assistant","reasoning_content":"think","tool_calls":[{"id":"c1","type":"function","function":{"name":"bash","arguments":"{\"cmd\":\"ls\"}"}}]},
		{"role":"tool","tool_call_id":"c1","content":"out"},
		{"role":"assistant","reasoning_content":"tail","content":[]}
	]}`
	req := mustParse(t, body)
	var messages []protocol.RenderMessage
	appendCore := func(cm pipeline.CoreMessage) {
		parts := make([]protocol.RenderPart, 0, len(cm.Parts))
		for i := range cm.Parts {
			parts = append(parts, protocol.RenderPart{Raw: cm.Parts[i].Raw, Kind: cm.Parts[i].Kind})
		}
		rm := protocol.RenderMessage{Role: cm.Role, Type: cm.Type, Parts: parts}
		if cm.ToolCall != nil {
			rm.ToolCall = cm.ToolCall
		}
		messages = append(messages, rm)
	}
	for i := range req.Hunits() {
		unit := req.Hunits()[i].Unit
		for j := range unit.Reasonings {
			appendCore(unit.Reasonings[j])
		}
		appendCore(*unit.Body)
	}
	for i := range req.Tail() {
		appendCore(req.Tail()[i])
	}
	rendered, err := req.Render(messages, []protocol.RenderMessage{{Role: "user", Type: pipeline.MessageTypeMessage, Parts: []protocol.RenderPart{{Text: "appendix"}}}}, "proxy system")
	if err != nil {
		t.Fatal(err)
	}
	reparsed, err := Parse(rendered)
	if err != nil {
		t.Fatalf("rendered body failed to parse: %v\n%s", err, rendered)
	}
	if reparsed.SystemRole() != "system" {
		t.Fatalf("reparsed system role = %q", reparsed.SystemRole())
	}
	if len(reparsed.Hunits()) == 0 {
		t.Fatal("reparsed body has no units")
	}
	msgs := decodeMessages(t, rendered)
	last := msgs[len(msgs)-1]
	if last.role != "user" || len(last.contentList) != 1 || string(last.contentList[0]) != `{"type":"text","text":"appendix"}` {
		t.Fatalf("appendix not last: %s", rendered)
	}
}

func TestRenderReasoningStandaloneAndSeparate(t *testing.T) {
	req := mustParse(t, `{"model":"m","messages":[]}`)
	rendered, err := req.Render([]protocol.RenderMessage{
		{Role: "assistant", Type: pipeline.MessageTypeReasoning, Parts: []protocol.RenderPart{{Raw: []byte(`"reasoning_content":"tail"`), Kind: pipeline.ContentKindField}}, Tag: "R"},
		{Role: "user", Type: pipeline.MessageTypeMessage, Parts: []protocol.RenderPart{{Raw: []byte(`"content":"hi"`), Kind: pipeline.ContentKindField}}},
	}, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	msgs := decodeMessages(t, rendered)
	if len(msgs) != 3 {
		t.Fatalf("messages = %d, want 3: %s", len(msgs), rendered)
	}
	if msgs[0].role != "assistant" || len(msgs[0].contentList) != 1 || string(msgs[0].contentList[0]) != `{"type":"text","text":"R"}` {
		t.Fatalf("tag reasoning message = %s", msgs[0].raw)
	}
	if msgs[1].role != "assistant" || msgs[1].reasoning == nil || *msgs[1].reasoning != "tail" || string(msgs[1].contentRaw) != "null" {
		t.Fatalf("raw reasoning message = %s", msgs[1].raw)
	}
	if msgs[2].role != "user" || string(msgs[2].contentRaw) != `"hi"` {
		t.Fatalf("user message = %s", msgs[2].raw)
	}

	rendered, err = req.Render([]protocol.RenderMessage{
		{Role: "user", Type: pipeline.MessageTypeMessage, Parts: []protocol.RenderPart{{Raw: []byte(`"content":"hi"`), Kind: pipeline.ContentKindField}}},
		{Role: "assistant", Type: pipeline.MessageTypeReasoning, Parts: []protocol.RenderPart{{Raw: []byte(`"reasoning_content":"end"`), Kind: pipeline.ContentKindField}}},
	}, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	msgs = decodeMessages(t, rendered)
	if len(msgs) != 2 || msgs[1].role != "assistant" || msgs[1].reasoning == nil || *msgs[1].reasoning != "end" {
		t.Fatalf("trailing reasoning = %s", rendered)
	}
}

func TestRenderAppendixToolCall(t *testing.T) {
	req := mustParse(t, `{"model":"m","messages":[]}`)
	call := `{"id":"ac","type":"function","function":{"name":"bash","arguments":"{}"}}`
	messages := []protocol.RenderMessage{{
		Role: "user", Type: pipeline.MessageTypeMessage, Parts: []protocol.RenderPart{{Raw: []byte(`"content":"hi"`), Kind: pipeline.ContentKindField}},
	}}
	appendix := []protocol.RenderMessage{{
		Role: "assistant", Type: pipeline.MessageTypeToolCall, ToolCall: &pipeline.ToolCall{Raw: []byte(call), Kind: "tool_calls", ID: "ac", Name: "bash"},
		Parts: []protocol.RenderPart{{Text: "ok"}},
	}}
	rendered, err := req.Render(messages, appendix, "")
	if err != nil {
		t.Fatal(err)
	}
	msgs := decodeMessages(t, rendered)
	if len(msgs) != 3 {
		t.Fatalf("messages = %d, want 3: %s", len(msgs), rendered)
	}
	if msgs[0].role != "user" || msgs[1].role != "assistant" || len(msgs[1].toolCalls) != 1 || string(msgs[1].toolCalls[0]) != call {
		t.Fatalf("appendix call = %s", rendered)
	}
	if msgs[2].role != "tool" || msgs[2].toolCallID == nil || *msgs[2].toolCallID != "ac" || len(msgs[2].contentList) != 1 ||
		string(msgs[2].contentList[0]) != `{"type":"text","text":"ok"}` {
		t.Fatalf("appendix result = %s", rendered)
	}
}

func TestRenderRawFragmentsAreOpaque(t *testing.T) {
	req := mustParse(t, `{"model":"m","messages":[]}`)

	// A raw reasoning field is emitted verbatim even if its value has an
	// unusual shape; the renderer never inspects the value.
	out, err := req.Render([]protocol.RenderMessage{{
		Role:  "assistant",
		Type:  pipeline.MessageTypeReasoning,
		Parts: []protocol.RenderPart{{Raw: []byte(`"reasoning_content":{"not":"a string"}`), Kind: pipeline.ContentKindField}},
	}}, nil, "")
	if err != nil {
		t.Fatalf("invalid raw reasoning rejected: %v", err)
	}
	if !bytes.Contains(out, []byte(`"reasoning_content":{"not":"a string"}`)) {
		t.Fatalf("raw reasoning not verbatim: %s", out)
	}
	if !json.Valid(out) {
		t.Fatalf("rendered body is not valid JSON: %s", out)
	}

	// A tag is a separate synthetic message; raw reasoning and content fields
	// keep their exact bytes.
	out, err = req.Render([]protocol.RenderMessage{
		{Role: "assistant", Type: pipeline.MessageTypeReasoning, Parts: []protocol.RenderPart{{Raw: []byte(`"reasoning_content":"a\u0041b"`), Kind: pipeline.ContentKindField}}, Tag: "T\n"},
		{Role: "assistant", Type: pipeline.MessageTypeMessage, Parts: []protocol.RenderPart{{Raw: []byte(`"content":"answer"`), Kind: pipeline.ContentKindField}}},
	}, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	tagPos := bytes.Index(out, []byte(`"reasoning_content":"T\n"`))
	rawPos := bytes.Index(out, []byte(`"reasoning_content":"a\u0041b"`))
	if rawPos < 0 || !bytes.Contains(out, []byte(`"text":"T\n"`)) {
		t.Fatalf("tag/raw output missing: %s", out)
	}
	if tagPos >= 0 {
		t.Fatalf("tag was inserted into raw reasoning: %s", out)
	}
	if !bytes.Contains(out, []byte(`"content":"answer"`)) {
		t.Fatalf("assistant content missing: %s", out)
	}

	rawToken := []byte(`"content":"x\u0041y"`)
	out, err = req.Render([]protocol.RenderMessage{{
		Role:  "user",
		Type:  pipeline.MessageTypeMessage,
		Parts: []protocol.RenderPart{{Raw: rawToken, Kind: pipeline.ContentKindField}},
		Tag:   "T\n",
	}}, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	contentTagPos := bytes.Index(out, []byte(`"text":"T\n"`))
	contentRawPos := bytes.Index(out, rawToken)
	if contentTagPos < 0 || contentRawPos < 0 || contentTagPos > contentRawPos {
		t.Fatalf("content tag/raw order wrong: %s", out)
	}
	if !json.Valid(out) {
		t.Fatalf("rendered body is not valid JSON: %s", out)
	}
}
