package openai

import (
	"bytes"
	"strings"
	"testing"
	"unsafe"

	"billioncontext/internal/identity"
	"billioncontext/internal/pipeline"
	"billioncontext/internal/pipeline/protocol"
)

func mustParse(t *testing.T, body string) *Request {
	t.Helper()
	req, err := Parse([]byte(body))
	if err != nil {
		t.Fatalf("Parse failed: %v", err)
	}
	return req
}

func assertAliasesBody(t *testing.T, body, raw []byte) {
	t.Helper()
	if len(raw) == 0 {
		t.Fatal("empty raw fragment")
	}
	base := uintptr(unsafe.Pointer(unsafe.SliceData(body)))
	ptr := uintptr(unsafe.Pointer(unsafe.SliceData(raw)))
	end := base + uintptr(len(body))
	if ptr < base || ptr+uintptr(len(raw)) > end {
		t.Fatalf("raw fragment %q is not a subslice of body", raw)
	}
	offset := int(ptr - base)
	if !bytes.Equal(body[offset:offset+len(raw)], raw) {
		t.Fatalf("raw fragment %q does not match body bytes at offset %d", raw, offset)
	}
}

func assertUnitHash(t *testing.T, hunit pipeline.Hunit, want [32]byte) {
	t.Helper()
	if hunit.Hash != want {
		t.Fatalf("unit hash = %x, want %x", hunit.Hash, want)
	}
}

func textHash(t *testing.T, raw string) [32]byte {
	t.Helper()
	h, err := identity.TextHash([]byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	return h
}

func TestParseFullBodyHashesAndAlias(t *testing.T) {
	const body = `{
  "model": "gpt-test",
  "temperature": 0.25,
  "stream": true,
  "tools": [{"type":"function","function":{"name":"bash","description":"run"}}],
  "messages": [
    {"role":"system","content":"sys prompt"},
    {"role":"user","content":"hello\r\nworld\n"},
    {"role":"assistant","reasoning_content":"think","content":null,"tool_calls":[{"id":"call_1","type":"function","function":{"name":"bash","arguments":"{\"cmd\":\"ls\"}"}}]},
    {"role":"tool","tool_call_id":"call_1","content":[{"type":"text","text":"out"},{"type":"image_url","image_url":{"url":"data:image/png;base64,aGVsbG8="}}]},
    {"role":"user","content":[{"type":"text","text":"look"},{"type":"image_url","image_url":{"url":"https://example.com/a.png"}}]},
    {"role":"assistant","reasoning_content":"tail thought","content":[]}
  ]
}`
	bodyBytes := []byte(body)
	bodyCopy := append([]byte(nil), bodyBytes...)
	req, err := Parse(bodyBytes)
	if err != nil {
		t.Fatalf("Parse failed: %v", err)
	}
	if !bytes.Equal(bodyBytes, bodyCopy) {
		t.Fatal("Parse mutated the body")
	}

	if req.SystemRole() != "system" {
		t.Fatalf("SystemRole = %q", req.SystemRole())
	}
	if len(req.SystemParts()) != 1 || string(req.SystemParts()[0].Raw) != `"content":"sys prompt"` {
		t.Fatalf("SystemParts = %#v", req.SystemParts())
	}
	if req.SystemParts()[0].Kind != pipeline.ContentKindField {
		t.Fatalf("SystemParts kind = %q", req.SystemParts()[0].Kind)
	}
	assertAliasesBody(t, bodyBytes, req.SystemParts()[0].Raw)

	units := req.Hunits()
	if len(units) != 5 {
		t.Fatalf("units = %d, want 5", len(units))
	}

	// Unit 0: user string.
	if u0 := units[0].Unit; u0.Body.Role != "user" || string(u0.Body.Parts[0].Raw) != `"content":"hello\r\nworld\n"` {
		t.Fatalf("unit0 = %#v", u0)
	}

	// Unit 1: assistant reasoning + content:null message; reasoning is not hashed.
	u1 := units[1].Unit
	if u1.Body.Role != "assistant" || u1.Body.Type != pipeline.MessageTypeMessage ||
		len(u1.Body.Parts) != 1 || string(u1.Body.Parts[0].Raw) != `"content":null` ||
		len(u1.Reasonings) != 1 || string(u1.Reasonings[0].Parts[0].Raw) != `"reasoning_content":"think"` {
		t.Fatalf("unit1_msg = %#v", u1)
	}
	assertUnitHash(t, units[1], identity.UnitHash(pipeline.MessageTypeMessage, "assistant", nil, nil))

	// Unit 2: toolcall + whole tool result message raw.
	u1 = units[2].Unit
	if u1.Body.Type != pipeline.MessageTypeToolCall || u1.Body.Role != "assistant" {
		t.Fatalf("unit1 = %#v", u1)
	}
	callRaw := `{"id":"call_1","type":"function","function":{"name":"bash","arguments":"{\"cmd\":\"ls\"}"}}`
	if u1.Body.ToolCall == nil || string(u1.Body.ToolCall.Raw) != callRaw {
		t.Fatalf("unit1 tool call raw = %q", u1.Body.ToolCall)
	}
	assertAliasesBody(t, bodyBytes, u1.Body.ToolCall.Raw)
	resultRaw := `{"role":"tool","tool_call_id":"call_1","content":[{"type":"text","text":"out"},{"type":"image_url","image_url":{"url":"data:image/png;base64,aGVsbG8="}}]}`
	if len(u1.Body.Parts) != 1 || string(u1.Body.Parts[0].Raw) != resultRaw {
		t.Fatalf("unit1 result parts = %#v", u1.Body.Parts)
	}
	if u1.Body.Parts[0].Kind != pipeline.ContentKindObject {
		t.Fatalf("unit1 result kind = %q", u1.Body.Parts[0].Kind)
	}
	assertAliasesBody(t, bodyBytes, u1.Body.Parts[0].Raw)
	argsHash, err := identity.ToolArgsHash([]byte(`{"cmd":"ls"}`))
	if err != nil {
		t.Fatal(err)
	}
	callHash := identity.ToolCallHash("bash", argsHash)
	imgHash, err := identity.ImageURLHash("data:image/png;base64,aGVsbG8=")
	if err != nil {
		t.Fatal(err)
	}
	assertUnitHash(t, units[2], identity.UnitHash(pipeline.MessageTypeToolCall, "assistant", &callHash,
		[][32]byte{textHash(t, `"out"`), imgHash}))

	// Unit 3: user content array; render raw is the whole content field, hash stays per-item.
	u2 := units[3].Unit
	if u2.Body.Role != "user" || len(u2.Body.Parts) != 1 {
		t.Fatalf("unit3 body = %#v", u2.Body)
	}
	userFieldRaw := `"content":[{"type":"text","text":"look"},{"type":"image_url","image_url":{"url":"https://example.com/a.png"}}]`
	if string(u2.Body.Parts[0].Raw) != userFieldRaw || u2.Body.Parts[0].Kind != pipeline.ContentKindField {
		t.Fatalf("unit3 raw = %q kind=%q", u2.Body.Parts[0].Raw, u2.Body.Parts[0].Kind)
	}
	assertAliasesBody(t, bodyBytes, u2.Body.Parts[0].Raw)
	urlHash, err := identity.ImageURLHash("https://example.com/a.png")
	if err != nil {
		t.Fatal(err)
	}
	assertUnitHash(t, units[3], identity.UnitHash(pipeline.MessageTypeMessage, "user", nil,
		[][32]byte{textHash(t, `"look"`), urlHash}))

	// Unit 4: trailing reasoning is attached to its content:[] message unit.
	u3 := units[4].Unit
	if len(u3.Reasonings) != 1 || string(u3.Reasonings[0].Parts[0].Raw) != `"reasoning_content":"tail thought"` ||
		len(u3.Body.Parts) != 1 || string(u3.Body.Parts[0].Raw) != `"content":[]` {
		t.Fatalf("unit4 = %#v", u3)
	}
	if len(req.Tail()) != 0 {
		t.Fatalf("tail = %#v", req.Tail())
	}
}
func TestParseDropsLFCRCOnlyTextPartsAndKeepsSpaces(t *testing.T) {
	const body = `{"messages":[
		{"role":"user","content":[{"type":"text","text":"\n\r"},{"type":"text","text":" \t"},{"type":"text","text":"x"}]},
		{"role":"assistant","content":[{"type":"text","text":"\n"},{"type":"text","text":"ok"}]},
		{"role":"user","content":"\r\n"}
	]}`
	req := mustParse(t, body)
	units := req.Hunits()
	if len(units) != 3 {
		t.Fatalf("units = %d, want 3", len(units))
	}
	u0 := units[0].Unit.Body
	u0Raw := `"content":[{"type":"text","text":"\n\r"},{"type":"text","text":" \t"},{"type":"text","text":"x"}]`
	if len(u0.Parts) != 1 || string(u0.Parts[0].Raw) != u0Raw || u0.Parts[0].Kind != pipeline.ContentKindField {
		t.Fatalf("u0 parts = %#v", u0.Parts)
	}
	assertUnitHash(t, units[0], identity.UnitHash(pipeline.MessageTypeMessage, "user", nil,
		[][32]byte{textHash(t, `" \tx"`)}))
	u1 := units[1].Unit.Body
	u1Raw := `"content":[{"type":"text","text":"\n"},{"type":"text","text":"ok"}]`
	if len(u1.Parts) != 1 || string(u1.Parts[0].Raw) != u1Raw {
		t.Fatalf("u1 parts = %#v", u1.Parts)
	}
	assertUnitHash(t, units[1], identity.UnitHash(pipeline.MessageTypeMessage, "assistant", nil,
		[][32]byte{textHash(t, `"ok"`)}))
	// A message whose only text was dropped still keeps its raw content field.
	u2 := units[2].Unit.Body
	if len(u2.Parts) != 1 || string(u2.Parts[0].Raw) != `"content":"\r\n"` {
		t.Fatalf("u2 parts = %#v", u2.Parts)
	}
	assertUnitHash(t, units[2], identity.UnitHash(pipeline.MessageTypeMessage, "user", nil, nil))
}
func TestParseImageAndURLHashes(t *testing.T) {
	const body = `{"messages":[{"role":"user","content":[
		{"type":"image_url","image_url":{"url":"data:image/png;base64,aGVsbG8="}},
		{"type":"image_url","image_url":"https://example.com/pic.png\n"}
	]}]}`
	bodyBytes := []byte(body)
	req, err := Parse(bodyBytes)
	if err != nil {
		t.Fatalf("Parse failed: %v", err)
	}
	units := req.Hunits()
	if len(units) != 1 {
		t.Fatalf("units = %d", len(units))
	}
	parts := units[0].Unit.Body.Parts
	if len(parts) != 1 {
		t.Fatalf("parts = %d, want 1 whole content field", len(parts))
	}
	if parts[0].Kind != pipeline.ContentKindField ||
		!bytes.HasPrefix(parts[0].Raw, []byte(`"content":[`)) ||
		!bytes.Contains(parts[0].Raw, []byte(`{"type":"image_url","image_url":{"url":"data:image/png;base64,aGVsbG8="}}`)) ||
		!bytes.Contains(parts[0].Raw, []byte(`{"type":"image_url","image_url":"https://example.com/pic.png\n"}`)) {
		t.Fatalf("part raw = %q kind=%q", parts[0].Raw, parts[0].Kind)
	}
	assertAliasesBody(t, bodyBytes, parts[0].Raw)
	wantHash := make([][32]byte, 2)
	h0, err := identity.Base64ImageHash("aGVsbG8=")
	if err != nil {
		t.Fatal(err)
	}
	wantHash[0] = h0
	wantHash[1], err = identity.ImageURLHash("https://example.com/pic.png\n")
	if err != nil {
		t.Fatal(err)
	}
	assertUnitHash(t, units[0], identity.UnitHash(pipeline.MessageTypeMessage, "user", nil, wantHash))
}

func TestParseImageErrors(t *testing.T) {
	cases := []struct {
		name    string
		content string
	}{
		{"data_url_invalid_base64", `[{"type":"image_url","image_url":{"url":"data:image/png;base64,not base64!"}}]`},
		{"data_url_invalid_percent", `[{"type":"image_url","image_url":"data:image/png,%zz"}]`},
		{"data_url_missing_comma", `[{"type":"image_url","image_url":"data:image/png;base64"}]`},
		{"harness_input_image_data", `[{"type":"input_image","data":"aGVsbG8=","mimeType":"image/png"}]`},
		{"harness_image_url", `[{"type":"image","url":"data:image/png,hello%20world"}]`},
		{"harness_direct_image_url", `[{"image_url":"https://example.com/direct.png"}]`},
		{"harness_flat_audio", `[{"type":"input_audio","data":"aGVsbG8=","format":"wav"}]`},
		{"image_missing_data", `[{"type":"image_url","image_url":{"url":""}}]`},
		{"image_missing_field", `[{"type":"image_url"}]`},
		{"text_missing_text", `[{"type":"text"}]`},
		{"missing_type", `[{"text":"x"}]`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			body := `{"messages":[{"role":"user","content":` + tc.content + `}]}`
			if _, err := Parse([]byte(body)); err == nil {
				t.Fatalf("Parse succeeded for %s", tc.content)
			}
		})
	}
}

func TestParseToolPairingErrors(t *testing.T) {
	call := `{"role":"assistant","tool_calls":[{"id":"a","type":"function","function":{"name":"bash","arguments":"{}"}}]}`
	result := `{"role":"tool","tool_call_id":"a","content":"ok"}`
	cases := []struct {
		name string
		body string
		want string
	}{
		{
			name: "orphan_result",
			body: `{"messages":[{"role":"tool","tool_call_id":"x","content":"ok"}]}`,
			want: "orphan",
		},
		{
			name: "duplicate_result",
			body: `{"messages":[` + call + `,` + result + `,` + result + `]}`,
			want: "duplicate",
		},
		{
			name: "missing_result",
			body: `{"messages":[` + call + `]}`,
			want: "missing",
		},
		{
			name: "mismatched_id",
			body: `{"messages":[` + call + `,` + `{"role":"tool","tool_call_id":"b","content":"ok"}` + `]}`,
			want: "mismatch",
		},
		{
			name: "invalid_arguments_json",
			body: `{"messages":[{"role":"assistant","tool_calls":[{"id":"a","type":"function","function":{"name":"bash","arguments":"{bad"}}]}]}`,
			want: "invalid arguments",
		},
		{
			name: "arguments_not_string",
			body: `{"messages":[{"role":"assistant","tool_calls":[{"id":"a","type":"function","function":{"name":"bash","arguments":{}}}]}]}`,
			want: "must be a string",
		},
		{
			name: "duplicate_call_id",
			body: `{"messages":[{"role":"assistant","tool_calls":[
				{"id":"a","type":"function","function":{"name":"bash","arguments":"{}"}},
				{"id":"a","type":"function","function":{"name":"bash","arguments":"{}"}}
			]},` + result + `]}`,
			want: "duplicate tool call",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Parse([]byte(tc.body))
			if err == nil {
				t.Fatal("Parse succeeded, want error")
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %q, want substring %q", err.Error(), tc.want)
			}
		})
	}
}

func TestParseMultipleToolCallsReasoningAndOrder(t *testing.T) {
	const body = `{"messages":[
		{"role":"assistant","reasoning_content":"r","content":"answer","tool_calls":[
			{"id":"a","type":"function","function":{"name":"a","arguments":"{}"}},
			{"id":"b","type":"function","function":{"name":"b","arguments":"{\"k\":1}"}}
		]},
		{"role":"tool","tool_call_id":"b","content":"res-b"},
		{"role":"tool","tool_call_id":"a","content":[{"type":"text","text":"res-a"}]},
		{"role":"assistant","reasoning_content":"r2","content":"answer2"}
	]}`
	req := mustParse(t, body)
	units := req.Hunits()
	if len(units) != 4 {
		t.Fatalf("units = %d, want 4", len(units))
	}
	// reasoning attaches to the content message, not the tool calls.
	u0 := units[0].Unit
	if u0.Body.Type != pipeline.MessageTypeMessage || u0.Body.Role != "assistant" || len(u0.Reasonings) != 1 {
		t.Fatalf("unit0 = %#v", u0)
	}
	if string(u0.Reasonings[0].Parts[0].Raw) != `"reasoning_content":"r"` {
		t.Fatalf("unit0 reasoning = %q", u0.Reasonings[0].Parts[0].Raw)
	}
	if string(u0.Body.Parts[0].Raw) != `"content":"answer"` {
		t.Fatalf("unit0 content = %q", u0.Body.Parts[0].Raw)
	}
	// tool call units have no reasoning and results paired by id as whole messages.
	u1 := units[1].Unit
	u2 := units[2].Unit
	if u1.Body.Type != pipeline.MessageTypeToolCall || len(u1.Reasonings) != 0 {
		t.Fatalf("unit1 = %#v", u1)
	}
	if !strings.Contains(string(u1.Body.ToolCall.Raw), `"id":"a"`) || len(u1.Body.Parts) != 1 ||
		string(u1.Body.Parts[0].Raw) != `{"role":"tool","tool_call_id":"a","content":[{"type":"text","text":"res-a"}]}` {
		t.Fatalf("unit1 = %#v", u1)
	}
	if !strings.Contains(string(u2.Body.ToolCall.Raw), `"id":"b"`) || len(u2.Body.Parts) != 1 ||
		string(u2.Body.Parts[0].Raw) != `{"role":"tool","tool_call_id":"b","content":"res-b"}` {
		t.Fatalf("unit2 = %#v", u2)
	}
	if u1.Body.Role != "assistant" || u2.Body.Role != "assistant" {
		t.Fatalf("tool call roles = %q, %q", u1.Body.Role, u2.Body.Role)
	}
	// second assistant content has reasoning r2 attached.
	u3 := units[3].Unit
	if len(u3.Reasonings) != 1 || string(u3.Reasonings[0].Parts[0].Raw) != `"reasoning_content":"r2"` ||
		string(u3.Body.Parts[0].Raw) != `"content":"answer2"` {
		t.Fatalf("unit3 = %#v", u3)
	}
	if len(req.Tail()) != 0 {
		t.Fatalf("tail = %#v", req.Tail())
	}
}
func TestParseReasoningOnlyAndEmptyReasoning(t *testing.T) {
	const body = `{"messages":[
		{"role":"assistant","reasoning_content":"","tool_calls":[{"id":"a","type":"function","function":{"name":"a","arguments":"{}"}}]},
		{"role":"tool","tool_call_id":"a","content":"ok"},
		{"role":"assistant","reasoning_content":"dangling","content":[]}
	]}`
	req := mustParse(t, body)
	units := req.Hunits()
	if len(units) != 2 {
		t.Fatalf("units = %d, want 2", len(units))
	}
	// reasoning-only assistant message attaches to its tool call unit.
	if len(units[0].Unit.Reasonings) != 1 || string(units[0].Unit.Reasonings[0].Parts[0].Raw) != `"reasoning_content":""` {
		t.Fatalf("empty reasoning not preserved: %#v", units[0].Unit.Reasonings)
	}
	if units[0].Unit.Body.Type != pipeline.MessageTypeToolCall {
		t.Fatalf("unit0 body = %#v", units[0].Unit.Body)
	}
	// reasoning + content:[] stays a message unit, not tail.
	if len(units[1].Unit.Reasonings) != 1 || string(units[1].Unit.Reasonings[0].Parts[0].Raw) != `"reasoning_content":"dangling"` ||
		string(units[1].Unit.Body.Parts[0].Raw) != `"content":[]` {
		t.Fatalf("unit1 = %#v", units[1].Unit)
	}
	if len(req.Tail()) != 0 {
		t.Fatalf("tail = %#v", req.Tail())
	}
}

func TestParseReasoningOnlyTailAndNextUnit(t *testing.T) {
	req := mustParse(t, `{"messages":[
		{"role":"assistant","reasoning_content":"dangling"},
		{"role":"user","content":"next"},
		{"role":"assistant","reasoning_content":"tail"}
	]}`)
	units := req.Hunits()
	if len(units) != 1 {
		t.Fatalf("units = %d, want 1", len(units))
	}
	if len(units[0].Unit.Reasonings) != 1 || string(units[0].Unit.Reasonings[0].Parts[0].Raw) != `"reasoning_content":"dangling"` {
		t.Fatalf("attached reasoning = %#v", units[0].Unit.Reasonings)
	}
	tail := req.Tail()
	if len(tail) != 1 || string(tail[0].Parts[0].Raw) != `"reasoning_content":"tail"` {
		t.Fatalf("tail = %#v", tail)
	}
}
func TestParseSystemHoist(t *testing.T) {
	t.Run("system_string_first", func(t *testing.T) {
		req := mustParse(t, `{"messages":[{"role":"system","content":"s"},{"role":"user","content":"u"}]}`)
		if req.SystemRole() != "system" || len(req.SystemParts()) != 1 || string(req.SystemParts()[0].Raw) != `"content":"s"` {
			t.Fatalf("system = role %q parts %#v", req.SystemRole(), req.SystemParts())
		}
		if len(req.Hunits()) != 1 || req.Hunits()[0].Unit.Body.Role != "user" {
			t.Fatalf("units = %#v", req.Hunits())
		}
	})
	t.Run("developer_string_first", func(t *testing.T) {
		req := mustParse(t, `{"messages":[{"role":"developer","content":"d"},{"role":"user","content":"u"}]}`)
		if req.SystemRole() != "developer" || len(req.SystemParts()) != 1 || string(req.SystemParts()[0].Raw) != `"content":"d"` {
			t.Fatalf("system = role %q parts %#v", req.SystemRole(), req.SystemParts())
		}
		if len(req.Hunits()) != 1 {
			t.Fatalf("units = %d", len(req.Hunits()))
		}
	})
	t.Run("system_array_first", func(t *testing.T) {
		const body = `{"messages":[{"role":"system","content":[{"type":"text","text":"a"},{"type":"text","text":"b"}]},{"role":"user","content":"u"}]}`
		bodyBytes := []byte(body)
		req, err := Parse(bodyBytes)
		if err != nil {
			t.Fatalf("Parse failed: %v", err)
		}
		if req.SystemRole() != "system" || len(req.SystemParts()) != 1 {
			t.Fatalf("system = role %q parts %#v", req.SystemRole(), req.SystemParts())
		}
		if string(req.SystemParts()[0].Raw) != `"content":[{"type":"text","text":"a"},{"type":"text","text":"b"}]` {
			t.Fatalf("system parts = %q", req.SystemParts()[0].Raw)
		}
		assertAliasesBody(t, bodyBytes, req.SystemParts()[0].Raw)
	})
	t.Run("consecutive_system_merged_then_hoisted", func(t *testing.T) {
		req := mustParse(t, `{"messages":[{"role":"system","content":"s1"},{"role":"system","content":"s2"},{"role":"user","content":"u"}]}`)
		if req.SystemRole() != "system" || len(req.SystemParts()) != 2 {
			t.Fatalf("system = role %q parts %#v", req.SystemRole(), req.SystemParts())
		}
		if string(req.SystemParts()[0].Raw) != `"content":"s1"` || string(req.SystemParts()[1].Raw) != `"content":"s2"` {
			t.Fatalf("system parts = %q, %q", req.SystemParts()[0].Raw, req.SystemParts()[1].Raw)
		}
		if len(req.Hunits()) != 1 {
			t.Fatalf("units = %d", len(req.Hunits()))
		}
	})
	t.Run("system_not_first_not_hoisted", func(t *testing.T) {
		req := mustParse(t, `{"messages":[{"role":"user","content":"u"},{"role":"system","content":"s"}]}`)
		if req.SystemRole() != "" || len(req.SystemParts()) != 0 {
			t.Fatalf("system = role %q parts %#v", req.SystemRole(), req.SystemParts())
		}
		if len(req.Hunits()) != 2 {
			t.Fatalf("units = %d, want 2", len(req.Hunits()))
		}
	})
	t.Run("system_with_reasoning_not_hoisted", func(t *testing.T) {
		req := mustParse(t, `{"messages":[{"role":"assistant","reasoning_content":"r","content":[]},{"role":"system","content":"s"}]}`)
		if req.SystemRole() != "" || len(req.SystemParts()) != 0 {
			t.Fatalf("system = role %q parts %#v", req.SystemRole(), req.SystemParts())
		}
		units := req.Hunits()
		if len(units) != 2 || len(units[0].Unit.Reasonings) != 1 || units[0].Unit.Body.Role != "assistant" || units[1].Unit.Body.Role != "system" {
			t.Fatalf("units = %#v", units)
		}
	})
	t.Run("first_system_then_developer_only_first_hoisted", func(t *testing.T) {
		req := mustParse(t, `{"messages":[{"role":"system","content":"s"},{"role":"developer","content":"d"},{"role":"user","content":"u"}]}`)
		if req.SystemRole() != "system" || len(req.SystemParts()) != 1 {
			t.Fatalf("system = role %q parts %#v", req.SystemRole(), req.SystemParts())
		}
		if len(req.Hunits()) != 2 || req.Hunits()[0].Unit.Body.Role != "developer" {
			t.Fatalf("units = %#v", req.Hunits())
		}
	})
}

func TestSystemHoistNonMessageGuard(t *testing.T) {
	// Chat Completions only exposes non-message system/developer units through
	// the unit guard, so exercise the guard with explicit units.
	for _, role := range []string{"system", "developer"} {
		t.Run(role+"_non_message_not_hoisted", func(t *testing.T) {
			for _, kind := range []pipeline.MessageType{
				pipeline.MessageTypeToolCall,
				pipeline.MessageTypeReasoning,
				"computer_call",
			} {
				hunit := pipeline.Hunit{Unit: &pipeline.Unit{Body: &pipeline.CoreMessage{
					Role: role,
					Type: kind,
				}}}
				if hoistableSystemUnit(hunit) {
					t.Fatalf("role=%s type=%s must not be hoisted", role, kind)
				}
			}
		})
	}
}

func TestParseBodyErrors(t *testing.T) {
	cases := []struct {
		name string
		body string
	}{
		{"invalid_json", "{"},
		{"top_level_array", "[]"},
		{"missing_messages", `{"model":"m"}`},
		{"messages_not_array", `{"messages":{}}`},
		{"message_not_object", `{"messages":[1]}`},
		{"missing_role", `{"messages":[{"content":"u"}]}`},
		{"non_string_role", `{"messages":[{"role":1,"content":"u"}]}`},
		{"content_number", `{"messages":[{"role":"user","content":1}]}`},
		{"content_block_unsupported", `{"messages":[{"role":"user","content":[{"type":"foo"}]}]}`},
		{"content_block_non_string_element", `{"messages":[{"role":"user","content":[1]}]}`},
		{"content_block_bare_string", `{"messages":[{"role":"user","content":["bare"]}]}`},
		{"assistant_content_block_bare_string", `{"messages":[{"role":"assistant","content":["bare"]}]}`},
		{"text_block_non_string", `{"messages":[{"role":"user","content":[{"type":"text","text":1}]}]}`},
		{"tool_calls_not_array", `{"messages":[{"role":"assistant","tool_calls":{}}]}`},
		{"tool_call_not_object", `{"messages":[{"role":"assistant","tool_calls":[1]}]}`},
		{"tool_call_missing_id", `{"messages":[{"role":"assistant","tool_calls":[{"function":{"name":"a","arguments":"{}"}}]}]}`},
		{"tool_call_missing_function", `{"messages":[{"role":"assistant","tool_calls":[{"id":"a"}]}]}`},
		{"tool_call_missing_arguments", `{"messages":[{"role":"assistant","tool_calls":[{"id":"a","function":{"name":"a"}}]}]}`},
		{"tool_result_missing_id", `{"messages":[{"role":"tool","content":"ok"},{"role":"assistant","tool_calls":[{"id":"a","function":{"name":"a","arguments":"{}"}}]}]}`},
		{"user_missing_content", `{"messages":[{"role":"user"}]}`},
		{"user_null_content", `{"messages":[{"role":"user","content":null}]}`},
		{"system_missing_content", `{"messages":[{"role":"system"}]}`},
		{"developer_null_content", `{"messages":[{"role":"developer","content":null}]}`},
		{"tool_missing_content", `{"messages":[{"role":"assistant","tool_calls":[{"id":"a","function":{"name":"a","arguments":"{}"}}]},{"role":"tool","tool_call_id":"a"}]}`},
		{"tool_null_content", `{"messages":[{"role":"assistant","tool_calls":[{"id":"a","function":{"name":"a","arguments":"{}"}}]},{"role":"tool","tool_call_id":"a","content":null}]}`},
		{"assistant_missing_content", `{"messages":[{"role":"assistant"}]}`},
		{"assistant_null_content", `{"messages":[{"role":"assistant","content":null}]}`},
		{"input_audio_missing_format", `{"messages":[{"role":"user","content":[{"type":"input_audio","input_audio":{"data":"aGVsbG8="}}]}]}`},
		{"input_audio_bad_base64", `{"messages":[{"role":"user","content":[{"type":"input_audio","input_audio":{"data":"not base64!","format":"wav"}}]}]}`},
		{"input_audio_not_object", `{"messages":[{"role":"user","content":[{"type":"input_audio","input_audio":"x"}]}]}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := Parse([]byte(tc.body)); err == nil {
				t.Fatalf("Parse succeeded for %s", tc.body)
			}
		})
	}
}

func TestRequestSatisfiesProtocolInterface(t *testing.T) {
	var req protocol.Request = &Request{}
	_ = req
}

func TestParseEmptyMessages(t *testing.T) {
	req := mustParse(t, `{"model":"m","messages":[]}`)
	if len(req.Hunits()) != 0 || len(req.Tail()) != 0 || len(req.SystemParts()) != 0 || req.SystemRole() != "" {
		t.Fatalf("unexpected parsed state: %#v", req)
	}
}

func TestParseMissingFunctionNameErrors(t *testing.T) {
	for _, body := range []string{
		`{"messages":[{"role":"assistant","tool_calls":[{"id":"a","function":{"arguments":"{}"}}]}]}`,
		`{"messages":[{"role":"assistant","tool_calls":[{"id":"a","function":{"name":"","arguments":"{}"}}]}]}`,
		`{"messages":[{"role":"assistant","tool_calls":[{"id":"a","function":{"name":null,"arguments":"{}"}}]}]}`,
	} {
		if _, err := Parse([]byte(body)); err == nil {
			t.Fatalf("Parse accepted missing/invalid function.name: %s", body)
		}
	}
}

func TestParseToolResultTextKeepsNewlines(t *testing.T) {
	body := `{"messages":[
		{"role":"assistant","tool_calls":[{"id":"a","type":"function","function":{"name":"bash","arguments":"{}"}}]},
		{"role":"tool","tool_call_id":"a","content":[
			{"type":"text","text":"a\r\nb"},
			{"type":"text","text":"\r\n"}
		]}
	]}`
	req := mustParse(t, body)
	parts := req.Hunits()[0].Unit.Body.Parts
	if len(parts) != 1 {
		t.Fatalf("tool result parts = %d, want 1 whole result message (LF/CR-only content stays in raw)", len(parts))
	}
	if !strings.Contains(string(parts[0].Raw), `{"type":"text","text":"\r\n"}`) {
		t.Fatalf("LF/CR-only text block was dropped from raw: %s", parts[0].Raw)
	}
	h1, err := identity.ExactTextHash([]byte(`"a\r\nb\r\n"`))
	if err != nil {
		t.Fatal(err)
	}
	argsHash, _ := identity.ToolArgsHash([]byte("{}"))
	tcHash := identity.ToolCallHash("bash", argsHash)
	want := identity.UnitHash(pipeline.MessageTypeToolCall, "assistant", &tcHash, [][32]byte{h1})
	if req.Hunits()[0].Hash != want {
		t.Fatalf("tool result unit hash = %x, want %x", req.Hunits()[0].Hash, want)
	}
}

func TestParseFileBlocks(t *testing.T) {
	body := `{"messages":[{"role":"user","content":[
		{"type":"file","file":{"file_data":"aGVsbG8=","filename":"f.txt"}},
		{"type":"file","file":{"file_data":"data:text/plain;base64,aGVsbG8="}}
	]}]}`
	req := mustParse(t, body)
	parts := req.Hunits()[0].Unit.Body.Parts
	if len(parts) != 1 {
		t.Fatalf("parts = %d, want 1 whole content field", len(parts))
	}
	h0, err := identity.HashFileData("aGVsbG8=", "f.txt", true)
	if err != nil {
		t.Fatal(err)
	}
	h1, err := identity.HashFileData("data:text/plain;base64,aGVsbG8=", "", false)
	if err != nil {
		t.Fatal(err)
	}
	want := identity.UnitHash(pipeline.MessageTypeMessage, "user", nil, [][32]byte{h0, h1})
	if req.Hunits()[0].Hash != want {
		t.Fatalf("file unit hash = %x, want %x", req.Hunits()[0].Hash, want)
	}
	for _, bad := range []string{
		`{"messages":[{"role":"user","content":[{"type":"file","file":{"file_data":"not base64!"}}]}]}`,
		`{"messages":[{"role":"user","content":[{"type":"file","file":{"file_data":"data:text/plain;base64,%%%"}}]}]}`,
		`{"messages":[{"role":"user","content":[{"type":"file","file":{}}]}]}`,
		`{"messages":[{"role":"user","content":[{"type":"file"}]}]}`,
		`{"messages":[{"role":"user","content":[{"type":"file","file":{"file_id":null}}]}]}`,
	} {
		if _, err := Parse([]byte(bad)); err == nil {
			t.Fatalf("Parse accepted invalid file block: %s", bad)
		}
	}
}

func TestRenderReasoningRawEscapesPreserved(t *testing.T) {
	req := mustParse(t, `{"model":"m","messages":[]}`)
	rendered, err := req.Render([]protocol.RenderMessage{{
		Role: "assistant",
		Type: pipeline.MessageTypeReasoning,
		Parts: []protocol.RenderPart{
			{Raw: []byte(`"reasoning_content":"a\u003cb"`), Kind: pipeline.ContentKindField},
			{Raw: []byte(`"reasoning_content":"c\n"`), Kind: pipeline.ContentKindField},
		},
		Tag: "T\n",
	}}, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	msgs := decodeMessages(t, rendered)
	if len(msgs) != 2 {
		t.Fatalf("messages = %d, want 2: %s", len(msgs), rendered)
	}
	if !bytes.Contains(msgs[0].raw, []byte(`"T\n"`)) {
		t.Fatalf("tag message = %s", msgs[0].raw)
	}
	if !bytes.Contains(rendered, []byte(`"reasoning_content":"a\u003cb"`)) ||
		!bytes.Contains(rendered, []byte(`"reasoning_content":"c\n"`)) {
		t.Fatalf("reasoning raw fields were re-encoded: %s", rendered)
	}
	if bytes.Contains(rendered, []byte(`"T\na\u003cbc\n"`)) {
		t.Fatalf("reasoning raw fields were concatenated: %s", rendered)
	}
	// A single raw reasoning field without tag must be byte-identical.
	rendered, err = req.Render([]protocol.RenderMessage{{
		Role:  "assistant",
		Type:  pipeline.MessageTypeReasoning,
		Parts: []protocol.RenderPart{{Raw: []byte(`"reasoning_content":"x\u003cy"`), Kind: pipeline.ContentKindField}},
	}}, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(rendered, []byte(`"reasoning_content":"x\u003cy"`)) {
		t.Fatalf("single reasoning raw not byte-identical: %s", rendered)
	}
}
func TestParseAssistantContentOptionalWithToolFields(t *testing.T) {
	req := mustParse(t, `{"messages":[
		{"role":"assistant","content":null,"tool_calls":[{"id":"a","type":"function","function":{"name":"f","arguments":"{}"}}]},
		{"role":"tool","tool_call_id":"a","content":"ok"},
		{"role":"assistant","content":null,"function_call":{"name":"g","arguments":"{}"}},
		{"role":"function","name":"g","content":"ok"}
	]}`)
	if len(req.Hunits()) != 4 {
		t.Fatalf("hunits = %d, want 4 (content:null + toolcall for each legacy/modern call)", len(req.Hunits()))
	}
	for i, h := range req.Hunits() {
		if len(h.Unit.Body.Parts) != 1 {
			t.Fatalf("unit %d parts = %#v", i, h.Unit.Body.Parts)
		}
	}
	if string(req.Hunits()[0].Unit.Body.Parts[0].Raw) != `"content":null` || string(req.Hunits()[2].Unit.Body.Parts[0].Raw) != `"content":null` {
		t.Fatalf("content:null raw not preserved: %#v / %#v", req.Hunits()[0].Unit.Body.Parts, req.Hunits()[2].Unit.Body.Parts)
	}
}

func TestParseInputAudioPart(t *testing.T) {
	body := []byte(`{"messages":[{"role":"user","content":[{"type":"input_audio","input_audio":{"data":"aGVsbG8=","format":"wav"}}]}]}`)
	req, err := Parse(body)
	if err != nil {
		t.Fatal(err)
	}
	parts := req.Hunits()[0].Unit.Body.Parts
	if len(parts) != 1 || !bytes.Equal(parts[0].Raw, []byte(`"content":[{"type":"input_audio","input_audio":{"data":"aGVsbG8=","format":"wav"}}]`)) {
		t.Fatalf("parts = %#v", parts)
	}
	h, _ := identity.Base64ImageHash("aGVsbG8=")
	if want := identity.UnitHash(pipeline.MessageTypeMessage, "user", nil, [][32]byte{h}); req.Hunits()[0].Hash != want {
		t.Fatalf("hash = %x, want %x", req.Hunits()[0].Hash, want)
	}
}

func TestParseReasoningRawExemptFromLFCRDrop(t *testing.T) {
	body := []byte(`{"messages":[{"role":"assistant","reasoning_content":"\r\n","content":"answer"}]}`)
	req, err := Parse(body)
	if err != nil {
		t.Fatal(err)
	}
	if len(req.Hunits()) != 1 || len(req.Hunits()[0].Unit.Reasonings) != 1 {
		t.Fatalf("units = %#v", req.Hunits())
	}
	if string(req.Hunits()[0].Unit.Reasonings[0].Parts[0].Raw) != `"reasoning_content":"\r\n"` {
		t.Fatalf("reasoning raw = %s", req.Hunits()[0].Unit.Reasonings[0].Parts[0].Raw)
	}
	req = mustParse(t, `{"messages":[{"role":"user","content":"hi"},{"role":"assistant","reasoning_content":"\r\n","content":[]}]}`)
	if len(req.Tail()) != 0 || len(req.Hunits()) != 2 || string(req.Hunits()[1].Unit.Reasonings[0].Parts[0].Raw) != `"reasoning_content":"\r\n"` {
		t.Fatalf("reasoning tail/content unit = units %#v tail %#v", req.Hunits(), req.Tail())
	}
}

func TestParseEscapedToolNameAtJSONLevel(t *testing.T) {
	body := []byte(`{"messages":[
		{"role":"assistant","tool_calls":[{"id":"a","type":"function","function":{"name":"ba\u0073h","arguments":"{}"}}]},
		{"role":"tool","tool_call_id":"a","content":"ok"}
	]}`)
	req, err := Parse(body)
	if err != nil {
		t.Fatal(err)
	}
	argsHash, _ := identity.ToolArgsHash([]byte("{}"))
	h, _ := identity.ExactTextHash([]byte(`"ok"`))
	tc := identity.ToolCallHash("bash", argsHash)
	if want := identity.UnitHash(pipeline.MessageTypeToolCall, "assistant", &tc, [][32]byte{h}); req.Hunits()[0].Hash != want {
		t.Fatalf("hash = %x, want %x", req.Hunits()[0].Hash, want)
	}
}

func TestParseMergedTextHashSegments(t *testing.T) {
	body := `{"messages":[
		{"role":"user","content":"a"},
		{"role":"user","content":"b"},
		{"role":"user","content":[
			{"type":"text","text":"c"},
			{"type":"image_url","image_url":"https://example.test/a.png"},
			{"type":"text","text":"d"}
		]},
		{"role":"assistant","reasoning_content":"r","content":"x"},
		{"role":"assistant","content":"y"}
	]}`
	req := mustParse(t, body)
	units := req.Hunits()
	if len(units) != 2 {
		t.Fatalf("units = %d, want 2", len(units))
	}
	userHashes := [][32]byte{
		textHash(t, `"abc"`),
	}
	imgHash, err := identity.ImageURLHash("https://example.test/a.png")
	if err != nil {
		t.Fatal(err)
	}
	userHashes = append(userHashes, imgHash, textHash(t, `"d"`))
	assertUnitHash(t, units[0], identity.UnitHash(pipeline.MessageTypeMessage, "user", nil, userHashes))
	if len(units[1].Unit.Reasonings) != 1 || string(units[1].Unit.Reasonings[0].Parts[0].Raw) != `"reasoning_content":"r"` {
		t.Fatalf("reasoning attachment = %#v", units[1].Unit.Reasonings)
	}
	assertUnitHash(t, units[1], identity.UnitHash(pipeline.MessageTypeMessage, "assistant", nil,
		[][32]byte{textHash(t, `"xy"`)}))
}

func TestRenderToolCallUsesMetadataWithoutParsingRaw(t *testing.T) {
	req := mustParse(t, `{"model":"m","messages":[]}`)
	raw := `{"id":"raw-id","type":"function","function":{"name":"f","arguments":"{}"}}`
	resultRaw := `{"role":"tool","tool_call_id":"meta-id","content":"ok"}`
	out, err := req.Render([]protocol.RenderMessage{{
		Role:     "assistant",
		Type:     pipeline.MessageTypeToolCall,
		ToolCall: &pipeline.ToolCall{Raw: []byte(raw), Kind: "tool_calls", ID: "meta-id", Name: "f"},
		Parts:    []protocol.RenderPart{{Raw: []byte(resultRaw), Kind: pipeline.ContentKindObject}},
	}}, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	msgs := decodeMessages(t, out)
	if len(msgs) != 2 || len(msgs[0].toolCalls) != 1 || string(msgs[0].toolCalls[0]) != raw {
		t.Fatalf("tool call raw not copied: %s", out)
	}
	if !bytes.Contains(out, []byte(resultRaw)) {
		t.Fatalf("tool result raw not copied verbatim: %s", out)
	}
}
