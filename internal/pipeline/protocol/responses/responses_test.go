package responses

import (
	"bytes"
	"encoding/base64"
	"fmt"
	"log"
	"strings"
	"testing"

	"billioncontext/internal/identity"
	"billioncontext/internal/pipeline"
	"billioncontext/internal/pipeline/protocol"
	"billioncontext/internal/pipeline/rawjson"
)

func mustAlias(t *testing.T, body, raw []byte) {
	t.Helper()
	if len(raw) == 0 {
		t.Fatal("raw part is empty")
	}
	idx := bytes.Index(body, raw)
	if idx < 0 {
		t.Fatalf("part raw not found in body: %s", raw)
	}
	if &raw[0] != &body[idx] {
		t.Fatalf("part raw is a copy, not a subslice of body: %s", raw)
	}
}

func inputItemsOf(t *testing.T, out []byte) [][]byte {
	t.Helper()
	input, ok := rawjson.FieldValue(out, "input")
	if !ok {
		t.Fatal("rendered body missing input")
	}
	if firstByte(input) != '[' {
		t.Fatalf("input is not an array: %s", input)
	}
	items, err := rawjson.ArrayItems(input)
	if err != nil {
		t.Fatal(err)
	}
	return items
}

func fieldString(t *testing.T, raw []byte, key string) (string, bool) {
	t.Helper()
	v, ok := rawjson.FieldValue(raw, key)
	if !ok {
		return "", false
	}
	s, err := identity.DecodeStringToken(v)
	if err != nil {
		t.Fatal(err)
	}
	return s, true
}

func fieldIs(t *testing.T, raw []byte, key, want string) {
	t.Helper()
	v, ok := rawjson.FieldValue(raw, key)
	if !ok {
		t.Fatalf("missing field %q in %s", key, raw)
	}
	if string(v) != want {
		t.Fatalf("field %q = %s, want %s", key, v, want)
	}
}

func TestParseStringInputRawAliasAndHash(t *testing.T) {
	body := []byte("{\"model\":\"gpt-4o\",\"instructions\":\"be nice\",\"tools\":[{\"type\":\"function\",\"name\":\"f\"}],\"temperature\":0.5,\"input\":\"  hi\\n\"}")
	req, err := Parse(body)
	if err != nil {
		t.Fatal(err)
	}
	if !req.inputWasString {
		t.Fatal("input should be marked as string")
	}
	if len(req.Hunits()) != 1 {
		t.Fatalf("hunits = %d", len(req.Hunits()))
	}
	unit := req.Hunits()[0]
	if unit.Unit.Body.Role != "user" || unit.Unit.Body.Type != pipeline.MessageTypeMessage {
		t.Fatalf("body = %#v", unit.Unit.Body)
	}
	if len(unit.Unit.Body.Parts) != 1 {
		t.Fatalf("parts = %#v", unit.Unit.Body.Parts)
	}
	raw := unit.Unit.Body.Parts[0].Raw
	if string(raw) != "\"  hi\\n\"" {
		t.Fatalf("raw = %q", raw)
	}
	if unit.Unit.Body.Parts[0].Kind != pipeline.ContentKindString {
		t.Fatalf("kind = %q, want string", unit.Unit.Body.Parts[0].Kind)
	}
	mustAlias(t, body, raw)
	partHash, err := identity.TextHash(raw)
	if err != nil {
		t.Fatal(err)
	}
	want := identity.UnitHash(pipeline.MessageTypeMessage, "user", nil, [][32]byte{partHash})
	if unit.Hash != want {
		t.Fatalf("hash = %x, want %x", unit.Hash, want)
	}
	if len(req.SystemParts()) != 0 || req.SystemRole() != "" {
		t.Fatalf("unexpected system: parts=%v role=%q", req.SystemParts(), req.SystemRole())
	}
	if len(req.Tail()) != 0 {
		t.Fatalf("tail = %#v", req.Tail())
	}
}

func TestParseMessageContentStringAndArray(t *testing.T) {
	imgB64 := base64.StdEncoding.EncodeToString([]byte("image-bytes"))
	dataURL := "data:image/png;base64," + imgB64
	body := []byte(fmt.Sprintf("{\"model\":\"gpt\",\"input\":["+
		"{\"type\":\"message\",\"role\":\"user\",\"content\":\"hello\"},"+
		"{\"type\":\"message\",\"role\":\"assistant\",\"content\":["+
		"{\"type\":\"input_text\",\"text\":\"a\"},"+
		"{\"type\":\"input_text\",\"text\":\"\\n\"},"+
		"{\"type\":\"input_image\",\"image_url\":%q,\"detail\":\"high\"}]},"+
		"{\"type\":\"message\",\"role\":\"user\",\"content\":[{\"type\":\"input_text\",\"text\":\" \\t\"}]}"+
		"]}", dataURL))
	req, err := Parse(body)
	if err != nil {
		t.Fatal(err)
	}
	if len(req.Hunits()) != 3 {
		t.Fatalf("hunits = %d", len(req.Hunits()))
	}
	u0 := req.Hunits()[0]
	if len(u0.Unit.Body.Parts) != 1 || string(u0.Unit.Body.Parts[0].Raw) != "\"content\":\"hello\"" {
		t.Fatalf("user parts = %#v", u0.Unit.Body.Parts)
	}
	if u0.Unit.Body.Parts[0].Kind != pipeline.ContentKindField {
		t.Fatalf("user part kind = %q, want field", u0.Unit.Body.Parts[0].Kind)
	}
	mustAlias(t, body, u0.Unit.Body.Parts[0].Raw)
	hHello, _ := identity.TextHash([]byte("\"hello\""))
	if want := identity.UnitHash(pipeline.MessageTypeMessage, "user", nil, [][32]byte{hHello}); u0.Hash != want {
		t.Fatalf("user hash = %x, want %x", u0.Hash, want)
	}
	u1 := req.Hunits()[1]
	if u1.Unit.Body.Role != "assistant" || len(u1.Unit.Body.Parts) != 1 {
		t.Fatalf("assistant body = %#v", u1.Unit.Body)
	}
	assistantField := []byte("\"content\":[{\"type\":\"input_text\",\"text\":\"a\"},{\"type\":\"input_text\",\"text\":\"\\n\"},{\"type\":\"input_image\",\"image_url\":" + fmt.Sprintf("%q", dataURL) + ",\"detail\":\"high\"}]")
	if string(u1.Unit.Body.Parts[0].Raw) != string(assistantField) {
		t.Fatalf("assistant content field = %s", u1.Unit.Body.Parts[0].Raw)
	}
	mustAlias(t, body, u1.Unit.Body.Parts[0].Raw)
	hText, _ := identity.TextHash([]byte("\"a\""))
	hImg, err := identity.DataURLImageHash(dataURL)
	if err != nil {
		t.Fatal(err)
	}
	if want := identity.UnitHash(pipeline.MessageTypeMessage, "assistant", nil, [][32]byte{hText, hImg}); u1.Hash != want {
		t.Fatalf("assistant hash = %x, want %x", u1.Hash, want)
	}
	u2 := req.Hunits()[2]
	if len(u2.Unit.Body.Parts) != 1 || string(u2.Unit.Body.Parts[0].Raw) != "\"content\":[{\"type\":\"input_text\",\"text\":\" \\t\"}]" {
		t.Fatalf("tab part was dropped: %#v", u2.Unit.Body.Parts)
	}
	hTab, _ := identity.TextHash([]byte("\" \\t\""))
	if want := identity.UnitHash(pipeline.MessageTypeMessage, "user", nil, [][32]byte{hTab}); u2.Hash != want {
		t.Fatalf("tab hash = %x, want %x", u2.Hash, want)
	}
}

func TestParseTextOnlyWhitespaceRawRetainedAndHashIgnored(t *testing.T) {
	body := []byte("{\"input\":[{\"type\":\"message\",\"role\":\"user\",\"content\":\"\\r\\n\"}]}")
	req, err := Parse(body)
	if err != nil {
		t.Fatal(err)
	}
	if len(req.Hunits()) != 1 {
		t.Fatalf("hunits = %d", len(req.Hunits()))
	}
	unit := req.Hunits()[0]
	if len(unit.Unit.Body.Parts) != 1 || string(unit.Unit.Body.Parts[0].Raw) != "\"content\":\"\\r\\n\"" {
		t.Fatalf("parts = %#v", unit.Unit.Body.Parts)
	}
	if unit.Unit.Body.Parts[0].Kind != pipeline.ContentKindField {
		t.Fatalf("kind = %q, want field", unit.Unit.Body.Parts[0].Kind)
	}
	if want := identity.UnitHash(pipeline.MessageTypeMessage, "user", nil, nil); unit.Hash != want {
		t.Fatalf("hash = %x, want %x", unit.Hash, want)
	}
}

func TestParseAdjacentMessagesMerge(t *testing.T) {
	body := []byte("{\"input\":[{\"type\":\"message\",\"role\":\"user\",\"content\":\"a\"},{\"type\":\"message\",\"role\":\"user\",\"content\":\"b\"}]}")
	req, err := Parse(body)
	if err != nil {
		t.Fatal(err)
	}
	if len(req.Hunits()) != 1 {
		t.Fatalf("hunits = %d", len(req.Hunits()))
	}
	unit := req.Hunits()[0]
	if len(unit.Unit.Body.Parts) != 2 {
		t.Fatalf("merged parts = %#v", unit.Unit.Body.Parts)
	}
	if string(unit.Unit.Body.Parts[0].Raw) != "\"content\":\"a\"" || string(unit.Unit.Body.Parts[1].Raw) != "\"content\":\"b\"" {
		t.Fatalf("merged raw = %s / %s", unit.Unit.Body.Parts[0].Raw, unit.Unit.Body.Parts[1].Raw)
	}
	if unit.Unit.Body.Parts[0].Kind != pipeline.ContentKindField || unit.Unit.Body.Parts[1].Kind != pipeline.ContentKindField {
		t.Fatalf("merged kinds = %q / %q", unit.Unit.Body.Parts[0].Kind, unit.Unit.Body.Parts[1].Kind)
	}
	merged, _ := identity.TextHash([]byte("\"ab\""))
	if want := identity.UnitHash(pipeline.MessageTypeMessage, "user", nil, [][32]byte{merged}); unit.Hash != want {
		t.Fatalf("hash = %x, want %x", unit.Hash, want)
	}
}

func TestParseEasyInputItemWithoutType(t *testing.T) {
	body := []byte("{\"input\":[{\"role\":\"user\",\"content\":\"hi\"}]}")
	req, err := Parse(body)
	if err != nil {
		t.Fatal(err)
	}
	if len(req.Hunits()) != 1 || req.Hunits()[0].Unit.Body.Role != "user" {
		t.Fatalf("hunits = %#v", req.Hunits())
	}
}

func TestParseReasoningAttachAndTail(t *testing.T) {
	body := []byte("{\"input\":[" +
		"{\"type\":\"reasoning\",\"summary\":[{\"type\":\"summary_text\",\"text\":\"r1\"}],\"id\":\"rs_1\"}," +
		"{\"type\":\"message\",\"role\":\"user\",\"content\":\"hi\"}," +
		"{\"type\":\"reasoning\",\"id\":\"rs_2\"}," +
		"{\"type\":\"reasoning\",\"id\":\"rs_3\"}" +
		"]}")
	req, err := Parse(body)
	if err != nil {
		t.Fatal(err)
	}
	if len(req.Hunits()) != 1 {
		t.Fatalf("hunits = %d", len(req.Hunits()))
	}
	unit := req.Hunits()[0]
	if len(unit.Unit.Reasonings) != 1 || len(unit.Unit.Reasonings[0].Parts) != 1 {
		t.Fatalf("reasonings = %#v", unit.Unit.Reasonings)
	}
	reasonRaw := unit.Unit.Reasonings[0].Parts[0].Raw
	if !strings.HasPrefix(string(reasonRaw), "{\"type\":\"reasoning\",\"summary\"") || !strings.HasSuffix(string(reasonRaw), "\"id\":\"rs_1\"}") {
		t.Fatalf("reason raw = %s", reasonRaw)
	}
	if unit.Unit.Reasonings[0].Role != "" {
		t.Fatalf("reasoning role = %q, want empty", unit.Unit.Reasonings[0].Role)
	}
	if unit.Unit.Reasonings[0].Parts[0].Kind != pipeline.ContentKindObject {
		t.Fatalf("reasoning kind = %q, want object", unit.Unit.Reasonings[0].Parts[0].Kind)
	}
	mustAlias(t, body, reasonRaw)
	if len(req.Tail()) != 1 || len(req.Tail()[0].Parts) != 2 {
		t.Fatalf("tail = %#v", req.Tail())
	}
	if req.Tail()[0].Role != "" || req.Tail()[0].Type != pipeline.MessageTypeReasoning {
		t.Fatalf("tail message = %#v", req.Tail()[0])
	}
	hHi, _ := identity.TextHash([]byte("\"hi\""))
	if want := identity.UnitHash(pipeline.MessageTypeMessage, "user", nil, [][32]byte{hHi}); unit.Hash != want {
		t.Fatalf("hash = %x, want %x", unit.Hash, want)
	}
}

func TestParseToolPairingAndHashes(t *testing.T) {
	body := []byte("{\"model\":\"gpt\",\"input\":[" +
		"{\"type\":\"function_call\",\"id\":\"fc_1\",\"status\":\"completed\",\"call_id\":\"c1\",\"name\":\"bash\",\"arguments\":{\"cmd\":\"echo\"}}," +
		"{\"type\":\"function_call_output\",\"id\":\"fco_1\",\"status\":\"completed\",\"call_id\":\"c1\",\"output\":\"ok\"}," +
		"{\"type\":\"custom_tool_call\",\"call_id\":\"c2\",\"name\":\"custom\",\"input\":\"print(1)\"}," +
		"{\"type\":\"custom_tool_call_output\",\"call_id\":\"c2\",\"output\":[{\"type\":\"input_text\",\"text\":\"line\"},{\"type\":\"input_image\",\"image_url\":\"https://example.test/a.png\"}]}" +
		"]}")
	req, err := Parse(body)
	if err != nil {
		t.Fatal(err)
	}
	if len(req.Hunits()) != 2 {
		t.Fatalf("hunits = %d", len(req.Hunits()))
	}
	u0 := req.Hunits()[0]
	if u0.Unit.Body.Role != "" || u0.Unit.Body.Type != pipeline.MessageTypeToolCall {
		t.Fatalf("toolcall body = %#v", u0.Unit.Body)
	}
	if len(u0.Unit.Body.Parts) != 1 || string(u0.Unit.Body.Parts[0].Raw) != "{\"type\":\"function_call_output\",\"id\":\"fco_1\",\"status\":\"completed\",\"call_id\":\"c1\",\"output\":\"ok\"}" {
		t.Fatalf("result parts = %#v", u0.Unit.Body.Parts)
	}
	callRaw0 := u0.Unit.Body.ToolCall.Raw
	if !strings.Contains(string(callRaw0), "\"id\":\"fc_1\"") || !strings.Contains(string(callRaw0), "\"arguments\"") {
		t.Fatalf("call raw is not the full item: %s", callRaw0)
	}
	mustAlias(t, body, callRaw0)
	mustAlias(t, body, u0.Unit.Body.Parts[0].Raw)
	args0, err := identity.ToolArgsHash([]byte("{\"cmd\":\"echo\"}"))
	if err != nil {
		t.Fatal(err)
	}
	tc0 := identity.ToolCallHash("bash", args0)
	res0, _ := identity.TextHash([]byte("\"ok\""))
	if want := identity.UnitHash(pipeline.MessageTypeToolCall, "", &tc0, [][32]byte{res0}); u0.Hash != want {
		t.Fatalf("call0 hash = %x, want %x", u0.Hash, want)
	}
	u1 := req.Hunits()[1]
	if len(u1.Unit.Body.Parts) != 1 {
		t.Fatalf("custom result parts = %#v", u1.Unit.Body.Parts)
	}
	customOutputItem := "{\"type\":\"custom_tool_call_output\",\"call_id\":\"c2\",\"output\":[{\"type\":\"input_text\",\"text\":\"line\"},{\"type\":\"input_image\",\"image_url\":\"https://example.test/a.png\"}]}"
	if string(u1.Unit.Body.Parts[0].Raw) != customOutputItem {
		t.Fatalf("custom result part0 = %s", u1.Unit.Body.Parts[0].Raw)
	}
	if u1.Unit.Body.Parts[0].Kind != pipeline.ContentKindObject {
		t.Fatalf("custom result kind = %q", u1.Unit.Body.Parts[0].Kind)
	}
	mustAlias(t, body, u1.Unit.Body.Parts[0].Raw)
	tc1 := identity.ToolCallHash("custom", identity.StringValueHash("print(1)"))
	rt, _ := identity.TextHash([]byte("\"line\""))
	ri, err := identity.ImageURLHash("https://example.test/a.png")
	if err != nil {
		t.Fatal(err)
	}
	if want := identity.UnitHash(pipeline.MessageTypeToolCall, "", &tc1, [][32]byte{rt, ri}); u1.Hash != want {
		t.Fatalf("call1 hash = %x, want %x", u1.Hash, want)
	}
}

func TestParseToolPairingErrors(t *testing.T) {
	cases := []struct {
		name string
		body string
		want string
	}{
		{
			name: "orphan result",
			body: "{\"input\":[{\"type\":\"function_call_output\",\"call_id\":\"c1\",\"output\":\"x\"}]}",
			want: "orphan",
		},
		{
			name: "duplicate result",
			body: "{\"input\":[{\"type\":\"function_call\",\"call_id\":\"c1\",\"name\":\"f\",\"arguments\":{}},{\"type\":\"function_call_output\",\"call_id\":\"c1\",\"output\":\"a\"},{\"type\":\"function_call_output\",\"call_id\":\"c1\",\"output\":\"b\"}]}",
			want: "duplicate",
		},
		{
			name: "missing result",
			body: "{\"input\":[{\"type\":\"function_call\",\"call_id\":\"c1\",\"name\":\"f\",\"arguments\":{}}]}",
			want: "missing",
		},
		{
			name: "mismatched call id",
			body: "{\"input\":[{\"type\":\"function_call\",\"call_id\":\"c1\",\"name\":\"f\",\"arguments\":{}},{\"type\":\"function_call_output\",\"call_id\":\"c2\",\"output\":\"x\"}]}",
			want: "orphan",
		},
		{
			name: "mismatched result type",
			body: "{\"input\":[{\"type\":\"function_call\",\"call_id\":\"c1\",\"name\":\"f\",\"arguments\":{}},{\"type\":\"custom_tool_call_output\",\"call_id\":\"c1\",\"output\":\"x\"}]}",
			want: "mismatched",
		},
		{
			name: "duplicate call",
			body: "{\"input\":[{\"type\":\"function_call\",\"call_id\":\"c1\",\"name\":\"f\",\"arguments\":{}},{\"type\":\"function_call\",\"call_id\":\"c1\",\"name\":\"f\",\"arguments\":{}},{\"type\":\"function_call_output\",\"call_id\":\"c1\",\"output\":\"x\"}]}",
			want: "duplicate",
		},
		{
			name: "missing call id",
			body: "{\"input\":[{\"type\":\"function_call\",\"name\":\"f\",\"arguments\":{}}]}",
			want: "call_id",
		},
		{
			name: "missing name",
			body: "{\"input\":[{\"type\":\"function_call\",\"call_id\":\"c1\",\"arguments\":{}}]}",
			want: "name",
		},
		{
			name: "invalid arguments",
			body: "{\"input\":[{\"type\":\"function_call\",\"call_id\":\"c1\",\"name\":\"f\",\"arguments\":\"not json\"}]}",
			want: "arguments",
		},
		{
			name: "string arguments rejected",
			body: "{\"input\":[{\"type\":\"function_call\",\"call_id\":\"c1\",\"name\":\"f\",\"arguments\":\"{}\"}]}",
			want: "arguments",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Parse([]byte(tc.body))
			if err == nil {
				t.Fatalf("expected error containing %q", tc.want)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %v, want containing %q", err, tc.want)
			}
		})
	}
}

func TestParseInvalidImageErrors(t *testing.T) {
	cases := []struct {
		name string
		body string
	}{
		{
			name: "invalid data url base64",
			body: "{\"input\":[{\"type\":\"message\",\"role\":\"user\",\"content\":[{\"type\":\"input_image\",\"image_url\":\"data:image/png;base64,!!!\"}]}]}",
		},
		{
			name: "data url missing comma",
			body: "{\"input\":[{\"type\":\"message\",\"role\":\"user\",\"content\":[{\"type\":\"input_image\",\"image_url\":\"data:image/png;base64\"}]}]}",
		},
		{
			name: "invalid bare base64",
			body: "{\"input\":[{\"type\":\"message\",\"role\":\"user\",\"content\":[{\"type\":\"input_image\",\"data\":\"@@@\"}]}]}",
		},
		{
			name: "invalid percent data url",
			body: "{\"input\":[{\"type\":\"message\",\"role\":\"user\",\"content\":[{\"type\":\"input_image\",\"image_url\":\"data:text/plain,abc%ZZ\"}]}]}",
		},
		{
			name: "data field rejected",
			body: "{\"input\":[{\"type\":\"message\",\"role\":\"user\",\"content\":[{\"type\":\"input_image\",\"data\":\"aGVsbG8=\"}]}]}",
		},
		{
			name: "image_url object rejected",
			body: "{\"input\":[{\"type\":\"message\",\"role\":\"user\",\"content\":[{\"type\":\"input_image\",\"image_url\":{\"url\":\"https://example.test/u.png\"}}]}]}",
		},
		{
			name: "direct url rejected",
			body: "{\"input\":[{\"type\":\"message\",\"role\":\"user\",\"content\":[{\"type\":\"input_image\",\"url\":\"https://example.test/u.png\"}]}]}",
		},
		{
			name: "both image sources",
			body: "{\"input\":[{\"type\":\"message\",\"role\":\"user\",\"content\":[{\"type\":\"input_image\",\"image_url\":\"https://example.test/u.png\",\"file_id\":\"f\"}]}]}",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := Parse([]byte(tc.body)); err == nil {
				t.Fatal("expected invalid image error")
			}
		})
	}
}

func TestParseImageForms(t *testing.T) {
	imgB64 := base64.StdEncoding.EncodeToString([]byte("raw-image"))
	dataURL := "data:image/png;base64," + imgB64
	body := []byte(fmt.Sprintf("{\"input\":[{\"type\":\"message\",\"role\":\"user\",\"content\":["+
		"{\"type\":\"input_image\",\"image_url\":\"https://example.test/u.png\"},"+
		"{\"type\":\"input_image\",\"image_url\":%q},"+
		"{\"type\":\"input_image\",\"file_id\":\"file-123\"}"+
		"]}]}", dataURL))
	req, err := Parse(body)
	if err != nil {
		t.Fatal(err)
	}
	if len(req.Hunits()) != 1 || len(req.Hunits()[0].Unit.Body.Parts) != 1 {
		t.Fatalf("hunits = %#v", req.Hunits())
	}
	h1, _ := identity.ImageURLHash("https://example.test/u.png")
	h2, err := identity.DataURLImageHash(dataURL)
	if err != nil {
		t.Fatal(err)
	}
	h3 := identity.HashFileReference("file-123", "", false)
	unit := req.Hunits()[0]
	if want := identity.UnitHash(pipeline.MessageTypeMessage, "user", nil, [][32]byte{h1, h2, h3}); unit.Hash != want {
		t.Fatalf("hash = %x, want %x", unit.Hash, want)
	}
}

func TestParseSystemHoist(t *testing.T) {
	body := []byte("{\"input\":[" +
		"{\"type\":\"message\",\"role\":\"system\",\"content\":[{\"type\":\"input_text\",\"text\":\"sys\"}]}," +
		"{\"type\":\"message\",\"role\":\"user\",\"content\":\"hi\"}" +
		"]}")
	req, err := Parse(body)
	if err != nil {
		t.Fatal(err)
	}
	if req.SystemRole() != "system" {
		t.Fatalf("system role = %q", req.SystemRole())
	}
	if len(req.SystemParts()) != 1 || string(req.SystemParts()[0].Raw) != "\"content\":[{\"type\":\"input_text\",\"text\":\"sys\"}]" {
		t.Fatalf("system parts = %#v", req.SystemParts())
	}
	mustAlias(t, body, req.SystemParts()[0].Raw)
	if len(req.Hunits()) != 1 || req.Hunits()[0].Unit.Body.Role != "user" {
		t.Fatalf("hunits = %#v", req.Hunits())
	}

	bodyDev := []byte("{\"input\":[{\"type\":\"message\",\"role\":\"developer\",\"content\":\"dev\"},{\"type\":\"message\",\"role\":\"user\",\"content\":\"hi\"}]}")
	reqDev, err := Parse(bodyDev)
	if err != nil {
		t.Fatal(err)
	}
	if reqDev.SystemRole() != "developer" || len(reqDev.SystemParts()) != 1 || string(reqDev.SystemParts()[0].Raw) != "\"content\":\"dev\"" {
		t.Fatalf("developer system = %q %#v", reqDev.SystemRole(), reqDev.SystemParts())
	}
	if len(reqDev.Hunits()) != 1 {
		t.Fatalf("developer hunits = %d", len(reqDev.Hunits()))
	}
}

func TestParseSystemNotHoistedWithReasoningOrLater(t *testing.T) {
	body := []byte("{\"input\":[" +
		"{\"type\":\"reasoning\",\"summary\":[]}," +
		"{\"type\":\"message\",\"role\":\"system\",\"content\":\"sys\"}," +
		"{\"type\":\"message\",\"role\":\"user\",\"content\":\"hi\"}" +
		"]}")
	req, err := Parse(body)
	if err != nil {
		t.Fatal(err)
	}
	if len(req.SystemParts()) != 0 || req.SystemRole() != "" {
		t.Fatalf("system should not hoist: %q %#v", req.SystemRole(), req.SystemParts())
	}
	if len(req.Hunits()) != 2 {
		t.Fatalf("hunits = %d", len(req.Hunits()))
	}
	if len(req.Hunits()[0].Unit.Reasonings) != 1 || req.Hunits()[0].Unit.Body.Role != "system" {
		t.Fatalf("first unit = %#v", req.Hunits()[0].Unit)
	}

	bodyLater := []byte("{\"input\":[{\"type\":\"message\",\"role\":\"user\",\"content\":\"hi\"},{\"type\":\"message\",\"role\":\"system\",\"content\":\"sys\"}]}")
	reqLater, err := Parse(bodyLater)
	if err != nil {
		t.Fatal(err)
	}
	if len(reqLater.SystemParts()) != 0 || len(reqLater.Hunits()) != 2 {
		t.Fatalf("later system hoisted: parts=%d hunits=%d", len(reqLater.SystemParts()), len(reqLater.Hunits()))
	}
}

func TestRenderPreservesTopLevelAndStringInput(t *testing.T) {
	body := []byte("{\"model\":\"gpt\",\"instructions\":\"be nice\",\"tools\":[{\"type\":\"function\",\"name\":\"f\"}],\"temperature\":0.5,\"metadata\":{\"k\":1},\"input\":\"hello\"}")
	req, err := Parse(body)
	if err != nil {
		t.Fatal(err)
	}
	out, err := req.Render([]protocol.RenderMessage{{
		Role:  "user",
		Type:  pipeline.MessageTypeMessage,
		Parts: []protocol.RenderPart{{Raw: []byte("\"hello\""), Kind: pipeline.ContentKindString}},
	}}, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	fieldIs(t, out, "model", "\"gpt\"")
	fieldIs(t, out, "instructions", "\"be nice\"")
	fieldIs(t, out, "tools", "[{\"type\":\"function\",\"name\":\"f\"}]")
	fieldIs(t, out, "temperature", "0.5")
	fieldIs(t, out, "metadata", "{\"k\":1}")
	fieldIs(t, out, "input", "\"hello\"")

	// A tag cannot be spliced into the raw string value, so the renderer
	// switches to the array form with the tag as its own text block.
	out2, err := req.Render([]protocol.RenderMessage{{
		Role:  "user",
		Type:  pipeline.MessageTypeMessage,
		Parts: []protocol.RenderPart{{Text: "new"}},
		Tag:   "TAG:",
	}}, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	fieldIs(t, out2, "instructions", "\"be nice\"")
	items := inputItemsOf(t, out2)
	if len(items) != 1 {
		t.Fatalf("items = %d: %s", len(items), out2)
	}
	if role, _ := fieldString(t, items[0], "role"); role != "user" {
		t.Fatalf("role = %q", role)
	}
	content, _ := rawjson.FieldValue(items[0], "content")
	parts, err := rawjson.ArrayItems(content)
	if err != nil {
		t.Fatal(err)
	}
	if len(parts) != 2 {
		t.Fatalf("content = %s", content)
	}
	if text, _ := fieldString(t, parts[0], "text"); text != "TAG:" {
		t.Fatalf("tag block = %q", text)
	}
	if text, _ := fieldString(t, parts[1], "text"); text != "new" {
		t.Fatalf("text block = %q", text)
	}
}

func TestRenderArrayInputSystemAppendixAndTag(t *testing.T) {
	const sysItem = `{"type":"message","role":"developer","content":[{"type":"input_text","text":"sys"}]}`
	body := []byte("{\"model\":\"gpt\",\"instructions\":\"top\",\"input\":[" +
		sysItem + "," +
		"{\"type\":\"message\",\"role\":\"user\",\"content\":[]}" +
		"]}")
	req, err := Parse(body)
	if err != nil {
		t.Fatal(err)
	}
	out, err := req.Render([]protocol.RenderMessage{{
		Role:  "user",
		Type:  pipeline.MessageTypeMessage,
		Parts: []protocol.RenderPart{{Text: "hi"}},
		Tag:   "TAG\\n",
	}}, []protocol.RenderMessage{{
		Role:  "assistant",
		Type:  pipeline.MessageTypeMessage,
		Parts: []protocol.RenderPart{{Text: "done"}},
	}}, "extra")
	if err != nil {
		t.Fatal(err)
	}
	fieldIs(t, out, "instructions", "\"top\"")
	items := inputItemsOf(t, out)
	if len(items) != 4 {
		t.Fatalf("items = %d: %s", len(items), out)
	}
	// Synthetic systemText is its own message item ahead of the untouched raw
	// hoisted developer item.
	if role, _ := fieldString(t, items[0], "role"); role != "developer" {
		t.Fatalf("system role = %q", role)
	}
	if typ, _ := fieldString(t, items[0], "type"); typ != "message" {
		t.Fatalf("system type = %q", typ)
	}
	sysContent, _ := rawjson.FieldValue(items[0], "content")
	sysParts, err := rawjson.ArrayItems(sysContent)
	if err != nil {
		t.Fatal(err)
	}
	if len(sysParts) != 1 {
		t.Fatalf("system content = %s", sysContent)
	}
	if text, _ := fieldString(t, sysParts[0], "text"); text != "extra" {
		t.Fatalf("system extra = %q", text)
	}
	if string(items[1]) != sysItem {
		t.Fatalf("raw system item changed = %s", items[1])
	}
	// The synthetic user message carries the tag as an independent part.
	if role, _ := fieldString(t, items[2], "role"); role != "user" {
		t.Fatalf("user role = %q", role)
	}
	userContent, _ := rawjson.FieldValue(items[2], "content")
	userParts, err := rawjson.ArrayItems(userContent)
	if err != nil {
		t.Fatal(err)
	}
	if len(userParts) != 2 {
		t.Fatalf("user content = %s", userContent)
	}
	if text, _ := fieldString(t, userParts[0], "text"); text != "TAG\\n" {
		t.Fatalf("tag text = %q", text)
	}
	if kind, _ := fieldString(t, userParts[0], "type"); kind != "input_text" {
		t.Fatalf("tag kind = %q", kind)
	}
	if text, _ := fieldString(t, userParts[1], "text"); text != "hi" {
		t.Fatalf("user text = %q", text)
	}
	if role, _ := fieldString(t, items[3], "role"); role != "assistant" {
		t.Fatalf("appendix role = %q", role)
	}
	appContent, _ := rawjson.FieldValue(items[3], "content")
	appParts, err := rawjson.ArrayItems(appContent)
	if err != nil {
		t.Fatal(err)
	}
	if len(appParts) != 1 {
		t.Fatalf("appendix content = %s", appContent)
	}
	if kind, _ := fieldString(t, appParts[0], "type"); kind != "output_text" {
		t.Fatalf("appendix text kind = %q", kind)
	}
	if text, _ := fieldString(t, appParts[0], "text"); text != "done" {
		t.Fatalf("appendix text = %q", text)
	}
}

func TestRenderTagDoesNotModifyRawMessageItem(t *testing.T) {
	const raw = `{"type":"message","role":"user","content":[{"type":"input_text","text":"hi","cache_control":{"type":"ephemeral"}}]}`
	body := []byte(`{"input":[` + raw + `]}`)
	req, err := Parse(body)
	if err != nil {
		t.Fatal(err)
	}
	partRaw := req.Hunits()[0].Unit.Body.Parts[0].Raw
	const field = `"content":[{"type":"input_text","text":"hi","cache_control":{"type":"ephemeral"}}]`
	if string(partRaw) != field {
		t.Fatalf("part raw = %s", partRaw)
	}
	out, err := req.Render([]protocol.RenderMessage{{
		Role:  "user",
		Type:  pipeline.MessageTypeMessage,
		Parts: []protocol.RenderPart{{Raw: partRaw, Kind: pipeline.ContentKindField}},
		Tag:   "T\\n",
	}}, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	items := inputItemsOf(t, out)
	if len(items) != 2 {
		t.Fatalf("items = %d: %s", len(items), out)
	}
	tagContent, _ := rawjson.FieldValue(items[0], "content")
	tagParts, err := rawjson.ArrayItems(tagContent)
	if err != nil {
		t.Fatal(err)
	}
	if len(tagParts) != 1 {
		t.Fatalf("tag content = %s", tagContent)
	}
	if text, _ := fieldString(t, tagParts[0], "text"); text != "T\\n" {
		t.Fatalf("tag text = %q", text)
	}
	if string(items[1]) != raw {
		t.Fatalf("raw item changed = %s", items[1])
	}
	if bytes.Contains(items[1], []byte("T\\n")) {
		t.Fatalf("tag was written into raw: %s", items[1])
	}
}

func TestRenderTagOnRawImageMessage(t *testing.T) {
	body := []byte(`{"input":[{"type":"message","role":"user","content":[{"type":"input_image","image_url":"https://example.test/a.png"}]}]}`)
	req, err := Parse(body)
	if err != nil {
		t.Fatal(err)
	}
	raw := req.Hunits()[0].Unit.Body.Parts[0].Raw
	const imageItem = `{"type":"message","role":"user","content":[{"type":"input_image","image_url":"https://example.test/a.png"}]}`
	out, err := req.Render([]protocol.RenderMessage{{
		Role:  "user",
		Type:  pipeline.MessageTypeMessage,
		Parts: []protocol.RenderPart{{Raw: raw, Kind: pipeline.ContentKindField}},
		Tag:   "T",
	}}, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	items := inputItemsOf(t, out)
	if len(items) != 2 {
		t.Fatalf("items = %d: %s", len(items), out)
	}
	content, _ := rawjson.FieldValue(items[0], "content")
	parts, err := rawjson.ArrayItems(content)
	if err != nil {
		t.Fatal(err)
	}
	if len(parts) != 1 {
		t.Fatalf("tag item content = %s", content)
	}
	if text, _ := fieldString(t, parts[0], "text"); text != "T" {
		t.Fatalf("tag block text = %q", text)
	}
	if string(items[1]) != imageItem {
		t.Fatalf("raw image message changed = %s", items[1])
	}
}

func TestRenderReasoningAndToolCallWrappers(t *testing.T) {
	body := []byte("{\"model\":\"gpt\",\"input\":[" +
		"{\"type\":\"reasoning\",\"summary\":[{\"type\":\"summary_text\",\"text\":\"think\"}]}," +
		"{\"type\":\"function_call\",\"id\":\"fc_1\",\"status\":\"completed\",\"call_id\":\"c1\",\"name\":\"bash\",\"arguments\":{}}," +
		"{\"type\":\"function_call_output\",\"call_id\":\"c1\",\"output\":\"ok\"}" +
		"]}")
	req, err := Parse(body)
	if err != nil {
		t.Fatal(err)
	}
	unit := req.Hunits()[0]
	reasonRaw := unit.Unit.Reasonings[0].Parts[0].Raw
	callRaw := unit.Unit.Body.ToolCall.Raw
	resultRaw := unit.Unit.Body.Parts[0].Raw
	customCallRaw := []byte("{\"type\":\"custom_tool_call\",\"id\":\"ctc_1\",\"call_id\":\"c2\",\"name\":\"custom\",\"input\":\"x\"}")
	out, err := req.Render([]protocol.RenderMessage{
		{Role: "assistant", Type: pipeline.MessageTypeReasoning, Parts: []protocol.RenderPart{{Raw: reasonRaw, Kind: pipeline.ContentKindObject}}},
		{Role: "assistant", Type: pipeline.MessageTypeToolCall, ToolCall: unit.Unit.Body.ToolCall, Parts: []protocol.RenderPart{{Raw: resultRaw, Kind: pipeline.ContentKindObject}}},
		{Role: "assistant", Type: pipeline.MessageTypeToolCall, ToolCall: &pipeline.ToolCall{Raw: customCallRaw, Kind: "custom_tool_call", ID: "c2", Name: "custom"}, Parts: []protocol.RenderPart{{Text: "out"}}, Tag: "T:"},
	}, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	items := inputItemsOf(t, out)
	if len(items) != 6 {
		t.Fatalf("items = %d: %s", len(items), out)
	}
	if string(items[0]) != string(reasonRaw) {
		t.Fatalf("reasoning item = %s", items[0])
	}
	if string(items[1]) != string(callRaw) {
		t.Fatalf("call item not raw-preserved: %s", items[1])
	}
	if role, _ := fieldString(t, items[2], "role"); role != "assistant" {
		t.Fatalf("tag role = %q", role)
	}
	tagContent, _ := rawjson.FieldValue(items[2], "content")
	tagParts, err := rawjson.ArrayItems(tagContent)
	if err != nil {
		t.Fatal(err)
	}
	if len(tagParts) != 1 {
		t.Fatalf("tag content = %s", tagContent)
	}
	if text, _ := fieldString(t, tagParts[0], "text"); text != "T:" {
		t.Fatalf("tag text = %q", text)
	}
	if string(items[3]) != string(customCallRaw) {
		t.Fatalf("custom call item = %s", items[3])
	}
	if string(items[4]) != string(resultRaw) {
		t.Fatalf("result item not raw-preserved: %s", items[4])
	}
	if typ, _ := fieldString(t, items[5], "type"); typ != "custom_tool_call_output" {
		t.Fatalf("custom result type = %q", typ)
	}
	if id, _ := fieldString(t, items[5], "call_id"); id != "c2" {
		t.Fatalf("custom result call_id = %q", id)
	}
	output, _ := rawjson.FieldValue(items[5], "output")
	outParts, err := rawjson.ArrayItems(output)
	if err != nil {
		t.Fatal(err)
	}
	if len(outParts) != 1 {
		t.Fatalf("custom output = %s", output)
	}
	if text, _ := fieldString(t, outParts[0], "text"); text != "out" {
		t.Fatalf("custom output text = %q", text)
	}
	if kind, _ := fieldString(t, outParts[0], "type"); kind != "input_text" {
		t.Fatalf("custom output kind = %q", kind)
	}
}

func TestRenderToolResultWholeItemsVerbatim(t *testing.T) {
	call := `{"type":"function_call","call_id":"c1","name":"f","arguments":{}}`
	result := `{"type":"function_call_output","call_id":"c1","output":[{"type":"input_text","text":"line"},{"type":"input_image","image_url":"https://example.test/a.png"}]}`
	body := []byte(`{"input":[` + call + `,` + result + `]}`)
	req, err := Parse(body)
	if err != nil {
		t.Fatal(err)
	}
	parts := req.Hunits()[0].Unit.Body.Parts
	if len(parts) != 1 {
		t.Fatalf("parts = %d", len(parts))
	}
	out, err := req.Render([]protocol.RenderMessage{{
		Role:     "assistant",
		Type:     pipeline.MessageTypeToolCall,
		ToolCall: req.Hunits()[0].Unit.Body.ToolCall,
		Parts:    []protocol.RenderPart{{Raw: parts[0].Raw, Kind: parts[0].Kind}},
	}}, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	items := inputItemsOf(t, out)
	if len(items) != 2 {
		t.Fatalf("items = %d: %s", len(items), out)
	}
	if string(items[0]) != call {
		t.Fatalf("call item = %s", items[0])
	}
	if string(items[1]) != result {
		t.Fatalf("result item = %s", items[1])
	}
}

func TestRenderStringInputWithSystemTextBecomesArray(t *testing.T) {
	body := []byte("{\"input\":\"hi\"}")
	req, err := Parse(body)
	if err != nil {
		t.Fatal(err)
	}
	out, err := req.Render([]protocol.RenderMessage{{
		Role:  "user",
		Type:  pipeline.MessageTypeMessage,
		Parts: []protocol.RenderPart{{Raw: []byte("\"hi\""), Kind: pipeline.ContentKindString}},
	}}, nil, "sys")
	if err != nil {
		t.Fatal(err)
	}
	items := inputItemsOf(t, out)
	if len(items) != 2 {
		t.Fatalf("items = %d: %s", len(items), out)
	}
	if role, _ := fieldString(t, items[0], "role"); role != "system" {
		t.Fatalf("system role = %q", role)
	}
	if role, _ := fieldString(t, items[1], "role"); role != "user" {
		t.Fatalf("user role = %q", role)
	}
	// The string input value is preserved verbatim as the wrapped content.
	fieldIs(t, items[1], "content", "\"hi\"")
}

func TestRenderToolCallMissingCallIDErrors(t *testing.T) {
	body := []byte("{\"input\":\"hi\"}")
	req, err := Parse(body)
	if err != nil {
		t.Fatal(err)
	}
	_, err = req.Render([]protocol.RenderMessage{{
		Role:     "assistant",
		Type:     pipeline.MessageTypeToolCall,
		ToolCall: &pipeline.ToolCall{Raw: []byte("{\"type\":\"function_call\",\"name\":\"f\",\"arguments\":\"{}\"}"), Kind: "function_call", Name: "f"},
		Parts:    []protocol.RenderPart{{Text: "out"}},
	}}, nil, "")
	if err == nil {
		t.Fatal("expected missing call_id render error")
	}
}

func TestRenderEmptyMessageAndAppendixOrdering(t *testing.T) {
	body := []byte("{\"input\":[]}")
	req, err := Parse(body)
	if err != nil {
		t.Fatal(err)
	}
	out, err := req.Render([]protocol.RenderMessage{
		{Role: "user", Type: pipeline.MessageTypeMessage},
	}, []protocol.RenderMessage{
		{Role: "user", Type: pipeline.MessageTypeMessage, Parts: []protocol.RenderPart{{Raw: []byte("\"content\":\"app\""), Kind: pipeline.ContentKindField}}},
	}, "")
	if err != nil {
		t.Fatal(err)
	}
	items := inputItemsOf(t, out)
	if len(items) != 2 {
		t.Fatalf("items = %d", len(items))
	}
	if _, ok := fieldString(t, items[0], "role"); !ok {
		t.Fatalf("item0 = %s", items[0])
	}
	content, _ := rawjson.FieldValue(items[1], "content")
	if string(content) != "\"app\"" {
		t.Fatalf("appendix content = %s", content)
	}
}

func TestParseUnplannedToolItem(t *testing.T) {
	var buf bytes.Buffer
	old := log.Writer()
	log.SetOutput(&buf)
	defer log.SetOutput(old)
	item := []byte(`{"type":"computer_call","id":"cu1","call_id":"c1","status":"completed","action":{"type":"click","x":1}}`)
	body := append([]byte(`{"input":[`), item...)
	body = append(body, []byte(`]}`)...)
	req, err := Parse(body)
	if err != nil {
		t.Fatal(err)
	}
	if len(req.Hunits()) != 1 {
		t.Fatalf("hunits = %d", len(req.Hunits()))
	}
	unit := req.Hunits()[0]
	if unit.Unit.Body.Type != "computer_call" || unit.Unit.Body.Role != "" {
		t.Fatalf("body = %#v", unit.Unit.Body)
	}
	if len(unit.Unit.Body.Parts) != 1 || string(unit.Unit.Body.Parts[0].Raw) != string(item) {
		t.Fatalf("parts = %#v", unit.Unit.Body.Parts)
	}
	mustAlias(t, body, unit.Unit.Body.Parts[0].Raw)
	partHash, err := identity.ToolArgsHash(item)
	if err != nil {
		t.Fatal(err)
	}
	if want := identity.UnitHash("computer_call", "", nil, [][32]byte{partHash}); unit.Hash != want {
		t.Fatalf("hash = %x, want %x", unit.Hash, want)
	}
	if !strings.Contains(buf.String(), "unplanned") || !strings.Contains(buf.String(), "computer_call") {
		t.Fatalf("warn log = %q", buf.String())
	}
	out, err := req.Render([]protocol.RenderMessage{{Type: "computer_call", Parts: []protocol.RenderPart{{Raw: item, Kind: pipeline.ContentKindObject}}}}, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	items := inputItemsOf(t, out)
	if len(items) != 1 || string(items[0]) != string(item) {
		t.Fatalf("rendered = %s", out)
	}
}

func TestParseWebSearchCallIsUnplannedAndBreaksToolGroups(t *testing.T) {
	var buf bytes.Buffer
	old := log.Writer()
	log.SetOutput(&buf)
	defer log.SetOutput(old)

	call1 := `{"type":"function_call","call_id":"c1","name":"f","arguments":{}}`
	result1 := `{"type":"function_call_output","call_id":"c1","output":"one"}`
	search := `{"type":"web_search_call","id":"ws1","status":"completed"}`
	call2 := `{"type":"function_call","call_id":"c2","name":"g","arguments":{}}`
	result2 := `{"type":"function_call_output","call_id":"c2","output":"two"}`
	body := []byte(`{"input":[` + call1 + `,` + result1 + `,` + search + `,` + call2 + `,` + result2 + `]}`)
	req, err := Parse(body)
	if err != nil {
		t.Fatal(err)
	}
	hunits := req.Hunits()
	if len(hunits) != 3 {
		t.Fatalf("hunits = %d, want 3", len(hunits))
	}
	searchUnit := hunits[1]
	if searchUnit.Unit.Body.Type != "web_search_call" || searchUnit.Unit.Body.Role != "" {
		t.Fatalf("search body = %#v", searchUnit.Unit.Body)
	}
	if searchUnit.Unit.Body.ToolCall != nil || len(searchUnit.Unit.Body.Parts) != 1 ||
		string(searchUnit.Unit.Body.Parts[0].Raw) != search {
		t.Fatalf("search parts/toolcall = %#v / %#v", searchUnit.Unit.Body.Parts, searchUnit.Unit.Body.ToolCall)
	}
	searchHash, err := identity.ToolArgsHash([]byte(search))
	if err != nil {
		t.Fatal(err)
	}
	if want := identity.UnitHash("web_search_call", "", nil, [][32]byte{searchHash}); searchUnit.Hash != want {
		t.Fatalf("search hash = %x, want %x", searchUnit.Hash, want)
	}
	if !strings.Contains(buf.String(), "unplanned") || !strings.Contains(buf.String(), "web_search_call") {
		t.Fatalf("warn log = %q", buf.String())
	}

	messages := make([]protocol.RenderMessage, 0, len(hunits))
	for _, h := range hunits {
		body := h.Unit.Body
		parts := make([]protocol.RenderPart, 0, len(body.Parts))
		for _, p := range body.Parts {
			parts = append(parts, protocol.RenderPart{Raw: p.Raw, Kind: p.Kind})
		}
		messages = append(messages, protocol.RenderMessage{
			Role: body.Role, Type: body.Type, Parts: parts, ToolCall: body.ToolCall,
		})
	}
	out, err := req.Render(messages, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	items := inputItemsOf(t, out)
	if len(items) != 5 {
		t.Fatalf("items = %d, want 5: %s", len(items), out)
	}
	want := []string{call1, result1, search, call2, result2}
	for i := range want {
		if string(items[i]) != want[i] {
			t.Fatalf("item %d = %s, want %s", i, items[i], want[i])
		}
	}
}

func TestParseCustomToolCallInputStrict(t *testing.T) {
	body := `{"input":[{"type":"custom_tool_call","call_id":"c1","name":"custom","input":{"x":1}},{"type":"custom_tool_call_output","call_id":"c1","output":"ok"}]}`
	if _, err := Parse([]byte(body)); err == nil {
		t.Fatal("custom_tool_call object input must be rejected")
	}
}

func TestParseInputFileFormsAndHashes(t *testing.T) {
	fileB64 := base64.StdEncoding.EncodeToString([]byte("hello"))
	fileDataURL := "data:text/plain;base64," + fileB64
	percentDataURL := "data:text/plain,hello%20world"
	item := `{"type":"message","role":"user","content":[` +
		`{"type":"input_file","file_data":"` + fileB64 + `","filename":"a.txt"},` +
		`{"type":"input_file","file_data":"` + fileDataURL + `"},` +
		`{"type":"input_file","file_id":"file-1","filename":"b.txt"},` +
		`{"type":"input_file","file_id":"file-2"},` +
		`{"type":"input_file","file_url":"https://example.test/f.txt","filename":"c.txt"},` +
		`{"type":"input_file","file_url":"https://example.test/g.txt"},` +
		`{"type":"input_file","file_url":"` + fileDataURL + `","filename":"d.txt"},` +
		`{"type":"input_file","file_url":"` + percentDataURL + `"}` +
		`]}`
	body := []byte(`{"input":[` + item + `]}`)
	req, err := Parse(body)
	if err != nil {
		t.Fatal(err)
	}
	if len(req.Hunits()) != 1 {
		t.Fatalf("hunits = %d", len(req.Hunits()))
	}
	mustFileData := func(decoded, filename string, hasFilename bool) [32]byte {
		t.Helper()
		h, err := identity.HashFileData(decoded, filename, hasFilename)
		if err != nil {
			t.Fatal(err)
		}
		return h
	}
	want := [][32]byte{
		mustFileData(fileB64, "a.txt", true),
		mustFileData(fileDataURL, "", false),
		identity.HashFileReference("file-1", "b.txt", true),
		identity.HashFileReference("file-2", "", false),
		identity.HashFileReference("https://example.test/f.txt", "c.txt", true),
		identity.HashFileReference("https://example.test/g.txt", "", false),
		mustFileData(fileDataURL, "d.txt", true),
		mustFileData(percentDataURL, "", false),
	}
	unit := req.Hunits()[0]
	parts := unit.Unit.Body.Parts
	if len(parts) != 1 {
		t.Fatalf("parts = %d, want 1", len(parts))
	}
	wantField := item[len(`{"type":"message","role":"user",`) : len(item)-1]
	if string(parts[0].Raw) != wantField {
		t.Fatalf("content field raw = %s", parts[0].Raw)
	}
	if parts[0].Kind != pipeline.ContentKindField {
		t.Fatalf("content field kind = %q", parts[0].Kind)
	}
	mustAlias(t, body, parts[0].Raw)
	if wantHash := identity.UnitHash(pipeline.MessageTypeMessage, "user", nil, want); unit.Hash != wantHash {
		t.Fatalf("hash = %x, want %x", unit.Hash, wantHash)
	}
}

func TestParseInputFileErrors(t *testing.T) {
	cases := []struct {
		name string
		part string
		want string
	}{
		{"invalid bare base64 file_data", `{"type":"input_file","file_data":"not base64!"}`, "invalid file_data"},
		{"invalid data url base64 file_data", `{"type":"input_file","file_data":"data:text/plain;base64,%%%"}`, "invalid file_data"},
		{"data url missing comma file_data", `{"type":"input_file","file_data":"data:text/plain;base64"}`, "invalid file_data"},
		{"invalid data url base64 file_url", `{"type":"input_file","file_url":"data:text/plain;base64,%%%"}`, "invalid file_url"},
		{"invalid percent data url file_url", `{"type":"input_file","file_url":"data:text/plain,abc%ZZ"}`, "invalid file_url"},
		{"data url missing comma file_url", `{"type":"input_file","file_url":"data:text/plain;base64"}`, "invalid file_url"},
		{"missing file source", `{"type":"input_file"}`, "missing file source"},
		{"multiple file_data and file_id", `{"type":"input_file","file_data":"aGVsbG8=","file_id":"f"}`, "multiple sources"},
		{"multiple file_id and file_url", `{"type":"input_file","file_id":"f","file_url":"https://example.test/f"}`, "multiple sources"},
		{"multiple file_data and file_url", `{"type":"input_file","file_data":"aGVsbG8=","file_url":"https://example.test/f"}`, "multiple sources"},
		{"null file_data", `{"type":"input_file","file_data":null}`, "file_data must be a string"},
		{"non-string file_id", `{"type":"input_file","file_id":123}`, "file_id must be a string"},
		{"non-string file_url", `{"type":"input_file","file_url":123}`, "file_url must be a string"},
		{"non-string filename", `{"type":"input_file","file_data":"aGVsbG8=","filename":null}`, "filename must be a string"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			body := []byte(`{"input":[{"type":"message","role":"user","content":[` + tc.part + `]}]}`)
			_, err := Parse(body)
			if err == nil {
				t.Fatalf("expected error containing %q", tc.want)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %v, want containing %q", err, tc.want)
			}
		})
	}
}

func TestSystemHoistGuardNonMessageType(t *testing.T) {
	parts := []pipeline.ContentPart{{Raw: []byte(`"sys"`)}}
	cases := []struct {
		name       string
		role       string
		typ        pipeline.MessageType
		reasonings bool
		want       bool
	}{
		{"system message", "system", pipeline.MessageTypeMessage, false, true},
		{"developer message", "developer", pipeline.MessageTypeMessage, false, true},
		{"system toolcall", "system", pipeline.MessageTypeToolCall, false, false},
		{"developer toolcall", "developer", pipeline.MessageTypeToolCall, false, false},
		{"system reasoning", "system", pipeline.MessageTypeReasoning, false, false},
		{"system unplanned type", "system", "computer_call", false, false},
		{"system message with reasoning", "system", pipeline.MessageTypeMessage, true, false},
		{"user message", "user", pipeline.MessageTypeMessage, false, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			unit := pipeline.Hunit{Unit: &pipeline.Unit{
				Body: &pipeline.CoreMessage{Role: tc.role, Type: tc.typ, Parts: parts},
			}}
			if tc.reasonings {
				unit.Unit.Reasonings = []pipeline.CoreMessage{{
					Role:  "assistant",
					Type:  pipeline.MessageTypeReasoning,
					Parts: parts,
				}}
			}
			if got := canHoistSystemUnit(unit); got != tc.want {
				t.Fatalf("canHoistSystemUnit(role=%q type=%q reasonings=%v) = %v, want %v", tc.role, tc.typ, tc.reasonings, got, tc.want)
			}
		})
	}
}

func TestRenderParsedToolResultWholeItemRaw(t *testing.T) {
	callItem := `{"type":"function_call","id":"fc_1","status":"completed","call_id":"c1","name":"bash","arguments":{"cmd":"echo"}}`
	resultItem := `{"type":"function_call_output","id":"fco_1","status":"completed","call_id":"c1","output":[{"type":"input_text","text":"line1"},{"type":"input_text","text":"line2"}]}`
	body := []byte(`{"input":[` + callItem + `,` + resultItem + `]}`)
	req, err := Parse(body)
	if err != nil {
		t.Fatal(err)
	}
	unit := req.Hunits()[0]
	callRaw := unit.Unit.Body.ToolCall.Raw
	if string(callRaw) != callItem {
		t.Fatalf("call raw = %s", callRaw)
	}
	mustAlias(t, body, callRaw)
	parts := unit.Unit.Body.Parts
	if len(parts) != 1 {
		t.Fatalf("result parts = %d, want 1", len(parts))
	}
	if string(parts[0].Raw) != resultItem {
		t.Fatalf("result part raw is not the whole result item: %s", parts[0].Raw)
	}
	if parts[0].Kind != pipeline.ContentKindObject {
		t.Fatalf("result part kind = %q", parts[0].Kind)
	}
	mustAlias(t, body, parts[0].Raw)

	out, err := req.Render([]protocol.RenderMessage{{
		Role:     "assistant",
		Type:     pipeline.MessageTypeToolCall,
		ToolCall: unit.Unit.Body.ToolCall,
		Parts:    []protocol.RenderPart{{Raw: parts[0].Raw, Kind: parts[0].Kind}},
	}}, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	items := inputItemsOf(t, out)
	if len(items) != 2 {
		t.Fatalf("items = %d, want 2: %s", len(items), out)
	}
	if string(items[0]) != callItem {
		t.Fatalf("call item = %s", items[0])
	}
	if string(items[1]) != resultItem {
		t.Fatalf("untagged result item not raw-preserved: %s", items[1])
	}

	tagged, err := req.Render([]protocol.RenderMessage{{
		Role:     "assistant",
		Type:     pipeline.MessageTypeToolCall,
		ToolCall: unit.Unit.Body.ToolCall,
		Parts:    []protocol.RenderPart{{Raw: parts[0].Raw, Kind: parts[0].Kind}},
		Tag:      "TAG\n",
	}}, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	items = inputItemsOf(t, tagged)
	if len(items) != 3 {
		t.Fatalf("tagged items = %d, want 3: %s", len(items), tagged)
	}
	if role, _ := fieldString(t, items[0], "role"); role != "assistant" {
		t.Fatalf("tag role = %q", role)
	}
	if string(items[1]) != callItem {
		t.Fatalf("tagged call item = %s", items[1])
	}
	tagContent, _ := rawjson.FieldValue(items[0], "content")
	tagParts, err := rawjson.ArrayItems(tagContent)
	if err != nil {
		t.Fatal(err)
	}
	if len(tagParts) != 1 {
		t.Fatalf("tag content = %s", tagContent)
	}
	if text, _ := fieldString(t, tagParts[0], "text"); text != "TAG\n" {
		t.Fatalf("tag text = %q", text)
	}
	if string(items[2]) != resultItem {
		t.Fatalf("tagged result item changed = %s", items[2])
	}
	if bytes.Contains(items[2], []byte("TAG")) {
		t.Fatalf("tag was written into raw result: %s", items[2])
	}

	t.Run("custom_string_output", func(t *testing.T) {
		call := `{"type":"custom_tool_call","call_id":"c2","name":"custom","input":"x"}`
		result := `{"type":"custom_tool_call_output","id":"ctco_1","call_id":"c2","output":"ok"}`
		body := []byte(`{"input":[` + call + `,` + result + `]}`)
		req, err := Parse(body)
		if err != nil {
			t.Fatal(err)
		}
		unit := req.Hunits()[0]
		parts := unit.Unit.Body.Parts
		if len(parts) != 1 || string(parts[0].Raw) != result {
			t.Fatalf("custom result parts = %#v", parts)
		}
		mustAlias(t, body, parts[0].Raw)
		out, err := req.Render([]protocol.RenderMessage{{
			Role:     "assistant",
			Type:     pipeline.MessageTypeToolCall,
			ToolCall: unit.Unit.Body.ToolCall,
			Parts:    []protocol.RenderPart{{Raw: parts[0].Raw, Kind: parts[0].Kind}},
			Tag:      "P:",
		}}, nil, "")
		if err != nil {
			t.Fatal(err)
		}
		items := inputItemsOf(t, out)
		if len(items) != 3 {
			t.Fatalf("items = %d, want 3: %s", len(items), out)
		}
		if role, _ := fieldString(t, items[0], "role"); role != "assistant" {
			t.Fatalf("tag role = %q", role)
		}
		if string(items[1]) != call {
			t.Fatalf("custom call item = %s", items[1])
		}
		if string(items[2]) != result {
			t.Fatalf("custom result item changed = %s", items[2])
		}
	})
}

func TestParseToolResultPreservesLFCR(t *testing.T) {
	t.Run("string_output", func(t *testing.T) {
		call := `{"type":"function_call","call_id":"c1","name":"f","arguments":{}}`
		result := `{"type":"function_call_output","call_id":"c1","output":"a\r\nb"}`
		body := []byte(`{"input":[` + call + `,` + result + `]}`)
		req, err := Parse(body)
		if err != nil {
			t.Fatal(err)
		}
		unit := req.Hunits()[0]
		parts := unit.Unit.Body.Parts
		if len(parts) != 1 || string(parts[0].Raw) != result {
			t.Fatalf("parts = %#v", parts)
		}
		mustAlias(t, body, parts[0].Raw)
		h, err := identity.ExactTextHash([]byte(`"a\r\nb"`))
		if err != nil {
			t.Fatal(err)
		}
		stripped, err := identity.TextHash([]byte(`"a\r\nb"`))
		if err != nil {
			t.Fatal(err)
		}
		if h == stripped {
			t.Fatal("test fixture did not contain CR/LF")
		}
		argsHash, err := identity.ToolArgsHash([]byte("{}"))
		if err != nil {
			t.Fatal(err)
		}
		tc := identity.ToolCallHash("f", argsHash)
		if want := identity.UnitHash(pipeline.MessageTypeToolCall, "", &tc, [][32]byte{h}); unit.Hash != want {
			t.Fatalf("hash = %x, want %x", unit.Hash, want)
		}
		out, err := req.Render([]protocol.RenderMessage{{
			Role:     "assistant",
			Type:     pipeline.MessageTypeToolCall,
			ToolCall: unit.Unit.Body.ToolCall,
			Parts:    []protocol.RenderPart{{Raw: parts[0].Raw, Kind: parts[0].Kind}},
		}}, nil, "")
		if err != nil {
			t.Fatal(err)
		}
		items := inputItemsOf(t, out)
		if len(items) != 2 || string(items[1]) != result {
			t.Fatalf("rendered = %s", out)
		}
	})

	t.Run("array_with_lfcr_only_part_retained", func(t *testing.T) {
		call := `{"type":"function_call","call_id":"c1","name":"f","arguments":{}}`
		result := `{"type":"function_call_output","call_id":"c1","output":[{"type":"input_text","text":"a\r\nb"},{"type":"input_text","text":"\r\n"}]}`
		body := []byte(`{"input":[` + call + `,` + result + `]}`)
		req, err := Parse(body)
		if err != nil {
			t.Fatal(err)
		}
		unit := req.Hunits()[0]
		parts := unit.Unit.Body.Parts
		if len(parts) != 1 {
			t.Fatalf("parts = %d, want 1 (whole result item must be retained)", len(parts))
		}
		if string(parts[0].Raw) != result {
			t.Fatalf("result part raw = %s", parts[0].Raw)
		}
		mustAlias(t, body, parts[0].Raw)
		h1, err := identity.ExactTextHash([]byte(`"a\r\nb\r\n"`))
		if err != nil {
			t.Fatal(err)
		}
		argsHash, err := identity.ToolArgsHash([]byte("{}"))
		if err != nil {
			t.Fatal(err)
		}
		tc := identity.ToolCallHash("f", argsHash)
		if want := identity.UnitHash(pipeline.MessageTypeToolCall, "", &tc, [][32]byte{h1}); unit.Hash != want {
			t.Fatalf("hash = %x, want %x", unit.Hash, want)
		}
		out, err := req.Render([]protocol.RenderMessage{{
			Role:     "assistant",
			Type:     pipeline.MessageTypeToolCall,
			ToolCall: unit.Unit.Body.ToolCall,
			Parts:    []protocol.RenderPart{{Raw: parts[0].Raw, Kind: parts[0].Kind}},
			Tag:      "T:\n",
		}}, nil, "")
		if err != nil {
			t.Fatal(err)
		}
		items := inputItemsOf(t, out)
		if len(items) != 3 {
			t.Fatalf("rendered = %s", out)
		}
		if role, _ := fieldString(t, items[0], "role"); role != "assistant" {
			t.Fatalf("tag role = %q", role)
		}
		if string(items[1]) != call {
			t.Fatalf("call item = %s", items[1])
		}
		tagContent, _ := rawjson.FieldValue(items[0], "content")
		tagParts, err := rawjson.ArrayItems(tagContent)
		if err != nil {
			t.Fatal(err)
		}
		if len(tagParts) != 1 {
			t.Fatalf("tag content = %s", tagContent)
		}
		if text, _ := fieldString(t, tagParts[0], "text"); text != "T:\n" {
			t.Fatalf("tag text = %q", text)
		}
		if string(items[2]) != result {
			t.Fatalf("result item changed = %s", items[2])
		}
		output, _ := rawjson.FieldValue(items[2], "output")
		outParts, err := rawjson.ArrayItems(output)
		if err != nil {
			t.Fatal(err)
		}
		if len(outParts) != 2 {
			t.Fatalf("output = %s", output)
		}
		if text, _ := fieldString(t, outParts[0], "text"); text != "a\r\nb" {
			t.Fatalf("first text = %q", text)
		}
		if text, _ := fieldString(t, outParts[1], "text"); text != "\r\n" {
			t.Fatalf("second text = %q", text)
		}
	})
}

func TestParseStrictRequiredContentAndOutput(t *testing.T) {
	cases := []struct {
		name string
		body string
		want string
	}{
		{
			"message content missing",
			`{"input":[{"type":"message","role":"user"}]}`,
			"missing content",
		},
		{
			"message content null",
			`{"input":[{"type":"message","role":"user","content":null}]}`,
			"content must not be null",
		},
		{
			"easy message content missing",
			`{"input":[{"role":"user"}]}`,
			"missing content",
		},
		{
			"function output missing",
			`{"input":[{"type":"function_call","call_id":"c1","name":"f","arguments":{}},{"type":"function_call_output","call_id":"c1"}]}`,
			"missing output",
		},
		{
			"function output null",
			`{"input":[{"type":"function_call","call_id":"c1","name":"f","arguments":{}},{"type":"function_call_output","call_id":"c1","output":null}]}`,
			"output must not be null",
		},
		{
			"custom output missing",
			`{"input":[{"type":"custom_tool_call","call_id":"c1","name":"f","input":"x"},{"type":"custom_tool_call_output","call_id":"c1"}]}`,
			"missing output",
		},
		{
			"custom output null",
			`{"input":[{"type":"custom_tool_call","call_id":"c1","name":"f","input":"x"},{"type":"custom_tool_call_output","call_id":"c1","output":null}]}`,
			"output must not be null",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Parse([]byte(tc.body))
			if err == nil {
				t.Fatalf("expected error containing %q", tc.want)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %v, want containing %q", err, tc.want)
			}
		})
	}
}

func TestParseRejectsGenericDataFieldDataURL(t *testing.T) {
	cases := []struct {
		name string
		part string
		want string
	}{
		{"image data field data url", `{"type":"input_image","data":"data:image/png;base64,aGVsbG8="}`, "data field is not supported"},
		{"image data field data url alongside image_url", `{"type":"input_image","image_url":"https://example.test/a.png","data":"data:image/png;base64,aGVsbG8="}`, "data field is not supported"},
		{"file generic data field", `{"type":"input_file","data":"data:image/png;base64,aGVsbG8="}`, "missing file source"},
		{"untyped generic data field", `{"data":"data:image/png;base64,aGVsbG8="}`, "missing type"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			body := []byte(`{"input":[{"type":"message","role":"user","content":[` + tc.part + `]}]}`)
			_, err := Parse(body)
			if err == nil {
				t.Fatalf("expected error containing %q", tc.want)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %v, want containing %q", err, tc.want)
			}
		})
	}
}

func TestParseContentPartStrictTypeErrors(t *testing.T) {
	cases := []struct {
		name string
		body string
		want string
	}{
		{
			"message content missing type with text",
			`{"input":[{"type":"message","role":"user","content":[{"text":"hi"}]}]}`,
			"missing type",
		},
		{
			"message content missing type with refusal",
			`{"input":[{"type":"message","role":"user","content":[{"refusal":"no"}]}]}`,
			"missing type",
		},
		{
			"message content missing type with image_url",
			`{"input":[{"type":"message","role":"user","content":[{"image_url":"https://example.test/a.png"}]}]}`,
			"missing type",
		},
		{
			"message content unknown type with text",
			`{"input":[{"type":"message","role":"user","content":[{"type":"input_audio","text":"hi"}]}]}`,
			"unsupported content part type",
		},
		{
			"message content unknown type with image_url",
			`{"input":[{"type":"message","role":"user","content":[{"type":"input_audio","image_url":"https://example.test/a.png"}]}]}`,
			"unsupported content part type",
		},
		{
			"tool result array missing type",
			`{"input":[{"type":"function_call","call_id":"c1","name":"f","arguments":{}},{"type":"function_call_output","call_id":"c1","output":[{"text":"hi"}]}]}`,
			"missing type",
		},
		{
			"tool result array unknown type",
			`{"input":[{"type":"function_call","call_id":"c1","name":"f","arguments":{}},{"type":"function_call_output","call_id":"c1","output":[{"type":"input_audio","text":"hi"}]}]}`,
			"unsupported content part type",
		},
		{
			"tool result object missing type",
			`{"input":[{"type":"function_call","call_id":"c1","name":"f","arguments":{}},{"type":"function_call_output","call_id":"c1","output":{"text":"hi"}}]}`,
			"missing type",
		},
		{
			"tool result object unknown type",
			`{"input":[{"type":"function_call","call_id":"c1","name":"f","arguments":{}},{"type":"function_call_output","call_id":"c1","output":{"type":"input_audio","image_url":"https://example.test/a.png"}}]}`,
			"unsupported content part type",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Parse([]byte(tc.body))
			if err == nil {
				t.Fatalf("expected error containing %q", tc.want)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %v, want containing %q", err, tc.want)
			}
		})
	}
}

func TestParseContentEmptyRawPreserved(t *testing.T) {
	body := []byte(`{"input":[{"type":"message","role":"user","content":""},{"type":"message","role":"user","content":[]},{"type":"message","role":"assistant","content":"a"}]}`)
	req, err := Parse(body)
	if err != nil {
		t.Fatal(err)
	}
	if len(req.Hunits()) != 2 {
		t.Fatalf("hunits = %d", len(req.Hunits()))
	}
}
