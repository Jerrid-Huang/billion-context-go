package openai

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"strconv"
	"strings"
	"testing"
)

// buildOpenAIBenchBody builds a representative large Chat Completions request
// with long text/reasoning, tool calls and tool results, images, and CRLF.
func buildOpenAIBenchBody(cycles int) []byte {
	quote := func(s string) string {
		b, err := json.Marshal(s)
		if err != nil {
			panic(err)
		}
		return string(b)
	}
	longText := strings.Repeat("the quick brown fox jumps over the lazy dog; ", 100)
	thinkingText := strings.Repeat("weighing the options before answering: ", 60)
	resultText := strings.Repeat("line one of tool output\nline two with \"quotes\" and \\slashes\t", 55)
	imgData := base64.StdEncoding.EncodeToString([]byte("PNGDATA\x00\x01\x02"))
	imgLarge := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{0x41, 0x42, 0x43}, 512))

	var b strings.Builder
	b.WriteString(`{"model":"gpt-4.1","temperature":0.5,"stream":false,"tools":[{"type":"function","function":{"name":"read_file","description":"Read a file"}}],"messages":[`)
	for c := 0; c < cycles; c++ {
		if c > 0 {
			b.WriteByte(',')
		}
		id := "call_" + strconv.Itoa(c)
		b.WriteString(`{"role":"user","content":`)
		b.WriteString(quote(longText))
		b.WriteString(`},{"role":"assistant","reasoning_content":`)
		b.WriteString(quote(thinkingText))
		b.WriteString(`,"content":`)
		b.WriteString(quote("Checking the file now.\n"))
		b.WriteString(`,"tool_calls":[{"id":"` + id + `","type":"function","function":{"name":"read_file","arguments":"{\"path\":\"src/main.go\",\"offset\":0,\"nested\":{\"a\":[1,2,3],\"b\":true}}"}}]}`)
		b.WriteString(`},{"role":"tool","tool_call_id":"` + id + `","content":[{"type":"text","text":`)
		b.WriteString(quote(resultText))
		b.WriteString(`},{"type":"image_url","image_url":{"url":"data:image/png;base64,` + imgData + `"}}]}`)
		b.WriteString(`},{"role":"user","content":[{"type":"text","text":`)
		b.WriteString(quote("Please inspect this screenshot."))
		b.WriteString(`},{"type":"image_url","image_url":{"url":"data:image/png;base64,` + imgLarge + `"}},{"type":"text","text":`)
		b.WriteString(quote(longText[:900]))
		b.WriteString(`}]},{"role":"assistant","reasoning_content":`)
		b.WriteString(quote(thinkingText[:1400]))
		b.WriteString(`,"content":`)
		b.WriteString(quote("Here is the summary: \"done\"\n"))
		b.WriteString(`},{"role":"user","content":`)
		b.WriteString(quote("trailing user text with CRLF\r\nand unicode: 你好世界\n"))
		b.WriteString(`}`)
	}
	b.WriteString(`]}`)
	return []byte(b.String())
}

func BenchmarkLocateOpenAI(b *testing.B) {
	body := buildOpenAIBenchBody(32)
	b.SetBytes(int64(len(body)))
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, _, err := locateOpenAI(body); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkHashOpenAI(b *testing.B) {
	body := buildOpenAIBenchBody(32)
	_, located, err := locateOpenAI(body)
	if err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := hashOpenAI(located); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkParseOpenAI(b *testing.B) {
	body := buildOpenAIBenchBody(32)
	b.SetBytes(int64(len(body)))
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := Parse(body); err != nil {
			b.Fatal(err)
		}
	}
}
