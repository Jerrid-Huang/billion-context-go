package google

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"strings"
	"testing"
	"unsafe"

	"billioncontext/internal/identity"
	"billioncontext/internal/jsonkit"
	"billioncontext/internal/pipeline"
	"billioncontext/internal/pipeline/ledger"
	"billioncontext/internal/pipeline/protocol"
	"billioncontext/internal/pipeline/rawjson"
	"billioncontext/internal/pipeline/view"
)

func mustParse(t *testing.T, body string) *Request {
	t.Helper()
	req, err := Parse([]byte(body))
	if err != nil {
		t.Fatalf("Parse failed: %v", err)
	}
	return req
}

func parseErr(t *testing.T, body string) error {
	t.Helper()
	_, err := Parse([]byte(body))
	if err == nil {
		t.Fatalf("expected Parse error for %s", body)
	}
	return err
}

func inBody(body, raw []byte) bool {
	if len(raw) == 0 {
		return false
	}
	base := uintptr(unsafe.Pointer(&body[0]))
	start := uintptr(unsafe.Pointer(&raw[0]))
	return start >= base && start+uintptr(len(raw)) <= base+uintptr(len(body))
}

func assertAliases(t *testing.T, body []byte, req *Request) {
	t.Helper()
	for _, unit := range req.Hunits() {
		bodyMessage := unit.Unit.Body
		if bodyMessage.ToolCall != nil && !inBody(body, bodyMessage.ToolCall.Raw) {
			t.Fatalf("tool call raw does not alias body: %q", bodyMessage.ToolCall.Raw)
		}
		for _, part := range bodyMessage.Parts {
			if !inBody(body, part.Raw) {
				t.Fatalf("part raw does not alias body: %.40q", part.Raw)
			}
		}
		for _, reasoning := range unit.Unit.Reasonings {
			for _, part := range reasoning.Parts {
				if !inBody(body, part.Raw) {
					t.Fatalf("reasoning raw does not alias body: %.40q", part.Raw)
				}
			}
		}
	}
	for _, tail := range req.Tail() {
		for _, part := range tail.Parts {
			if !inBody(body, part.Raw) {
				t.Fatalf("tail raw does not alias body: %.40q", part.Raw)
			}
		}
	}
	for _, part := range req.SystemParts() {
		if !inBody(body, part.Raw) {
			t.Fatalf("system raw does not alias body: %.40q", part.Raw)
		}
	}
}

func TestParseTextReasoningImageToolAndHashes(t *testing.T) {
	body := `{
  "model": "gemini-2.5-pro",
  "systemInstruction": {"parts": [{"text": "sys"}]},
  "tools": [{"functionDeclarations": [{"name": "bash"}]}],
  "generationConfig": {"temperature": 0.2},
  "contents": [
    {"role": "user", "parts": [
      {"text": "hello\nworld"},
      {"text": "\n"},
      {"inlineData": {"mimeType": "image/png", "data": "aGVsbG8="}},
      {"fileData": {"mimeType": "image/png", "fileUri": "https://example.com/x.png"}}
    ]},
    {"role": "model", "parts": [
      {"text": "thinking", "thought": true},
      {"text": "answer"},
      {"functionCall": {"name": "bash", "args": {"cmd": "echo"}, "id": "call_1"}}
    ]},
    {"role": "user", "parts": [
      {"functionResponse": {"name": "bash", "id": "call_1", "response": {"output": "ok"}}}
    ]}
  ]
}`
	req := mustParse(t, body)
	units := req.Hunits()
	if len(units) != 3 {
		t.Fatalf("units = %d, want 3", len(units))
	}
	if len(req.Tail()) != 0 || len(req.SystemParts()) != 0 || req.SystemRole() != "" {
		t.Fatalf("unexpected tail/system: tail=%d sys=%d role=%q", len(req.Tail()), len(req.SystemParts()), req.SystemRole())
	}

	user := units[0]
	if user.Unit.Body.Role != "user" || user.Unit.Body.Type != pipeline.MessageTypeMessage {
		t.Fatalf("unit0 body = %+v", user.Unit.Body)
	}
	if len(user.Unit.Body.Parts) != 4 {
		t.Fatalf("unit0 parts = %d, want 4 (LF-only text raw retained)", len(user.Unit.Body.Parts))
	}
	textHash, _ := identity.TextHash([]byte(`"hello\nworld"`))
	imgData := "aGVsbG8="
	imgHash, _ := identity.Base64ImageHash(imgData)
	fileHash, _ := identity.ImageURLHash("https://example.com/x.png")
	if user.Hash != identity.UnitHash(pipeline.MessageTypeMessage, "user", nil, [][32]byte{textHash, imgHash, fileHash}) {
		t.Fatalf("unit0 hash mismatch: %x", user.Hash)
	}
	if user.Unit.Body.Parts[0].Kind != pipeline.ContentKindField || user.Unit.Body.Parts[1].Kind != pipeline.ContentKindField {
		t.Fatalf("text part kinds = %q / %q", user.Unit.Body.Parts[0].Kind, user.Unit.Body.Parts[1].Kind)
	}
	if !strings.HasPrefix(string(user.Unit.Body.Parts[2].Raw), `"inlineData":`) || !strings.HasPrefix(string(user.Unit.Body.Parts[3].Raw), `"fileData":`) {
		t.Fatalf("image raws = %q / %q", user.Unit.Body.Parts[2].Raw, user.Unit.Body.Parts[3].Raw)
	}

	answer := units[1]
	if answer.Unit.Body.Role != "model" || answer.Unit.Body.Type != pipeline.MessageTypeMessage {
		t.Fatalf("unit1 body = %+v", answer.Unit.Body)
	}
	if len(answer.Unit.Reasonings) != 1 {
		t.Fatalf("unit1 reasonings = %d, want 1", len(answer.Unit.Reasonings))
	}
	if string(answer.Unit.Reasonings[0].Parts[0].Raw) != `"text": "thinking"` || answer.Unit.Reasonings[0].Parts[0].Kind != pipeline.ContentKindField {
		t.Fatalf("reasoning raw = %q kind=%q", answer.Unit.Reasonings[0].Parts[0].Raw, answer.Unit.Reasonings[0].Parts[0].Kind)
	}
	if len(answer.Unit.Body.Parts) != 1 || string(answer.Unit.Body.Parts[0].Raw) != `"text": "answer"` || answer.Unit.Body.Parts[0].Kind != pipeline.ContentKindField {
		t.Fatalf("answer raw = %#v", answer.Unit.Body.Parts)
	}
	answerHash, _ := identity.TextHash([]byte(`"answer"`))
	if answer.Hash != identity.UnitHash(pipeline.MessageTypeMessage, "model", nil, [][32]byte{answerHash}) {
		t.Fatalf("unit1 hash mismatch")
	}

	call := units[2]
	if call.Unit.Body.Role != "model" || call.Unit.Body.Type != pipeline.MessageTypeToolCall {
		t.Fatalf("unit2 body = %+v", call.Unit.Body)
	}
	if call.Unit.Body.ToolCall == nil || !strings.HasPrefix(string(call.Unit.Body.ToolCall.Raw), `"functionCall":`) || call.Unit.Body.ToolCall.Kind != "functionCall" {
		t.Fatalf("tool call raw = %s", call.Unit.Body.ToolCall.Raw)
	}
	argsHash, _ := identity.ToolArgsHash([]byte(`{"cmd": "echo"}`))
	tcHash := identity.ToolCallHash("bash", argsHash)
	resultHash, _ := identity.ToolArgsHash([]byte(`{"output": "ok"}`))
	if call.Hash != identity.UnitHash(pipeline.MessageTypeToolCall, "model", &tcHash, [][32]byte{resultHash}) {
		t.Fatalf("unit2 hash mismatch got %x want %x", call.Hash, identity.UnitHash(pipeline.MessageTypeToolCall, "model", &tcHash, [][32]byte{resultHash}))
	}
	if len(call.Unit.Body.Parts) != 1 || !strings.HasPrefix(string(call.Unit.Body.Parts[0].Raw), `{"functionResponse":`) || call.Unit.Body.Parts[0].Kind != pipeline.ContentKindObject {
		t.Fatalf("tool result raw = %q kind=%q", call.Unit.Body.Parts[0].Raw, call.Unit.Body.Parts[0].Kind)
	}
	assertAliases(t, req.body, req)
}

func TestTextDecodeDropAndHashRules(t *testing.T) {
	body := `{"contents":[{"role":"user","parts":[
    {"text":"\r\n"},
    {"text":" \t"},
    {"text":"a\r\nb"},
    {"text":"\u000a"},
    {"text":"c\\nd"}
  ]}]}`
	req := mustParse(t, body)
	units := req.Hunits()
	if len(units) != 1 {
		t.Fatalf("units = %d", len(units))
	}
	parts := units[0].Unit.Body.Parts
	if len(parts) != 5 {
		t.Fatalf("parts = %d, want 5 (%q)", len(parts), parts)
	}
	hWant := sha256.Sum256([]byte(" \t"))
	if !bytes.Equal(parts[1].Raw, []byte(`"text":" \t"`)) {
		t.Fatalf("part1 = %s", parts[1].Raw)
	}
	for i, part := range parts {
		if part.Kind != pipeline.ContentKindField {
			t.Fatalf("part %d kind = %q", i, part.Kind)
		}
	}
	// Verify the text hash excludes decoded LF/CR but keeps tabs and spaces.
	if units[0].Hash != identity.UnitHash(pipeline.MessageTypeMessage, "user", nil, [][32]byte{
		sha256.Sum256([]byte(" \tabc\\nd")),
	}) {
		t.Fatalf("unit hash = %x", units[0].Hash)
	}
	_ = hWant
}

func TestParseMergedTextHashAcrossContents(t *testing.T) {
	req := mustParse(t, `{"contents":[
		{"role":"user","parts":[{"text":"a"}]},
		{"role":"user","parts":[{"text":"b"}]}
	]}`)
	units := req.Hunits()
	if len(units) != 1 {
		t.Fatalf("units = %d, want 1", len(units))
	}
	merged := sha256.Sum256([]byte("ab"))
	if want := identity.UnitHash(pipeline.MessageTypeMessage, "user", nil, [][32]byte{merged}); units[0].Hash != want {
		t.Fatalf("hash = %x, want %x", units[0].Hash, want)
	}
}

func TestImageAndURLHashErrors(t *testing.T) {
	valid := mustParse(t, `{"contents":[{"role":"user","parts":[
	{"inlineData":{"data":"aGVsbG8="}},
	{"fileData":{"fileUri":"data:image/png;base64,aGVsbG8="}},
	{"fileData":{"fileUri":"https://example.com/a.png"}}]}]}`)
	parts := valid.Hunits()[0].Unit.Body.Parts
	if len(parts) != 3 {
		t.Fatalf("parts = %d", len(parts))
	}
	wantImg := sha256.Sum256([]byte("hello"))
	wantURL := sha256.Sum256([]byte("https://example.com/a.png"))
	if valid.Hunits()[0].Hash != identity.UnitHash(pipeline.MessageTypeMessage, "user", nil, [][32]byte{wantImg, wantImg, wantURL}) {
		t.Fatalf("hash mismatch: %x", valid.Hunits()[0].Hash)
	}

	for _, bad := range []string{
		`{"contents":[{"role":"user","parts":[{"inlineData":{"data":"%%%"}}]}]}`,
		`{"contents":[{"role":"user","parts":[{"inlineData":{}}]}]}`,
		`{"contents":[{"role":"user","parts":[{"fileData":{"fileUri":"data:image/png;base64,%%%"}}]}]}`,
		`{"contents":[{"role":"user","parts":[{"fileData":{"fileUri":"data:text/plain,%ZZ"}}]}]}`,
		`{"contents":[{"role":"user","parts":[{"fileData":{}}]}]}`,
		`{"contents":[{"role":"user","parts":[{"inline_data":{"data":"bad base64!"}}]}]}`,
	} {
		if err := parseErr(t, bad); err == nil {
			t.Fatalf("expected error")
		}
	}
}

func TestToolPairingByIDAndOrder(t *testing.T) {
	body := `{"contents":[
  {"role":"model","parts":[
    {"functionCall":{"name":"f","args":{"n":1},"id":"a"}},
    {"functionCall":{"name":"f","args":{"n":2},"id":"b"}}
  ]},
  {"role":"user","parts":[
    {"functionResponse":{"name":"f","id":"b","response":{"output":"B"}}},
    {"functionResponse":{"name":"f","id":"a","response":{"output":"A"}}}
  ]}
]}`
	req := mustParse(t, body)
	units := req.Hunits()
	if len(units) != 2 {
		t.Fatalf("units = %d", len(units))
	}
	if got := string(units[0].Unit.Body.Parts[0].Raw); got != `{"functionResponse":{"name":"f","id":"a","response":{"output":"A"}}}` {
		t.Fatalf("call a result = %s", got)
	}
	if got := string(units[1].Unit.Body.Parts[0].Raw); !strings.Contains(got, `"B"`) {
		t.Fatalf("call b result = %s", got)
	}

	orderBody := `{"contents":[
  {"role":"model","parts":[{"functionCall":{"name":"f","args":{}}},{"functionCall":{"name":"f","args":{}}}]},
  {"role":"user","parts":[{"functionResponse":{"name":"f","response":{"output":"first"}}},{"functionResponse":{"name":"f","response":{"output":"second"}}}]}
]}`
	orderReq := mustParse(t, orderBody)
	orderUnits := orderReq.Hunits()
	if len(orderUnits) != 2 {
		t.Fatalf("order units = %d", len(orderUnits))
	}
	if !strings.Contains(string(orderUnits[0].Unit.Body.Parts[0].Raw), "first") || !strings.Contains(string(orderUnits[1].Unit.Body.Parts[0].Raw), "second") {
		t.Fatalf("order pairing wrong: %q / %q", orderUnits[0].Unit.Body.Parts[0].Raw, orderUnits[1].Unit.Body.Parts[0].Raw)
	}

	// One side may omit the id and still pair by name and order.
	mixed := mustParse(t, `{"contents":[
  {"role":"model","parts":[{"functionCall":{"name":"f","args":{},"id":"x"}}]},
  {"role":"user","parts":[{"functionResponse":{"name":"f","response":{"output":"ok"}}}]}
]}`)
	if len(mixed.Hunits()) != 1 || !strings.Contains(string(mixed.Hunits()[0].Unit.Body.Parts[0].Raw), "ok") {
		t.Fatalf("mixed pairing failed")
	}

	callOnlyID := mustParse(t, `{"contents":[
  {"role":"model","parts":[{"functionCall":{"name":"f","args":{}}}]},
  {"role":"user","parts":[{"functionResponse":{"name":"f","id":"y","response":{"output":"ok"}}}]}
]}`)
	if len(callOnlyID.Hunits()) != 1 {
		t.Fatalf("result-id-only pairing failed")
	}
}

func TestToolPairingErrors(t *testing.T) {
	cases := []struct {
		name string
		body string
		want string
	}{
		{"orphan", `{"contents":[{"role":"user","parts":[{"functionResponse":{"name":"f","response":{}}}]}]}`, "orphan"},
		{"duplicate", `{"contents":[
      {"role":"model","parts":[{"functionCall":{"name":"f","args":{},"id":"c"}}]},
      {"role":"user","parts":[{"functionResponse":{"name":"f","id":"c","response":{}}},{"functionResponse":{"name":"f","id":"c","response":{}}}]}]}`, "duplicate"},
		{"missing", `{"contents":[{"role":"model","parts":[{"functionCall":{"name":"f","args":{}}}]}]}`, "missing"},
		{"mismatch", `{"contents":[
      {"role":"model","parts":[{"functionCall":{"name":"f","args":{},"id":"a"}}]},
      {"role":"user","parts":[{"functionResponse":{"name":"f","id":"b","response":{}}}]}]}`, "mismatched"},
		{"non-object-args", `{"contents":[{"role":"model","parts":[{"functionCall":{"name":"f","args":[1]}}]}]}`, "args"},
		{"missing-name", `{"contents":[{"role":"model","parts":[{"functionCall":{"args":{}}}]}]}`, "name"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := parseErr(t, tc.body)
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %v, want substring %q", err, tc.want)
			}
		})
	}
}

func TestToolCallHashCoversOnlyNameAndArgs(t *testing.T) {
	bodyA := `{"contents":[{"role":"model","parts":[{"functionCall":{"name":"f","args":{"a":1,"b":true},"id":"one"}}]},{"role":"user","parts":[{"functionResponse":{"name":"f","id":"one","response":{}}}]}]}`
	bodyB := `{"contents":[{"role":"model","parts":[{"thoughtSignature":"sig","functionCall":{"id":"two","args":{"b":true,"a":1},"name":"f"}}]},{"role":"user","parts":[{"functionResponse":{"name":"f","id":"two","response":{}}}]}]}`
	a := mustParse(t, bodyA)
	b := mustParse(t, bodyB)
	if a.Hunits()[0].Hash != b.Hunits()[0].Hash {
		t.Fatalf("hash should ignore call id/wrapper/arg order: %x vs %x", a.Hunits()[0].Hash, b.Hunits()[0].Hash)
	}
	argsHash, _ := identity.ToolArgsHash([]byte(`{"a":1,"b":true}`))
	want := identity.ToolCallHash("f", argsHash)
	resultHash, _ := identity.ToolArgsHash([]byte("{}"))
	if a.Hunits()[0].Hash != identity.UnitHash(pipeline.MessageTypeToolCall, "model", &want, [][32]byte{resultHash}) {
		t.Fatalf("tool unit hash mismatch")
	}
	if !strings.Contains(string(a.Hunits()[0].Unit.Body.ToolCall.Raw), `"functionCall"`) {
		t.Fatalf("tool call raw = %s", a.Hunits()[0].Unit.Body.ToolCall.Raw)
	}
}

func TestReasoningTailAndSystemHoist(t *testing.T) {
	tailReq := mustParse(t, `{"contents":[
  {"role":"user","parts":[{"text":"hi"}]},
  {"role":"model","parts":[{"text":"tail thought","thought":true}]}
]}`)
	if len(tailReq.Hunits()) != 1 || len(tailReq.Tail()) != 1 {
		t.Fatalf("units=%d tail=%d", len(tailReq.Hunits()), len(tailReq.Tail()))
	}
	if tailReq.Tail()[0].Type != pipeline.MessageTypeReasoning || tailReq.Tail()[0].Role != "model" {
		t.Fatalf("tail = %+v", tailReq.Tail()[0])
	}

	hoist := mustParse(t, `{"contents":[
  {"role":"system","parts":[{"text":"rule one"},{"text":"rule two"}]},
  {"role":"user","parts":[{"text":"hi"}]}
]}`)
	if len(hoist.SystemParts()) != 2 || hoist.SystemRole() != "system" {
		t.Fatalf("system parts=%d role=%q", len(hoist.SystemParts()), hoist.SystemRole())
	}
	if len(hoist.Hunits()) != 1 || hoist.Hunits()[0].Unit.Body.Role != "user" {
		t.Fatalf("hoisted units = %+v", hoist.Hunits())
	}
	dev := mustParse(t, `{"contents":[{"role":"developer","parts":[{"text":"d"}]},{"role":"user","parts":[{"text":"hi"}]}]}`)
	if dev.SystemRole() != "" || len(dev.SystemParts()) != 0 || len(dev.Hunits()) != 2 {
		t.Fatalf("developer hoist failed role=%q parts=%d units=%d", dev.SystemRole(), len(dev.SystemParts()), len(dev.Hunits()))
	}

	withReasoning := mustParse(t, `{"contents":[
  {"role":"system","parts":[{"text":"think","thought":true},{"text":"sys"}]},
  {"role":"user","parts":[{"text":"hi"}]}
]}`)
	if len(withReasoning.SystemParts()) != 0 || len(withReasoning.Hunits()) != 2 || len(withReasoning.Hunits()[0].Unit.Reasonings) != 1 {
		t.Fatalf("system with reasoning should not hoist: sys=%d units=%d", len(withReasoning.SystemParts()), len(withReasoning.Hunits()))
	}

	notFirst := mustParse(t, `{"contents":[{"role":"user","parts":[{"text":"u"}]},{"role":"system","parts":[{"text":"s"}]}]}`)
	if len(notFirst.SystemParts()) != 0 || len(notFirst.Hunits()) != 2 {
		t.Fatalf("non-first system should remain a unit")
	}
}

func TestAliasingIncludesReasoningToolAndResultParts(t *testing.T) {
	body := `{"contents":[
  {"role":"user","parts":[{"text":"u"}]},
  {"role":"model","parts":[{"text":"r","thought":true},{"text":"m"}]},
  {"role":"model","parts":[{"functionCall":{"name":"f","args":{"x":1}}}]},
  {"role":"user","parts":[{"functionResponse":{"name":"f","response":{"result":{"inlineData":{"data":"aGVsbG8="}}}}}]}
]}`
	req := mustParse(t, body)
	assertAliases(t, req.body, req)
}

func decodeRendered(t *testing.T, out []byte) (fields []rawjson.Field, contents [][]byte) {
	t.Helper()
	if !jsonkit.Valid(out) {
		t.Fatalf("rendered JSON invalid: %s", out)
	}
	var err error
	fields, err = rawjson.ObjectFields(out)
	if err != nil {
		t.Fatalf("rendered fields: %v", err)
	}
	contentsRaw, ok := rawjson.FieldValue(out, "contents")
	if !ok {
		t.Fatalf("rendered body lacks contents: %s", out)
	}
	contents, err = rawjson.ArrayItems(contentsRaw)
	if err != nil {
		t.Fatalf("rendered contents: %v", err)
	}
	return fields, contents
}

func fieldRaw(t *testing.T, out []byte, key string) []byte {
	t.Helper()
	v, ok := rawjson.FieldValue(out, key)
	if !ok {
		t.Fatalf("missing field %s in %s", key, out)
	}
	return v
}

func TestRenderPreservesFieldsAndEmitsShape(t *testing.T) {
	body := `{"model":"gemini-2.5-pro","systemInstruction":{"role":"system","parts":[{"text":"client sys"}],"extra":7},"tools":[{"functionDeclarations":[{"name":"bash"}]}],"generationConfig":{"temperature":0.2},"safetySettings":[{"category":"X"}],"customField":{"k":[1,2,3]},"contents":[{"role":"user","parts":[{"text":"old"}]}]}`
	req := mustParse(t, body)
	messages := []protocol.RenderMessage{
		{
			Role: "user",
			Type: pipeline.MessageTypeMessage,
			Parts: []protocol.RenderPart{
				{Raw: []byte(`"text":"hi","extra":"kept"`), Kind: pipeline.ContentKindField},
				{Text: "tail"},
			},
			Tag: "[T] ",
		},
		{
			Role:  "model",
			Type:  pipeline.MessageTypeReasoning,
			Parts: []protocol.RenderPart{{Raw: []byte(`"text":"think"`), Kind: pipeline.ContentKindField}},
		},
		{
			Role:  "model",
			Type:  pipeline.MessageTypeMessage,
			Parts: []protocol.RenderPart{{Text: "answer"}},
		},
	}
	appendix := []protocol.RenderMessage{{
		Role:  "user",
		Type:  pipeline.MessageTypeMessage,
		Parts: []protocol.RenderPart{{Text: "appendix"}},
	}}
	out, err := req.Render(messages, appendix, "")
	if err != nil {
		t.Fatal(err)
	}
	if !jsonkit.Valid(out) {
		t.Fatalf("invalid json: %s", out)
	}
	for _, key := range []string{"model", "tools", "generationConfig", "safetySettings", "customField"} {
		orig, _ := rawjson.FieldValue([]byte(body), key)
		got := fieldRaw(t, out, key)
		if !bytes.Equal(bytes.TrimSpace(orig), bytes.TrimSpace(got)) {
			t.Fatalf("field %s not preserved: %s vs %s", key, got, orig)
		}
	}
	origSys, _ := rawjson.FieldValue([]byte(body), "systemInstruction")
	if !bytes.Equal(bytes.TrimSpace(origSys), bytes.TrimSpace(fieldRaw(t, out, "systemInstruction"))) {
		t.Fatalf("systemInstruction not preserved: %s", fieldRaw(t, out, "systemInstruction"))
	}
	_, contents := decodeRendered(t, out)
	if len(contents) != 3 {
		t.Fatalf("contents = %d, want 3: %s", len(contents), out)
	}
	// user merged message: tag is a separate synthetic part ahead of the
	// untouched raw part, synthetic tail follows.
	if !strings.Contains(string(contents[0]), `{"text":"[T] "}`) {
		t.Fatalf("synthetic tag part missing: %s", contents[0])
	}
	if !strings.Contains(string(contents[0]), `{"text":"hi","extra":"kept"}`) {
		t.Fatalf("raw part was rewritten: %s", contents[0])
	}
	if strings.Contains(string(contents[0]), `"[T] hi"`) {
		t.Fatalf("tag was spliced into raw text: %s", contents[0])
	}
	if !strings.Contains(string(contents[0]), `{"text":"tail"}`) {
		t.Fatalf("synthetic part missing: %s", contents[0])
	}
	// model reasoning + message merged into one model content.
	if !strings.Contains(string(contents[1]), `{"text":"think","thought":true}`) || !strings.Contains(string(contents[1]), `{"text":"answer"}`) {
		t.Fatalf("model content wrong: %s", contents[1])
	}
	// appendix appended as its own user content.
	if !strings.Contains(string(contents[2]), `{"text":"appendix"}`) {
		t.Fatalf("appendix missing: %s", contents[2])
	}

	// systemText merges with preserved original system instruction parts.
	out2, err := req.Render(messages, nil, "static prompt")
	if err != nil {
		t.Fatal(err)
	}
	sys2 := fieldRaw(t, out2, "systemInstruction")
	if !strings.Contains(string(sys2), `{"text":"static prompt"}`) || !strings.Contains(string(sys2), `{"text":"client sys"}`) || !strings.Contains(string(sys2), `"extra":7`) {
		t.Fatalf("systemInstruction merge wrong: %s", sys2)
	}
	if strings.Index(string(sys2), "static prompt") > strings.Index(string(sys2), "client sys") {
		t.Fatalf("systemText should precede original system parts: %s", sys2)
	}
}

func TestRenderToolCallAndResultWrapper(t *testing.T) {
	body := `{"contents":[{"role":"user","parts":[{"text":"old"}]}]}`
	req := mustParse(t, body)
	callRaw := `"functionCall":{"name":"bash","args":{"cmd":"echo"},"id":"call_9"}`
	resultRaw := `{"functionResponse":{"name":"bash","id":"call_9","response":{"output":"ok"}}}`
	messages := []protocol.RenderMessage{
		{
			Role:     "model",
			Type:     pipeline.MessageTypeToolCall,
			ToolCall: &pipeline.ToolCall{Raw: []byte(callRaw), Kind: "functionCall", ID: "call_9", Name: "bash"},
			Parts:    []protocol.RenderPart{{Raw: []byte(resultRaw), Kind: pipeline.ContentKindObject}},
		},
		{
			Role:     "model",
			Type:     pipeline.MessageTypeToolCall,
			ToolCall: &pipeline.ToolCall{Raw: []byte(`"functionCall":{"name":"other","args":{}}`), Kind: "functionCall", Name: "other"},
			Parts: []protocol.RenderPart{
				{Raw: []byte(`{"functionResponse":{"name":"other","response":{}}}`), Kind: pipeline.ContentKindObject},
				{Text: "result text"},
			},
			Tag: "[A] ",
		},
	}
	out, err := req.Render(messages, nil, "")
	if err != nil {
		t.Fatalf("Render: %v", err)
	}
	if !jsonkit.Valid(out) {
		t.Fatalf("invalid json: %s", out)
	}
	if !strings.Contains(string(out), `"functionCall":{"name":"bash","args":{"cmd":"echo"},"id":"call_9"}`) {
		t.Fatalf("call fragment not emitted as-is: %s", out)
	}
	if !strings.Contains(string(out), resultRaw) {
		t.Fatalf("functionResponse raw not emitted as-is: %s", out)
	}
	if !strings.Contains(string(out), `{"functionCall":{"name":"other","args":{}}}`) {
		t.Fatalf("second call raw not emitted as-is: %s", out)
	}
	if !strings.Contains(string(out), `{"functionResponse":{"name":"other","response":{}}}`) {
		t.Fatalf("second functionResponse raw missing: %s", out)
	}
	if !strings.Contains(string(out), `{"text":"[A] "}`) || !strings.Contains(string(out), `{"text":"result text"}`) {
		t.Fatalf("synthetic result parts missing: %s", out)
	}
	if strings.Contains(string(out), `"functionResponse":{"name":"other","response":{},"parts"`) {
		t.Fatalf("renderer must not rebuild functionResponse wrapper: %s", out)
	}
	_, contents := decodeRendered(t, out)
	// Consecutive tool calls group calls into one model content and defer all
	// responses into the following user content.
	if len(contents) != 2 {
		t.Fatalf("contents = %d, want 2: %s", len(contents), out)
	}
	if !strings.Contains(string(contents[0]), `"role":"model"`) || !strings.Contains(string(contents[0]), `"functionCall"`) {
		t.Fatalf("first content should be model call: %s", contents[0])
	}
	if !strings.Contains(string(contents[0]), `"name":"bash"`) || !strings.Contains(string(contents[0]), `"name":"other"`) {
		t.Fatalf("both calls should group into first content: %s", contents[0])
	}
	if !strings.Contains(string(contents[1]), `"role":"user"`) || !strings.Contains(string(contents[1]), `"functionResponse"`) {
		t.Fatalf("second content should be user response: %s", contents[1])
	}
	if !strings.Contains(string(contents[1]), `"id":"call_9"`) || !strings.Contains(string(contents[1]), `"name":"other"`) {
		t.Fatalf("both responses should group into second content: %s", contents[1])
	}

	out, err = req.Render([]protocol.RenderMessage{{Type: pipeline.MessageTypeToolCall, ToolCall: &pipeline.ToolCall{Raw: []byte(`"nope":1`)}}}, nil, "")
	if err != nil {
		t.Fatalf("renderer must not inspect tool_call field names: %v", err)
	}
	if !strings.Contains(string(out), `{"nope":1}`) {
		t.Fatalf("opaque tool_call field fragment missing: %s", out)
	}
	if _, err := req.Render([]protocol.RenderMessage{{Type: pipeline.MessageTypeToolCall}}, nil, ""); err == nil {
		t.Fatal("expected render error for tool call without tool_call")
	}
	badImg := []protocol.RenderMessage{{Type: pipeline.MessageTypeToolCall, ToolCall: &pipeline.ToolCall{Raw: []byte(callRaw), Kind: "functionCall", ID: "call_9", Name: "bash"}, Parts: []protocol.RenderPart{
		{Raw: []byte(resultRaw), Kind: pipeline.ContentKindObject},
		{Raw: []byte(`"inlineData":{"data":"%%%"}`), Kind: pipeline.ContentKindField},
	}}}
	out, err = req.Render(badImg, nil, "")
	if err != nil {
		t.Fatalf("render must not validate raw media: %v", err)
	}
	if !strings.Contains(string(out), `{"inlineData":{"data":"%%%"}}`) {
		t.Fatalf("opaque media raw was rewritten: %s", out)
	}
	if !jsonkit.Valid(out) {
		t.Fatalf("invalid json: %s", out)
	}
}

func TestRenderHoistedSystemParts(t *testing.T) {
	body := `{"contents":[{"role":"system","parts":[{"text":"sys content"},{"text":"second rule"}]},{"role":"user","parts":[{"text":"hi"}]}]}`
	req := mustParse(t, body)
	if len(req.SystemParts()) != 2 {
		t.Fatalf("system parts = %d", len(req.SystemParts()))
	}
	out, err := req.Render(nil, nil, "static")
	if err != nil {
		t.Fatal(err)
	}
	sys := fieldRaw(t, out, "systemInstruction")
	if !strings.Contains(string(sys), `{"text":"static"}`) {
		t.Fatalf("static systemText missing: %s", sys)
	}
	if strings.Contains(string(sys), "sys content") || strings.Contains(string(sys), "second rule") {
		t.Fatalf("hoisted system must not merge with systemInstruction: %s", sys)
	}
	_, contents := decodeRendered(t, out)
	if len(contents) != 1 {
		t.Fatalf("hoisted system contents = %d, want 1: %s", len(contents), out)
	}
	if !strings.Contains(string(contents[0]), `"role":"system"`) ||
		!strings.Contains(string(contents[0]), `{"text":"sys content"}`) ||
		!strings.Contains(string(contents[0]), `{"text":"second rule"}`) {
		t.Fatalf("hoisted system content wrong: %s", contents[0])
	}
}

func TestRenderTagWithoutTextPartAndReasoningText(t *testing.T) {
	req := mustParse(t, `{"contents":[]}`)
	messages := []protocol.RenderMessage{
		{
			Role:  "user",
			Type:  pipeline.MessageTypeMessage,
			Parts: []protocol.RenderPart{{Raw: []byte(`"inlineData":{"data":"aGVsbG8="}`), Kind: pipeline.ContentKindField}},
			Tag:   "TAG\n",
		},
		{
			Role:  "model",
			Type:  pipeline.MessageTypeReasoning,
			Parts: []protocol.RenderPart{{Text: "reason"}},
		},
	}
	out, err := req.Render(messages, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(out), `{"text":"TAG\n"}`) {
		t.Fatalf("tag part missing: %s", out)
	}
	if !strings.Contains(string(out), `{"text":"reason","thought":true}`) {
		t.Fatalf("synthetic reasoning shape wrong: %s", out)
	}
	if !strings.Contains(string(out), `{"inlineData":{"data":"aGVsbG8="}}`) {
		t.Fatalf("field fragment raw missing: %s", out)
	}
}

func TestParseRejectsMalformedShapes(t *testing.T) {
	for _, bad := range []string{
		``,
		`[]`,
		`"x"`,
		`{"contents":{}}`,
		`{"contents":[1]}`,
		`{"contents":[{"role":"user","parts":{}}]}`,
		`{"contents":[{"role":"user","parts":[1]}]}`,
		`{"contents":[{"role":"user","parts":[{"unknown":1}]}]}`,
	} {
		if _, err := Parse([]byte(bad)); err == nil {
			t.Fatalf("expected error for %q", bad)
		}
	}
	// null request is tolerated as an empty request, matching the old decoder.
	if _, err := Parse([]byte("null")); err != nil {
		t.Fatalf("null body: %v", err)
	}
}

func TestFunctionResponsePartsAndStrictErrors(t *testing.T) {
	body := `{"contents":[
		{"role":"model","parts":[{"functionCall":{"name":"f","args":{},"id":"c1"}}]},
		{"role":"user","parts":[{"functionResponse":{"name":"f","id":"c1","response":{"ok":true},"parts":[
			{"inlineData":{"mimeType":"image/png","data":"aGVsbG8="}},
			{"fileData":{"mimeType":"image/png","fileUri":"https://example.com/a.png"}},
			{"text":"note"}
		]}}]}
	]}`
	req := mustParse(t, body)
	units := req.Hunits()
	if len(units) != 1 || units[0].Unit.Body.Type != pipeline.MessageTypeToolCall {
		t.Fatalf("units = %#v", units)
	}
	parts := units[0].Unit.Body.Parts
	if len(parts) != 1 {
		t.Fatalf("parts = %d, want 1 (complete functionResponse object)", len(parts))
	}
	if parts[0].Kind != pipeline.ContentKindObject || !strings.HasPrefix(string(parts[0].Raw), `{"functionResponse":`) ||
		!strings.Contains(string(parts[0].Raw), `"inlineData"`) || !strings.Contains(string(parts[0].Raw), `"fileData"`) ||
		!strings.Contains(string(parts[0].Raw), `"note"`) {
		t.Fatalf("functionResponse raw = %q kind=%q", parts[0].Raw, parts[0].Kind)
	}
	if !inBody(req.body, parts[0].Raw) {
		t.Fatalf("functionResponse raw does not alias body: %q", parts[0].Raw)
	}
	h0, _ := identity.ToolArgsHash([]byte(`{"ok":true}`))
	h1, _ := identity.Base64ImageHash("aGVsbG8=")
	h2, _ := identity.ImageURLHash("https://example.com/a.png")
	h3, err := identity.ExactTextHash([]byte(`"note"`))
	if err != nil {
		t.Fatal(err)
	}
	tc := identity.ToolCallHash("f", func() [32]byte { h, _ := identity.ToolArgsHash([]byte("{}")); return h }())
	if want := identity.UnitHash(pipeline.MessageTypeToolCall, "model", &tc, [][32]byte{h0, h1, h2, h3}); units[0].Hash != want {
		t.Fatalf("hash = %x, want %x", units[0].Hash, want)
	}
	for name, bad := range map[string]string{
		"missing parts":                     `{"contents":[{"role":"user"}]}`,
		"parts null":                        `{"contents":[{"role":"user","parts":null}]}`,
		"role null":                         `{"contents":[{"role":null,"parts":[{"text":"x"}]}]}`,
		"text null":                         `{"contents":[{"role":"user","parts":[{"text":null}]}]}`,
		"functionCall missing args":         `{"contents":[{"role":"model","parts":[{"functionCall":{"name":"f"}}]}]}`,
		"functionCall args null":            `{"contents":[{"role":"model","parts":[{"functionCall":{"name":"f","args":null}}]}]}`,
		"functionResponse missing response": `{"contents":[{"role":"user","parts":[{"functionResponse":{"name":"f"}}]}]}`,
		"functionResponse response null":    `{"contents":[{"role":"user","parts":[{"functionResponse":{"name":"f","response":null}}]}]}`,
		"inlineData missing data":           `{"contents":[{"role":"user","parts":[{"inlineData":{"mimeType":"image/png"}}]}]}`,
		"inlineData data null":              `{"contents":[{"role":"user","parts":[{"inlineData":{"mimeType":"image/png","data":null}}]}]}`,
		"fileData missing uri":              `{"contents":[{"role":"user","parts":[{"fileData":{"mimeType":"image/png"}}]}]}`,
		"fileData uri null":                 `{"contents":[{"role":"user","parts":[{"fileData":{"mimeType":"image/png","fileUri":null}}]}]}`,
		"response parts not array":          `{"contents":[{"role":"user","parts":[{"functionResponse":{"name":"f","response":{},"parts":{}}}]}]}`,
		"response media text null":          `{"contents":[{"role":"user","parts":[{"functionResponse":{"name":"f","response":{},"parts":[{"text":null}]}}]}]}`,
		"response media mixed":              `{"contents":[{"role":"user","parts":[{"functionResponse":{"name":"f","response":{},"parts":[{"text":"x","inlineData":{"data":"aGVsbG8="}}]}}]}]}`,
		"response media duplicate":          `{"contents":[{"role":"user","parts":[{"functionResponse":{"name":"f","response":{},"parts":[{"inlineData":{"data":"aGVsbG8="},"fileData":{"fileUri":"https://e/x"}}]}}]}]}`,
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := Parse([]byte(bad)); err == nil {
				t.Fatalf("Parse accepted %s", bad)
			}
		})
	}
}

func TestRenderFunctionResponseWithMediaLikeResponseKey(t *testing.T) {
	body := `{"contents":[{"role":"model","parts":[{"functionCall":{"name":"f","args":{},"id":"c1"}}]},{"role":"user","parts":[{"functionResponse":{"name":"f","id":"c1","response":{"ok":true}}}]}]}`
	req := mustParse(t, body)
	responseRaw := `{"functionResponse":{"name":"f","id":"c1","response":{"inlineData":"opaque","fileData":{"k":1}},"extra":{"keep":true}}}`
	messages := []protocol.RenderMessage{{
		Role:     "model",
		Type:     pipeline.MessageTypeToolCall,
		ToolCall: &pipeline.ToolCall{Raw: []byte(`"functionCall":{"name":"f","args":{},"id":"c1"}`), Kind: "functionCall", ID: "c1", Name: "f"},
		Parts: []protocol.RenderPart{
			{Raw: []byte(responseRaw), Kind: pipeline.ContentKindObject},
			{Raw: []byte(`"text":"extra"`), Kind: pipeline.ContentKindField},
		},
		Tag: "[T] ",
	}}
	out, err := req.Render(messages, nil, "")
	if err != nil {
		t.Fatalf("Render: %v", err)
	}
	if !jsonkit.Valid(out) {
		t.Fatalf("invalid json: %s", out)
	}
	if !strings.Contains(string(out), responseRaw) {
		t.Fatalf("response object was not preserved: %s", out)
	}
	if !strings.Contains(string(out), `{"text":"extra"}`) {
		t.Fatalf("raw parts entry was rewritten: %s", out)
	}
	if !strings.Contains(string(out), `{"text":"[T] "}`) {
		t.Fatalf("synthetic tag part missing: %s", out)
	}
	if strings.Contains(string(out), `"[T] extra"`) {
		t.Fatalf("tag was spliced into raw text: %s", out)
	}
}

func TestSystemHoistNonMessageGuard(t *testing.T) {
	for _, role := range []string{"system", "developer"} {
		t.Run(role, func(t *testing.T) {
			body := `{"contents":[{"role":"` + role + `","parts":[{"functionCall":{"name":"f","args":{},"id":"c1"}}]},{"role":"user","parts":[{"functionResponse":{"name":"f","id":"c1","response":{"ok":true}}}]}]}`
			req := mustParse(t, body)
			if req.SystemRole() != "" || len(req.SystemParts()) != 0 {
				t.Fatalf("role=%s functionCall unit must not hoist: role=%q parts=%d", role, req.SystemRole(), len(req.SystemParts()))
			}
			units := req.Hunits()
			if len(units) != 1 || units[0].Unit.Body.Role != role || units[0].Unit.Body.Type != pipeline.MessageTypeToolCall {
				t.Fatalf("units = %#v", units)
			}
		})
	}
}

func TestFunctionResponseHashPreservesLFCRAndTabs(t *testing.T) {
	const response = `{"result":{"output":"line1\n\tline2\r\n"}}`
	const body = `{"contents":[` +
		`{"role":"model","parts":[{"functionCall":{"name":"f","args":{},"id":"c1"}}]},` +
		`{"role":"user","parts":[{"functionResponse":{"name":"f","id":"c1","response":` + response + `}}]}]}`
	bodyBytes := []byte(body)
	req, err := Parse(bodyBytes)
	if err != nil {
		t.Fatalf("Parse failed: %v", err)
	}
	units := req.Hunits()
	if len(units) != 1 || len(units[0].Unit.Body.Parts) != 1 {
		t.Fatalf("units = %#v", units)
	}
	part := units[0].Unit.Body.Parts[0]
	wantRaw := `{"functionResponse":{"name":"f","id":"c1","response":` + response + `}}`
	if string(part.Raw) != wantRaw {
		t.Fatalf("functionResponse raw = %q, want %q", part.Raw, wantRaw)
	}
	if part.Kind != pipeline.ContentKindObject {
		t.Fatalf("functionResponse kind = %q", part.Kind)
	}
	if !inBody(bodyBytes, part.Raw) {
		t.Fatalf("functionResponse raw does not alias body: %q", part.Raw)
	}
	// Exact recursive value hash: hash the decoded string bytes (LF, CR, tab)
	// through the nested object/entries without any LF/CR stripping.
	exactString := "line1\n\tline2\r\n"
	sha256Concat := func(parts ...[]byte) [32]byte {
		h := sha256.New()
		for _, p := range parts {
			_, _ = h.Write(p)
		}
		var out [32]byte
		copy(out[:], h.Sum(nil))
		return out
	}
	stringHash := identity.StringValueHash(exactString)
	outputEntry := sha256Concat([]byte("output"), stringHash[:])
	resultObject := sha256Concat(outputEntry[:])
	resultEntry := sha256Concat([]byte("result"), resultObject[:])
	want := sha256Concat(resultEntry[:])
	if got, err := identity.ToolArgsHash([]byte(response)); err != nil || got != want {
		t.Fatalf("ToolArgsHash(response) = %x err=%v, want %x", got, err, want)
	}
	stripped, err := identity.ToolArgsHash([]byte(`{"result":{"output":"line1\tline2"}}`))
	if err != nil {
		t.Fatal(err)
	}
	if stripped == want {
		t.Fatal("stripped response hash unexpectedly equals exact hash")
	}
	argsHash, err := identity.ToolArgsHash([]byte(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	toolHash := identity.ToolCallHash("f", argsHash)
	wantUnit := identity.UnitHash(pipeline.MessageTypeToolCall, "model", &toolHash, [][32]byte{want})
	if units[0].Hash != wantUnit {
		t.Fatalf("unit hash = %x, want exact response value hash, unit %x", units[0].Hash, wantUnit)
	}
	strippedUnit := identity.UnitHash(pipeline.MessageTypeToolCall, "model", &toolHash, [][32]byte{stripped})
	if units[0].Hash == strippedUnit {
		t.Fatal("unit hash used LF/CR-stripped functionResponse response")
	}
}

func viewRenderMessages(t *testing.T, req *Request) []protocol.RenderMessage {
	t.Helper()
	led, err := ledger.New(nil)
	if err != nil {
		t.Fatalf("ledger.New: %v", err)
	}
	v, err := view.Build(req.Hunits(), req.Tail(), led, nil)
	if err != nil {
		t.Fatalf("view.Build: %v", err)
	}
	return v.RenderMessages()
}

func TestRenderFunctionResponseRawSlotsPreserved(t *testing.T) {
	const response = `{"ok":true,"nested":{"inlineData":"opaque"}}`
	const textPart = `{"text":"note"}`
	const inlinePart = `{"inlineData":{"mimeType":"image/png","data":"aGVsbG8="}}`
	const filePart = `{"fileData":{"mimeType":"image/png","fileUri":"https://e/x.png"}}`
	body := `{"contents":[` +
		`{"role":"model","parts":[{"functionCall":{"name":"f","args":{},"id":"c1"}}]},` +
		`{"role":"user","parts":[{"functionResponse":{"name":"f","id":"c1","response":` + response + `,"parts":[` +
		textPart + `,` + inlinePart + `,` + filePart + `]}}]}]}`
	req := mustParse(t, body)
	messages := viewRenderMessages(t, req)
	out, err := req.Render(messages, nil, "")
	if err != nil {
		t.Fatalf("Render: %v", err)
	}
	if !jsonkit.Valid(out) {
		t.Fatalf("rendered JSON invalid: %s", out)
	}
	s := string(out)
	for _, fragment := range []string{response, textPart, inlinePart, filePart} {
		if !strings.Contains(s, fragment) {
			t.Fatalf("raw fragment missing or rewritten: want %s in %s", fragment, out)
		}
	}
	order := []string{textPart, inlinePart, filePart}
	prev := strings.Index(s, response)
	if prev < 0 {
		t.Fatalf("response raw missing: %s", out)
	}
	for _, fragment := range order {
		at := strings.Index(s, fragment)
		if at <= prev {
			t.Fatalf("raw slot order changed (%s): %s", fragment, out)
		}
		prev = at
	}
	if strings.Contains(s, `"output":`) {
		t.Fatalf("render derived projected text from response: %s", out)
	}
}

func TestRenderRawFragmentsStayOpaque(t *testing.T) {
	req := mustParse(t, `{"contents":[]}`)
	messages := []protocol.RenderMessage{
		{
			Role:  "user",
			Type:  pipeline.MessageTypeMessage,
			Parts: []protocol.RenderPart{{Raw: []byte(`"line\nnext"`), Kind: pipeline.ContentKindString}, {Text: "synth"}},
			Tag:   "TAG\n",
		},
		{
			Role:  "model",
			Type:  pipeline.MessageTypeReasoning,
			Parts: []protocol.RenderPart{{Raw: []byte(`"text":"raw-think"`), Kind: pipeline.ContentKindField}},
		},
		{
			Role:  "model",
			Type:  pipeline.MessageTypeReasoning,
			Parts: []protocol.RenderPart{{Raw: []byte(`"bare-think"`), Kind: pipeline.ContentKindString}},
		},
	}
	out, err := req.Render(messages, nil, "")
	if err != nil {
		t.Fatalf("Render: %v", err)
	}
	if !jsonkit.Valid(out) {
		t.Fatalf("rendered JSON invalid: %s", out)
	}
	s := string(out)
	for _, want := range []string{
		`{"text":"TAG\n"}`,
		`{"text":"line\nnext"}`,
		`{"text":"raw-think","thought":true}`,
		`{"text":"bare-think","thought":true}`,
		`{"text":"synth"}`,
	} {
		if !strings.Contains(s, want) {
			t.Fatalf("missing %s in %s", want, out)
		}
	}
	if strings.Contains(s, `{{`) {
		t.Fatalf("render double-wrapped a raw field fragment: %s", out)
	}
}

func TestRenderSystemInstructionMergeKeepsRawFragments(t *testing.T) {
	body := `{"systemInstruction":{"role":"system","parts":[{"text":"client sys","extra":{"raw":1}},"bare\n"],"custom":{"k":1}},"contents":[]}`
	req := mustParse(t, body)
	out, err := req.Render(nil, nil, "static")
	if err != nil {
		t.Fatalf("Render: %v", err)
	}
	if !jsonkit.Valid(out) {
		t.Fatalf("rendered JSON invalid: %s", out)
	}
	s := string(out)
	for _, want := range []string{
		`{"text":"static"}`,
		`{"text":"client sys","extra":{"raw":1}}`,
		`{"text":"client sys","extra":{"raw":1}},"bare\n"]`,
		`"custom":{"k":1}`,
	} {
		if !strings.Contains(s, want) {
			t.Fatalf("missing %s in %s", want, out)
		}
	}
	if strings.Contains(s, `{"text":"bare\n"}`) {
		t.Fatalf("bare string system part was wrapped instead of kept raw: %s", out)
	}
	if strings.Index(s, "static") > strings.Index(s, "client sys") {
		t.Fatalf("systemText should precede original system parts: %s", out)
	}
}

func TestRenderStopsAtMaxRenderBytes(t *testing.T) {
	req := mustParse(t, `{"contents":[]}`)
	raw := []byte(`"text":"` + strings.Repeat("a", protocol.MaxRenderBytes) + `"`)
	out, err := req.Render([]protocol.RenderMessage{{
		Role:  "user",
		Type:  pipeline.MessageTypeMessage,
		Parts: []protocol.RenderPart{{Raw: raw, Kind: pipeline.ContentKindField}},
	}}, nil, "")
	if !errors.Is(err, protocol.ErrOutboundTooLarge) {
		t.Fatalf("Render error = %v, want ErrOutboundTooLarge", err)
	}
	if out != nil {
		t.Fatalf("Render returned %d bytes on over-limit error", len(out))
	}
}

func TestRenderWriterCapsBackingBuffer(t *testing.T) {
	w := newRenderWriter(128)
	w.raw(make([]byte, protocol.MaxRenderBytes))
	if w.err != nil {
		t.Fatalf("exactly cap-sized write failed: %v", w.err)
	}
	if cap(w.buf) > protocol.MaxRenderBytes {
		t.Fatalf("writer buffer cap = %d, want <= %d", cap(w.buf), protocol.MaxRenderBytes)
	}
	w.raw([]byte("x"))
	if !errors.Is(w.err, protocol.ErrOutboundTooLarge) {
		t.Fatalf("over-limit write error = %v, want ErrOutboundTooLarge", w.err)
	}
}

func TestRenderBenchBodyRoundTripsThroughView(t *testing.T) {
	body := benchGoogleBody()
	req, err := Parse(body)
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	out, err := req.Render(viewRenderMessages(t, req), nil, "")
	if err != nil {
		t.Fatalf("Render: %v", err)
	}
	if !jsonkit.Valid(out) {
		t.Fatal("rendered JSON is invalid")
	}
	if _, err := Parse(out); err != nil {
		t.Fatalf("rendered body does not parse again: %v", err)
	}
}

func TestRenderRawIsOpaqueAndNotTrimmed(t *testing.T) {
	req := mustParse(t, `{"contents":[]}`)
	for _, raw := range [][]byte{[]byte("  "), []byte(`"text":not-json`)} {
		out, err := req.Render([]protocol.RenderMessage{{
			Role: "user", Type: pipeline.MessageTypeMessage,
			Parts: []protocol.RenderPart{{Raw: raw, Kind: pipeline.ContentKindField}},
		}}, nil, "")
		if err != nil {
			t.Fatalf("Render raw %q: %v", raw, err)
		}
		if !strings.Contains(string(out), "{"+string(raw)+"}") {
			t.Fatalf("raw %q was not emitted verbatim: %s", raw, out)
		}
	}
}
