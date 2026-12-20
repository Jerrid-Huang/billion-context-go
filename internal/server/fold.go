package server

import (
	"errors"
	"fmt"
	"net/http"
)

// foldLane is the protocol surface an emergency fold needs: build the probe
// body for a window, shrink it down to a character budget, post the
// non-streaming request, and read the model's answer text. Everything else -
// windows, the budget, retries and the commit of returned ranges - is shared by
// every lane.
type foldLane struct {
	name   string
	full   func(turn *preparedTurn, start, maxCount int, feedback string) ([]byte, error)
	window func(turn *preparedTurn, start, maxCount, budget int, feedback string) (int, []byte, error)
	post   func(r *http.Request, body []byte) (int, []byte, error)
	answer func(respBody []byte) (string, error)
}

// foldEmergency is the single emergency-compression loop. It sends a whole
// batch of compression windows concurrently with no concurrency cap
// and adapts the character budget from the batch outcome: any failed request
// backs the window off, all-success grows it. There is no separate calibration
// probe; the compression requests themselves carry the current window.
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
	batches := 0
	failures := 0
	committed := 0
	feedback := ""
	initialImages := turn.imageCount()
	imageLimited := initialImages > maxRequestImages
	s.logf("[overflow] trigger scope=%s failed_body_chars=%d initial_l=%d images=%d lane=%s", turn.Scope, failedBodyChars, l, initialImages, lane.name)
	confirmFull := func() (bool, error) {
		answer := s.probeFullContext(r, turn, lane, feedback)
		if answer.err != nil {
			return false, answer.err
		}
		if len(answer.calls.Ranges) == 0 {
			s.logf("[overflow] done scope=%s batches=%d reason=probe-full-context lane=%s", turn.Scope, batches, lane.name)
			return true, nil
		}
		committedNow, applyErr := s.applyOverflowWindowBatch(r.Context(), turn, []overflowWindowAnswer{answer})
		if committedNow > 0 {
			committed += committedNow
			*turn = *s.refreshPreparedTurn(turn)
			return false, nil
		}
		if applyErr != nil {
			return false, applyErr
		}
		return false, fmt.Errorf("overflow: full-context probe returned ranges that did not commit")
	}
	for {
		// A request rejected for its image count only needs enough folds to
		// bring the visible view back under the provider's item cap.
		if imageLimited && turn.imageCount() <= maxRequestImages {
			s.logf("[overflow] done scope=%s batches=%d reason=image-limit images=%d lane=%s", turn.Scope, batches, turn.imageCount(), lane.name)
			return committed, nil
		}
		end := turn.ProtectedAt
		if end > len(turn.Messages) {
			end = len(turn.Messages)
		}
		start := 0
		for start < end && !compressibleAt(turn.Compressible, start) {
			start++
		}
		if start >= end || nextCompressible(turn.Compressible, start) >= end {
			stop, err := confirmFull()
			if stop {
				return committed, nil
			}
			if err != nil {
				return committed, err
			}
			continue
		}
		maxCount := safeMessagePrefix(turn.Messages, start, end, end)
		if maxCount <= start {
			stop, err := confirmFull()
			if stop {
				return committed, nil
			}
			if err != nil {
				return committed, err
			}
			continue
		}
		budget := overflowChunkBudget(l)
		windows := splitOverflowWindows(turn.Messages, turn.Compressible, start, maxCount, budget, 0)
		if len(windows) == 0 {
			stop, err := confirmFull()
			if stop {
				return committed, nil
			}
			if err != nil {
				return committed, err
			}
			continue
		}
		batches++
		s.logf("[overflow] batch scope=%s n=%d windows=%d window=%d..%d l=%d char_budget=%d lane=%s", turn.Scope, batches, len(windows), start, maxCount, l, budget, lane.name)
		answers := s.probeOverflowFoldWindows(r, turn, lane, windows, l, feedback)
		ordinaryFailed := false
		contextOverflow := false
		budgetTooSmall := false
		terminalErr := error(nil)
		var failureErr error
		for _, answer := range answers {
			if answer.err == nil {
				continue
			}
			if errors.Is(answer.err, errProbeBudgetTooSmall) {
				budgetTooSmall = true
				continue
			}
			if errors.Is(answer.err, errProbeContextOverflow) {
				contextOverflow = true
				s.logf("[overflow] probe-too-long scope=%s n=%d window=%d..%d l=%d err=%v lane=%s", turn.Scope, batches, answer.window.start, answer.window.count, l, answer.err, lane.name)
				continue
			}
			ordinaryFailed = true
			if failureErr == nil {
				failureErr = answer.err
			}
			if errors.Is(answer.err, errProbeTerminal) && terminalErr == nil {
				terminalErr = answer.err
			}
			s.logf("[overflow] probe-failed scope=%s n=%d window=%d..%d l=%d err=%v lane=%s", turn.Scope, batches, answer.window.start, answer.window.count, l, answer.err, lane.name)
		}
		committedNow, applyErr := s.applyOverflowWindowBatch(r.Context(), turn, answers)
		if applyErr != nil {
			ordinaryFailed = true
			if failureErr == nil {
				failureErr = applyErr
			}
			s.logf("[overflow] invalid scope=%s n=%d committed=%d err=%v lane=%s", turn.Scope, batches, committedNow, applyErr, lane.name)
		}
		if committedNow > 0 {
			committed += committedNow
			failures = 0
			*turn = *s.refreshPreparedTurn(turn)
		}
		if terminalErr != nil {
			return committed, terminalErr
		}
		if budgetTooSmall && !ordinaryFailed && !contextOverflow {
			feedback = ""
			l = growOverflowBudget(l, l*2)
			continue
		}
		if contextOverflow {
			if ordinaryFailed && committedNow == 0 {
				failures++
				if failures >= overflowFailureLimit {
					reason := "batch failed"
					if failureErr != nil {
						reason = failureErr.Error()
					}
					return committed, fmt.Errorf("overflow: %d consecutive failures (last: %s)", failures, reason)
				}
			} else if committedNow > 0 {
				failures = 0
			}
			l = shrinkOverflowBudget(l)
			if failureErr != nil {
				feedback = failureErr.Error()
			} else {
				feedback = ""
			}
			continue
		}
		if ordinaryFailed {
			if committedNow == 0 {
				failures++
				if failures >= overflowFailureLimit {
					reason := "batch failed"
					if failureErr != nil {
						reason = failureErr.Error()
					}
					return committed, fmt.Errorf("overflow: %d consecutive failures (last: %s)", failures, reason)
				}
			} else {
				failures = 0
			}
			if failureErr != nil {
				feedback = failureErr.Error()
			} else {
				feedback = ""
			}
			continue
		}
		failures = 0
		feedback = ""
		if committedNow == 0 {
			stop, confirmErr := confirmFull()
			if stop {
				return committed, nil
			}
			if confirmErr != nil {
				return committed, confirmErr
			}
			continue
		}
		l = growOverflowBudget(l, l*2)
	}
}

// probeFullContext sends the entire current context as the final normal check.
// The emergency loop stops only when this full-context probe is accepted with no
// further compress ranges.
func (s *Server) probeFullContext(r *http.Request, turn *preparedTurn, lane foldLane, feedback string) overflowWindowAnswer {
	if turn == nil {
		return overflowWindowAnswer{err: fmt.Errorf("overflow: no turn for full-context probe")}
	}
	answer := overflowWindowAnswer{window: overflowWindow{start: 0, count: len(turn.Messages)}}
	count := len(turn.Messages)
	body, err := lane.full(turn, 0, count, feedback)
	if err != nil {
		answer.err = err
		return answer
	}
	answer.window.refs = overflowVisibleRefs(turn.Messages, turn.Compressible, 0, count)
	status, respBody, err := lane.post(r, body)
	if err != nil {
		answer.err = fmt.Errorf("probe transport: %w", err)
		return answer
	}
	if status < 200 || status >= 300 {
		if isContextOverflow(status, respBody) {
			answer.err = fmt.Errorf("%w: status %d", errProbeContextOverflow, status)
		} else if terminalProbeStatus(status, respBody) {
			answer.err = fmt.Errorf("%w: probe status %d: %s", errProbeTerminal, status, truncateForLog(string(respBody), 300))
		} else {
			answer.err = fmt.Errorf("probe status %d: %s", status, truncateForLog(string(respBody), 300))
		}
		return answer
	}
	text, err := lane.answer(respBody)
	if err != nil {
		answer.err = fmt.Errorf("decode probe: %w", err)
		return answer
	}
	parsed, err := parseOverflowAnswer(text)
	if err != nil {
		answer.err = err
		return answer
	}
	answer.calls = parsed.Calls
	answer.nextErr = parsed.NextErr
	return answer
}

// shrinkOverflowBudget halves the per-request window after a failed batch.
func shrinkOverflowBudget(current int) int {
	next := current / 2
	if next < overflowMinBudget {
		next = overflowMinBudget
	}
	if next >= current {
		return current
	}
	return next
}
