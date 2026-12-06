package server

import (
	"billioncontext/internal/jsonkit"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"billioncontext/internal/core"
	"billioncontext/internal/wire/google"
)

// googleWireRole collapses core roles to the two Gemini content roles. The
// encoder merges adjacent contents of the same role, so a probe prefix must not
// end inside such a run.
func googleWireRole(message core.CoreMessage) string {
	if message.Role == core.RoleAssistant {
		return "model"
	}
	return "user"
}

// safeGooglePrefix avoids ending inside a run of adjacent same-role messages:
// CoreToGoogle merges those into one content item, so truncating a run would
// change the bytes of an item the normal request sends whole.
func safeGooglePrefix(messages []core.CoreMessage, start, count, max int) int {
	count = safeMessagePrefix(messages, start, count, max)
	for count > start && count < len(messages) && googleWireRole(messages[count-1]) == googleWireRole(messages[count]) {
		count--
	}
	return count
}

func (s *Server) renderGoogleContents(turn *preparedTurn, model string) []google.GoogleContent {
	return google.CoreToGoogle(s.rescaleOutboundLane(turn.Messages, turn.Source, turn.Lane), model)
}

func googleProbeInstruction(feedback string) string {
	if feedback == "" {
		return openAIOverflowInstruction
	}
	return openAIOverflowInstruction + "\n\nThe previous compression attempt was rejected: " + feedback + "\nReturn a corrected compression-only answer."
}

// googleProbeRaw clones the client body for a non-streaming probe: no tools,
// no cached content, one candidate and a fixed output budget.
func googleProbeRaw(rawBody map[string]jsonkit.RawMessage) map[string]jsonkit.RawMessage {
	probe := make(map[string]jsonkit.RawMessage, len(rawBody))
	for key, value := range rawBody {
		probe[key] = value
	}
	delete(probe, "tools")
	delete(probe, "toolConfig")
	delete(probe, "cachedContent")
	delete(probe, "stream")
	delete(probe, "streamOptions")
	generation := map[string]jsonkit.RawMessage{}
	if raw, ok := probe["generationConfig"]; ok {
		_ = jsonkit.Unmarshal(raw, &generation)
	}
	generation["maxOutputTokens"] = jsonkit.RawMessage("8192")
	generation["candidateCount"] = jsonkit.RawMessage("1")
	if encoded, err := jsonkit.Marshal(generation); err == nil {
		probe["generationConfig"] = encoded
	}
	return probe
}

func (s *Server) buildGoogleProbe(rawBody map[string]jsonkit.RawMessage, turn *preparedTurn, model, clientSystem, staticSystem string, start, count int, feedback string) ([]byte, error) {
	prefixTurn := *turn
	prefixTurn.Messages = sanitizeProbeWindow(turn.Messages[start:count])
	contents := s.renderGoogleContents(&prefixTurn, model)
	instruction := googleProbeInstruction(feedback)
	if refs := overflowVisibleRefList(turn.Messages, turn.Compressible, start, count); len(refs) > 0 {
		instruction += "\n\nVisible refs in this window (use only these): " + strings.Join(refs, ", ")
	}
	contents = append(contents, google.GoogleContent{
		Role:         googleStrPtr("user"),
		Parts:        []google.GooglePart{{Text: &instruction}},
		PartsPresent: true,
	})
	probe := googleProbeRaw(rawBody)
	var systemInstruction jsonkit.RawMessage
	if system := googleSystemText(clientSystem, staticSystem); system != "" {
		encoded, err := jsonkit.Marshal(map[string]any{"parts": []any{map[string]any{"text": system}}})
		if err != nil {
			return nil, err
		}
		systemInstruction = encoded
	}
	return google.EncodeRequestBody(probe, contents, systemInstruction, nil)
}

func (s *Server) longestGoogleProbe(rawBody map[string]jsonkit.RawMessage, turn *preparedTurn, model, clientSystem, staticSystem string, start, end, limit int, feedback string) (int, []byte) {
	lo, hi := start+1, end
	best, bestBody := start, []byte(nil)
	for lo <= hi {
		mid := (lo + hi) / 2
		count := safeGooglePrefix(turn.Messages, start, mid, end)
		if count <= start {
			hi = mid - 1
			continue
		}
		body, err := s.buildGoogleProbe(rawBody, turn, model, clientSystem, staticSystem, start, count, feedback)
		if err != nil {
			hi = mid - 1
			continue
		}
		if utf8.RuneCount(body) <= limit {
			// Gemini merges adjacent roles, and a range needs two user-side
			// anchors; a budget that fits only one cannot produce one.
			if overflowUserRefCount(turn.Messages, turn.Compressible, start, count) < 1 {
				lo = mid + 1
				continue
			}
			best, bestBody = count, body
			lo = mid + 1
		} else {
			hi = mid - 1
		}
	}
	return best, bestBody
}

func googleProbeText(body []byte) string {
	var parsed googleResponseContent
	if err := jsonkit.Unmarshal(body, &parsed); err != nil || len(parsed.Candidates) == 0 || parsed.Candidates[0].Content == nil {
		return ""
	}
	var out string
	for _, part := range parsed.Candidates[0].Content.Parts {
		if part.Text != nil {
			out += *part.Text
		}
	}
	return out
}

func (s *Server) postProbeQuery(r *http.Request, body []byte, path, query string) (int, []byte, error) {
	proc := s.beginInflight(scopeFromRequest(r), "probe")
	defer s.endInflight(proc)
	var last error
	for attempt := 0; attempt < overflowRetryLimit; attempt++ {
		if attempt > 0 {
			time.Sleep(time.Duration(attempt) * 200 * time.Millisecond)
		}
		resp, err := s.postUpstreamPathQuery(r, body, path, query)
		if err != nil {
			last = err
			continue
		}
		data, readErr := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if readErr != nil {
			last = readErr
			continue
		}
		if isContextOverflow(resp.StatusCode, data) || (resp.StatusCode >= 200 && resp.StatusCode < 300) {
			return resp.StatusCode, data, nil
		}
		if resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500 {
			last = fmt.Errorf("status %d: %s", resp.StatusCode, truncateForLog(string(data), 200))
			continue
		}
		return resp.StatusCode, data, nil
	}
	if last == nil {
		last = fmt.Errorf("probe failed")
	}
	return 0, nil, last
}
