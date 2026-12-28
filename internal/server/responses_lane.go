package server

import (
	"billioncontext/internal/jsonkit"
	"bytes"
	"fmt"
	"net/http"

	"billioncontext/internal/acp"
)

const responsesUpstreamPath = "/v1/responses"

// responsesEnvelope is the subset of an upstream Responses API response the
// lane needs in order to decide whether another ACP tool round is required.
type responsesEnvelope struct {
	ID        string               `json:"id"`
	Object    string               `json:"object"`
	CreatedAt int64                `json:"created_at"`
	Model     string               `json:"model"`
	Status    string               `json:"status"`
	Output    []jsonkit.RawMessage `json:"output"`
}

// responsesEnvelopeItem is a single entry of the upstream "output" array.
type responsesEnvelopeItem struct {
	Type      string             `json:"type"`
	ID        string             `json:"id"`
	Role      string             `json:"role"`
	CallID    string             `json:"call_id"`
	Name      string             `json:"name"`
	Arguments jsonkit.RawMessage `json:"arguments"`
	Content   jsonkit.RawMessage `json:"content"`
}

type responsesContentPart struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

// recordResponsesUsage feeds one completed response envelope into the stats
// counters. Every upstream round is recorded, including rounds that only carry
// ACP function calls.
func (s *Server) recordResponsesUsage(response map[string]jsonkit.RawMessage) {
	if len(response) == 0 {
		return
	}
	s.recordUsage("responses", response["usage"])
}

// responsesOutboundTools keeps the client's tools and appends the Responses
// flavoured ACP tool definitions, skipping names that are already present.
func (s *Server) responsesOutboundTools(clientTools []jsonkit.RawMessage) ([]jsonkit.RawMessage, error) {
	acpTools := acp.ResponsesFor(noteModeFromRawTools(clientTools))
	tools := make([]jsonkit.RawMessage, 0, len(clientTools)+len(acpTools))
	seen := make(map[string]bool, len(clientTools)+len(acpTools))
	for _, raw := range clientTools {
		var tool struct {
			Name string `json:"name"`
		}
		_ = jsonkit.Unmarshal(raw, &tool)
		if tool.Name != "" {
			if isAcpToolName(tool.Name) || isRetiredACPToolName(tool.Name) {
				continue
			}
			if seen[tool.Name] {
				continue
			}
			seen[tool.Name] = true
		}
		tools = append(tools, raw)
	}
	for _, tool := range acpTools {
		var entry struct {
			Name string `json:"name"`
		}
		raw, err := jsonkit.Marshal(tool)
		if err != nil {
			return nil, err
		}
		if err := jsonkit.Unmarshal(raw, &entry); err == nil && entry.Name != "" {
			if seen[entry.Name] {
				continue
			}
			seen[entry.Name] = true
		}
		tools = append(tools, raw)
	}
	if tools == nil {
		tools = []jsonkit.RawMessage{}
	}
	return tools, nil
}

// responsesACPCalls partitions a response's output into proxy-owned function
// calls and reports whether it also carries a client-owned tool item. A round
// may mix both; when it does, the shared driver ends the turn without executing
// any ACP call, and the proxy-owned items are stripped from the relayed body.
func (s *Server) responsesACPCalls(output []jsonkit.RawMessage, isACP func(string) bool) ([]acpCall, bool) {
	calls := make([]acpCall, 0, len(output))
	clientTool := false
	for _, raw := range output {
		var item responsesEnvelopeItem
		if err := jsonkit.Unmarshal(raw, &item); err != nil {
			continue
		}
		switch item.Type {
		case "function_call":
			if !isACP(item.Name) {
				clientTool = true
				continue
			}
			callID := item.CallID
			if callID == "" {
				callID = item.ID
			}
			calls = append(calls, acpCall{ID: callID, Name: item.Name, Input: decodeResponsesArguments(item.Arguments)})
		case "custom_tool_call":
			clientTool = true
		case "message", "reasoning", "":
			// Not a tool item.
		default:
			// Every other output item is a client-owned tool item (for example
			// computer_call, web_search_call, file_search_call, mcp_call,
			// local_shell_call, image_generation_call, code_interpreter_call).
			clientTool = true
		}
	}
	return calls, clientTool
}

// stripResponsesACPCalls removes proxy-owned function_call items from a
// non-streaming response body, preserving the rest of the output.
func stripResponsesACPCalls(body []byte, isACP func(string) bool) []byte {
	var doc map[string]jsonkit.RawMessage
	if jsonkit.Unmarshal(body, &doc) != nil {
		return body
	}
	var output []jsonkit.RawMessage
	if jsonkit.Unmarshal(doc["output"], &output) != nil {
		return body
	}
	kept := make([]jsonkit.RawMessage, 0, len(output))
	changed := false
	for _, raw := range output {
		var item responsesEnvelopeItem
		if jsonkit.Unmarshal(raw, &item) == nil && item.Type == "function_call" && isACP(item.Name) {
			changed = true
			continue
		}
		kept = append(kept, raw)
	}
	if !changed {
		return body
	}
	encodedOutput, err := jsonkit.Marshal(kept)
	if err != nil {
		return body
	}
	doc["output"] = encodedOutput
	encoded, err := jsonkit.Marshal(doc)
	if err != nil {
		return body
	}
	return encoded
}

// decodeResponsesArguments unwraps the JSON-encoded argument string carried by
// Responses function_call items into the raw JSON object executeTool expects.
func decodeResponsesArguments(raw jsonkit.RawMessage) jsonkit.RawMessage {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return jsonkit.RawMessage("{}")
	}
	var text string
	if err := jsonkit.Unmarshal(trimmed, &text); err == nil {
		arguments := bytes.TrimSpace([]byte(text))
		if len(arguments) > 0 && arguments[0] == '{' && jsonkit.Valid(arguments) {
			return jsonkit.RawMessage(arguments)
		}
		return jsonkit.RawMessage("{}")
	}
	if len(trimmed) > 0 && trimmed[0] == '{' && jsonkit.Valid(trimmed) {
		return jsonkit.RawMessage(trimmed)
	}
	return jsonkit.RawMessage("{}")
}

type responsesSSE struct {
	w        http.ResponseWriter
	flusher  http.Flusher
	sequence int
}

func (s *responsesSSE) send(event string, payload map[string]any) {
	payload["sequence_number"] = s.sequence
	s.sequence++
	data, err := jsonkit.MarshalNoEscapeHTML(payload)
	if err != nil {
		return
	}
	_, _ = fmt.Fprintf(s.w, "event: %s\ndata: %s\n\n", event, data)
	if s.flusher != nil {
		s.flusher.Flush()
	}
}

func responsesMessageAddedItem(raw jsonkit.RawMessage) jsonkit.RawMessage {
	var object map[string]jsonkit.RawMessage
	if err := jsonkit.Unmarshal(raw, &object); err != nil {
		return raw
	}
	if content, ok := object["content"]; ok {
		var parts []map[string]jsonkit.RawMessage
		if err := jsonkit.Unmarshal(content, &parts); err == nil && len(parts) > 0 {
			for _, part := range parts {
				if _, exists := part["text"]; exists {
					part["text"] = jsonkit.RawMessage(`""`)
				}
			}
			if encoded, err := jsonkit.Marshal(parts); err == nil {
				object["content"] = encoded
			}
		}
	}
	object["status"] = jsonkit.RawMessage(`"in_progress"`)
	encoded, err := jsonkit.Marshal(object)
	if err != nil {
		return raw
	}
	return encoded
}

func responsesFunctionCallAddedItem(raw jsonkit.RawMessage) jsonkit.RawMessage {
	var object map[string]jsonkit.RawMessage
	if err := jsonkit.Unmarshal(raw, &object); err != nil {
		return raw
	}
	object["arguments"] = jsonkit.RawMessage(`""`)
	encoded, err := jsonkit.Marshal(object)
	if err != nil {
		return raw
	}
	return encoded
}

func mustRawJSON(value any) jsonkit.RawMessage {
	data, err := jsonkit.Marshal(value)
	if err != nil {
		return jsonkit.RawMessage("null")
	}
	return data
}
