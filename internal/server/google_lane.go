package server

import (
	"billioncontext/internal/jsonkit"
	"bytes"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"billioncontext/internal/acp"
)

// recordGoogleUsage feeds one completed Gemini response into the stats.
func (s *Server) recordGoogleUsage(body []byte) {
	if len(body) == 0 {
		return
	}
	var payload map[string]jsonkit.RawMessage
	if err := jsonkit.Unmarshal(body, &payload); err != nil {
		return
	}
	s.recordUsage("google", payload["usageMetadata"])
}

// googleOutboundTools preserves the client's declared tools and appends the
// Google ACP function declarations as one extra tool object.
func (s *Server) googleOutboundTools(raw jsonkit.RawMessage) (jsonkit.RawMessage, error) {
	tools := make([]jsonkit.RawMessage, 0, 2)
	var clientTools []jsonkit.RawMessage
	if len(bytes.TrimSpace(raw)) > 0 {
		if err := jsonkit.Unmarshal(raw, &clientTools); err != nil {
			return nil, fmt.Errorf("decode client tools: %w", err)
		}
		for _, tool := range clientTools {
			trimmed := bytes.TrimSpace(tool)
			if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
				continue
			}
			filtered, keep := stripRetiredGoogleDeclarations(tool)
			if !keep {
				continue
			}
			tools = append(tools, filtered)
		}
	}
	declarations := acp.GoogleFor(noteModeFromRawTools(clientTools))
	acp, err := jsonkit.Marshal(map[string]any{"functionDeclarations": declarations})
	if err != nil {
		return nil, err
	}
	tools = append(tools, acp)
	return jsonkit.Marshal(tools)
}

// stripRetiredGoogleDeclarations removes retired proxy-owned names from one
// client tool object. keep is false when the object held nothing else.
func stripRetiredGoogleDeclarations(raw jsonkit.RawMessage) (jsonkit.RawMessage, bool) {
	var entry map[string]jsonkit.RawMessage
	if err := jsonkit.Unmarshal(raw, &entry); err != nil {
		return raw, true
	}
	declsRaw, ok := entry["functionDeclarations"]
	if !ok {
		return raw, true
	}
	var declarations []jsonkit.RawMessage
	if err := jsonkit.Unmarshal(declsRaw, &declarations); err != nil {
		return raw, true
	}
	kept := make([]jsonkit.RawMessage, 0, len(declarations))
	changed := false
	for _, declaration := range declarations {
		var header struct {
			Name string `json:"name"`
		}
		_ = jsonkit.Unmarshal(declaration, &header)
		if isRetiredACPToolName(header.Name) {
			changed = true
			continue
		}
		kept = append(kept, declaration)
	}
	if !changed {
		return raw, true
	}
	if len(kept) == 0 {
		return nil, false
	}
	encoded, err := jsonkit.Marshal(kept)
	if err != nil {
		return raw, true
	}
	entry["functionDeclarations"] = encoded
	out, err := jsonkit.Marshal(entry)
	if err != nil {
		return raw, true
	}
	return out, true
}

// googleResponseContent is the subset of a Gemini response that the lane
// needs for tool-loop decisions.
type googleResponseContent struct {
	Candidates []struct {
		Content *googleUpstreamContent `json:"content"`
	} `json:"candidates"`
}

// inspectGoogleResponse extracts the first candidate's content and the ACP
// calls it contains. clientTool reports a function call the lane must not
// execute locally; both kinds may appear in one response.
func (s *Server) inspectGoogleResponse(body []byte, isACP func(string) bool) (*googleUpstreamContent, []acpCall, bool, error) {
	var parsed googleResponseContent
	if err := jsonkit.Unmarshal(body, &parsed); err != nil {
		return nil, nil, false, err
	}
	if len(parsed.Candidates) == 0 || parsed.Candidates[0].Content == nil {
		return nil, nil, false, nil
	}
	content := parsed.Candidates[0].Content
	calls := make([]acpCall, 0)
	clientTool := false
	for _, part := range content.Parts {
		if part.FunctionCall == nil {
			continue
		}
		name := ""
		if part.FunctionCall.Name != nil {
			name = *part.FunctionCall.Name
		}
		if name == "" || !isACP(name) {
			clientTool = true
			continue
		}
		input := part.FunctionCall.Args
		if len(bytes.TrimSpace(input)) == 0 {
			input = jsonkit.RawMessage("{}")
		}
		id := ""
		if part.FunctionCall.ID != nil {
			id = *part.FunctionCall.ID
		}
		calls = append(calls, acpCall{ID: id, Name: name, Input: input})
	}
	return content, calls, clientTool, nil
}

// stripGoogleACPParts removes proxy-owned function calls from a non-streaming
// Gemini response body, preserving the rest of the candidate.
func stripGoogleACPParts(body []byte, isACP func(string) bool) []byte {
	var doc map[string]jsonkit.RawMessage
	if jsonkit.Unmarshal(body, &doc) != nil {
		return body
	}
	var candidates []map[string]jsonkit.RawMessage
	if jsonkit.Unmarshal(doc["candidates"], &candidates) != nil || len(candidates) == 0 {
		return body
	}
	var content map[string]jsonkit.RawMessage
	if jsonkit.Unmarshal(candidates[0]["content"], &content) != nil {
		return body
	}
	var parts []map[string]jsonkit.RawMessage
	if jsonkit.Unmarshal(content["parts"], &parts) != nil {
		return body
	}
	kept := make([]map[string]jsonkit.RawMessage, 0, len(parts))
	changed := false
	for _, part := range parts {
		var call map[string]jsonkit.RawMessage
		if jsonkit.Unmarshal(part["functionCall"], &call) == nil {
			var name string
			_ = jsonkit.Unmarshal(call["name"], &name)
			if isACP(name) {
				changed = true
				continue
			}
		}
		kept = append(kept, part)
	}
	if !changed {
		return body
	}
	encodedParts, err := jsonkit.Marshal(kept)
	if err != nil {
		return body
	}
	content["parts"] = encodedParts
	encodedContent, err := jsonkit.Marshal(content)
	if err != nil {
		return body
	}
	candidates[0]["content"] = encodedContent
	encodedCandidates, err := jsonkit.Marshal(candidates)
	if err != nil {
		return body
	}
	doc["candidates"] = encodedCandidates
	encoded, err := jsonkit.Marshal(doc)
	if err != nil {
		return body
	}
	return encoded
}

// googleLimitResponse builds a synthetic Gemini response for the round limit.
func googleLimitResponse(rounds int) ([]byte, error) {
	text := fmt.Sprintf("The compression loop reached its %d-round limit before the model stopped requesting ACP tools. No further tool calls were executed; the conversation state has been saved. Continue with your current task.", rounds)
	return jsonkit.Marshal(map[string]any{
		"candidates": []any{
			map[string]any{
				"content": map[string]any{
					"role":  "model",
					"parts": []any{map[string]any{"text": text}},
				},
				"finishReason": "STOP",
				"index":        0,
			},
		},
	})
}

// googleUpstreamPath maps the streaming entrypoint onto its non-streaming
// counterpart. The query string is preserved by postUpstreamPath.
func googleUpstreamPath(path string) string {
	return strings.Replace(path, ":streamGenerateContent", ":generateContent", 1)
}

// googleUpstreamQuery strips alt=sse from the client query. The lane always
// asks the non-streaming endpoint for one JSON body, and Gemini would otherwise
// honor alt=sse and answer with SSE even on :generateContent. Other parameters
// (notably key) are preserved.
func googleUpstreamQuery(values url.Values) string {
	cloned := make(url.Values, len(values))
	for key, value := range values {
		if key == "alt" {
			continue
		}
		cloned[key] = append([]string(nil), value...)
	}
	return cloned.Encode()
}

// googleClientStreams reports whether the client expects a synthesized stream.
func googleClientStreams(r *http.Request) bool {
	if strings.Contains(r.URL.Path, ":streamGenerateContent") {
		return true
	}
	return strings.EqualFold(r.URL.Query().Get("alt"), "sse")
}
