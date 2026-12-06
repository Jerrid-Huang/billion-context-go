package server

import (
	"fmt"
	"net/http"
	"unicode/utf8"
)

// foldLane is the protocol surface an emergency fold needs: build the probe
// body for a window, shrink it down to a character budget, post the
// non-streaming request, and read the model's answer text. Everything else -
// windows, the budget backoff, retry accounting, NEXT handling and committing
// the returned ranges - is shared by every lane.
type foldLane struct {
	name   string
	full   func(turn *preparedTurn, start, maxCount int, feedback string) ([]byte, error)
	window func(turn *preparedTurn, start, maxCount, budget int, feedback string) (int, []byte, error)
	post   func(r *http.Request, body []byte) (int, []byte, error)
	answer func(respBody []byte) (string, error)
}

// foldEmergency is the single emergency-compression loop. A lane renders and
// posts one non-streaming probe window; this loop owns the cursor, the
// character budget, the retries and the commit of the ranges in the answer, so
// a protocol never re-implements the algorithm.
func (s *Server) foldEmergency(r *http.Request, turn *preparedTurn, lane foldLane, failedBodyChars int) (int, error) {
	if turn == nil || turn.Flat == nil {
		return 0, fmt.Errorf("overflow: no flat session for this turn")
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
	noText := 0
	applied := 0
	feedback := ""
	cursor := newOverflowCursor()
	s.logf("[overflow] trigger scope=%s failed_body_chars=%d initial_l=%d lane=%s", turn.Scope, failedBodyChars, l, lane.name)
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
				if applied > 0 {
					s.logf("[overflow] done scope=%s probes=%d reason=all-compressed lane=%s", turn.Scope, probes, lane.name)
					return applied, nil
				}
				return 0, fmt.Errorf("overflow: no compressible messages before the protected tail")
			}
			cursor.wrap()
			feedback = ""
			continue
		}
		maxCount := safeMessagePrefix(turn.Messages, start, end, end)
		if maxCount <= start {
			if startedAtFirst {
				if applied > 0 {
					s.logf("[overflow] done scope=%s probes=%d reason=all-compressed lane=%s", turn.Scope, probes, lane.name)
					return applied, nil
				}
				return 0, fmt.Errorf("overflow: no compressible messages before the protected tail")
			}
			cursor.wrap()
			feedback = ""
			continue
		}
		fullBody, err := lane.full(turn, start, maxCount, feedback)
		if err != nil {
			return applied, err
		}
		if chars := utf8.RuneCount(fullBody); l > chars {
			l = chars
		}
		count, body, err := lane.window(turn, start, maxCount, l, feedback)
		if err != nil {
			return applied, err
		}
		if count <= start {
			fullChars := utf8.RuneCount(fullBody)
			if l >= fullChars {
				return applied, fmt.Errorf("overflow: probe budget %d leaves no usable prefix", l)
			}
			l = growOverflowBudget(l, fullChars)
			continue
		}
		s.logf("[overflow] probe scope=%s n=%d window=%d..%d limit=%d body_chars=%d l=%d lane=%s", turn.Scope, probes, start, count, maxCount, utf8.RuneCount(body), l, lane.name)
		status, respBody, err := lane.post(r, body)
		if err != nil {
			feedback = ""
			s.logf("[overflow] probe-transport scope=%s n=%d err=%v lane=%s", turn.Scope, probes, err, lane.name)
			if failErr := overflowFailure(&failures, "probe transport: "+err.Error()); failErr != nil {
				return applied, failErr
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
					return applied, fmt.Errorf("overflow: probe cannot shrink below %d", l)
				}
				l = next
				feedback = ""
				continue
			}
			if terminalProbeStatus(status, respBody) {
				reason := fmt.Sprintf("probe status %d: %s", status, truncateForLog(string(respBody), 300))
				s.logf("[overflow] probe-terminal scope=%s n=%d %s lane=%s", turn.Scope, probes, reason, lane.name)
				return applied, fmt.Errorf("%w: %s", errProbeTerminal, reason)
			}
			feedback = ""
			reason := fmt.Sprintf("probe status %d: %s", status, truncateForLog(string(respBody), 300))
			s.logf("[overflow] probe-failed scope=%s n=%d %s lane=%s", turn.Scope, probes, reason, lane.name)
			if failErr := overflowFailure(&failures, reason); failErr != nil {
				return applied, failErr
			}
			continue
		}
		text, parseErr := lane.answer(respBody)
		if parseErr != nil {
			feedback = ""
			s.logf("[overflow] probe-decode scope=%s n=%d err=%v lane=%s body=%s", turn.Scope, probes, parseErr, lane.name, truncateForLog(string(respBody), 200))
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
				return applied, failErr
			}
			continue
		}
		answer, parseErr := parseOverflowAnswer(text)
		if parseErr != nil {
			feedback = parseErr.Error()
			s.logf("[overflow] unparsable scope=%s n=%d err=%v", turn.Scope, probes, parseErr)
			if failErr := overflowFailure(&failures, parseErr.Error()); failErr != nil {
				return applied, failErr
			}
			continue
		}
		calls, hasRanges, nextRef, hasNext := answer.Calls, answer.HasRanges, answer.NextRef, answer.HasNext
		visible := overflowVisibleRefs(turn.Messages, turn.Compressible, start, count)
		if hasRanges {
			appliedNow, applyErr := s.applyOverflowCalls(r.Context(), turn, visible, calls)
			if appliedNow > 0 {
				applied += appliedNow
				failures = 0
			}
			if applyErr != nil {
				feedback = applyErr.Error()
				s.logf("[overflow] invalid scope=%s n=%d applied=%d err=%v", turn.Scope, probes, appliedNow, applyErr)
				if appliedNow == 0 {
					if failErr := overflowFailure(&failures, applyErr.Error()); failErr != nil {
						return applied, failErr
					}
				}
				continue
			}
			feedback = ""
			*turn = *s.refreshPreparedTurn(turn)
		}
		if answer.NextErr != nil {
			feedback = answer.NextErr.Error()
			s.logf("[overflow] invalid-next scope=%s n=%d err=%v", turn.Scope, probes, answer.NextErr)
			if failErr := overflowFailure(&failures, answer.NextErr.Error()); failErr != nil {
				return applied, failErr
			}
			continue
		}
		endReached := count >= maxCount
		if hasRanges {
			endReached = false
		}
		if hasNext {
			if !cursor.advance(turn.Messages, turn.Compressible, visible, nextRef) {
				feedback = fmt.Sprintf("NEXT %s is not usable: it must be visible in this probe and later than the current window start", nextRef)
				s.logf("[overflow] invalid-next scope=%s n=%d ref=%s start=%d", turn.Scope, probes, nextRef, start)
				if failErr := overflowFailure(&failures, feedback); failErr != nil {
					return applied, failErr
				}
				continue
			}
			l = growOverflowBudget(l, utf8.RuneCount(fullBody))
			if endReached {
				if startedAtFirst {
					s.logf("[overflow] done scope=%s probes=%d reason=model-saw-all-next lane=%s", turn.Scope, probes, lane.name)
					return applied, nil
				}
				cursor.wrap()
				feedback = ""
				s.logf("[overflow] wrap scope=%s probes=%d reason=window-end lane=%s", turn.Scope, probes, lane.name)
				continue
			}
			s.logf("[overflow] next scope=%s n=%d ref=%s start=%d lane=%s", turn.Scope, probes, nextRef, start, lane.name)
			continue
		}
		if endReached {
			if startedAtFirst {
				s.logf("[overflow] done scope=%s probes=%d reason=model-saw-all lane=%s", turn.Scope, probes, lane.name)
				return applied, nil
			}
			if hasRanges {
				l = growOverflowBudget(l, utf8.RuneCount(fullBody))
			}
			failures = 0
			cursor.wrap()
			feedback = ""
			s.logf("[overflow] wrap scope=%s probes=%d reason=window-end lane=%s", turn.Scope, probes, lane.name)
			continue
		}
		if hasRanges {
			l = growOverflowBudget(l, utf8.RuneCount(fullBody))
			continue
		}
		feedback = "the previous answer contained neither compress blocks nor NEXT; return blocks, a NEXT line, or NONE only when this window reaches the protected tail"
		s.logf("[overflow] no-ranges scope=%s n=%d window=%d..%d limit=%d", turn.Scope, probes, start, count, maxCount)
		if failErr := overflowFailure(&failures, "model returned neither blocks nor NEXT"); failErr != nil {
			return applied, failErr
		}
	}
}
