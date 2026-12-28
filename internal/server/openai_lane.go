package server

import (
	"billioncontext/internal/jsonkit"
	"bytes"
	"strings"
	"time"
)

// openAIChatPath is the upstream path for OpenAI Chat Completions.
const openAIChatPath = "/v1/chat/completions"

// openAIUpstreamFunction is the function payload of a tool call.
type openAIUpstreamFunction struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

// openAIUpstreamToolCall is one tool call returned by the upstream model.
type openAIUpstreamToolCall struct {
	ID       string                 `json:"id"`
	Type     string                 `json:"type"`
	Function openAIUpstreamFunction `json:"function"`
}

// openAIUpstreamFunctionCall is the legacy single-function-call field.
type openAIUpstreamFunctionCall struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

// openAIUpstreamMessage is choices[0].message.
type openAIUpstreamMessage struct {
	Role             string                      `json:"role"`
	Content          jsonkit.RawMessage          `json:"content"`
	ReasoningContent *string                     `json:"reasoning_content"`
	ToolCalls        []openAIUpstreamToolCall    `json:"tool_calls"`
	FunctionCall     *openAIUpstreamFunctionCall `json:"function_call"`
}

// openAIUpstreamChoice is one entry of the upstream choices array.
type openAIUpstreamChoice struct {
	Index        int                   `json:"index"`
	Message      openAIUpstreamMessage `json:"message"`
	FinishReason string                `json:"finish_reason"`
}

// openAIUpstreamResponse is a non-streaming chat completion response.
type openAIUpstreamResponse struct {
	ID      string                 `json:"id"`
	Object  string                 `json:"object"`
	Created int64                  `json:"created"`
	Model   string                 `json:"model"`
	Choices []openAIUpstreamChoice `json:"choices"`
	Usage   jsonkit.RawMessage     `json:"usage"`
}

func openAIContentText(raw jsonkit.RawMessage) string {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return ""
	}
	doc, err := jsonkit.ParseBytes(trimmed)
	if err != nil {
		return ""
	}
	switch doc.Kind {
	case jsonkit.KindString:
		var text string
		if jsonkit.Unmarshal(trimmed, &text) != nil {
			return ""
		}
		return text
	case jsonkit.KindArray:
		var b strings.Builder
		for _, item := range doc.Array {
			if item.Kind != jsonkit.KindObject {
				continue
			}
			var text *string
			for _, field := range item.Object {
				if field.Key != "text" {
					continue
				}
				text = nil
				if field.Value.Kind != jsonkit.KindString {
					continue
				}
				var decoded string
				if jsonkit.BindValue(trimmed, field.Value, &decoded, false) == nil {
					text = &decoded
				}
			}
			if text != nil {
				b.WriteString(*text)
			}
		}
		return b.String()
	default:
		return ""
	}
}

// openAIToolCallSplit partitions one response's calls into proxy-owned ACP
// calls and reports whether the message also carries a client-owned call. If a
// round mixes both, it ends the turn without executing any ACP call: the proxy
// calls are stripped from the response and the client call is handed back to
// the host.
func openAIToolCallSplit(message openAIUpstreamMessage, isACP func(string) bool) ([]acpCall, bool) {
	calls := make([]acpCall, 0, len(message.ToolCalls)+1)
	clientTool := false
	for _, call := range message.ToolCalls {
		if !isACP(call.Function.Name) {
			clientTool = true
			continue
		}
		calls = append(calls, acpCall{
			ID:    call.ID,
			Name:  call.Function.Name,
			Input: openAIArguments(call.Function.Arguments),
		})
	}
	if message.FunctionCall != nil {
		if isACP(message.FunctionCall.Name) {
			calls = append(calls, acpCall{Name: message.FunctionCall.Name, Input: openAIArguments(message.FunctionCall.Arguments)})
		} else {
			clientTool = true
		}
	}
	return calls, clientTool
}

// stripOpenAIAcpToolCalls removes proxy-owned tool calls from a non-streaming
// chat completion body, preserving every other field.
func stripOpenAIAcpToolCalls(body []byte, isACP func(string) bool) []byte {
	var doc map[string]jsonkit.RawMessage
	if jsonkit.Unmarshal(body, &doc) != nil {
		return body
	}
	var choices []map[string]jsonkit.RawMessage
	if jsonkit.Unmarshal(doc["choices"], &choices) != nil || len(choices) == 0 {
		return body
	}
	var message map[string]jsonkit.RawMessage
	if jsonkit.Unmarshal(choices[0]["message"], &message) != nil {
		return body
	}
	changed := false
	if raw, ok := message["tool_calls"]; ok {
		var calls []map[string]jsonkit.RawMessage
		if jsonkit.Unmarshal(raw, &calls) == nil {
			kept := make([]map[string]jsonkit.RawMessage, 0, len(calls))
			for _, call := range calls {
				var function map[string]jsonkit.RawMessage
				_ = jsonkit.Unmarshal(call["function"], &function)
				var name string
				_ = jsonkit.Unmarshal(function["name"], &name)
				if isACP(name) {
					changed = true
					continue
				}
				kept = append(kept, call)
			}
			if changed {
				if len(kept) == 0 {
					delete(message, "tool_calls")
				} else if encoded, err := jsonkit.Marshal(kept); err == nil {
					message["tool_calls"] = encoded
				}
			}
		}
	}
	if raw, ok := message["function_call"]; ok {
		var function map[string]jsonkit.RawMessage
		_ = jsonkit.Unmarshal(raw, &function)
		var name string
		_ = jsonkit.Unmarshal(function["name"], &name)
		if isACP(name) {
			delete(message, "function_call")
			changed = true
		}
	}
	if !changed {
		return body
	}
	encodedMessage, err := jsonkit.Marshal(message)
	if err != nil {
		return body
	}
	choices[0]["message"] = encodedMessage
	encodedChoices, err := jsonkit.Marshal(choices)
	if err != nil {
		return body
	}
	doc["choices"] = encodedChoices
	encoded, err := jsonkit.Marshal(doc)
	if err != nil {
		return body
	}
	return encoded
}

func openAIArguments(raw string) jsonkit.RawMessage {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		trimmed = "{}"
	}
	return jsonkit.RawMessage(trimmed)
}

func openAILoopLimitBody(parsed openAIUpstreamResponse, fallbackModel, text string) ([]byte, error) {
	model := parsed.Model
	if model == "" {
		model = fallbackModel
	}
	return jsonkit.Marshal(map[string]any{
		"id":      "chatcmpl-loop-limit",
		"object":  "chat.completion",
		"created": time.Now().Unix(),
		"model":   model,
		"choices": []any{map[string]any{
			"index": 0,
			"message": map[string]any{
				"role":    "assistant",
				"content": text,
			},
			"finish_reason": "stop",
		}},
	})
}
