package responses

import (
	"bytes"
	"errors"
	"testing"

	"billioncontext/internal/pipeline"
	"billioncontext/internal/pipeline/protocol"
	"billioncontext/internal/pipeline/rawjson"
)

func mustParseMinimal(t *testing.T) *Request {
	t.Helper()
	req, err := Parse([]byte(`{"input":[]}`))
	if err != nil {
		t.Fatal(err)
	}
	return req
}

func TestRenderRawIsOpaqueAndUntouched(t *testing.T) {
	t.Run("spacing_and_escapes_preserved", func(t *testing.T) {
		req := mustParseMinimal(t)
		raw := []byte("  \"content\":\"hi\\u0041\"  ")
		out, err := req.Render([]protocol.RenderMessage{{
			Role:  "user",
			Type:  pipeline.MessageTypeMessage,
			Parts: []protocol.RenderPart{{Raw: raw, Kind: pipeline.ContentKindField}},
		}}, nil, "")
		if err != nil {
			t.Fatal(err)
		}
		if got := bytes.Count(out, raw); got != 1 {
			t.Fatalf("raw occurrences = %d: %s", got, out)
		}
		if !bytes.Contains(out, []byte(`hi\u0041`)) {
			t.Fatalf("raw escape was decoded: %s", out)
		}
	})

	t.Run("invalid_raw_passes_through_with_separate_tag", func(t *testing.T) {
		req := mustParseMinimal(t)
		// Invalid JSON escape: a renderer that parsed raw would reject or
		// rewrite this. Render must pass it through unchanged.
		raw := []byte(`"content":"\q"`)
		out, err := req.Render([]protocol.RenderMessage{{
			Role:  "user",
			Type:  pipeline.MessageTypeMessage,
			Parts: []protocol.RenderPart{{Raw: raw, Kind: pipeline.ContentKindField}},
			Tag:   "M:",
		}}, nil, "")
		if err != nil {
			t.Fatal(err)
		}
		if got := bytes.Count(out, raw); got != 1 {
			t.Fatalf("raw occurrences = %d: %s", got, out)
		}
		tagPos := bytes.Index(out, []byte(`"text":"M:"`))
		rawPos := bytes.Index(out, raw)
		if tagPos < 0 || rawPos < 0 || tagPos > rawPos {
			t.Fatalf("tag is not an independent item before raw: %s", out)
		}
	})
}

func TestRenderRepeatedRawPartsAllEmitted(t *testing.T) {
	req := mustParseMinimal(t)
	field := []byte(`"content":"x"`)
	const wantItem = `{"type":"message","role":"user","content":"x"}`

	out, err := req.Render([]protocol.RenderMessage{{
		Role: "user",
		Type: pipeline.MessageTypeMessage,
		Parts: []protocol.RenderPart{
			{Raw: field, Kind: pipeline.ContentKindField},
			{Raw: field, Kind: pipeline.ContentKindField},
			{Raw: field, Kind: pipeline.ContentKindField},
		},
	}}, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	items := inputItemsOf(t, out)
	if len(items) != 3 {
		t.Fatalf("repeated raw parts were dropped: %s", out)
	}
	for i := range items {
		if string(items[i]) != wantItem {
			t.Fatalf("item %d = %s", i, items[i])
		}
	}

	// Equal bytes in a distinct backing slice are emitted independently too.
	other := append([]byte(nil), field...)
	out, err = req.Render([]protocol.RenderMessage{{
		Role: "user",
		Type: pipeline.MessageTypeMessage,
		Parts: []protocol.RenderPart{
			{Raw: field, Kind: pipeline.ContentKindField},
			{Raw: other, Kind: pipeline.ContentKindField},
		},
	}}, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	items = inputItemsOf(t, out)
	if len(items) != 2 {
		t.Fatalf("distinct equal-byte raws were collapsed: %s", out)
	}
	for i := range items {
		if string(items[i]) != wantItem {
			t.Fatalf("distinct item %d = %s", i, items[i])
		}
	}
}

func TestRenderAdjacentIdenticalItemsBothEmitted(t *testing.T) {
	body := []byte(`{"input":[{"type":"message","role":"user","content":"same"},{"type":"message","role":"user","content":"same"}]}`)
	req, err := Parse(body)
	if err != nil {
		t.Fatal(err)
	}
	if len(req.Hunits()) != 1 {
		t.Fatalf("hunits = %d", len(req.Hunits()))
	}
	parts := req.Hunits()[0].Unit.Body.Parts
	if len(parts) != 2 || string(parts[0].Raw) != string(parts[1].Raw) {
		t.Fatalf("parts = %#v", parts)
	}
	if &parts[0].Raw[0] == &parts[1].Raw[0] {
		t.Fatal("test fixture did not create distinct slices")
	}
	out, err := req.Render([]protocol.RenderMessage{{
		Role:  "user",
		Type:  pipeline.MessageTypeMessage,
		Parts: []protocol.RenderPart{{Raw: parts[0].Raw, Kind: parts[0].Kind}, {Raw: parts[1].Raw, Kind: parts[1].Kind}},
	}}, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	items := inputItemsOf(t, out)
	if len(items) != 2 {
		t.Fatalf("items = %d: %s", len(items), out)
	}
	const wantItem = `{"type":"message","role":"user","content":"same"}`
	for i := range items {
		if string(items[i]) != wantItem {
			t.Fatalf("item %d = %s", i, items[i])
		}
	}
}

func TestRenderTagOnSyntheticMessageIsSeparatePart(t *testing.T) {
	req := mustParseMinimal(t)
	out, err := req.Render([]protocol.RenderMessage{{
		Role:  "system",
		Type:  pipeline.MessageTypeMessage,
		Parts: []protocol.RenderPart{{Text: "[Compressed conversation section]\nsummary"}},
		Tag:   "<acp type=\"text\">b0</acp>\n",
	}}, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	items := inputItemsOf(t, out)
	if len(items) != 1 {
		t.Fatalf("items = %d: %s", len(items), out)
	}
	content, _ := rawjson.FieldValue(items[0], "content")
	blocks, err := rawjson.ArrayItems(content)
	if err != nil {
		t.Fatal(err)
	}
	if len(blocks) != 2 {
		t.Fatalf("content = %s", content)
	}
	if text, _ := fieldString(t, blocks[0], "text"); text != "<acp type=\"text\">b0</acp>\n" {
		t.Fatalf("tag block = %q", text)
	}
	if text, _ := fieldString(t, blocks[1], "text"); text != "[Compressed conversation section]\nsummary" {
		t.Fatalf("summary block = %q", text)
	}
}

func TestRenderRawReasoningTagBecomesMessageItem(t *testing.T) {
	req := mustParseMinimal(t)
	raw := []byte(`{"type":"reasoning","summary":[{"type":"summary_text","text":"think"}]}`)
	out, err := req.Render([]protocol.RenderMessage{{
		Role:  "assistant",
		Type:  pipeline.MessageTypeReasoning,
		Parts: []protocol.RenderPart{{Raw: raw, Kind: pipeline.ContentKindObject}},
		Tag:   "R:",
	}}, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	items := inputItemsOf(t, out)
	if len(items) != 2 {
		t.Fatalf("items = %d: %s", len(items), out)
	}
	if role, _ := fieldString(t, items[0], "role"); role != "assistant" {
		t.Fatalf("tag item role = %q", role)
	}
	if string(items[1]) != string(raw) {
		t.Fatalf("reasoning raw changed = %s", items[1])
	}
}

func TestRenderUnplannedRawWithTagSeparate(t *testing.T) {
	req := mustParseMinimal(t)
	raw := []byte(`{"type":"computer_call","call_id":"c1","action":{"type":"click"}}`)
	out, err := req.Render([]protocol.RenderMessage{{
		Role:  "assistant",
		Type:  "computer_call",
		Parts: []protocol.RenderPart{{Raw: raw, Kind: pipeline.ContentKindObject}},
		Tag:   "C:",
	}}, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	items := inputItemsOf(t, out)
	if len(items) != 2 || string(items[1]) != string(raw) {
		t.Fatalf("rendered = %s", out)
	}
}

func TestRenderStringInputTagKeepsRawToken(t *testing.T) {
	body := []byte(`{"input":"a\u0041\n"}`)
	req, err := Parse(body)
	if err != nil {
		t.Fatal(err)
	}
	if !req.inputWasString {
		t.Fatal("input should be marked as string")
	}
	raw := req.Hunits()[0].Unit.Body.Parts[0].Raw
	if string(raw) != `"a\u0041\n"` {
		t.Fatalf("raw = %q", raw)
	}

	// No tag: the string input value is emitted verbatim.
	out, err := req.Render([]protocol.RenderMessage{{
		Role:  "user",
		Type:  pipeline.MessageTypeMessage,
		Parts: []protocol.RenderPart{{Raw: raw, Kind: pipeline.ContentKindString}},
	}}, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	fieldIs(t, out, "input", string(raw))

	// With a tag: array form, tag as its own synthetic item, raw token wrapped
	// in the fixed message-content shell and byte-identical.
	out, err = req.Render([]protocol.RenderMessage{{
		Role:  "user",
		Type:  pipeline.MessageTypeMessage,
		Parts: []protocol.RenderPart{{Raw: raw, Kind: pipeline.ContentKindString}},
		Tag:   "TAG\n",
	}}, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	items := inputItemsOf(t, out)
	if len(items) != 2 {
		t.Fatalf("items = %d: %s", len(items), out)
	}
	content, _ := rawjson.FieldValue(items[1], "content")
	if string(content) != string(raw) {
		t.Fatalf("raw string token changed: %s", content)
	}
	if typ, _ := fieldString(t, items[0], "type"); typ != "message" {
		t.Fatalf("tag item type = %q", typ)
	}
}

func TestRenderPartialDroppedContentEntryKeepsWholeRawItem(t *testing.T) {
	body := []byte("{\"input\":[{\"type\":\"message\",\"role\":\"user\",\"content\":[{\"type\":\"input_text\",\"text\":\"a\"},{\"type\":\"input_text\",\"text\":\"\\n\"}]}]}")
	req, err := Parse(body)
	if err != nil {
		t.Fatal(err)
	}
	parts := req.Hunits()[0].Unit.Body.Parts
	if len(parts) != 1 {
		t.Fatalf("parts = %d, want 1 (LF-only entry is dropped from segments)", len(parts))
	}
	raw := parts[0].Raw
	if !bytes.Contains(raw, []byte(`"text":"\n"`)) {
		t.Fatalf("raw lost the LF-only entry: %s", raw)
	}
	out, err := req.Render([]protocol.RenderMessage{{
		Role:  "user",
		Type:  pipeline.MessageTypeMessage,
		Parts: []protocol.RenderPart{{Raw: raw, Kind: pipeline.ContentKindField}},
	}}, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	items := inputItemsOf(t, out)
	const wantItem = `{"type":"message","role":"user","content":[{"type":"input_text","text":"a"},{"type":"input_text","text":"\n"}]}`
	if len(items) != 1 || string(items[0]) != wantItem {
		t.Fatalf("whole item raw was filtered: %s", out)
	}
}

func TestRenderStopsAtMaxRenderBytes(t *testing.T) {
	req := mustParseMinimal(t)
	probe, err := req.Render([]protocol.RenderMessage{{
		Role:  "user",
		Type:  pipeline.MessageTypeMessage,
		Parts: []protocol.RenderPart{{Raw: []byte("x"), Kind: pipeline.ContentKindField}},
	}}, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	overhead := len(probe) - 1
	exact := bytes.Repeat([]byte("x"), protocol.MaxRenderBytes-overhead)
	big := bytes.Repeat([]byte("x"), protocol.MaxRenderBytes)
	out, err := req.Render([]protocol.RenderMessage{{
		Role:  "user",
		Type:  pipeline.MessageTypeMessage,
		Parts: []protocol.RenderPart{{Raw: exact, Kind: pipeline.ContentKindField}},
	}}, nil, "")
	if err != nil {
		t.Fatalf("exactly MaxRenderBytes must be allowed: %v", err)
	}
	if len(out) != protocol.MaxRenderBytes {
		t.Fatalf("len = %d, want %d", len(out), protocol.MaxRenderBytes)
	}

	out, err = req.Render([]protocol.RenderMessage{{
		Role:  "user",
		Type:  pipeline.MessageTypeMessage,
		Parts: []protocol.RenderPart{{Raw: big, Kind: pipeline.ContentKindField}},
	}}, nil, "")
	if !errors.Is(err, protocol.ErrOutboundTooLarge) {
		t.Fatalf("err = %v, want ErrOutboundTooLarge", err)
	}
	if out != nil {
		t.Fatal("over-limit render returned a body")
	}
}

func TestRenderCapStopsBeforeLaterErrors(t *testing.T) {
	req := mustParseMinimal(t)
	big := bytes.Repeat([]byte("x"), protocol.MaxRenderBytes+1)
	out, err := req.Render([]protocol.RenderMessage{
		{Role: "user", Type: pipeline.MessageTypeMessage, Parts: []protocol.RenderPart{{Raw: big, Kind: pipeline.ContentKindField}}},
		{Role: "assistant", Type: pipeline.MessageTypeToolCall}, // would error if rendered
	}, nil, "")
	if !errors.Is(err, protocol.ErrOutboundTooLarge) {
		t.Fatalf("err = %v, want ErrOutboundTooLarge", err)
	}
	if out != nil {
		t.Fatal("over-limit render returned a body")
	}
}

func TestRenderWriterReserveStaysUnderLimit(t *testing.T) {
	w := &renderWriter{buf: make([]byte, 0, 4), limit: 16}
	w.raw([]byte("0123456789ab"))
	if w.err != nil {
		t.Fatal(w.err)
	}
	if len(w.buf) != 12 || cap(w.buf) > 16 {
		t.Fatalf("len=%d cap=%d", len(w.buf), cap(w.buf))
	}
	w.raw([]byte("cdefg"))
	if !errors.Is(w.err, protocol.ErrOutboundTooLarge) {
		t.Fatalf("err = %v, want ErrOutboundTooLarge", w.err)
	}
	if len(w.buf) != 12 || cap(w.buf) > 16 {
		t.Fatalf("oversized write grew buffer: len=%d cap=%d", len(w.buf), cap(w.buf))
	}
	w.raw([]byte("x"))
	if len(w.buf) != 12 || !errors.Is(w.err, protocol.ErrOutboundTooLarge) {
		t.Fatal("writer kept appending after error")
	}
}

func TestRenderWriterStringEscapingMatchesJSON(t *testing.T) {
	w := &renderWriter{buf: make([]byte, 0, 4), limit: 64}
	in := "a\"b\\c\n\r\t\x00\x1f\uFFFD"
	w.str(in)
	if w.err != nil {
		t.Fatal(w.err)
	}
	got := string(w.buf)
	decoded, err := rawjson.DecodeString(w.buf)
	if err != nil {
		t.Fatalf("invalid JSON string %q: %v", got, err)
	}
	if decoded != in {
		t.Fatalf("decoded = %q, want %q (wire %q)", decoded, in, got)
	}
}
