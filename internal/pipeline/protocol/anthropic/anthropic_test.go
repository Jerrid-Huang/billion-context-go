package anthropic

import (
	"bytes"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"unsafe"

	"billioncontext/internal/identity"
	"billioncontext/internal/pipeline"
	"billioncontext/internal/pipeline/protocol"
	"billioncontext/internal/pipeline/rawjson"
)

func mustParse(t *testing.T, body string) *Request {
	t.Helper()
	req, err := Parse([]byte(body))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	return req
}

func mustParseBytes(t *testing.T, body []byte) *Request {
	t.Helper()
	req, err := Parse(body)
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	return req
}

func within(body, raw []byte) bool {
	if len(raw) == 0 {
		return false
	}
	b := uintptr(unsafe.Pointer(unsafe.SliceData(body)))
	r := uintptr(unsafe.Pointer(unsafe.SliceData(raw)))
	return r >= b && r+uintptr(len(raw)) <= b+uintptr(len(body))
}

func checkRaw(t *testing.T, body, raw []byte, want string) {
	t.Helper()
	if string(raw) != want {
		t.Fatalf("raw = %q, want %q", raw, want)
	}
	if !within(body, raw) {
		t.Fatalf("raw %q is not a subslice of the original body", raw)
	}
}

func mustTextHash(t *testing.T, raw string) [32]byte {
	t.Helper()
	h, err := identity.TextHash([]byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	return h
}

type decodedBody struct {
	Model       string          `json:"model"`
	MaxTokens   int             `json:"max_tokens"`
	Stream      *bool           `json:"stream"`
	Temperature *float64        `json:"temperature"`
	System      json.RawMessage `json:"system"`
	Tools       json.RawMessage `json:"tools"`
	Messages    []struct {
		Role    string          `json:"role"`
		Content json.RawMessage `json:"content"`
	} `json:"messages"`
}

func decodeBody(t *testing.T, out []byte) decodedBody {
	t.Helper()
	var d decodedBody
	if err := json.Unmarshal(out, &d); err != nil {
		t.Fatalf("rendered body is not JSON: %v\n%s", err, out)
	}
	return d
}

func contentItems(t *testing.T, raw json.RawMessage) [][]byte {
	t.Helper()
	items, err := rawjson.ArrayItems(raw)
	if err != nil {
		t.Fatalf("content is not an array: %v (%s)", err, raw)
	}
	return items
}

func blockField(t *testing.T, block []byte, key string) []byte {
	t.Helper()
	v, ok := rawjson.FieldValue(block, key)
	if !ok {
		t.Fatalf("block missing field %q: %s", key, block)
	}
	return v
}

func TestParseBasicAndHashes(t *testing.T) {
	body := []byte(`{"model":"claude","max_tokens":100,"system":"base prompt","messages":[` +
		`{"role":"user","content":"hello"},` +
		`{"role":"assistant","content":[` +
		`{"type":"text","text":"hi\n","cache_control":{"type":"ephemeral"}},` +
		`{"type":"text","text":"\r\n"},` +
		`{"type":"image","source":{"type":"base64","media_type":"image/png","data":"aGVsbG8="}}` +
		`]}]}`)
	req := mustParseBytes(t, body)
	if len(req.SystemParts()) != 0 || req.SystemRole() != "" {
		t.Fatalf("top-level system must not become a system unit: parts=%d role=%q", len(req.SystemParts()), req.SystemRole())
	}
	hunits := req.Hunits()
	if len(hunits) != 2 {
		t.Fatalf("hunits = %d, want 2", len(hunits))
	}
	user := hunits[0].Unit.Body
	if user.Role != "user" || user.Type != pipeline.MessageTypeMessage || len(user.Parts) != 1 {
		t.Fatalf("user unit = %#v", user)
	}
	checkRaw(t, body, user.Parts[0].Raw, `"hello"`)
	if user.Parts[0].Kind != pipeline.ContentKindString {
		t.Fatalf("user string part kind = %q, want string", user.Parts[0].Kind)
	}
	userHash := identity.UnitHash(pipeline.MessageTypeMessage, "user", nil, [][32]byte{mustTextHash(t, `"hello"`)})
	if hunits[0].Hash != userHash {
		t.Fatalf("user unit hash = %x, want %x", hunits[0].Hash, userHash)
	}
	assistant := hunits[1].Unit.Body
	if assistant.Role != "assistant" || len(assistant.Parts) != 3 {
		t.Fatalf("assistant unit = %#v (LF/CR-only text raw must be retained)", assistant)
	}
	textBlockRaw := `{"type":"text","text":"hi\n","cache_control":{"type":"ephemeral"}}`
	crlfBlockRaw := `{"type":"text","text":"\r\n"}`
	imageBlockRaw := `{"type":"image","source":{"type":"base64","media_type":"image/png","data":"aGVsbG8="}}`
	checkRaw(t, body, assistant.Parts[0].Raw, textBlockRaw)
	checkRaw(t, body, assistant.Parts[1].Raw, crlfBlockRaw)
	checkRaw(t, body, assistant.Parts[2].Raw, imageBlockRaw)
	for i := range assistant.Parts {
		if assistant.Parts[i].Kind != pipeline.ContentKindObject {
			t.Fatalf("assistant part %d kind = %q, want object", i, assistant.Parts[i].Kind)
		}
	}
	textHash := mustTextHash(t, `"hi\n"`)
	imageHash, err := identity.Base64ImageHash("aGVsbG8=")
	if err != nil {
		t.Fatal(err)
	}
	assistantHash := identity.UnitHash(pipeline.MessageTypeMessage, "assistant", nil, [][32]byte{textHash, imageHash})
	if hunits[1].Hash != assistantHash {
		t.Fatalf("assistant unit hash = %x, want %x", hunits[1].Hash, assistantHash)
	}
	if len(req.Tail()) != 0 {
		t.Fatalf("tail = %d, want 0", len(req.Tail()))
	}
}

func TestParseReasoningAndTail(t *testing.T) {
	body := []byte(`{"messages":[` +
		`{"role":"assistant","content":[` +
		`{"type":"thinking","thinking":"plan","signature":"sig"},` +
		`{"type":"redacted_thinking","data":"redacted"},` +
		`{"type":"text","text":"answer"}` +
		`]},` +
		`{"role":"user","content":"next"},` +
		`{"role":"assistant","content":[{"type":"thinking","thinking":"tail"}]}` +
		`]}`)
	req := mustParseBytes(t, body)
	hunits := req.Hunits()
	if len(hunits) != 2 {
		t.Fatalf("hunits = %d, want 2", len(hunits))
	}
	unit := hunits[0].Unit
	if len(unit.Reasonings) != 1 || len(unit.Reasonings[0].Parts) != 2 {
		t.Fatalf("reasonings = %#v", unit.Reasonings)
	}
	thinkingRaw := `{"type":"thinking","thinking":"plan","signature":"sig"}`
	redactedRaw := `{"type":"redacted_thinking","data":"redacted"}`
	checkRaw(t, body, unit.Reasonings[0].Parts[0].Raw, thinkingRaw)
	checkRaw(t, body, unit.Reasonings[0].Parts[1].Raw, redactedRaw)
	textRaw := `{"type":"text","text":"answer"}`
	checkRaw(t, body, unit.Body.Parts[0].Raw, textRaw)
	wantHash := identity.UnitHash(pipeline.MessageTypeMessage, "assistant", nil, [][32]byte{mustTextHash(t, `"answer"`)})
	if hunits[0].Hash != wantHash {
		t.Fatalf("unit hash = %x, want %x (reasoning must not hash)", hunits[0].Hash, wantHash)
	}
	if len(req.Tail()) != 1 {
		t.Fatalf("tail = %d, want 1", len(req.Tail()))
	}
	tail := req.Tail()[0]
	if tail.Role != "assistant" || tail.Type != pipeline.MessageTypeReasoning || len(tail.Parts) != 1 {
		t.Fatalf("tail = %#v", tail)
	}
	checkRaw(t, body, tail.Parts[0].Raw, `{"type":"thinking","thinking":"tail"}`)
}

func TestParseImageHashesAndErrors(t *testing.T) {
	makeBody := func(source string) string {
		return `{"messages":[{"role":"user","content":[{"type":"image","source":` + source + `}]}]}`
	}
	base64Body := []byte(makeBody(`{"type":"base64","media_type":"image/png","data":"aGVsbG8="}`))
	req := mustParseBytes(t, base64Body)
	wantBase64, _ := identity.Base64ImageHash("aGVsbG8=")
	if got := req.Hunits()[0].Unit.Body.Parts[0]; !within(base64Body, got.Raw) {
		t.Fatalf("image raw is not an alias")
	} else if req.Hunits()[0].Hash != identity.UnitHash(pipeline.MessageTypeMessage, "user", nil, [][32]byte{wantBase64}) {
		t.Fatalf("base64 image unit hash mismatch")
	}
	url := "https://example.com/a%20b.png"
	urlBody := []byte(makeBody(`{"type":"url","url":"` + url + `"}`))
	req = mustParseBytes(t, urlBody)
	wantURL, _ := identity.ImageURLHash(url)
	if req.Hunits()[0].Hash != identity.UnitHash(pipeline.MessageTypeMessage, "user", nil, [][32]byte{wantURL}) {
		t.Fatalf("url image unit hash mismatch")
	}
	dataURL := "data:image/png,hello%20world"
	dataBody := []byte(makeBody(`{"type":"url","url":"` + dataURL + `"}`))
	req = mustParseBytes(t, dataBody)
	wantData, err := identity.DataURLImageHash(dataURL)
	if err != nil {
		t.Fatal(err)
	}
	if req.Hunits()[0].Hash != identity.UnitHash(pipeline.MessageTypeMessage, "user", nil, [][32]byte{wantData}) {
		t.Fatalf("data URL image unit hash mismatch")
	}
	badSources := []string{
		`{"type":"base64","media_type":"image/png","data":"not base64!"}`,
		`{"type":"url","url":"data:image/png;base64"}`,
		`{"type":"url","url":"data:image/png,%zz"}`,
		`{"type":"unknown"}`,
	}
	for _, src := range badSources {
		if _, err := Parse([]byte(makeBody(src))); err == nil {
			t.Fatalf("Parse accepted invalid image source %s", src)
		}
	}
	badToolResult := `{"messages":[` +
		`{"role":"assistant","content":[{"type":"tool_use","id":"t","name":"n","input":{}}]},` +
		`{"role":"user","content":[{"type":"tool_result","tool_use_id":"t","content":[` +
		`{"type":"image","source":{"type":"base64","media_type":"image/png","data":"not base64!"}}]}]}]}`
	if _, err := Parse([]byte(badToolResult)); err == nil {
		t.Fatal("Parse accepted invalid base64 in tool_result")
	}
}

func TestParseToolPairing(t *testing.T) {
	body := []byte(`{"messages":[` +
		`{"role":"assistant","content":[{"type":"tool_use","id":"toolu_1","name":"bash","input":{"b":1,"a":2}}]},` +
		`{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_1","content":[` +
		`{"type":"text","text":"ok"},` +
		`{"type":"image","source":{"type":"base64","media_type":"image/png","data":"aGVsbG8="}}` +
		`]}]}]}`)
	req := mustParseBytes(t, body)
	hunits := req.Hunits()
	if len(hunits) != 1 {
		t.Fatalf("hunits = %d, want 1", len(hunits))
	}
	unit := hunits[0].Unit.Body
	if unit.Role != "assistant" || unit.Type != pipeline.MessageTypeToolCall || unit.ToolCall == nil {
		t.Fatalf("toolcall unit = %#v", unit)
	}
	toolRaw := `{"type":"tool_use","id":"toolu_1","name":"bash","input":{"b":1,"a":2}}`
	checkRaw(t, body, unit.ToolCall.Raw, toolRaw)
	if unit.ToolCall.Kind != "tool_use" {
		t.Fatalf("tool_call kind = %q, want tool_use", unit.ToolCall.Kind)
	}
	resultRaw := `{"type":"tool_result","tool_use_id":"toolu_1","content":[` +
		`{"type":"text","text":"ok"},` +
		`{"type":"image","source":{"type":"base64","media_type":"image/png","data":"aGVsbG8="}}` +
		`]}`
	if len(unit.Parts) != 1 {
		t.Fatalf("tool result parts = %d, want 1 whole tool_result block", len(unit.Parts))
	}
	checkRaw(t, body, unit.Parts[0].Raw, resultRaw)
	if unit.Parts[0].Kind != pipeline.ContentKindObject {
		t.Fatalf("tool result part kind = %q, want object", unit.Parts[0].Kind)
	}
	argsHash, err := identity.ToolArgsHash([]byte(`{"b":1,"a":2}`))
	if err != nil {
		t.Fatal(err)
	}
	toolHash := identity.ToolCallHash("bash", argsHash)
	textHash := mustTextHash(t, `"ok"`)
	imageHash, _ := identity.Base64ImageHash("aGVsbG8=")
	wantHash := identity.UnitHash(pipeline.MessageTypeToolCall, "assistant", &toolHash, [][32]byte{textHash, imageHash})
	if hunits[0].Hash != wantHash {
		t.Fatalf("toolcall unit hash = %x, want %x", hunits[0].Hash, wantHash)
	}
	canonical := []byte(strings.Replace(string(body), `"input":{"b":1,"a":2}`, `"input":{"a":2,"b":1}`, 1))
	req2 := mustParseBytes(t, canonical)
	if req2.Hunits()[0].Hash != hunits[0].Hash {
		t.Fatal("reordered tool args must hash the same")
	}
	stringResult := []byte(`{"messages":[` +
		`{"role":"assistant","content":[{"type":"tool_use","id":"t","name":"n","input":{}}]},` +
		`{"role":"user","content":[{"type":"tool_result","tool_use_id":"t","content":"done"}]}]}`)
	req3 := mustParseBytes(t, stringResult)
	part := req3.Hunits()[0].Unit.Body.Parts[0]
	checkRaw(t, stringResult, part.Raw, `{"type":"tool_result","tool_use_id":"t","content":"done"}`)
	if part.Kind != pipeline.ContentKindObject {
		t.Fatalf("string tool result part kind = %q, want object", part.Kind)
	}
}

func TestParseToolPairingErrors(t *testing.T) {
	cases := map[string]string{
		"orphan result":    `{"messages":[{"role":"user","content":[{"type":"tool_result","tool_use_id":"x","content":"ok"}]}]}`,
		"duplicate result": `{"messages":[{"role":"assistant","content":[{"type":"tool_use","id":"t","name":"n","input":{}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"t","content":"a"},{"type":"tool_result","tool_use_id":"t","content":"b"}]}]}`,
		"missing result":   `{"messages":[{"role":"assistant","content":[{"type":"tool_use","id":"t","name":"n","input":{}}]}]}`,
		"mismatched id":    `{"messages":[{"role":"assistant","content":[{"type":"tool_use","id":"t","name":"n","input":{}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"other","content":"ok"}]}]}`,
		"duplicate call":   `{"messages":[{"role":"assistant","content":[{"type":"tool_use","id":"t","name":"n","input":{}},{"type":"tool_use","id":"t","name":"n","input":{}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"t","content":"ok"}]}]}`,
		"input not object": `{"messages":[{"role":"assistant","content":[{"type":"tool_use","id":"t","name":"n","input":"oops"}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"t","content":"ok"}]}]}`,
		"missing input":    `{"messages":[{"role":"assistant","content":[{"type":"tool_use","id":"t","name":"n"}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"t","content":"ok"}]}]}`,
		"truncated body":   `{"messages":`,
	}
	for name, body := range cases {
		if _, err := Parse([]byte(body)); err == nil {
			t.Fatalf("%s: Parse succeeded, want error", name)
		}
	}
}

func TestParseSystemHoist(t *testing.T) {
	body := []byte(`{"messages":[{"role":"system","content":"sys body"},{"role":"user","content":"hi"}]}`)
	req := mustParseBytes(t, body)
	if len(req.Hunits()) != 1 || req.Hunits()[0].Unit.Body.Role != "user" {
		t.Fatalf("hunits after hoist = %#v", req.Hunits())
	}
	if req.SystemRole() != "system" || len(req.SystemParts()) != 1 {
		t.Fatalf("hoisted system role=%q parts=%d", req.SystemRole(), len(req.SystemParts()))
	}
	checkRaw(t, body, req.SystemParts()[0].Raw, `"sys body"`)
	devBody := []byte(`{"messages":[{"role":"developer","content":[{"type":"text","text":"dev"},{"type":"image","source":{"type":"base64","media_type":"image/png","data":"aGVsbG8="}}]},{"role":"user","content":"hi"}]}`)
	req = mustParseBytes(t, devBody)
	if req.SystemRole() != "" || len(req.SystemParts()) != 0 || len(req.Hunits()) != 2 {
		t.Fatalf("developer hoist role=%q parts=%d hunits=%d", req.SystemRole(), len(req.SystemParts()), len(req.Hunits()))
	}
	reasoned := []byte(`{"messages":[{"role":"system","content":[{"type":"thinking","thinking":"plan","signature":"s"},{"type":"text","text":"sys"}]},{"role":"user","content":"hi"}]}`)
	req = mustParseBytes(t, reasoned)
	if len(req.SystemParts()) != 0 || req.SystemRole() != "" {
		t.Fatalf("system unit with reasoning must not hoist: role=%q parts=%d", req.SystemRole(), len(req.SystemParts()))
	}
	if len(req.Hunits()) != 2 || len(req.Hunits()[0].Unit.Reasonings) != 1 {
		t.Fatalf("reasoned system unit not kept: %#v", req.Hunits())
	}
}

func TestRenderPreservesTopLevel(t *testing.T) {
	body := []byte(`{"model":"claude-x","max_tokens":256,"system":"SYS","tools":[{"name":"bash","input_schema":{"type":"object"}}],"stream":true,"temperature":0.2,"messages":[{"role":"user","content":"old"}]}`)
	req := mustParseBytes(t, body)
	rawBlock := []byte(`{"type":"text","text":"raw block"}`)
	messages := []protocol.RenderMessage{
		{Role: "user", Type: pipeline.MessageTypeMessage, Parts: []protocol.RenderPart{{Raw: rawBlock, Kind: pipeline.ContentKindObject}}},
		{Role: "assistant", Type: pipeline.MessageTypeMessage, Parts: []protocol.RenderPart{{Text: "synthetic"}}},
	}
	appendix := []protocol.RenderMessage{
		{Role: "user", Type: pipeline.MessageTypeMessage, Parts: []protocol.RenderPart{{Text: "appended"}}, Tag: "LINE\n"},
	}
	out, err := req.Render(messages, appendix, "")
	if err != nil {
		t.Fatalf("Render: %v", err)
	}
	d := decodeBody(t, out)
	if d.Model != "claude-x" || d.MaxTokens != 256 || d.Stream == nil || !*d.Stream || d.Temperature == nil || *d.Temperature != 0.2 {
		t.Fatalf("top-level options changed: %+v", d)
	}
	if string(d.System) != `"SYS"` {
		t.Fatalf("system = %s, want preserved string", d.System)
	}
	toolsRaw, ok := rawjson.FieldValue(out, "tools")
	if !ok || string(toolsRaw) != `[{"name":"bash","input_schema":{"type":"object"}}]` {
		t.Fatalf("tools changed: %s", toolsRaw)
	}
	fields, err := rawjson.ObjectFields(out)
	if err != nil {
		t.Fatal(err)
	}
	gotOrder := make([]string, 0, len(fields))
	for _, f := range fields {
		gotOrder = append(gotOrder, f.Key)
	}
	if want := "model,max_tokens,system,tools,stream,temperature,messages"; strings.Join(gotOrder, ",") != want {
		t.Fatalf("field order = %v, want %s", gotOrder, want)
	}
	if len(d.Messages) != 3 {
		t.Fatalf("messages = %d, want 3", len(d.Messages))
	}
	if d.Messages[0].Role != "user" || d.Messages[1].Role != "assistant" || d.Messages[2].Role != "user" {
		t.Fatalf("roles = %q %q %q", d.Messages[0].Role, d.Messages[1].Role, d.Messages[2].Role)
	}
	items := contentItems(t, d.Messages[0].Content)
	if len(items) != 1 || string(items[0]) != string(rawBlock) {
		t.Fatalf("raw block not emitted as-is: %s", items)
	}
	items = contentItems(t, d.Messages[1].Content)
	if len(items) != 1 || string(items[0]) != `{"type":"text","text":"synthetic"}` {
		t.Fatalf("synthetic text block = %s", items)
	}
	items = contentItems(t, d.Messages[2].Content)
	if len(items) != 2 || string(items[0]) != `{"type":"text","text":"LINE\n"}` || string(items[1]) != `{"type":"text","text":"appended"}` {
		t.Fatalf("tagged appendix blocks = %s", items)
	}
}

func TestRenderSystemArea(t *testing.T) {
	body := []byte(`{"model":"m","max_tokens":10,"system":"top","messages":[{"role":"system","content":"hoist"},{"role":"user","content":"u"}],"stream":false}`)
	req := mustParseBytes(t, body)
	if len(req.Hunits()) != 1 {
		t.Fatalf("hunits = %d, want 1", len(req.Hunits()))
	}
	out, err := req.Render([]protocol.RenderMessage{{Role: "user", Parts: []protocol.RenderPart{{Text: "hello"}}}}, nil, "EXTRA")
	if err != nil {
		t.Fatalf("Render: %v", err)
	}
	var parsed struct {
		System []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"system"`
		Messages []struct {
			Role    string          `json:"role"`
			Content json.RawMessage `json:"content"`
		} `json:"messages"`
		MaxTokens int   `json:"max_tokens"`
		Stream    *bool `json:"stream"`
	}
	if err := json.Unmarshal(out, &parsed); err != nil {
		t.Fatalf("system is not a block array: %v\n%s", err, out)
	}
	if len(parsed.System) != 2 || parsed.System[0].Text != "EXTRA" || parsed.System[1].Text != "top" {
		t.Fatalf("system blocks = %+v", parsed.System)
	}
	for _, b := range parsed.System {
		if b.Type != "text" {
			t.Fatalf("system block type = %q", b.Type)
		}
	}
	if parsed.MaxTokens != 10 || parsed.Stream == nil || *parsed.Stream {
		t.Fatalf("options changed: %+v", parsed)
	}
	if len(parsed.Messages) != 2 || parsed.Messages[0].Role != "system" || parsed.Messages[1].Role != "user" {
		t.Fatalf("messages = %+v", parsed.Messages)
	}
	if got := string(parsed.Messages[0].Content); got != `"hoist"` {
		t.Fatalf("hoisted system content = %s, want scalar string token", got)
	}
	out, err = req.Render([]protocol.RenderMessage{{Role: "user", Parts: []protocol.RenderPart{{Text: "hello"}}}}, nil, "")
	if err != nil {
		t.Fatalf("Render without systemText: %v", err)
	}
	if sysRaw, ok := rawjson.FieldValue(out, "system"); !ok || string(sysRaw) != `"top"` {
		t.Fatalf("top-level system with empty systemText = %s ok=%v, want untouched", sysRaw, ok)
	}
	arrayBody := []byte(`{"system":[{"type":"text","text":"a","cache_control":{"type":"ephemeral"}}],"messages":[{"role":"user","content":"u"}]}`)
	req = mustParse(t, string(arrayBody))
	out, err = req.Render([]protocol.RenderMessage{{Role: "user", Parts: []protocol.RenderPart{{Text: "x"}}}}, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	sysRaw, ok := rawjson.FieldValue(out, "system")
	if !ok || string(sysRaw) != `[{"type":"text","text":"a","cache_control":{"type":"ephemeral"}}]` {
		t.Fatalf("original system array not preserved: %s", sysRaw)
	}
	out, err = req.Render([]protocol.RenderMessage{{Role: "user", Parts: []protocol.RenderPart{{Text: "x"}}}}, nil, "extra")
	if err != nil {
		t.Fatal(err)
	}
	sysRaw, _ = rawjson.FieldValue(out, "system")
	items, err := rawjson.ArrayItems(sysRaw)
	if err != nil || len(items) != 2 || string(items[0]) != `{"type":"text","text":"extra"}` || !bytes.Contains(items[1], []byte(`"cache_control"`)) {
		t.Fatalf("system array with additions = %s err=%v", sysRaw, err)
	}
}

func TestRenderTagAndRawShape(t *testing.T) {
	mustReq := mustParse(t, `{"messages":[{"role":"user","content":"x"}]}`)
	render := func(t *testing.T, msgs []protocol.RenderMessage) decodedBody {
		t.Helper()
		out, err := mustReq.Render(msgs, nil, "")
		if err != nil {
			t.Fatalf("Render: %v", err)
		}
		return decodeBody(t, out)
	}
	t.Run("string tag", func(t *testing.T) {
		d := render(t, []protocol.RenderMessage{{Role: "user", Parts: []protocol.RenderPart{{Raw: []byte(`"hello"`), Kind: pipeline.ContentKindString}}, Tag: "T1 "}})
		items := contentItems(t, d.Messages[0].Content)
		if len(items) != 2 || string(items[0]) != `{"type":"text","text":"T1 "}` || string(items[1]) != `{"type":"text","text":"hello"}` {
			t.Fatalf("blocks = %s", items)
		}
	})
	t.Run("text block tag", func(t *testing.T) {
		block := []byte(`{"type":"text","text":"body","cache_control":{"type":"ephemeral"}}`)
		d := render(t, []protocol.RenderMessage{{Role: "user", Parts: []protocol.RenderPart{{Raw: block, Kind: pipeline.ContentKindObject}}, Tag: "TAG\n"}})
		items := contentItems(t, d.Messages[0].Content)
		if len(items) != 2 || string(items[0]) != `{"type":"text","text":"TAG\n"}` || string(items[1]) != string(block) {
			t.Fatalf("blocks = %s", items)
		}
	})
	t.Run("image only tag", func(t *testing.T) {
		img := []byte(`{"type":"image","source":{"type":"base64","media_type":"image/png","data":"aGVsbG8="}}`)
		d := render(t, []protocol.RenderMessage{{Role: "user", Parts: []protocol.RenderPart{{Raw: img, Kind: pipeline.ContentKindObject}}, Tag: "T"}})
		items := contentItems(t, d.Messages[0].Content)
		if len(items) != 2 || string(items[0]) != `{"type":"text","text":"T"}` || string(items[1]) != string(img) {
			t.Fatalf("blocks = %s", items)
		}
	})
	t.Run("raw and synthetic together", func(t *testing.T) {
		block := []byte(`{"type":"text","text":"body"}`)
		d := render(t, []protocol.RenderMessage{{Role: "user", Parts: []protocol.RenderPart{{Raw: block, Kind: pipeline.ContentKindObject}, {Text: "syn"}}}})
		items := contentItems(t, d.Messages[0].Content)
		if len(items) != 2 || string(items[0]) != string(block) || string(items[1]) != `{"type":"text","text":"syn"}` {
			t.Fatalf("blocks = %s", items)
		}
	})
	t.Run("multiple synthetic texts tag", func(t *testing.T) {
		d := render(t, []protocol.RenderMessage{{Role: "user", Parts: []protocol.RenderPart{{Text: "a"}, {Text: "b"}}, Tag: "T"}})
		items := contentItems(t, d.Messages[0].Content)
		if len(items) != 3 || string(items[0]) != `{"type":"text","text":"T"}` || string(items[1]) != `{"type":"text","text":"a"}` || string(items[2]) != `{"type":"text","text":"b"}` {
			t.Fatalf("blocks = %s", items)
		}
	})
	t.Run("multiple raw string tokens stay separate", func(t *testing.T) {
		d := render(t, []protocol.RenderMessage{{Role: "user", Parts: []protocol.RenderPart{{Raw: []byte(`"a"`), Kind: pipeline.ContentKindString}, {Raw: []byte(`"b"`), Kind: pipeline.ContentKindString}}}})
		items := contentItems(t, d.Messages[0].Content)
		if len(items) != 2 || string(items[0]) != `{"type":"text","text":"a"}` || string(items[1]) != `{"type":"text","text":"b"}` {
			t.Fatalf("blocks = %s", items)
		}
	})
	t.Run("raw string token escapes preserved", func(t *testing.T) {
		raw := []byte(`"a\u0041\n"`)
		d := render(t, []protocol.RenderMessage{{Role: "user", Parts: []protocol.RenderPart{{Raw: raw, Kind: pipeline.ContentKindString}}, Tag: "T"}})
		items := contentItems(t, d.Messages[0].Content)
		if len(items) != 2 || string(items[1]) != `{"type":"text","text":`+string(raw)+`}` {
			t.Fatalf("blocks = %s", items)
		}
	})
}

func TestRenderToolCallAndGrouping(t *testing.T) {
	req := mustParse(t, `{"messages":[{"role":"user","content":"x"}]}`)
	thinkingRaw := []byte(`{"type":"thinking","thinking":"think","signature":"sig"}`)
	textRaw := []byte(`{"type":"text","text":"calling"}`)
	tool1 := []byte(`{"type":"tool_use","id":"toolu_1","name":"bash","input":{"cmd":"ls"}}`)
	tool2 := []byte(`{"type":"tool_use","id":"toolu_2","name":"read","input":{"path":"x"}}`)
	result1 := []byte(`{"type":"tool_result","tool_use_id":"toolu_1","content":"ok"}`)
	result2 := []byte(`{"type":"tool_result","tool_use_id":"toolu_2","content":[{"type":"text","text":"done"}]}`)
	messages := []protocol.RenderMessage{
		{Role: "assistant", Type: pipeline.MessageTypeReasoning, Parts: []protocol.RenderPart{{Raw: thinkingRaw, Kind: pipeline.ContentKindObject}}},
		{Role: "assistant", Type: pipeline.MessageTypeMessage, Parts: []protocol.RenderPart{{Raw: textRaw, Kind: pipeline.ContentKindObject}}},
		{Role: "assistant", Type: pipeline.MessageTypeToolCall, ToolCall: &pipeline.ToolCall{Raw: tool1, Kind: "tool_use", ID: "toolu_1", Name: "bash"}, Parts: []protocol.RenderPart{{Raw: result1, Kind: pipeline.ContentKindObject}}, Tag: "m1\n"},
		{Role: "assistant", Type: pipeline.MessageTypeToolCall, ToolCall: &pipeline.ToolCall{Raw: tool2, Kind: "tool_use", ID: "toolu_2", Name: "read"}, Parts: []protocol.RenderPart{{Raw: result2, Kind: pipeline.ContentKindObject}}},
		{Role: "user", Type: pipeline.MessageTypeMessage, Parts: []protocol.RenderPart{{Text: "after"}}},
	}
	out, err := req.Render(messages, nil, "")
	if err != nil {
		t.Fatalf("Render: %v", err)
	}
	d := decodeBody(t, out)
	if len(d.Messages) != 3 || d.Messages[0].Role != "assistant" || d.Messages[1].Role != "user" || d.Messages[2].Role != "user" {
		t.Fatalf("messages = %+v", d.Messages)
	}
	assistantBlocks := contentItems(t, d.Messages[0].Content)
	if len(assistantBlocks) != 4 {
		t.Fatalf("assistant blocks = %d, want 4: %s", len(assistantBlocks), d.Messages[0].Content)
	}
	if string(assistantBlocks[0]) != string(thinkingRaw) || string(assistantBlocks[1]) != string(textRaw) || string(assistantBlocks[2]) != string(tool1) || string(assistantBlocks[3]) != string(tool2) {
		t.Fatalf("assistant blocks = %s", assistantBlocks)
	}
	userBlocks := contentItems(t, d.Messages[1].Content)
	if len(userBlocks) != 3 {
		t.Fatalf("user blocks = %d, want 3: %s", len(userBlocks), d.Messages[1].Content)
	}
	if string(userBlocks[0]) != `{"type":"text","text":"m1\n"}` || string(userBlocks[1]) != string(result1) || string(userBlocks[2]) != string(result2) {
		t.Fatalf("user blocks = %s", userBlocks)
	}
	afterBlocks := contentItems(t, d.Messages[2].Content)
	if len(afterBlocks) != 1 || string(afterBlocks[0]) != `{"type":"text","text":"after"}` {
		t.Fatalf("following user message = %s", afterBlocks)
	}
	if _, err := req.Render([]protocol.RenderMessage{{Role: "assistant", Type: pipeline.MessageTypeToolCall, ToolCall: &pipeline.ToolCall{Raw: []byte(`{"type":"tool_use","name":"x","input":{}}`), Kind: "tool_use"}}}, nil, ""); err == nil {
		t.Fatal("Render accepted tool_call without id")
	}
}

func TestRenderAppendixSeparateRole(t *testing.T) {
	req := mustParse(t, `{"messages":[{"role":"user","content":"x"}]}`)
	out, err := req.Render(
		[]protocol.RenderMessage{{Role: "assistant", Parts: []protocol.RenderPart{{Text: "main"}}}},
		[]protocol.RenderMessage{{Role: "user", Parts: []protocol.RenderPart{{Text: "app"}}}},
		"",
	)
	if err != nil {
		t.Fatalf("Render: %v", err)
	}
	d := decodeBody(t, out)
	if len(d.Messages) != 2 || d.Messages[0].Role != "assistant" || d.Messages[1].Role != "user" {
		t.Fatalf("messages = %+v", d.Messages)
	}
	if got := string(contentItems(t, d.Messages[1].Content)[0]); got != `{"type":"text","text":"app"}` {
		t.Fatalf("appendix block = %s", got)
	}
}

func TestParseToolResultTextKeepsNewlines(t *testing.T) {
	body := `{"messages":[{"role":"assistant","content":[{"type":"tool_use","id":"t","name":"n","input":{}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"t","content":[{"type":"text","text":"a\r\nb"},{"type":"text","text":"\r\n"}]}]}]}`
	req := mustParse(t, body)
	parts := req.Hunits()[0].Unit.Body.Parts
	if len(parts) != 1 {
		t.Fatalf("tool result parts = %d, want 1 whole tool_result block", len(parts))
	}
	if got, want := string(parts[0].Raw), `{"type":"tool_result","tool_use_id":"t","content":[{"type":"text","text":"a\r\nb"},{"type":"text","text":"\r\n"}]}`; got != want {
		t.Fatalf("tool result raw = %s, want %s", got, want)
	}
	h1, err := identity.ExactTextHash([]byte(`"a\r\nb\r\n"`))
	if err != nil {
		t.Fatal(err)
	}
	argsHash, _ := identity.ToolArgsHash([]byte("{}"))
	tc := identity.ToolCallHash("n", argsHash)
	if want := identity.UnitHash(pipeline.MessageTypeToolCall, "assistant", &tc, [][32]byte{h1}); req.Hunits()[0].Hash != want {
		t.Fatalf("hash = %x, want %x", req.Hunits()[0].Hash, want)
	}
}

func TestParseMergedTextHashAcrossMessages(t *testing.T) {
	body := `{"messages":[
		{"role":"user","content":"a"},
		{"role":"user","content":[{"type":"text","text":"b"},{"type":"text","text":"c"}]},
		{"role":"assistant","content":[{"type":"thinking","thinking":"r"},{"type":"text","text":"x"}]}
	]}`
	req := mustParse(t, body)
	units := req.Hunits()
	if len(units) != 2 {
		t.Fatalf("units = %d, want 2", len(units))
	}
	merged, _ := identity.TextHash([]byte(`"abc"`))
	if want := identity.UnitHash(pipeline.MessageTypeMessage, "user", nil, [][32]byte{merged}); units[0].Hash != want {
		t.Fatalf("user merged hash = %x, want %x", units[0].Hash, want)
	}
	if len(units[1].Unit.Reasonings) != 1 || string(units[1].Unit.Reasonings[0].Parts[0].Raw) != `{"type":"thinking","thinking":"r"}` {
		t.Fatalf("reasoning attachment = %#v", units[1].Unit.Reasonings)
	}
	xHash, _ := identity.TextHash([]byte(`"x"`))
	if want := identity.UnitHash(pipeline.MessageTypeMessage, "assistant", nil, [][32]byte{xHash}); units[1].Hash != want {
		t.Fatalf("assistant hash = %x, want %x", units[1].Hash, want)
	}
}

func TestSystemHoistNonMessageGuard(t *testing.T) {
	for _, role := range []string{"system", "developer"} {
		t.Run(role, func(t *testing.T) {
			body := []byte(`{"messages":[{"role":"` + role + `","content":[{"type":"tool_use","id":"t1","name":"f","input":{}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"t1","content":"ok"}]}]}`)
			req := mustParseBytes(t, body)
			if req.SystemRole() != "" || len(req.SystemParts()) != 0 {
				t.Fatalf("role=%s toolcall unit must not hoist: role=%q parts=%d", role, req.SystemRole(), len(req.SystemParts()))
			}
			units := req.Hunits()
			if len(units) != 1 || units[0].Unit.Body.Role != role || units[0].Unit.Body.Type != pipeline.MessageTypeToolCall {
				t.Fatalf("units = %#v", units)
			}
		})
	}
}

func TestRenderOutboundCap(t *testing.T) {
	req := mustParse(t, `{"messages":[{"role":"user","content":"x"}]}`)
	huge := strings.Repeat("a", protocol.MaxRenderBytes)
	rawToken := append(append([]byte(`"`), huge...), '"')
	toolResultRaw := append(append([]byte(`{"type":"tool_result","tool_use_id":"t","content":"`), huge...), []byte(`"}`)...)
	cases := map[string][]protocol.RenderMessage{
		"synthetic text": {
			{Role: "user", Type: pipeline.MessageTypeMessage, Parts: []protocol.RenderPart{{Text: huge}}},
		},
		"raw string token": {
			{Role: "user", Type: pipeline.MessageTypeMessage, Parts: []protocol.RenderPart{{Raw: rawToken, Kind: pipeline.ContentKindString}}},
		},
		"tool result": {
			{Role: "assistant", Type: pipeline.MessageTypeToolCall, ToolCall: &pipeline.ToolCall{Raw: []byte(`{"type":"tool_use","id":"t","name":"n","input":{}}`), Kind: "tool_use", ID: "t", Name: "n"}, Parts: []protocol.RenderPart{{Raw: toolResultRaw, Kind: pipeline.ContentKindObject}}},
		},
	}
	for name, messages := range cases {
		t.Run(name, func(t *testing.T) {
			out, err := req.Render(messages, nil, "")
			if !errors.Is(err, protocol.ErrOutboundTooLarge) {
				t.Fatalf("err = %v, want ErrOutboundTooLarge", err)
			}
			if out != nil {
				t.Fatalf("body = %d bytes, want nil", len(out))
			}
		})
	}
}

func TestRenderRawFormsPreserved(t *testing.T) {
	req := mustParse(t, `{"messages":[{"role":"user","content":"x"}]}`)
	thinking := []byte(`{"type":"thinking","thinking":"plan","signature":"sig"}`)
	redacted := []byte(`{"type":"redacted_thinking","data":"abc"}`)
	tool := []byte(`{"type":"tool_use","id":"t","name":"n","input":{}}`)
	result := []byte(`{"type":"tool_result","tool_use_id":"t","content":"done"}`)
	out, err := req.Render([]protocol.RenderMessage{
		{Role: "assistant", Type: pipeline.MessageTypeReasoning, Parts: []protocol.RenderPart{{Raw: thinking, Kind: pipeline.ContentKindObject}, {Raw: redacted, Kind: pipeline.ContentKindObject}}},
		{Role: "assistant", Type: pipeline.MessageTypeToolCall, ToolCall: &pipeline.ToolCall{Raw: tool, Kind: "tool_use", ID: "t", Name: "n"}, Parts: []protocol.RenderPart{{Raw: result, Kind: pipeline.ContentKindObject}}},
	}, nil, "")
	if err != nil {
		t.Fatalf("Render: %v", err)
	}
	d := decodeBody(t, out)
	if len(d.Messages) != 2 || d.Messages[0].Role != "assistant" || d.Messages[1].Role != "user" {
		t.Fatalf("messages = %+v", d.Messages)
	}
	items := contentItems(t, d.Messages[0].Content)
	if len(items) != 3 || string(items[0]) != string(thinking) || string(items[1]) != string(redacted) || string(items[2]) != string(tool) {
		t.Fatalf("assistant blocks = %s", items)
	}
	results := contentItems(t, d.Messages[1].Content)
	if len(results) != 1 || string(results[0]) != string(result) {
		t.Fatalf("tool_result = %s", results)
	}
}

func TestParseRawRetentionAndReasoningMerge(t *testing.T) {
	body := []byte(`{"messages":[` +
		`{"role":"user","content":""},` +
		`{"role":"user","content":"\r\n"},` +
		`{"role":"user","content":[]},` +
		`{"role":"assistant","content":[` +
		`{"type":"thinking","thinking":"plan","signature":"s"},` +
		`{"type":"redacted_thinking","data":"r"},` +
		`{"type":"text","text":"a"},` +
		`{"type":"text","text":"\r\n"},` +
		`{"type":"image","source":{"type":"base64","media_type":"image/png","data":"aGVsbG8="}}` +
		`]},` +
		`{"role":"assistant","content":[{"type":"thinking","thinking":"tail"},{"type":"text","text":"b"}]}` +
		`]}`)
	req := mustParseBytes(t, body)
	units := req.Hunits()
	if len(units) != 3 {
		t.Fatalf("units = %d, want 3", len(units))
	}
	user := units[0].Unit.Body
	if len(user.Parts) != 2 {
		t.Fatalf("user parts = %d, want 2 retained string tokens", len(user.Parts))
	}
	checkRaw(t, body, user.Parts[0].Raw, `""`)
	checkRaw(t, body, user.Parts[1].Raw, `"\r\n"`)
	for i := range user.Parts {
		if user.Parts[i].Kind != pipeline.ContentKindString {
			t.Fatalf("user part %d kind = %q, want string", i, user.Parts[i].Kind)
		}
	}
	if want := identity.UnitHash(pipeline.MessageTypeMessage, "user", nil, nil); units[0].Hash != want {
		t.Fatalf("user hash = %x, want %x (empty/LFCR-only text must not hash)", units[0].Hash, want)
	}
	assistant := units[1].Unit
	if len(assistant.Reasonings) != 1 || len(assistant.Reasonings[0].Parts) != 2 {
		t.Fatalf("reasonings = %#v, want merged thinking+redacted", assistant.Reasonings)
	}
	checkRaw(t, body, assistant.Reasonings[0].Parts[0].Raw, `{"type":"thinking","thinking":"plan","signature":"s"}`)
	checkRaw(t, body, assistant.Reasonings[0].Parts[1].Raw, `{"type":"redacted_thinking","data":"r"}`)
	if len(assistant.Body.Parts) != 3 {
		t.Fatalf("assistant body parts = %d, want 3", len(assistant.Body.Parts))
	}
	checkRaw(t, body, assistant.Body.Parts[1].Raw, `{"type":"text","text":"\r\n"}`)
	imageHash, err := identity.Base64ImageHash("aGVsbG8=")
	if err != nil {
		t.Fatal(err)
	}
	wantAssistant := identity.UnitHash(pipeline.MessageTypeMessage, "assistant", nil, [][32]byte{mustTextHash(t, `"a"`), imageHash})
	if units[1].Hash != wantAssistant {
		t.Fatalf("assistant hash = %x, want %x", units[1].Hash, wantAssistant)
	}
	second := units[2].Unit
	if len(second.Reasonings) != 1 || len(second.Body.Parts) != 1 {
		t.Fatalf("second assistant unit = %#v", second)
	}
	checkRaw(t, body, second.Reasonings[0].Parts[0].Raw, `{"type":"thinking","thinking":"tail"}`)
	checkRaw(t, body, second.Body.Parts[0].Raw, `{"type":"text","text":"b"}`)
	if want := identity.UnitHash(pipeline.MessageTypeMessage, "assistant", nil, [][32]byte{mustTextHash(t, `"b"`)}); units[2].Hash != want {
		t.Fatalf("second assistant hash = %x, want %x", units[2].Hash, want)
	}
}

func TestParseReasoningDifferentRolesDoNotMerge(t *testing.T) {
	body := `{"messages":[
		{"role":"assistant","content":[{"type":"thinking","thinking":"a"}]},
		{"role":"user","content":[{"type":"redacted_thinking","data":"b"}]},
		{"role":"user","content":"text"}
	]}`
	req := mustParse(t, body)
	units := req.Hunits()
	if len(units) != 1 {
		t.Fatalf("units = %d, want 1", len(units))
	}
	unit := units[0].Unit
	if len(unit.Reasonings) != 2 {
		t.Fatalf("reasonings = %#v, want 2 role-separated CoreMessages", unit.Reasonings)
	}
	if unit.Reasonings[0].Role != "assistant" || unit.Reasonings[1].Role != "user" {
		t.Fatalf("reasoning roles = %q, %q", unit.Reasonings[0].Role, unit.Reasonings[1].Role)
	}
	if len(unit.Body.Parts) != 1 || unit.Body.Parts[0].Kind != pipeline.ContentKindString {
		t.Fatalf("body = %#v", unit.Body)
	}
	if want := identity.UnitHash(pipeline.MessageTypeMessage, "user", nil, [][32]byte{mustTextHash(t, `"text"`)}); units[0].Hash != want {
		t.Fatalf("unit hash = %x, want %x (reasoning must not hash)", units[0].Hash, want)
	}
}

func TestParseToolResultOpaqueNullAndMissingContent(t *testing.T) {
	body := []byte(`{"messages":[` +
		`{"role":"assistant","content":[{"type":"tool_use","id":"t1","name":"n","input":{}}]},` +
		`{"role":"user","content":[{"type":"tool_result","tool_use_id":"t1","content":null}]},` +
		`{"role":"assistant","content":[{"type":"tool_use","id":"t2","name":"n","input":{}}]},` +
		`{"role":"user","content":[{"type":"tool_result","tool_use_id":"t2"}]}` +
		`]}`)
	req := mustParseBytes(t, body)
	units := req.Hunits()
	if len(units) != 2 {
		t.Fatalf("units = %d, want 2", len(units))
	}
	wantRaw := []string{
		`{"type":"tool_result","tool_use_id":"t1","content":null}`,
		`{"type":"tool_result","tool_use_id":"t2"}`,
	}
	argsHash, _ := identity.ToolArgsHash([]byte("{}"))
	for i := range units {
		unitBody := units[i].Unit.Body
		if len(unitBody.Parts) != 1 || unitBody.Parts[0].Kind != pipeline.ContentKindObject {
			t.Fatalf("unit %d parts = %#v", i, unitBody.Parts)
		}
		checkRaw(t, body, unitBody.Parts[0].Raw, wantRaw[i])
		toolHash := identity.ToolCallHash("n", argsHash)
		if want := identity.UnitHash(pipeline.MessageTypeToolCall, "assistant", &toolHash, nil); units[i].Hash != want {
			t.Fatalf("unit %d hash = %x, want %x", i, units[i].Hash, want)
		}
	}
}

func TestRenderKindControlsShape(t *testing.T) {
	req := mustParse(t, `{"messages":[{"role":"user","content":"x"}]}`)
	out, err := req.Render([]protocol.RenderMessage{{
		Role: "user",
		Type: pipeline.MessageTypeMessage,
		Parts: []protocol.RenderPart{
			{Raw: []byte(`"hello"`), Kind: pipeline.ContentKindObject},
		},
	}}, nil, "")
	if err != nil {
		t.Fatalf("Render: %v", err)
	}
	items := contentItems(t, decodeBody(t, out).Messages[0].Content)
	if len(items) != 1 || string(items[0]) != `"hello"` {
		t.Fatalf("object kind was not emitted verbatim: %s", items)
	}
	bad := []struct {
		name string
		msg  protocol.RenderMessage
	}{
		{"message missing kind", protocol.RenderMessage{Role: "user", Type: pipeline.MessageTypeMessage, Parts: []protocol.RenderPart{{Raw: []byte(`"x"`)}}}},
		{"reasoning wrong kind", protocol.RenderMessage{Role: "assistant", Type: pipeline.MessageTypeReasoning, Parts: []protocol.RenderPart{{Raw: []byte(`"x"`), Kind: pipeline.ContentKindString}}}},
		{"tool result wrong kind", protocol.RenderMessage{Role: "assistant", Type: pipeline.MessageTypeToolCall, ToolCall: &pipeline.ToolCall{Raw: []byte(`{"type":"tool_use","id":"t","name":"n","input":{}}`), Kind: "tool_use", ID: "t", Name: "n"}, Parts: []protocol.RenderPart{{Raw: []byte(`"x"`), Kind: pipeline.ContentKindString}}}},
		{"tool call wrong kind", protocol.RenderMessage{Role: "assistant", Type: pipeline.MessageTypeToolCall, ToolCall: &pipeline.ToolCall{Raw: []byte(`{"type":"tool_use","id":"t","name":"n","input":{}}`), Kind: "bogus", ID: "t", Name: "n"}}},
	}
	for _, tc := range bad {
		if _, err := req.Render([]protocol.RenderMessage{tc.msg}, nil, ""); err == nil {
			t.Fatalf("%s: Render succeeded, want error", tc.name)
		}
	}
}

func TestRenderToolGroupingBoundaries(t *testing.T) {
	req := mustParse(t, `{"messages":[{"role":"user","content":"x"}]}`)
	text := []byte(`{"type":"text","text":"assistant body"}`)
	thinking := []byte(`{"type":"thinking","thinking":"plan"}`)
	tool1 := []byte(`{"type":"tool_use","id":"t1","name":"n","input":{}}`)
	tool2 := []byte(`{"type":"tool_use","id":"t2","name":"n","input":{}}`)
	tool3 := []byte(`{"type":"tool_use","id":"t3","name":"n","input":{}}`)
	result1 := []byte(`{"type":"tool_result","tool_use_id":"t1","content":"r1"}`)
	result2 := []byte(`{"type":"tool_result","tool_use_id":"t2","content":"r2"}`)
	result3 := []byte(`{"type":"tool_result","tool_use_id":"t3","content":"r3"}`)
	out, err := req.Render([]protocol.RenderMessage{
		{Role: "assistant", Type: pipeline.MessageTypeMessage, Parts: []protocol.RenderPart{{Raw: text, Kind: pipeline.ContentKindObject}}},
		{Role: "assistant", Type: pipeline.MessageTypeToolCall, ToolCall: &pipeline.ToolCall{Raw: tool1, Kind: "tool_use", ID: "t1", Name: "n"}, Parts: []protocol.RenderPart{{Raw: result1, Kind: pipeline.ContentKindObject}}},
		{Role: "assistant", Type: pipeline.MessageTypeReasoning, Parts: []protocol.RenderPart{{Raw: thinking, Kind: pipeline.ContentKindObject}}},
		{Role: "assistant", Type: pipeline.MessageTypeToolCall, ToolCall: &pipeline.ToolCall{Raw: tool2, Kind: "tool_use", ID: "t2", Name: "n"}, Parts: []protocol.RenderPart{{Raw: result2, Kind: pipeline.ContentKindObject}}},
		{Role: "system", Type: pipeline.MessageTypeMessage, Parts: []protocol.RenderPart{{Text: "summary"}}, Tag: "b1\n"},
		{Role: "assistant", Type: pipeline.MessageTypeToolCall, ToolCall: &pipeline.ToolCall{Raw: tool3, Kind: "tool_use", ID: "t3", Name: "n"}, Parts: []protocol.RenderPart{{Raw: result3, Kind: pipeline.ContentKindObject}}},
	}, nil, "")
	if err != nil {
		t.Fatalf("Render: %v", err)
	}
	d := decodeBody(t, out)
	wantRoles := []string{"assistant", "user", "assistant", "user", "system", "assistant", "user"}
	if len(d.Messages) != len(wantRoles) {
		t.Fatalf("messages = %d, want %d", len(d.Messages), len(wantRoles))
	}
	for i := range wantRoles {
		if d.Messages[i].Role != wantRoles[i] {
			t.Fatalf("message %d role = %q, want %q", i, d.Messages[i].Role, wantRoles[i])
		}
	}
	firstBlocks := contentItems(t, d.Messages[0].Content)
	if len(firstBlocks) != 2 || string(firstBlocks[0]) != string(text) || string(firstBlocks[1]) != string(tool1) {
		t.Fatalf("first assistant blocks = %s", firstBlocks)
	}
	res1 := contentItems(t, d.Messages[1].Content)
	if len(res1) != 1 || string(res1[0]) != string(result1) {
		t.Fatalf("first results = %s", res1)
	}
	secondBlocks := contentItems(t, d.Messages[2].Content)
	if len(secondBlocks) != 2 || string(secondBlocks[0]) != string(thinking) || string(secondBlocks[1]) != string(tool2) {
		t.Fatalf("reasoned tool blocks = %s", secondBlocks)
	}
	res2 := contentItems(t, d.Messages[3].Content)
	if len(res2) != 1 || string(res2[0]) != string(result2) {
		t.Fatalf("second results = %s", res2)
	}
	summaryBlocks := contentItems(t, d.Messages[4].Content)
	if len(summaryBlocks) != 2 || string(summaryBlocks[0]) != `{"type":"text","text":"b1\n"}` || string(summaryBlocks[1]) != `{"type":"text","text":"summary"}` {
		t.Fatalf("summary blocks = %s", summaryBlocks)
	}
	thirdBlocks := contentItems(t, d.Messages[5].Content)
	if len(thirdBlocks) != 1 || string(thirdBlocks[0]) != string(tool3) {
		t.Fatalf("post-summary tool blocks = %s", thirdBlocks)
	}
	res3 := contentItems(t, d.Messages[6].Content)
	if len(res3) != 1 || string(res3[0]) != string(result3) {
		t.Fatalf("third results = %s", res3)
	}
}

func TestRenderHoistedSystemWithoutTopLevelSystem(t *testing.T) {
	req := mustParse(t, `{"messages":[{"role":"system","content":"sys body"},{"role":"user","content":"u"}]}`)
	out, err := req.Render([]protocol.RenderMessage{{Role: "user", Type: pipeline.MessageTypeMessage, Parts: []protocol.RenderPart{{Text: "hello"}}}}, nil, "STATIC")
	if err != nil {
		t.Fatalf("Render: %v", err)
	}
	sysRaw, ok := rawjson.FieldValue(out, "system")
	if !ok {
		t.Fatal("missing injected top-level system")
	}
	sysItems, err := rawjson.ArrayItems(sysRaw)
	if err != nil || len(sysItems) != 1 || string(sysItems[0]) != `{"type":"text","text":"STATIC"}` {
		t.Fatalf("top-level system = %s err=%v", sysRaw, err)
	}
	var parsed struct {
		Messages []struct {
			Role    string          `json:"role"`
			Content json.RawMessage `json:"content"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(out, &parsed); err != nil {
		t.Fatalf("rendered body is not JSON: %v\n%s", err, out)
	}
	if len(parsed.Messages) != 2 || parsed.Messages[0].Role != "system" || string(parsed.Messages[0].Content) != `"sys body"` {
		t.Fatalf("messages = %+v", parsed.Messages)
	}
}
