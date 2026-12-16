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
// batch of compression windows concurrently (bounded by overflowParallelProbes)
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
	applied := 0
	feedback := ""
	s.logf("[overflow] trigger scope=%s failed_body_chars=%d initial_l=%d lane=%s", turn.Scope, failedBodyChars, l, lane.name)
	for {
		end := turn.ProtectedAt
		if end > len(turn.Messages) {
			end = len(turn.Messages)
		}
		start := 0
		for start < end && !compressibleAt(turn.Compressible, start) {
			start++
		}
		if start >= end || nextCompressible(turn.Compressible, start) >= end {
			if applied > 0 {
				s.logf("[overflow] done scope=%s batches=%d reason=all-compressed lane=%s", turn.Scope, batches, lane.name)
				return applied, nil
			}
			return 0, fmt.Errorf("overflow: no compressible messages before the protected tail")
		}
		maxCount := safeMessagePrefix(turn.Messages, start, end, end)
		if maxCount <= start {
			if applied > 0 {
				s.logf("[overflow] done scope=%s batches=%d reason=all-compressed lane=%s", turn.Scope, batches, lane.name)
				return applied, nil
			}
			return 0, fmt.Errorf("overflow: no compressible messages before the protected tail")
		}
		budget := overflowChunkBudget(l)
		windows := splitOverflowWindows(turn.Messages, turn.Compressible, start, maxCount, budget, 0)
		if len(windows) == 0 {
			if applied > 0 {
				s.logf("[overflow] done scope=%s batches=%d reason=all-compressed lane=%s", turn.Scope, batches, lane.name)
				return applied, nil
			}
			return 0, fmt.Errorf("overflow: no compressible windows before the protected tail")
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
		appliedNow, applyErr := s.applyOverflowWindowBatch(r.Context(), turn, answers)
		if applyErr != nil {
			ordinaryFailed = true
			if failureErr == nil {
				failureErr = applyErr
			}
			s.logf("[overflow] invalid scope=%s n=%d applied=%d err=%v lane=%s", turn.Scope, batches, appliedNow, applyErr, lane.name)
		}
		if appliedNow > 0 {
			applied += appliedNow
			failures = 0
			*turn = *s.refreshPreparedTurn(turn)
		}
		if terminalErr != nil {
			return applied, terminalErr
		}
		if budgetTooSmall && !ordinaryFailed && !contextOverflow {
			feedback = ""
			l = growOverflowBudget(l, l*2)
			continue
		}
		if contextOverflow {
			if ordinaryFailed && appliedNow == 0 {
				failures++
				if failures >= overflowFailureLimit {
					reason := "batch failed"
					if failureErr != nil {
						reason = failureErr.Error()
					}
					return applied, fmt.Errorf("overflow: %d consecutive failures (last: %s)", failures, reason)
				}
			} else if appliedNow > 0 {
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
			if appliedNow == 0 {
				failures++
				if failures >= overflowFailureLimit {
					reason := "batch failed"
					if failureErr != nil {
						reason = failureErr.Error()
					}
					return applied, fmt.Errorf("overflow: %d consecutive failures (last: %s)", failures, reason)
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
		if appliedNow == 0 {
			s.logf("[overflow] done scope=%s batches=%d reason=model-saw-all lane=%s", turn.Scope, batches, lane.name)
			return applied, nil
		}
		l = growOverflowBudget(l, l*2)
	}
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
