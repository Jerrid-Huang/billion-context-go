package google

import (
	"bytes"
	"encoding/base64"
	"fmt"
	"strings"
	"testing"

	"billioncontext/internal/jsonkit"
	"billioncontext/internal/pipeline/ledger"
	"billioncontext/internal/pipeline/view"
)

// benchGoogleBody builds a representative large Gemini request: many contents
// with plain/thought text, function calls/results, and inline/file media parts.
func benchGoogleBody() []byte {
	rawImage := bytes.Repeat([]byte{0x89, 'P', 'N', 'G', 0x0d, 0x0a, 0x1a, 0x0a, 0x01, 0x02, 0x03, 0x04}, 512) // 6 KiB
	imageB64 := base64.StdEncoding.EncodeToString(rawImage)
	text1k := strings.Repeat("lorem ipsum dolor sit amet consectetur adipiscing elit ", 20)
	text512 := strings.Repeat("reasoning trace step ", 25)

	var b bytes.Buffer
	b.WriteString(`{"systemInstruction":{"parts":[{"text":"system prompt"}]},"contents":[`)
	const pairs = 50
	for i := 0; i < pairs; i++ {
		if i > 0 {
			b.WriteByte(',')
		}
		// model content: thought reasoning + text + functionCall
		b.WriteString(`{"role":"model","parts":[`)
		fmt.Fprintf(&b, `{"text":%q,"thought":true},`, text512)
		fmt.Fprintf(&b, `{"text":%q},`, text1k)
		fmt.Fprintf(&b, `{"functionCall":{"name":"lookup_%d","args":{"query":%q,"limit":%d},"id":"call_%d"}}`, i, text1k[:200], i, i)
		b.WriteString(`]},`)
		// user content: functionResponse (response + text/media parts), text,
		// inline media, file media, and one bare string part.
		b.WriteString(`{"role":"user","parts":[`)
		fmt.Fprintf(&b, `{"functionResponse":{"name":"lookup_%d","id":"call_%d","response":{"ok":true,"output":%q},"parts":[`, i, i, text1k[:300])
		b.WriteString(`{"text":"function result note"},`)
		fmt.Fprintf(&b, `{"inlineData":{"mimeType":"image/png","data":%q}},`, imageB64)
		fmt.Fprintf(&b, `{"fileData":{"mimeType":"image/png","fileUri":"https://example.com/image_%d.png"}}`, i)
		b.WriteString(`]}},`)
		fmt.Fprintf(&b, `{"text":%q},`, text1k)
		fmt.Fprintf(&b, `{"inlineData":{"mimeType":"image/png","data":%q}},`, imageB64)
		fmt.Fprintf(&b, `{"fileData":{"mimeType":"image/png","fileUri":"https://example.com/upload_%d.png"}}`, i)
		if i%5 == 0 {
			b.WriteString(`,"bare string part"`)
		}
		b.WriteString(`]}`)
	}
	b.WriteString(`]}`)
	return b.Bytes()
}

func BenchmarkLocateGoogle(b *testing.B) {
	body := benchGoogleBody()
	b.SetBytes(int64(len(body)))
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, _, _, _, err := locateGoogle(body); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkHashGoogle(b *testing.B) {
	body := benchGoogleBody()
	_, located, _, _, err := locateGoogle(body)
	if err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := hashGoogle(located); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkParseGoogle(b *testing.B) {
	body := benchGoogleBody()
	b.SetBytes(int64(len(body)))
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := Parse(body); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkRenderGoogle(b *testing.B) {
	body := benchGoogleBody()
	req, err := Parse(body)
	if err != nil {
		b.Fatal(err)
	}
	led, err := ledger.New(nil)
	if err != nil {
		b.Fatal(err)
	}
	v, err := view.Build(req.Hunits(), req.Tail(), led, nil)
	if err != nil {
		b.Fatal(err)
	}
	messages := v.RenderMessages()
	out, err := req.Render(messages, nil, "")
	if err != nil {
		b.Fatal(err)
	}
	if !jsonkit.Valid(out) {
		b.Fatal("rendered JSON is invalid")
	}
	b.SetBytes(int64(len(body)))
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := req.Render(messages, nil, ""); err != nil {
			b.Fatal(err)
		}
	}
}
