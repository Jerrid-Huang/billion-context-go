package server

import (
	"billioncontext/internal/jsonkit"
	"fmt"
	"strings"
	"unicode/utf8"

	"billioncontext/internal/core"
	"billioncontext/internal/wire/responses"
)

// renderResponsesItems rebuilds the Responses input array exactly as the normal
// lane does: preamble items first, then the projected messages, then the
// developer/system message when the proxy is injecting its prompt.
func (s *Server) renderResponsesItems(turn *preparedTurn, projection responses.ResponsesProjection) ([]jsonkit.RawMessage, error) {
	items := make([]jsonkit.RawMessage, 0, len(projection.Preamble)+len(turn.Messages)+2)
	for _, item := range projection.Preamble {
		raw, err := jsonkit.Marshal(item)
		if err != nil {
			continue
		}
		items = append(items, raw)
	}
	for _, item := range responses.CoreToResponses(turn.Messages, projection.CustomToolCallIDs) {
		raw, err := jsonkit.Marshal(item)
		if err != nil {
			return nil, err
		}
		items = append(items, raw)
	}

	devParts := make([]string, 0, len(projection.SystemParts)+1)
	if strings.TrimSpace(turn.System) != "" {
		devParts = append(devParts, turn.System+SystemBoundaryNote)
	}
	devParts = append(devParts, projection.SystemParts...)
	if devContent := strings.Join(devParts, "\n\n---\n\n"); strings.TrimSpace(devContent) != "" {
		role := projection.HeadRole
		if role == "" {
			role = "developer"
		}
		injected := responses.InjectResponsesDeveloperMessage(responsesItemsJSON(items), devContent, role)
		rebuilt := make([]jsonkit.RawMessage, 0, len(injected))
		for _, item := range injected {
			raw, err := jsonkit.Marshal(item)
			if err != nil {
				return nil, err
			}
			rebuilt = append(rebuilt, raw)
		}
		items = rebuilt
	}
	return items, nil
}

// safeResponsesPrefix avoids ending inside a run of consecutive user messages:
// CoreToResponses merges such a run into one input item, so a truncated run
// would change the bytes of an item the normal request sends whole.
func safeResponsesPrefix(messages []core.CoreMessage, start, count, max int) int {
	count = safeMessagePrefix(messages, start, count, max)
	for count > start && count < len(messages) && messages[count-1].Role == core.RoleUser && messages[count].Role == core.RoleUser {
		count--
	}
	return count
}

func responsesProbeInstruction(feedback string) string {
	instruction := openAIOverflowInstruction
	if feedback != "" {
		instruction += "\n\nThe previous compression attempt was rejected: " + feedback + "\nReturn only valid, fully visible ranges."
	}
	return instruction
}

func responsesUserMessage(text string) jsonkit.RawMessage {
	raw, err := jsonkit.Marshal(map[string]any{"type": "message", "role": "user", "content": text})
	if err != nil {
		return jsonkit.RawMessage("{\"type\":\"message\",\"role\":\"user\",\"content\":\"\"}")
	}
	return raw
}

// buildResponsesProbe keeps the normal preamble/developer prefix and rendered
// messages byte-for-byte, then appends the compression-only instruction at the
// end. Tools are removed so the probe cannot execute anything.
func (s *Server) buildResponsesProbe(rawBody map[string]jsonkit.RawMessage, turn *preparedTurn, projection responses.ResponsesProjection, start, count int, feedback string) ([]byte, error) {
	prefixTurn := *turn
	if start < 0 {
		start = 0
	}
	if count > len(prefixTurn.Messages) {
		count = len(prefixTurn.Messages)
	}
	if start > count {
		start = count
	}
	prefixTurn.Messages = sanitizeProbeWindow(prefixTurn.Messages[start:count])
	items, err := s.renderResponsesItems(&prefixTurn, projection)
	if err != nil {
		return nil, err
	}
	instruction := responsesProbeInstruction(feedback)
	if refs := overflowVisibleRefList(turn.Messages, turn.Compressible, start, count); len(refs) > 0 {
		instruction += "\n\nVisible refs in this window (use only these): " + strings.Join(refs, ", ")
	}
	items = append(items, responsesUserMessage(instruction))
	raw := cloneRawBody(rawBody)
	raw["stream"] = jsonkit.RawMessage("false")
	raw["max_output_tokens"] = jsonkit.RawMessage(fmt.Sprintf("%d", overflowProbeOutput))
	delete(raw, "max_tokens")
	delete(raw, "stream_options")
	delete(raw, "instructions")
	delete(raw, "tools")
	delete(raw, "tool_choice")
	delete(raw, "parallel_tool_calls")
	delete(raw, "max_tool_calls")
	return responses.EncodeRequestBody(raw, responsesItemsJSON(items), nil, false)
}

func (s *Server) longestResponsesProbe(rawBody map[string]jsonkit.RawMessage, turn *preparedTurn, projection responses.ResponsesProjection, start, end int, limit int, feedback string) (int, []byte, error) {
	if start < 0 {
		start = 0
	}
	if end > len(turn.Messages) {
		end = len(turn.Messages)
	}
	bestCount := start
	var bestBody []byte
	lo, hi := start+1, end
	for lo <= hi {
		mid := (lo + hi) / 2
		count := safeResponsesPrefix(turn.Messages, start, mid, end)
		if count <= start {
			lo = mid + 1
			continue
		}
		body, err := s.buildResponsesProbe(rawBody, turn, projection, start, count, feedback)
		if err != nil {
			return 0, nil, err
		}
		if utf8.RuneCount(body) <= limit {
			if len(overflowVisibleRefList(turn.Messages, turn.Compressible, start, count)) < 1 {
				lo = mid + 1
				continue
			}
			bestCount, bestBody = count, body
			lo = mid + 1
		} else {
			hi = mid - 1
		}
	}
	return bestCount, bestBody, nil
}

func responsesProbeText(body []byte) (string, error) {
	var envelope struct {
		Output []struct {
			Type    string             `json:"type"`
			Role    string             `json:"role"`
			Content jsonkit.RawMessage `json:"content"`
		} `json:"output"`
	}
	if err := jsonkit.Unmarshal(body, &envelope); err != nil {
		return "", err
	}
	var text strings.Builder
	for _, item := range envelope.Output {
		if item.Type != "" && item.Type != "message" {
			continue
		}
		var direct string
		if jsonkit.Unmarshal(item.Content, &direct) == nil {
			text.WriteString(direct)
			continue
		}
		var parts []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		}
		if jsonkit.Unmarshal(item.Content, &parts) != nil {
			continue
		}
		for _, part := range parts {
			if part.Type == "output_text" || part.Type == "text" {
				text.WriteString(part.Text)
			}
		}
	}
	if text.Len() == 0 {
		return "", fmt.Errorf("no text content")
	}
	return text.String(), nil
}
