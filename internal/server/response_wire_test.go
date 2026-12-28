package server

import "testing"

func TestOpenAIContentTextVariants(t *testing.T) {
	cases := []struct {
		raw  string
		want string
	}{
		{`"hello"`, "hello"},
		{`[{"type":"text","text":"a"},{"text":"b"},{"text":null},{"text":"c"},"x",{"text":"d","text":"e"}]`, "abce"},
		{`null`, ""},
		{`{"text":"ignored"}`, ""},
		{`[]`, ""},
		{`"bad`, ""},
	}
	for _, tc := range cases {
		if got := openAIContentText([]byte(tc.raw)); got != tc.want {
			t.Fatalf("openAIContentText(%s) = %q, want %q", tc.raw, got, tc.want)
		}
	}
}

func TestInspectGoogleResponseExtractsACPCalls(t *testing.T) {
	body := []byte(`{"candidates":[{"content":{"role":"model","parts":[
		{"text":"hi"},
		{"functionCall":{"name":"compress","args":{"content":"x"},"id":"call1"}},
		{"functionCall":{"name":"client_tool","args":{}}},
		{"functionCall":"bad"},
		{"functionCall":{"name":123,"args":{}}},
		{"functionCall":{"name":"compress"}}
	]}}]}`)
	content, calls, clientTool, err := (&Server{}).inspectGoogleResponse(body, func(name string) bool { return name == "compress" })
	if err != nil {
		t.Fatal(err)
	}
	if content == nil || len(content.Parts) != 6 {
		t.Fatalf("content = %#v, want 6 parts", content)
	}
	if len(calls) != 2 || calls[0].ID != "call1" || calls[0].Name != "compress" || string(calls[0].Input) != `{"content":"x"}` {
		t.Fatalf("calls = %#v", calls)
	}
	if string(calls[1].Input) != "{}" {
		t.Fatalf("missing args input = %q, want {}", calls[1].Input)
	}
	if !clientTool {
		t.Fatal("clientTool = false, want true for client function calls")
	}
}

func TestInspectGoogleResponseToleratesNonObjectContent(t *testing.T) {
	body := []byte(`{"candidates":[{"content":[]}]}`)
	content, calls, clientTool, err := (&Server{}).inspectGoogleResponse(body, func(string) bool { return true })
	if err != nil {
		t.Fatal(err)
	}
	if content == nil || len(content.Parts) != 0 || len(calls) != 0 || clientTool {
		t.Fatalf("content=%#v calls=%#v clientTool=%v", content, calls, clientTool)
	}
}

func TestGoogleStreamChunkStripsACPCalls(t *testing.T) {
	data := []byte(`{"candidates":[{"content":{"role":"model","parts":[
		{"text":"visible"},
		{"functionCall":{"name":"compress","args":{"content":"x"}}},
		{"functionCall":{"name":"client_tool","args":{}}}
	]} ,"finishReason":"STOP"}]}`)
	out, calls, clientTool, replay, tail, err := googleStreamChunk(data, func(name string) bool { return name == "compress" })
	if err != nil {
		t.Fatal(err)
	}
	if len(calls) != 1 || calls[0].Name != "compress" || !clientTool || len(replay) != 3 || !tail {
		t.Fatalf("calls=%#v clientTool=%v replay=%d tail=%v", calls, clientTool, len(replay), tail)
	}
	if len(out) == 0 {
		t.Fatal("tail chunk was not preserved")
	}
	text := string(out)
	for _, want := range []string{"visible", "client_tool"} {
		if !containsString(text, want) {
			t.Fatalf("output chunk lost %q: %s", want, text)
		}
	}
	if containsString(text, "\"compress\"") {
		t.Fatalf("output chunk still carries the ACP call: %s", text)
	}
}

func containsString(haystack, needle string) bool {
	return len(needle) == 0 || (len(haystack) >= len(needle) && indexString(haystack, needle) >= 0)
}

func indexString(haystack, needle string) int {
	for i := 0; i+len(needle) <= len(haystack); i++ {
		if haystack[i:i+len(needle)] == needle {
			return i
		}
	}
	return -1
}
