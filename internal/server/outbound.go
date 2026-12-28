package server

import (
	"billioncontext/internal/jsonkit"

	"billioncontext/internal/acp"
)

func isAcpToolName(name string) bool {
	return acp.IsTool(name)
}

// retiredACPToolNames are proxy-owned names from earlier releases. A host that
// still carries them in its tool table must not leak them upstream: the proxy
// no longer executes them, so a call would fall through to the host, which has
// no executor for it.
var retiredACPToolNames = map[string]bool{
	"acp_status":              true,
	"acp_cache":               true,
	"acp_retrieve":            true,
	"acp_read_original_image": true,
	"absorb":                  true,
	"acp_rule":                true,
	"acp_retire":              true,
	"acp_restore":             true,
	"acp_rewrite":             true,
}

// isRetiredACPToolName reports a proxy-owned name this build no longer serves.
func isRetiredACPToolName(name string) bool {
	return retiredACPToolNames[name]
}

// noteModeFromRawTools resolves the calling-convention note mode from a raw
// client tool table (Anthropic/Responses flat names, Google nested decls).
func noteModeFromRawTools(tools []jsonkit.RawMessage) string {
	names := make([]string, 0, len(tools))
	for _, raw := range tools {
		var tool struct {
			Name     string `json:"name"`
			Function struct {
				Name string `json:"name"`
			} `json:"function"`
			FunctionDeclarations []struct {
				Name string `json:"name"`
			} `json:"functionDeclarations"`
		}
		if err := jsonkit.Unmarshal(raw, &tool); err != nil {
			continue
		}
		if tool.Name != "" {
			names = append(names, tool.Name)
		}
		if tool.Function.Name != "" {
			names = append(names, tool.Function.Name)
		}
		for _, decl := range tool.FunctionDeclarations {
			names = append(names, decl.Name)
		}
	}
	return acp.NoteMode(names)
}

func (s *Server) outboundTools(clientTools []jsonkit.RawMessage) ([]jsonkit.RawMessage, error) {
	acpTools := acp.AnthropicFor(noteModeFromRawTools(clientTools))
	seen := make(map[string]struct{}, len(clientTools)+len(acpTools))
	out := make([]jsonkit.RawMessage, 0, len(clientTools)+len(acpTools)+1)
	for _, raw := range clientTools {
		var tool struct {
			Name string `json:"name"`
		}
		if err := jsonkit.Unmarshal(raw, &tool); err != nil {
			out = append(out, raw)
			continue
		}
		if isAcpToolName(tool.Name) || isRetiredACPToolName(tool.Name) {
			continue
		}
		seen[tool.Name] = struct{}{}
		out = append(out, raw)
	}
	for _, tool := range acpTools {
		encoded, err := jsonkit.Marshal(tool)
		if err != nil {
			return nil, err
		}
		var parsed struct {
			Name string `json:"name"`
		}
		if err := jsonkit.Unmarshal(encoded, &parsed); err != nil {
			return nil, err
		}
		if _, ok := seen[parsed.Name]; ok {
			continue
		}
		seen[parsed.Name] = struct{}{}
		out = append(out, encoded)
	}
	return out, nil
}
