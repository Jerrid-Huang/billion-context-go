package server

import (
	"billioncontext/internal/jsonkit"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"billioncontext/internal/core"
	"billioncontext/internal/unit"
	"billioncontext/internal/wire/anthropic"
	"billioncontext/internal/wire/openai"
)

// The overflow path implements the TCP-like recovery loop requested for
// context-window overflows: keep a character budget l for the outbound wire
// body, probe the longest compressed-sequence prefix that fits it, let the
// model fold whatever it considers worth folding, grow l on success and halve
// it on another overflow. A probe is compression-only: it carries no ACP tools
// and the model answers with ordinary range/summary blocks.
//
// The probe keeps the normal request system prompt and message prefix
// byte-for-byte and appends every compression-specific instruction at the END.
// That preserves the prefix (and its cache) and matches the rule that the
// relevant instruction is emphasized in the tail.
const (
	overflowFailureLimit  = 3
	overflowRetryLimit    = 3
	overflowMinBudget     = 1024
	overflowProbeOutput   = 8192
	overflowNoTextRetries = 3
)

var openAIOverflowInstruction = strings.Join([]string{
	"Compression-only pass. The transcript above is the longest prefix of this conversation that fits the current probe budget; you are not talking to the user and must not continue the conversation.",
	"",
	"Decide which visible spans are safe to fold into summaries. Compress spans whose details have already been consumed or whose information density is low. Return one or more compress blocks in this single answer: each block becomes its own compress call, applied in the order you write them. Never compress the most recent turns or the current user request; they are not included in this probe.",
	"",
	"Do not call any tool. Answer in plain text using exactly this format, with no prose before the first block:",
	"mNNNNN\u2013mMMMMM optional topic",
	"summary text",
	"",
	"mNNNNN\u2013mMMMMM optional topic",
	"summary text",
	"",
	"To move the next probe window forward without folding anything, add one line:",
	"NEXT: mNNNNN",
	"",
	"Rules:",
	"- Emit every compress block you want applied in this answer; do not wait for another probe.",
	"- This pass exists to make the transcript fit. Prefer a few large, coherent ranges over many small ones; folding 50k-200k tokens in one block is normal when the detail is consumed and the summary can stay compact.",
	"- Do not fold a span if its summary would be nearly as long as the span. Leave that span raw and use NEXT.",
	"- Blocks must not overlap, and each block is applied as a separate compress call in order.",
	"- Use only refs from the 'Visible refs in this window' list at the end of this message. Tags elsewhere in the transcript may belong to already-compressed or protected messages and are NOT legal endpoints. Never use a cNNNNN summary ref in a range.",
	"- A range may cover only never-compressed original messages. It must not include a summary, an already-folded message, or a decompressed view.",
	"- A legal range is a contiguous run of that visible list: if the list skips a ref number, that gap is already compressed. Split the fold into separate blocks around the gap instead of spanning it.",
	"- Both ends of a range must be refs from that visible list.",
	"- Keep tool calls and their results together in one range.",
	"- Each summary must be self-contained and preserve decisions, numbers, file paths, errors, and constraints.",
	"- You may return blocks, one NEXT line, both, or NONE. A NEXT-only answer is valid and is not a failure.",
	"- NEXT must be a visible never-compressed original message ref later than the first message of this window. It must not point at a summary, the current window start, a message you folded, or the protected recent tail.",
	"- Blocks are applied first. If NEXT is unusable, the answer is an ordinary probe failure after any blocks are applied.",
	"- If later history remains and nothing in this window is worth folding, return NEXT instead of NONE.",
	"- NONE is only for a window that reaches the protected tail and has nothing worth folding.",
}, "\n")

// isContextOverflow reports whether an upstream failure is the context-window
// signal that starts the recovery loop, as opposed to a transport or auth error.
func isContextOverflow(status int, body []byte) bool {
	if status == http.StatusRequestEntityTooLarge {
		return true
	}
	if status != http.StatusBadRequest && status != http.StatusUnprocessableEntity {
		return false
	}
	text := strings.ToLower(string(body))
	for _, needle := range []string{
		"context_length_exceeded",
		"maximum context length",
		"context length",
		"context window",
		"too many tokens",
		"prompt is too long",
		"input is too long",
		"exceeds the maximum number of tokens",
		"token count exceeds",
		"requested too many tokens",
	} {
		if strings.Contains(text, needle) {
			return true
		}
	}
	return false
}

// errProbeTerminal marks an upstream rejection that retrying cannot fix: an
// exhausted key budget, a rejected credential, or a model the account may not
// use. The emergency job stops at once and its scope cools down instead of
// re-probing on every client retry.
var errProbeTerminal = errors.New("upstream rejected the compression probe")

// terminalProbeStatus reports a probe status no retry can fix. Context
// overflow is checked first by the caller: that one shrinks the budget.
func terminalProbeStatus(status int, body []byte) bool {
	if status == http.StatusUnauthorized || status == http.StatusForbidden || status == http.StatusUnprocessableEntity {
		return true
	}
	text := strings.ToLower(string(body))
	for _, needle := range []string{"budget_exceeded", "exceededbudget", "over budget", "quota exceeded", "insufficient quota"} {
		if strings.Contains(text, needle) {
			return true
		}
	}
	return false
}

// overflowFailure records one recoverable probe failure: an unparsable or
// empty model answer, rejected ranges, a transport error, or a non-overflow
// HTTP status. There is deliberately no probe-count ceiling: the loop keeps
// folding until the whole compressed prefix fits, and only consecutive
// failures end it. Context-overflow responses are handled separately by
// shrinking the probe budget and do not count here.
func overflowFailure(failures *int, reason string) error {
	*failures = *failures + 1
	if *failures >= overflowFailureLimit {
		return fmt.Errorf("overflow: %d consecutive failures (last: %s)", *failures, reason)
	}
	return nil
}

// openAIOverflowCompress runs the probe loop and mutates turn as summaries are
// committed. The caller re-renders and sends the real request afterwards.
func (s *Server) openAIOverflowCompress(r *http.Request, turn *preparedTurn, rawBody map[string]jsonkit.RawMessage, systemText string, failedBodyChars int) (bool, error) {
	if turn == nil {
		return false, fmt.Errorf("overflow: no turn")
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
	probes := 0
	failures := 0
	applied := false
	feedback := ""
	cursor := newOverflowCursor()
	s.logf("[overflow] trigger scope=%s failed_body_chars=%d initial_l=%d", turn.Scope, failedBodyChars, l)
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
					s.logf("[overflow] done scope=%s probes=%d reason=all-compressed lane=openai", turn.Scope, probes)
					return true, nil
				}
				return false, fmt.Errorf("overflow: no compressible messages before the protected tail")
			}
			cursor.wrap()
			feedback = ""
			continue
		}
		maxCount := safeMessagePrefix(turn.Messages, start, end, end)
		if maxCount <= start {
			if startedAtFirst {
				if applied {
					s.logf("[overflow] done scope=%s probes=%d reason=all-compressed lane=openai", turn.Scope, probes)
					return true, nil
				}
				return false, fmt.Errorf("overflow: no compressible messages before the protected tail")
			}
			cursor.wrap()
			feedback = ""
			continue
		}
		fullBody, fullErr := s.buildOpenAIProbe(rawBody, turn, start, maxCount, systemText, feedback)
		if fullErr != nil {
			return false, fullErr
		}
		if chars := utf8.RuneCount(fullBody); l > chars {
			l = chars
		}
		count, body, err := s.longestOpenAIProbe(rawBody, turn, start, maxCount, systemText, l, feedback)
		if err != nil {
			return false, err
		}
		if count <= start {
			fullChars := utf8.RuneCount(fullBody)
			if l >= fullChars {
				return false, fmt.Errorf("overflow: probe budget %d leaves no usable prefix", l)
			}
			l = growOverflowBudget(l, fullChars)
			continue
		}
		s.logf("[overflow] probe scope=%s n=%d window=%d..%d limit=%d body_chars=%d l=%d", turn.Scope, probes, start, count, maxCount, utf8.RuneCount(body), l)
		status, respBody, err := s.postProbe(r, body, wirePath(r, openAIChatPath))
		if err != nil {
			feedback = ""
			s.logf("[overflow] probe-transport scope=%s n=%d err=%v", turn.Scope, probes, err)
			if failErr := overflowFailure(&failures, "probe transport: "+err.Error()); failErr != nil {
				return false, failErr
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
					return false, fmt.Errorf("overflow: probe cannot shrink below %d", l)
				}
				l = next
				feedback = ""
				continue
			}
			if terminalProbeStatus(status, respBody) {
				reason := fmt.Sprintf("probe status %d: %s", status, truncateForLog(string(respBody), 300))
				s.logf("[overflow] probe-terminal scope=%s n=%d %s", turn.Scope, probes, reason)
				return false, fmt.Errorf("%w: %s", errProbeTerminal, reason)
			}
			feedback = ""
			reason := fmt.Sprintf("probe status %d: %s", status, truncateForLog(string(respBody), 300))
			s.logf("[overflow] probe-failed scope=%s n=%d %s", turn.Scope, probes, reason)
			if failErr := overflowFailure(&failures, reason); failErr != nil {
				return false, failErr
			}
			continue
		}
		text, parseErr := openAIProbeText(respBody)
		if parseErr != nil {
			feedback = ""
			s.logf("[overflow] probe-decode scope=%s n=%d err=%v", turn.Scope, probes, parseErr)
			if failErr := overflowFailure(&failures, "decode probe: "+parseErr.Error()); failErr != nil {
				return false, failErr
			}
			continue
		}
		answer, parseErr := parseOverflowAnswer(text)
		if parseErr != nil {
			feedback = parseErr.Error()
			s.logf("[overflow] unparsable scope=%s n=%d err=%v", turn.Scope, probes, parseErr)
			if failErr := overflowFailure(&failures, parseErr.Error()); failErr != nil {
				return false, failErr
			}
			continue
		}
		calls, hasRanges, nextRef, hasNext := answer.Calls, answer.HasRanges, answer.NextRef, answer.HasNext
		visible := overflowVisibleRefs(turn.Messages, turn.Compressible, start, count)
		appliedNow := 0
		var applyErr error
		if hasRanges {
			appliedNow, applyErr = s.applyOverflowCalls(r.Context(), turn, visible, calls)
			if appliedNow > 0 {
				applied = true
				failures = 0
			}
			if applyErr != nil {
				feedback = applyErr.Error()
				s.logf("[overflow] invalid scope=%s n=%d applied=%d err=%v", turn.Scope, probes, appliedNow, applyErr)
				if appliedNow == 0 {
					if failErr := overflowFailure(&failures, applyErr.Error()); failErr != nil {
						return false, failErr
					}
				}
				continue
			}
			feedback = ""
			*turn = *s.refreshPreparedTurn(turn)
		}
		if appliedNow > 0 && turn.Flat != nil {
			// One successful probe established a safe window length. Split the
			// rest of the compressible prefix into windows of that size and fold
			// them in parallel instead of walking them one at a time.
			window := count - start
			if n, perr := s.parallelOpenAIOverflowRemainder(r, turn, rawBody, systemText, window, utf8.RuneCount(body)); n > 0 {
				applied = true
				failures = 0
				s.logf("[overflow] parallel-applied scope=%s blocks=%d err=%v", turn.Scope, n, perr)
				continue
			}
		}
		if answer.NextErr != nil {
			feedback = answer.NextErr.Error()
			s.logf("[overflow] invalid-next scope=%s n=%d err=%v", turn.Scope, probes, answer.NextErr)
			if failErr := overflowFailure(&failures, answer.NextErr.Error()); failErr != nil {
				return false, failErr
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
					return false, failErr
				}
				continue
			}
			failures = 0
			l = growOverflowBudget(l, utf8.RuneCount(fullBody))
			if endReached {
				if startedAtFirst {
					s.logf("[overflow] done scope=%s probes=%d reason=model-saw-all-next", turn.Scope, probes)
					return applied, nil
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
				return applied, nil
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
			return false, failErr
		}
	}
}

func growOverflowBudget(current, full int) int {
	next := current + current/2
	if step := 16 * 1024; next < current+step {
		next = current + step
	}
	if next > full {
		next = full
	}
	if next <= current && current < full {
		next = current + 1
	}
	return next
}

func (s *Server) buildOpenAIProbe(rawBody map[string]jsonkit.RawMessage, turn *preparedTurn, start, count int, systemText, feedback string) ([]byte, error) {
	if start < 0 {
		start = 0
	}
	if count > len(turn.Messages) {
		count = len(turn.Messages)
	}
	if start > count {
		start = count
	}
	prefix := sanitizeProbeWindow(turn.Messages[start:count])
	prefix = s.rescaleOutboundLane(prefix, turn.Source, turn.Lane)
	messages := openai.HardenAssistantContent(openai.CoreToOpenAI(prefix))
	systemParts := make([]string, 0, 2)
	if turn.System != "" {
		systemParts = append(systemParts, turn.System+SystemBoundaryNote)
	}
	if systemText != "" {
		systemParts = append(systemParts, systemText)
	}
	messages = openai.InjectOpenAISystem(messages, systemParts)
	instruction := openAIOverflowInstruction
	if feedback != "" {
		instruction += "\n\nThe previous compression attempt was rejected: " + feedback + "\nReturn only valid, fully visible ranges."
	}
	if refs := overflowVisibleRefList(turn.Messages, turn.Compressible, start, count); len(refs) > 0 {
		instruction += "\n\nVisible refs in this window (use only these): " + strings.Join(refs, ", ")
	}
	probe := make([]openai.OpenAIMessage, 0, len(messages)+1)
	probe = append(probe, messages...)
	probe = append(probe, openai.OpenAIMessage{Role: "user", Content: openAIStringContent(instruction)})
	raw := cloneRawBody(rawBody)
	raw["stream"] = jsonkit.RawMessage("false")
	delete(raw, "stream_options")
	delete(raw, "tools")
	delete(raw, "tool_choice")
	delete(raw, "parallel_tool_calls")
	delete(raw, "function_call")
	delete(raw, "functions")
	delete(raw, "response_format")
	raw["n"] = jsonkit.RawMessage("1")
	if _, ok := raw["max_completion_tokens"]; ok {
		raw["max_completion_tokens"] = jsonkit.RawMessage(fmt.Sprintf("%d", overflowProbeOutput))
	} else if _, ok := raw["max_tokens"]; ok {
		raw["max_tokens"] = jsonkit.RawMessage(fmt.Sprintf("%d", overflowProbeOutput))
	} else {
		raw["max_completion_tokens"] = jsonkit.RawMessage(fmt.Sprintf("%d", overflowProbeOutput))
	}
	return openai.EncodeRequestBody(raw, probe, []jsonkit.RawMessage{}, false)
}

func cloneRawBody(raw map[string]jsonkit.RawMessage) map[string]jsonkit.RawMessage {
	out := make(map[string]jsonkit.RawMessage, len(raw)+4)
	for key, value := range raw {
		out[key] = value
	}
	return out
}

// longestOpenAIProbe binary-searches the longest safe prefix whose encoded
// probe body fits limit. A prefix always ends on a tool-pair boundary.
func (s *Server) longestOpenAIProbe(rawBody map[string]jsonkit.RawMessage, turn *preparedTurn, start, end int, systemText string, limit int, feedback string) (int, []byte, error) {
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
		count := safeMessagePrefix(turn.Messages, start, mid, end)
		if count <= start {
			lo = mid + 1
			continue
		}
		body, err := s.buildOpenAIProbe(rawBody, turn, start, count, systemText, feedback)
		if err != nil {
			return 0, nil, err
		}
		if utf8.RuneCount(body) <= limit {
			bestCount, bestBody = count, body
			lo = mid + 1
		} else {
			hi = mid - 1
		}
	}
	return bestCount, bestBody, nil
}

func safeMessagePrefix(messages []core.CoreMessage, start, count, max int) int {
	if start < 0 {
		start = 0
	}
	if count > max {
		count = max
	}
	if count < start {
		count = start
	}
	// A probe may not end inside a compression unit: a tool call and the result
	// that answers it are one message, so an end that splits them is pulled back.
	// The window may be the whole transcript, so the guard also has to run when
	// count == len(messages).
	spans := overflowUnitSpans(messages)
	for count > start {
		// Never end on a tool call: its result is either the next message (which
		// the window would cut) or already folded away, and the probe appends its
		// instruction right after the window, so a trailing call has no answer.
		if messages[count-1].ContentType == core.ContentToolCall {
			count--
			continue
		}
		if count < len(messages) {
			if span, ok := spans[count-1]; ok && span[1] > count {
				count--
				continue
			}
		}
		break
	}
	return count
}

// overflowUnitSpans maps every source message index to its unit's [start,end)
// source bounds. A unit can own non-adjacent indexes (parallel calls), so the
// bounds are the min/max of its sources; a probe may not end inside that span.
func overflowUnitSpans(messages []core.CoreMessage) map[int][2]int {
	table, err := unit.BuildTable(messages)
	if err != nil {
		return nil
	}
	spans := make(map[int][2]int, len(messages))
	for u := 0; u < table.Len(); u++ {
		src := table.Messages(u)
		if len(src) == 0 {
			continue
		}
		lo, hi := src[0], src[0]
		for _, at := range src {
			if at < lo {
				lo = at
			}
			if at > hi {
				hi = at
			}
		}
		for _, at := range src {
			spans[at] = [2]int{lo, hi + 1}
		}
	}
	return spans
}

// alignProbeStart moves a probe window start back to the head of its
// compression unit, so a probe never opens with the result half of a pair. When
// the pair was split apart in the view (a summary between the halves, or a
// repair that moved the result), the matching call is found directly.
func alignProbeStart(messages []core.CoreMessage, start int) int {
	if start <= 0 || start >= len(messages) {
		return start
	}
	if messages[start].ContentType == core.ContentToolResult && messages[start].ToolCallID != nil {
		id := *messages[start].ToolCallID
		for i := start - 1; i >= 0; i-- {
			if messages[i].ContentType == core.ContentToolCall && messages[i].ToolCallID != nil && *messages[i].ToolCallID == id {
				return i
			}
		}
	}
	if span, ok := overflowUnitSpans(messages)[start]; ok && span[0] < start {
		return span[0]
	}
	return start
}

// sanitizeProbeWindow drops the half-pairs a prefix slice can leave at its
// edges: a tool result whose call is outside the window, and a trailing tool
// call whose result is outside. Providers reject both shapes, and the slice
// bounds are chosen on indexes before the window is rendered.
func sanitizeProbeWindow(messages []core.CoreMessage) []core.CoreMessage {
	results := make(map[string]core.CoreMessage, 4)
	for _, message := range messages {
		if message.ContentType == core.ContentToolResult && message.ToolCallID != nil {
			results[*message.ToolCallID] = message
		}
	}
	out := make([]core.CoreMessage, 0, len(messages))
	for _, message := range messages {
		switch {
		case message.ContentType == core.ContentToolResult && message.ToolCallID != nil:
			// Results are emitted right after their call, never in place.
			continue
		case message.ContentType == core.ContentToolCall && message.ToolCallID != nil:
			id := *message.ToolCallID
			result, ok := results[id]
			if !ok {
				continue
			}
			out = append(out, message, result)
		default:
			out = append(out, message)
		}
	}
	return out
}

// postProbe retries transport errors and retryable upstream statuses. A
// context-overflow status is returned immediately: it is the signal that drives
// the budget backoff, not a transient failure.
func (s *Server) postProbe(r *http.Request, body []byte, path string) (int, []byte, error) {
	// The probe is an upstream request of its own: the console's in-flight
	// column counts it while it waits on the provider.
	proc := s.beginInflight(scopeFromRequest(r), "probe")
	defer s.endInflight(proc)
	var last error
	for attempt := 0; attempt < overflowRetryLimit; attempt++ {
		if attempt > 0 {
			time.Sleep(time.Duration(attempt) * 200 * time.Millisecond)
		}
		resp, err := s.postUpstreamPath(r, body, path)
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

func openAIProbeText(body []byte) (string, error) {
	var parsed openAIUpstreamResponse
	if err := jsonkit.Unmarshal(body, &parsed); err != nil {
		return "", err
	}
	if len(parsed.Choices) == 0 {
		return "", fmt.Errorf("no choices")
	}
	return openAIContentText(parsed.Choices[0].Message.Content), nil
}

func visibleRefs(refs map[string]bool) string {
	names := make([]string, 0, len(refs))
	for ref := range refs {
		names = append(names, ref)
	}
	sort.Strings(names)
	if len(names) > 8 {
		names = names[:8]
	}
	return strings.Join(names, ",")
}

// applyOverflowCalls commits every compress call of one probe response as soon
// as it arrives. Each call is validated and applied on its own: a rejected
// range never discards folds that already succeeded, because a committed block
// is immediately part of the compressed view the next probe renders. The
// first rejection is returned so the model can correct the range, and a
// partially applied response still counts as progress.
func (s *Server) applyOverflowCalls(ctx context.Context, turn *preparedTurn, refs map[string]bool, calls core.CompressCall) (int, error) {
	if turn == nil || turn.Flat == nil {
		return 0, fmt.Errorf("overflow: no flat session for this turn")
	}
	applied := 0
	var firstErr error
	for i, spec := range calls.Ranges {
		end := spec.EndRef
		if strings.TrimSpace(end) == "" {
			end = spec.StartRef
		}
		if !refs[spec.StartRef] {
			if firstErr == nil {
				firstErr = fmt.Errorf("range %s is not visible in this probe (visible: %s)", spec.StartRef, visibleRefs(refs))
			}
			continue
		}
		if spec.EndRef != "" && !refs[spec.EndRef] {
			if firstErr == nil {
				firstErr = fmt.Errorf("range end %s is not visible in this probe", spec.EndRef)
			}
			continue
		}
		receipt, failed := s.applyFlatOverflowCall(ctx, turn, spec)
		if failed {
			if firstErr == nil {
				firstErr = fmt.Errorf("compress call %d/%d (%s\u2013%s): %s", i+1, len(calls.Ranges), spec.StartRef, end, strings.TrimSpace(receipt))
			}
			continue
		}
		applied++
		s.logf("[overflow] applied scope=%s call=%d/%d range=%s\u2013%s receipt=%s", turn.Scope, i+1, len(calls.Ranges), spec.StartRef, end, truncateForLog(receipt, 240))
		// Refresh the prepared view after every committed call. Callers also
		// refresh after the batch, but this keeps a partially applied batch
		// consistent if a later call is rejected.
		if fresh := s.refreshPreparedTurn(turn); fresh != nil {
			*turn = *fresh
		}
	}
	return applied, firstErr
}

// applyFlatOverflowCall commits one probe range against the flat ledger. The refs
// are the tags the probe carried - mNNNNN for a unit, bNN for a summary - so the
// range resolves exactly as the model saw it.
func (s *Server) applyFlatOverflowCall(ctx context.Context, turn *preparedTurn, spec core.CompressRangeSpec) (string, bool) {
	startRef := strings.TrimSpace(spec.StartRef)
	endRef := strings.TrimSpace(spec.EndRef)
	if endRef == "" {
		endRef = startRef
	}
	view := turn.Flat.View()
	first, ok := flatRefElement(view, startRef)
	if !ok {
		return "compress range " + startRef + ": not a visible mNNNNN unit or bN block", true
	}
	last, ok := flatRefElement(view, endRef)
	if !ok {
		return "compress range " + endRef + ": not a visible mNNNNN unit or bN block", true
	}
	if last < first {
		return fmt.Sprintf("compress %s\u2013%s: the range ends before it starts", startRef, endRef), true
	}
	tokens := flatRangeTokens(view, first, last)
	number, block, err := turn.Flat.Compress(ctx, startRef, endRef, spec.Summary)
	if err != nil {
		return fmt.Sprintf("compress %s\u2013%s: %s", startRef, endRef, flatCompressError(err)), true
	}
	s.recordFold(tokens)
	gain := tokens - block.SummaryTokens
	if gain < 0 {
		gain = 0
	}
	if number >= 0 {
		return fmt.Sprintf("[Compressed %s\u2013%s \u2192 b%d, ~%d tokens saved.]", startRef, endRef, number, gain), false
	}
	return fmt.Sprintf("[Compressed %s\u2013%s \u2192 block %s, ~%d tokens saved.]", startRef, endRef, shortHash(block.ID()), gain), false
}

// anthropicOverflowCompress is the Anthropic-lane counterpart of
// openAIOverflowCompress. It keeps the normal system prompt and message prefix
// byte-for-byte, appends the compression instruction as the final user turn,
// and rerenders messages after every committed fold.
func (s *Server) anthropicOverflowCompress(r *http.Request, turn *preparedTurn, rawBody map[string]jsonkit.RawMessage, system jsonkit.RawMessage, cacheControls map[string]jsonkit.RawMessage, failedBodyChars int) ([]anthropic.AnthropicWireMessage, bool, error) {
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
	messages := s.renderAnthropicMessages(turn, cacheControls)
	probes := 0
	failures := 0
	noText := 0
	applied := false
	feedback := ""
	s.logf("[overflow] trigger scope=%s failed_body_chars=%d initial_l=%d lane=anthropic", turn.Scope, failedBodyChars, l)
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
					s.logf("[overflow] done scope=%s probes=%d reason=all-compressed lane=anthropic", turn.Scope, probes)
					return messages, true, nil
				}
				return messages, false, fmt.Errorf("overflow: no compressible messages before the protected tail")
			}
			cursor.wrap()
			feedback = ""
			continue
		}
		maxCount := safeMessagePrefix(turn.Messages, start, end, end)
		if maxCount <= start {
			if startedAtFirst {
				return messages, false, fmt.Errorf("overflow: no compressible messages before the protected tail")
			}
			cursor.wrap()
			feedback = ""
			continue
		}
		fullBody, fullErr := s.buildAnthropicProbe(rawBody, turn, start, maxCount, system, cacheControls, feedback)
		if fullErr != nil {
			return messages, false, fullErr
		}
		if chars := utf8.RuneCount(fullBody); l > chars {
			l = chars
		}
		count, body, err := s.longestAnthropicProbe(rawBody, turn, start, maxCount, system, cacheControls, l, feedback)
		if err != nil {
			return messages, false, err
		}
		if count <= start {
			fullChars := utf8.RuneCount(fullBody)
			if l >= fullChars {
				return messages, false, fmt.Errorf("overflow: probe budget %d leaves no usable prefix", l)
			}
			l = growOverflowBudget(l, fullChars)
			continue
		}
		s.logf("[overflow] probe scope=%s n=%d window=%d..%d limit=%d body_chars=%d l=%d lane=anthropic", turn.Scope, probes, start, count, maxCount, utf8.RuneCount(body), l)
		status, respBody, err := s.postProbe(r, body, wirePath(r, messagesPath))
		if err != nil {
			feedback = ""
			s.logf("[overflow] probe-transport scope=%s n=%d err=%v lane=anthropic", turn.Scope, probes, err)
			if failErr := overflowFailure(&failures, "probe transport: "+err.Error()); failErr != nil {
				return messages, false, failErr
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
					return messages, false, fmt.Errorf("overflow: probe cannot shrink below %d", l)
				}
				l = next
				feedback = ""
				continue
			}
			if terminalProbeStatus(status, respBody) {
				reason := fmt.Sprintf("probe status %d: %s", status, truncateForLog(string(respBody), 300))
				s.logf("[overflow] probe-terminal scope=%s n=%d %s lane=anthropic", turn.Scope, probes, reason)
				return messages, false, fmt.Errorf("%w: %s", errProbeTerminal, reason)
			}
			feedback = ""
			reason := fmt.Sprintf("probe status %d: %s", status, truncateForLog(string(respBody), 300))
			s.logf("[overflow] probe-failed scope=%s n=%d %s lane=anthropic", turn.Scope, probes, reason)
			if failErr := overflowFailure(&failures, reason); failErr != nil {
				return messages, false, failErr
			}
			continue
		}
		text, parseErr := anthropicProbeText(respBody)
		if parseErr != nil {
			feedback = ""
			s.logf("[overflow] probe-decode scope=%s n=%d err=%v lane=anthropic body=%s", turn.Scope, probes, parseErr, truncateForLog(string(respBody), 200))
			// A response without a single text block usually means the probe body was
			// more than the model could read: halve the budget and ask again instead
			// of burning a failure on a body size this loop controls.
			if noText < overflowNoTextRetries {
				next := utf8.RuneCount(body) / 2
				if next >= l {
					next = l / 2
				}
				if next < overflowMinBudget {
					next = overflowMinBudget
				}
				if next < l {
					noText++
					l = next
					continue
				}
			}
			if failErr := overflowFailure(&failures, "decode probe: "+parseErr.Error()); failErr != nil {
				return messages, false, failErr
			}
			continue
		}
		answer, parseErr := parseOverflowAnswer(text)
		if parseErr != nil {
			feedback = parseErr.Error()
			s.logf("[overflow] unparsable scope=%s n=%d err=%v", turn.Scope, probes, parseErr)
			if failErr := overflowFailure(&failures, parseErr.Error()); failErr != nil {
				return messages, false, failErr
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
						return messages, false, failErr
					}
				}
				continue
			}
			feedback = ""
			*turn = *s.refreshPreparedTurn(turn)
			messages = s.renderAnthropicMessages(turn, cacheControls)
		}
		if answer.NextErr != nil {
			feedback = answer.NextErr.Error()
			s.logf("[overflow] invalid-next scope=%s n=%d err=%v", turn.Scope, probes, answer.NextErr)
			if failErr := overflowFailure(&failures, answer.NextErr.Error()); failErr != nil {
				return messages, false, failErr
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
					return messages, false, failErr
				}
				continue
			}
			l = growOverflowBudget(l, utf8.RuneCount(fullBody))
			if endReached {
				if startedAtFirst {
					s.logf("[overflow] done scope=%s probes=%d reason=model-saw-all-next", turn.Scope, probes)
					return messages, applied, nil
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
				return messages, applied, nil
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
			return messages, false, failErr
		}
	}
}

func (s *Server) renderAnthropicMessages(turn *preparedTurn, cacheControls map[string]jsonkit.RawMessage) []anthropic.AnthropicWireMessage {
	rescaled := s.rescaleOutboundLane(turn.Messages, turn.Source, turn.Lane)
	return anthropic.CoreToAnthropic(rescaled, remapCacheControls(turn, cacheControls))
}

func (s *Server) buildAnthropicProbe(rawBody map[string]jsonkit.RawMessage, turn *preparedTurn, start, count int, system jsonkit.RawMessage, cacheControls map[string]jsonkit.RawMessage, feedback string) ([]byte, error) {
	if start < 0 {
		start = 0
	}
	if count > len(turn.Messages) {
		count = len(turn.Messages)
	}
	if start > count {
		start = count
	}
	prefix := sanitizeProbeWindow(turn.Messages[start:count])
	prefix = s.rescaleOutboundLane(prefix, turn.Source, turn.Lane)
	messages := anthropic.CoreToAnthropic(prefix, remapCacheControls(turn, cacheControls))
	instruction := openAIOverflowInstruction
	if feedback != "" {
		instruction += "\n\nThe previous compression attempt was rejected: " + feedback + "\nReturn only valid, fully visible ranges."
	}
	if refs := overflowVisibleRefList(turn.Messages, turn.Compressible, start, count); len(refs) > 0 {
		instruction += "\n\nVisible refs in this window (use only these): " + strings.Join(refs, ", ")
	}
	messages = append(messages, userTextWireMessage(instruction))
	raw := cloneRawBody(rawBody)
	raw["stream"] = jsonkit.RawMessage("false")
	delete(raw, "tools")
	delete(raw, "tool_choice")
	delete(raw, "thinking")
	raw["max_tokens"] = jsonkit.RawMessage(fmt.Sprintf("%d", overflowProbeOutput))
	return anthropic.EncodeRequestBody(raw, system, nil, messages, false)
}

func (s *Server) longestAnthropicProbe(rawBody map[string]jsonkit.RawMessage, turn *preparedTurn, start, end int, system jsonkit.RawMessage, cacheControls map[string]jsonkit.RawMessage, limit int, feedback string) (int, []byte, error) {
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
		count := safeMessagePrefix(turn.Messages, start, mid, end)
		if count <= start {
			lo = mid + 1
			continue
		}
		body, err := s.buildAnthropicProbe(rawBody, turn, start, count, system, cacheControls, feedback)
		if err != nil {
			return 0, nil, err
		}
		if utf8.RuneCount(body) <= limit {
			bestCount, bestBody = count, body
			lo = mid + 1
		} else {
			hi = mid - 1
		}
	}
	return bestCount, bestBody, nil
}

func anthropicProbeText(body []byte) (string, error) {
	var message upstreamMessage
	if err := jsonkit.Unmarshal(body, &message); err != nil {
		return "", err
	}
	var text strings.Builder
	for _, raw := range message.Content {
		var block contentBlock
		if err := jsonkit.Unmarshal(raw, &block); err != nil {
			continue
		}
		if block.Type == "text" {
			text.WriteString(block.Text)
		}
	}
	if text.Len() == 0 {
		return "", fmt.Errorf("no text content")
	}
	return text.String(), nil
}

func truncateForLog(text string, max int) string {
	if len(text) <= max {
		return text
	}
	return text[:max] + "..."
}
