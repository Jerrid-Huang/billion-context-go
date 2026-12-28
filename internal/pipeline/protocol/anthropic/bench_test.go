package anthropic

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"strconv"
	"testing"

	"billioncontext/internal/pipeline/ledger"
	"billioncontext/internal/pipeline/view"
)

// buildAnthropicLargeBody builds a representative large Messages request that
// exercises long text, thinking/redacted_thinking, mixed image content,
// tool_use/tool_result pairing, and both string and block-array tool results.
func buildAnthropicBenchLargeBody(cycles int) []byte {
	quote := func(s string) []byte {
		b, err := json.Marshal(s)
		if err != nil {
			panic(err)
		}
		return b
	}
	longText := make([]byte, 0, 4096)
	for len(longText) < 4096 {
		longText = append(longText, "the quick brown fox jumps over the lazy dog; "...)
	}
	thinkingText := make([]byte, 0, 2048)
	for len(thinkingText) < 2048 {
		thinkingText = append(thinkingText, "weighing the options before answering: "...)
	}
	resultText := make([]byte, 0, 3072)
	for len(resultText) < 3072 {
		resultText = append(resultText, "line one of tool output\nline two with \"quotes\" and \\slashes\t"...)
	}
	imgData := base64.StdEncoding.EncodeToString([]byte("PNGDATA\x00\x01\x02"))
	imgLarge := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{0x41, 0x42, 0x43}, 512))

	var out []byte
	appendRaw := func(s string) { out = append(out, s...) }
	appendJSON := func(b []byte) { out = append(out, b...) }

	appendRaw(`{"model":"claude-sonnet-4-20250514","max_tokens":8192,"stream":false,`)
	appendRaw(`"system":[{"type":"text","text":"You are a careful assistant.","cache_control":{"type":"ephemeral"}}],`)
	appendRaw(`"tools":[{"name":"read_file","description":"Read a file from disk","input_schema":{"type":"object","properties":{"path":{"type":"string"},"offset":{"type":"integer"}},"required":["path"]}}],`)
	appendRaw(`"metadata":{"user_id":"benchmark-user"},"messages":[`)
	for c := 0; c < cycles; c++ {
		toolID1 := "toolu_" + strconv.Itoa(c) + "_a"
		toolID2 := "toolu_" + strconv.Itoa(c) + "_b"
		if c > 0 {
			appendRaw(",")
		}
		// 0: user string content.
		appendRaw(`{"role":"user","content":`)
		appendJSON(quote(string(longText)))
		appendRaw(`}`)
		// 1: assistant thinking + text + tool_use.
		appendRaw(`,{"role":"assistant","content":[{"type":"thinking","thinking":`)
		appendJSON(quote(string(thinkingText)))
		appendRaw(`,"signature":"sig"},{"type":"text","text":`)
		appendJSON(quote("Checking the file now.\n"))
		appendRaw(`,"cache_control":{"type":"ephemeral"}},{"type":"tool_use","id":"` + toolID1 + `","name":"read_file","input":{"path":"src/main.go","offset":0,"limit":200}}]}`)
		// 2: user tool_result string content (exact LF/CR preserved).
		appendRaw(`,{"role":"user","content":[{"type":"tool_result","tool_use_id":"` + toolID1 + `","content":`)
		appendJSON(quote(string(resultText)))
		appendRaw(`,"is_error":false}]}`)
		// 3: assistant thinking + redacted_thinking + text.
		appendRaw(`,{"role":"assistant","content":[{"type":"thinking","thinking":`)
		appendJSON(quote(string(thinkingText[:1400])))
		appendRaw(`,"signature":"sig2"},{"type":"redacted_thinking","data":"abcdef"},{"type":"text","text":`)
		appendJSON(quote("Here is the summary: \"done\"\n"))
		appendRaw(`}]}`)
		// 4: user mixed content: text, image, text.
		appendRaw(`,{"role":"user","content":[{"type":"text","text":`)
		appendJSON(quote("Please inspect this screenshot."))
		appendRaw(`},{"type":"image","source":{"type":"base64","media_type":"image/png","data":"` + imgData + `"}},{"type":"text","text":`)
		appendJSON(quote(string(longText[:900])))
		appendRaw(`}]}`)
		// 5: assistant text + tool_use.
		appendRaw(`,{"role":"assistant","content":[{"type":"text","text":`)
		appendJSON(quote("Running the next read."))
		appendRaw(`},{"type":"tool_use","id":"` + toolID2 + `","name":"read_file","input":{"path":"src/util.go","offset":10,"limit":50}}]}`)
		// 6: user tool_result block-array content with text + image.
		appendRaw(`,{"role":"user","content":[{"type":"tool_result","tool_use_id":"` + toolID2 + `","content":[{"type":"text","text":`)
		appendJSON(quote("output line\nwith newline"))
		appendRaw(`},{"type":"image","source":{"type":"base64","media_type":"image/png","data":"` + imgLarge + `"}}]}]}`)
		// 7: user text string with CRLF and unicode.
		appendRaw(`,{"role":"user","content":`)
		appendJSON(quote("trailing user text with CRLF\r\nand unicode: 你好世界\n"))
		appendRaw(`}`)
	}
	appendRaw(`]}`)
	return out
}

func BenchmarkLocateAnthropicLarge(b *testing.B) {
	body := buildAnthropicBenchLargeBody(32)
	b.SetBytes(int64(len(body)))
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_, _, _, _, err := locateAnthropic(body)
		if err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkHashAnthropicLarge(b *testing.B) {
	body := buildAnthropicBenchLargeBody(32)
	_, located, _, _, err := locateAnthropic(body)
	if err != nil {
		b.Fatal(err)
	}
	b.SetBytes(int64(len(body)))
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := hashAnthropic(located); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkParseAnthropicLarge(b *testing.B) {
	body := buildAnthropicBenchLargeBody(32)
	b.SetBytes(int64(len(body)))
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := Parse(body); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkRenderAnthropicLarge builds the request view once with view.Build
// and measures Request.Render over the full large request body.
func BenchmarkRenderAnthropicLarge(b *testing.B) {
	body := buildAnthropicBenchLargeBody(32)
	req, err := Parse(body)
	if err != nil {
		b.Fatal(err)
	}
	led, err := ledger.New(nil)
	if err != nil {
		b.Fatal(err)
	}
	v, err := view.Build(req.Hunits(), req.Tail(), led, view.NewNumbering())
	if err != nil {
		b.Fatal(err)
	}
	messages := v.RenderMessages()
	const systemText = "static system prompt"
	rendered, err := req.Render(messages, nil, systemText)
	if err != nil {
		b.Fatal(err)
	}
	if !json.Valid(rendered) {
		b.Fatal("rendered body is not valid JSON")
	}
	b.Logf("rendered %d bytes from %d-byte body, valid JSON", len(rendered), len(body))
	b.SetBytes(int64(len(body)))
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		out, err := req.Render(messages, nil, systemText)
		if err != nil {
			b.Fatal(err)
		}
		_ = out
	}
}
