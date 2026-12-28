package responses

import (
	"encoding/base64"
	"fmt"
	"strings"
	"testing"

	"billioncontext/internal/pipeline/ledger"
	"billioncontext/internal/pipeline/protocol"
	"billioncontext/internal/pipeline/view"
)

// responsesBenchBody builds a representative large /v1/responses request:
// many input items with mixed message content (text/image/file), reasoning,
// function_call/custom_tool_call and their outputs.
func responsesBenchBody() []byte {
	imgB64 := base64.StdEncoding.EncodeToString([]byte("benchmark-image-bytes"))
	dataURL := "data:image/png;base64," + imgB64
	fileB64 := base64.StdEncoding.EncodeToString([]byte("benchmark-file-bytes"))
	longText := strings.Repeat("The quick brown fox jumps over the lazy dog. ", 8)
	var b strings.Builder
	b.WriteString(`{"model":"gpt-4.1","instructions":"benchmark instructions","temperature":0.5,"tools":[{"type":"function","name":"f"}],"input":[`)
	first := true
	sep := func() {
		if !first {
			b.WriteByte(',')
		}
		first = false
	}
	for i := 0; i < 40; i++ {
		// message with mixed content array
		sep()
		fmt.Fprintf(&b, `{"type":"message","role":"%s","content":[{"type":"input_text","text":%q},{"type":"output_text","text":%q},{"type":"input_image","image_url":%q,"detail":"high"},{"type":"input_image","image_url":%q},{"type":"input_file","file_id":"file-%d","filename":"a.txt"},{"type":"refusal","refusal":"no"}]}`,
			[]string{"user", "assistant"}[i%2], longText, longText, dataURL, "https://example.test/img.png", i)
		// message with string content
		sep()
		fmt.Fprintf(&b, `{"type":"message","role":"user","content":%q}`, longText)
		// reasoning
		sep()
		b.WriteString(`{"type":"reasoning","summary":[{"type":"summary_text","text":"reasoning"}]}`)
		// function call
		sep()
		fmt.Fprintf(&b, `{"type":"function_call","call_id":"call-%d","name":"lookup","arguments":{"query":%q,"nested":{"a":[1,2,3],"b":true}}}`, i, longText)
		// function call output with array content
		sep()
		fmt.Fprintf(&b, `{"type":"function_call_output","call_id":"call-%d","output":[{"type":"input_text","text":%q},{"type":"input_image","image_url":%q}]}`, i, longText, dataURL)
		// custom call
		sep()
		fmt.Fprintf(&b, `{"type":"custom_tool_call","call_id":"custom-%d","name":"shell","input":%q}`, i, longText)
		// custom output as object
		sep()
		fmt.Fprintf(&b, `{"type":"custom_tool_call_output","call_id":"custom-%d","output":{"type":"input_text","text":%q}}`, i, longText)
		// second, uniquely-paired function call with a string output
		sep()
		fmt.Fprintf(&b, `{"type":"function_call","call_id":"call-str-%d","name":"lookup","arguments":{"query":%q}}`, i, longText)
		sep()
		fmt.Fprintf(&b, `{"type":"function_call_output","call_id":"call-str-%d","output":%q}`, i, longText)
		// file data content part
		sep()
		fmt.Fprintf(&b, `{"type":"message","role":"user","content":[{"type":"input_file","file_data":%q,"filename":"f.bin"}]}`, fileB64)
	}
	b.WriteString(`],"stream":false}`)
	return []byte(b.String())
}

func BenchmarkResponsesLocate(b *testing.B) {
	body := responsesBenchBody()
	b.ReportAllocs()
	b.SetBytes(int64(len(body)))
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		fields, items, _, err := locateResponses(body)
		if err != nil {
			b.Fatal(err)
		}
		if len(fields) == 0 || len(items) == 0 {
			b.Fatal("empty")
		}
	}
}

func BenchmarkResponsesHash(b *testing.B) {
	body := responsesBenchBody()
	_, items, _, err := locateResponses(body)
	if err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	b.SetBytes(int64(len(body)))
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		blocks, err := hashResponses(items)
		if err != nil {
			b.Fatal(err)
		}
		if len(blocks) == 0 {
			b.Fatal("empty")
		}
	}
}

// responsesBenchRequest parses responsesBenchBody and builds its view once so
// the render benchmarks measure only view.Build / Request.Render.
func responsesBenchRequest(b *testing.B) (*Request, []protocol.RenderMessage, []protocol.RenderMessage, string) {
	b.Helper()
	body := responsesBenchBody()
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
	b.ReportMetric(float64(len(body)), "body-bytes")
	b.ReportMetric(float64(len(v.Elements)), "elements")
	return req, v.RenderMessages(), nil, ""
}

func BenchmarkResponsesViewBuild(b *testing.B) {
	body := responsesBenchBody()
	req, err := Parse(body)
	if err != nil {
		b.Fatal(err)
	}
	led, err := ledger.New(nil)
	if err != nil {
		b.Fatal(err)
	}
	b.ReportMetric(float64(len(body)), "body-bytes")
	b.ReportMetric(float64(len(req.Hunits())), "hunits")
	b.SetBytes(int64(len(body)))
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		v, err := view.Build(req.Hunits(), req.Tail(), led, view.NewNumbering())
		if err != nil {
			b.Fatal(err)
		}
		if len(v.Elements) == 0 {
			b.Fatal("empty view")
		}
	}
}

func BenchmarkResponsesRender(b *testing.B) {
	req, messages, appendix, systemText := responsesBenchRequest(b)
	b.SetBytes(int64(len(req.body)))
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		out, err := req.Render(messages, appendix, systemText)
		if err != nil {
			b.Fatal(err)
		}
		if len(out) == 0 {
			b.Fatal("empty render")
		}
	}
}
