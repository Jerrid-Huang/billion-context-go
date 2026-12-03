package server

import (
	"billioncontext/internal/jsonkit"
	"fmt"
	"net/http"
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
	for _, item := range responses.CoreToResponses(s.rescaleOutboundLane(turn.Messages, turn.Source, turn.Lane), projection.CustomToolCallIDs) {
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
	return responses.EncodeRequestBody(raw, responsesItemsJSON(items), []jsonkit.RawMessage{}, false)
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

// responsesOverflowCompress runs the same TCP-like budget loop for the
// Responses lane and returns the rerendered head. The caller keeps any live
// tool-call/output tail and appends it after this head.
func (s *Server) responsesOverflowCompress(r *http.Request, turn *preparedTurn, rawBody map[string]jsonkit.RawMessage, projection responses.ResponsesProjection, failedBodyChars int) ([]jsonkit.RawMessage, bool, error) {
	if turn == nil {
		return nil, false, fmt.Errorf("overflow: no turn")
	}
	if failedBodyChars <= 0 {
		failedBodyChars = 1
	}
	l := failedBodyChars / 2
	if l < overflowMinBudget {
		l = overflowMinBudget
		if l >= failedBodyChars && failedBodyChars > 1 {
			l = failedBodyChars - 1
		}
	}
	head, err := s.renderResponsesItems(turn, projection)
	if err != nil {
		return nil, false, err
	}
	probes := 0
	failures := 0
	applied := false
	feedback := ""
	s.logf("[overflow] trigger scope=%s failed_body_chars=%d initial_l=%d lane=responses", turn.Scope, failedBodyChars, l)
	cursor := newOverflowCursor()
	for {
		probes++
		start := cursor.resolve(turn.Messages, turn.Compressible)
		start = alignProbeStart(turn.Messages, start)
		startedAtFirst := cursor.atFirst
		end := turn.ProtectedAt
		if end > len(turn.Messages) {
			end = len(turn.Messages)
		}
		if end < start {
			end = start
		}
		if start >= len(turn.Messages) || end <= start || nextCompressible(turn.Compressible, start) >= end {
			if startedAtFirst {
				if applied {
					s.logf("[overflow] done scope=%s probes=%d reason=all-compressed lane=responses", turn.Scope, probes)
					return head, true, nil
				}
				return head, false, fmt.Errorf("overflow: no compressible messages before the protected tail")
			}
			cursor.wrap()
			feedback = ""
			continue
		}
		maxCount := safeResponsesPrefix(turn.Messages, start, end, end)
		if maxCount <= start {
			if startedAtFirst {
				if applied {
					s.logf("[overflow] done scope=%s probes=%d reason=all-compressed lane=responses", turn.Scope, probes)
					return head, true, nil
				}
				return head, false, fmt.Errorf("overflow: no compressible messages before the protected tail")
			}
			cursor.wrap()
			feedback = ""
			continue
		}
		fullBody, fullErr := s.buildResponsesProbe(rawBody, turn, projection, start, maxCount, feedback)
		if fullErr != nil {
			return head, false, fullErr
		}
		if chars := utf8.RuneCount(fullBody); l > chars {
			l = chars
		}
		count, body, err := s.longestResponsesProbe(rawBody, turn, projection, start, maxCount, l, feedback)
		if err != nil {
			return head, false, err
		}
		if count <= start {
			fullChars := utf8.RuneCount(fullBody)
			if l >= fullChars {
				return head, false, fmt.Errorf("overflow: probe budget %d leaves no usable prefix", l)
			}
			l = growOverflowBudget(l, fullChars)
			continue
		}
		s.logf("[overflow] probe scope=%s n=%d window=%d..%d limit=%d body_chars=%d l=%d lane=responses", turn.Scope, probes, start, count, maxCount, utf8.RuneCount(body), l)
		status, respBody, err := s.postProbe(r, body, wirePath(r, responsesUpstreamPath))
		if err != nil {
			feedback = ""
			s.logf("[overflow] probe-transport scope=%s n=%d err=%v lane=responses", turn.Scope, probes, err)
			if failErr := overflowFailure(&failures, "probe transport: "+err.Error()); failErr != nil {
				return head, false, failErr
			}
			continue
		}
		if status < 200 || status >= 300 {
			if isContextOverflow(status, respBody) {
				next := utf8.RuneCount(body) / 2
				if next >= l {
					next = l / 2
				}
				if next < overflowMinBudget {
					next = overflowMinBudget
				}
				if next >= l {
					return head, false, fmt.Errorf("overflow: probe cannot shrink below %d", l)
				}
				l = next
				feedback = ""
				continue
			}
			if terminalProbeStatus(status, respBody) {
				reason := fmt.Sprintf("probe status %d: %s", status, truncateForLog(string(respBody), 300))
				s.logf("[overflow] probe-terminal scope=%s n=%d %s lane=responses", turn.Scope, probes, reason)
				return head, false, fmt.Errorf("%w: %s", errProbeTerminal, reason)
			}
			feedback = ""
			reason := fmt.Sprintf("probe status %d: %s", status, truncateForLog(string(respBody), 300))
			s.logf("[overflow] probe-failed scope=%s n=%d %s lane=responses", turn.Scope, probes, reason)
			if failErr := overflowFailure(&failures, reason); failErr != nil {
				return head, false, failErr
			}
			continue
		}
		text, parseErr := responsesProbeText(respBody)
		if parseErr != nil {
			feedback = ""
			s.logf("[overflow] probe-decode scope=%s n=%d err=%v lane=responses", turn.Scope, probes, parseErr)
			if failErr := overflowFailure(&failures, "decode probe: "+parseErr.Error()); failErr != nil {
				return head, false, failErr
			}
			continue
		}
		answer, parseErr := parseOverflowAnswer(text)
		if parseErr != nil {
			feedback = parseErr.Error()
			s.logf("[overflow] unparsable scope=%s n=%d err=%v", turn.Scope, probes, parseErr)
			if failErr := overflowFailure(&failures, parseErr.Error()); failErr != nil {
				return head, false, failErr
			}
			continue
		}
		calls, hasRanges, nextRef, hasNext := answer.Calls, answer.HasRanges, answer.NextRef, answer.HasNext
		visible := overflowVisibleRefs(turn.Messages, turn.Compressible, start, count)
		if hasRanges {
			appliedNow, applyErr := s.applyOverflowCalls(r.Context(), turn, visible, calls)
			if appliedNow > 0 {
				applied = true
				failures = 0
			}
			if applyErr != nil {
				feedback = applyErr.Error()
				s.logf("[overflow] invalid scope=%s n=%d applied=%d err=%v", turn.Scope, probes, appliedNow, applyErr)
				if appliedNow == 0 {
					if failErr := overflowFailure(&failures, applyErr.Error()); failErr != nil {
						return head, false, failErr
					}
				}
				continue
			}
			feedback = ""
			*turn = *s.refreshPreparedTurn(turn)
			head, err = s.renderResponsesItems(turn, projection)
			if err != nil {
				return head, false, err
			}
		}
		if answer.NextErr != nil {
			feedback = answer.NextErr.Error()
			s.logf("[overflow] invalid-next scope=%s n=%d err=%v", turn.Scope, probes, answer.NextErr)
			if failErr := overflowFailure(&failures, answer.NextErr.Error()); failErr != nil {
				return head, false, failErr
			}
			continue
		}
		endReached := count >= maxCount
		if hasRanges {
			// A committed fold changes the sequence; the next probe must show the
			// compressed view before this sweep can be declared complete.
			endReached = false
		}
		if hasNext {
			if !cursor.advance(turn.Messages, turn.Compressible, visible, nextRef) {
				feedback = fmt.Sprintf("NEXT %s is not usable: it must be visible in this probe and later than the current window start", nextRef)
				s.logf("[overflow] invalid-next scope=%s n=%d ref=%s start=%d", turn.Scope, probes, nextRef, start)
				if failErr := overflowFailure(&failures, feedback); failErr != nil {
					return head, false, failErr
				}
				continue
			}
			failures = 0
			l = growOverflowBudget(l, utf8.RuneCount(fullBody))
			if endReached {
				if startedAtFirst {
					s.logf("[overflow] done scope=%s probes=%d reason=model-saw-all-next", turn.Scope, probes)
					return head, applied, nil
				}
				cursor.wrap()
				feedback = ""
				s.logf("[overflow] wrap scope=%s probes=%d reason=window-end", turn.Scope, probes)
				continue
			}
			s.logf("[overflow] next scope=%s n=%d ref=%s start=%d", turn.Scope, probes, nextRef, start)
			continue
		}
		if endReached {
			if startedAtFirst {
				s.logf("[overflow] done scope=%s probes=%d reason=model-saw-all", turn.Scope, probes)
				return head, applied, nil
			}
			if hasRanges {
				l = growOverflowBudget(l, utf8.RuneCount(fullBody))
			}
			failures = 0
			cursor.wrap()
			feedback = ""
			s.logf("[overflow] wrap scope=%s probes=%d reason=window-end", turn.Scope, probes)
			continue
		}
		if hasRanges {
			l = growOverflowBudget(l, utf8.RuneCount(fullBody))
			continue
		}
		feedback = "the previous answer contained neither compress blocks nor NEXT; return blocks, a NEXT line, or NONE only when this window reaches the protected tail"
		s.logf("[overflow] no-ranges scope=%s n=%d window=%d..%d limit=%d", turn.Scope, probes, start, count, maxCount)
		if failErr := overflowFailure(&failures, "model returned neither blocks nor NEXT"); failErr != nil {
			return head, false, failErr
		}
	}
}
