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

// googleOverflowCompress runs the TCP-style character-budget probe loop for the
// Gemini lane. It returns the freshly rendered compressed contents when at least
// one fold was applied.
func (s *Server) googleOverflowCompress(r *http.Request, turn *preparedTurn, rawBody map[string]jsonkit.RawMessage, model, clientSystem, staticSystem string, failedBodyChars int) ([]google.GoogleContent, bool, error) {
	contents := s.renderGoogleContents(turn, model)
	fullBody, err := s.buildGoogleOutboundBody(rawBody, contents, clientSystem, staticSystem, turn.PluginMode)
	if err != nil {
		return nil, false, err
	}
	fullChars := utf8.RuneCount(fullBody)
	l := failedBodyChars / 2
	if l < overflowMinBudget {
		l = overflowMinBudget
	}
	if l >= fullChars && fullChars > 1 {
		l = fullChars - 1
	}
	applied := false
	feedback := ""
	failures := 0
	path := googleUpstreamPath(r.URL.Path)
	query := googleUpstreamQuery(r.URL.Query())
	s.logf("[overflow] trigger scope=%s failed_body_chars=%d initial_l=%d lane=google", turn.Scope, failedBodyChars, l)
	cursor := newOverflowCursor()
	for probe := 1; ; probe++ {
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
					s.logf("[overflow] done scope=%s probes=%d reason=all-compressed lane=google", turn.Scope, probe)
					return contents, true, nil
				}
				return contents, applied, fmt.Errorf("no compressible prefix")
			}
			cursor.wrap()
			feedback = ""
			continue
		}
		maxCount := safeGooglePrefix(turn.Messages, start, end, end)
		if maxCount <= start {
			if startedAtFirst {
				if applied {
					s.logf("[overflow] done scope=%s probes=%d reason=all-compressed lane=google", turn.Scope, probe)
					return contents, true, nil
				}
				return contents, applied, fmt.Errorf("no compressible prefix")
			}
			cursor.wrap()
			feedback = ""
			continue
		}
		count, body := s.longestGoogleProbe(rawBody, turn, model, clientSystem, staticSystem, start, maxCount, l, feedback)
		if count <= start || len(body) == 0 {
			if l >= fullChars {
				return contents, applied, fmt.Errorf("no probe fits the budget")
			}
			l = growOverflowBudget(l, fullChars)
			continue
		}
		status, respBody, postErr := s.postProbeQuery(r, body, path, query)
		if postErr != nil {
			feedback = ""
			s.logf("[overflow] probe-transport scope=%s n=%d err=%v lane=google", turn.Scope, probe, postErr)
			if failErr := overflowFailure(&failures, "probe transport: "+postErr.Error()); failErr != nil {
				return contents, applied, failErr
			}
			continue
		}
		s.logf("[overflow] probe scope=%s n=%d window=%d..%d limit=%d body_chars=%d l=%d lane=google", turn.Scope, probe, start, count, maxCount, utf8.RuneCount(body), l)
		if status < 200 || status >= 300 {
			if !isContextOverflow(status, respBody) {
				if terminalProbeStatus(status, respBody) {
					reason := fmt.Sprintf("probe status %d: %s", status, truncateForLog(string(respBody), 300))
					s.logf("[overflow] probe-terminal scope=%s n=%d %s lane=google", turn.Scope, probe, reason)
					return contents, applied, fmt.Errorf("%w: %s", errProbeTerminal, reason)
				}
				feedback = ""
				reason := fmt.Sprintf("probe status %d: %s", status, truncateForLog(string(respBody), 300))
				s.logf("[overflow] probe-failed scope=%s n=%d %s lane=google", turn.Scope, probe, reason)
				if failErr := overflowFailure(&failures, reason); failErr != nil {
					return contents, applied, failErr
				}
				continue
			}
			next := utf8.RuneCount(body) / 2
			if next < overflowMinBudget {
				next = overflowMinBudget
			}
			if next >= l {
				next = l / 2
			}
			if next <= 0 || next >= l {
				return contents, applied, fmt.Errorf("probe context overflow and budget cannot shrink below %d", l)
			}
			l = next
			feedback = ""
			continue
		}
		text := googleProbeText(respBody)
		answer, parseErr := parseOverflowAnswer(text)
		if parseErr != nil {
			feedback = parseErr.Error()
			s.logf("[overflow] unparsable scope=%s n=%d err=%v lane=google", turn.Scope, probe, parseErr)
			if failErr := overflowFailure(&failures, parseErr.Error()); failErr != nil {
				return contents, applied, failErr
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
				s.logf("[overflow] invalid scope=%s n=%d applied=%d err=%v lane=google", turn.Scope, probe, appliedNow, applyErr)
				if appliedNow == 0 {
					if failErr := overflowFailure(&failures, applyErr.Error()); failErr != nil {
						return contents, applied, failErr
					}
				}
				continue
			}
			feedback = ""
			*turn = *s.refreshPreparedTurn(turn)
			contents = s.renderGoogleContents(turn, model)
		}
		if answer.NextErr != nil {
			feedback = answer.NextErr.Error()
			s.logf("[overflow] invalid-next scope=%s n=%d err=%v lane=google", turn.Scope, probe, answer.NextErr)
			if failErr := overflowFailure(&failures, answer.NextErr.Error()); failErr != nil {
				return contents, applied, failErr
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
				s.logf("[overflow] invalid-next scope=%s n=%d ref=%s start=%d lane=google", turn.Scope, probe, nextRef, start)
				if failErr := overflowFailure(&failures, feedback); failErr != nil {
					return contents, applied, failErr
				}
				continue
			}
			failures = 0
			l = growOverflowBudget(l, fullChars)
			if endReached {
				if startedAtFirst {
					s.logf("[overflow] done scope=%s probes=%d reason=model-saw-all-next lane=google", turn.Scope, probe)
					return contents, applied, nil
				}
				cursor.wrap()
				feedback = ""
				s.logf("[overflow] wrap scope=%s probes=%d reason=window-end lane=google", turn.Scope, probe)
				continue
			}
			s.logf("[overflow] next scope=%s n=%d ref=%s start=%d lane=google", turn.Scope, probe, nextRef, start)
			continue
		}
		if endReached {
			if startedAtFirst {
				s.logf("[overflow] done scope=%s probes=%d reason=model-saw-all lane=google", turn.Scope, probe)
				return contents, applied, nil
			}
			if hasRanges {
				l = growOverflowBudget(l, fullChars)
			}
			failures = 0
			cursor.wrap()
			feedback = ""
			s.logf("[overflow] wrap scope=%s probes=%d reason=window-end lane=google", turn.Scope, probe)
			continue
		}
		if hasRanges {
			l = growOverflowBudget(l, fullChars)
			continue
		}
		feedback = "the previous answer contained neither compress blocks nor NEXT; return blocks, a NEXT line, or NONE only when this window reaches the protected tail"
		s.logf("[overflow] no-ranges scope=%s n=%d window=%d..%d limit=%d lane=google", turn.Scope, probe, start, count, maxCount)
		if failErr := overflowFailure(&failures, "model returned neither blocks nor NEXT"); failErr != nil {
			return contents, applied, failErr
		}
	}
}
