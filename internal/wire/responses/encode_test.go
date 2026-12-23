package responses

import (
	"encoding/json"
	"testing"

	"billioncontext/internal/jsonkit"
)

func TestEncodeRequestBodyOmitToolsWhenNil(t *testing.T) {
	raw := map[string]jsonkit.RawMessage{
		"model": jsonkit.RawMessage(`"test"`),
		"tools": jsonkit.RawMessage(`[{"type":"function","name":"x"}]`),
	}
	input := jsonkit.RawMessage(`[]`)
	body, err := EncodeRequestBody(raw, input, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	var parsed map[string]jsonkit.RawMessage
	if err := json.Unmarshal(body, &parsed); err != nil {
		t.Fatal(err)
	}
	if tools, ok := parsed["tools"]; ok {
		t.Fatalf("nil tools must remove tools from body, got %s", tools)
	}

	body, err = EncodeRequestBody(raw, input, []jsonkit.RawMessage{jsonkit.RawMessage(`{"type":"function","name":"y"}`)}, false)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		t.Fatal(err)
	}
	if got := string(parsed["tools"]); got != `[{"type":"function","name":"y"}]` {
		t.Fatalf("tools = %s", got)
	}
}
