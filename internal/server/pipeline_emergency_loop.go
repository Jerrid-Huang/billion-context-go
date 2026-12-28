package server

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"billioncontext/internal/pipeline/session"
)

// Transferable from the old adaptive overflow loop: character budgets, retry
// ceilings and the per-window probe timeout.
const (
	overflowFailureLimit         = 3
	overflowRetryLimit           = 3
	overflowMinBudget            = 1024
	overflowParallelProbeTimeout = 15 * time.Minute
	emergencyJobTimeout          = 4 * time.Hour
	pipelineEmergencyMaxImages   = 10
)

// errProbeTerminal marks an upstream rejection that retrying cannot fix: an
// exhausted key budget, a rejected credential, or a model the account may not
// use. The emergency job stops at once instead of re-probing.
var errProbeTerminal = errors.New("upstream rejected the compression probe")

// errProbeContextOverflow marks a probe window that is too large for the
// provider. Only this outcome shrinks the window budget; ordinary probe
// failures keep the window and count toward the consecutive-failure limit.
var errProbeContextOverflow = errors.New("probe context overflow")

// errProbeImageLimit marks a probe rejected specifically for carrying too many
// image items. The image budget adapts separately from l.
var errProbeImageLimit = errors.New("probe image limit")

// errProbeBudgetTooSmall means the current character budget cannot fit even one
// compression unit in a window. It is not an upstream failure: the adaptive
// loop grows the window instead of backing off.
var errProbeBudgetTooSmall = errors.New("overflow: probe budget leaves no usable prefix")

// pipelineOverflowWindow is one disjoint slice of the compressible view prefix
// that can be probed on its own: refs are the mN/bN tags visible inside it.
type pipelineOverflowWindow struct {
	start, count int
	refs         map[string]bool
}

// pipelineOverflowProbeAnswer is one window probe outcome. calls holds the
// compression ranges parsed from the model's plain-text answer.
type pipelineOverflowProbeAnswer struct {
	window pipelineOverflowWindow
	ranges []pipelineRangeSpec
	err    error
}

func pipelineProtocolName(turn *preparedTurn) string {
	if turn == nil {
		return ""
	}
	if turn.Protocol != "" {
		return turn.Protocol
	}
	return turn.Lane
}

// pipelineEmergencyCapChars limits the trigger size used to derive the initial
// per-window budget. The outbound guard never ships a body above 8 MiB, so the
// first window budget is at most 4 MiB.
func pipelineEmergencyCapChars(n int) int {
	if n <= 0 {
		return 1
	}
	if n > pipelineMaxOutboundBytes {
		return pipelineMaxOutboundBytes
	}
	return n
}

// pipelineEmergencyInitialBudget returns l, the per-window character budget.
func pipelineEmergencyInitialBudget(failedBodyChars int) int {
	failedBodyChars = pipelineEmergencyCapChars(failedBodyChars)
	l := failedBodyChars / 2
	if l < overflowMinBudget {
		l = overflowMinBudget
		if l >= failedBodyChars && failedBodyChars > 1 {
			l = failedBodyChars - 1
		}
	}
	return l
}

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

// growOverflowBudget raises the per-window budget after a successful
// batch or when the current budget cannot fit any prefix.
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

// shrinkOverflowBudget halves the per-window budget after a failed batch.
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

// foldPipelineEmergency is the single adaptive emergency-compression loop on
// the new pipeline session. It sends a whole batch of compression-only windows
// concurrently with no concurrency cap and adapts the character budget from the
// batch outcome: any failed request backs the window off, all-success grows it.
// A full-context probe ends the loop only when the whole current context is
// accepted with no further ranges.
func (s *Server) foldPipelineEmergency(ctx context.Context, r *http.Request, turn *preparedTurn, failedBodyChars int) (int, error) {
	if turn == nil || turn.Pipeline == nil {
		return 0, fmt.Errorf("overflow: no pipeline session for this turn")
	}
	if failedBodyChars <= 0 {
		failedBodyChars = 1
	}
	failedBodyChars = pipelineEmergencyCapChars(failedBodyChars)
	l := pipelineEmergencyInitialBudget(failedBodyChars)
	batches := 0
	failures := 0
	committed := 0
	feedback := ""
	lane := pipelineProtocolName(turn)
	initialImages := pipelineViewImageCount(turn.Pipeline.View)
	imageCap := pipelineEmergencyMaxImages
	if initialImages > 0 {
		imageCap = initialImages
	}
	imageFrozen := initialImages == 0
	imageAscending := false
	imageLastGood := 0
	imageLimited := false
	s.logf("[overflow] trigger scope=%s failed_body_chars=%d initial_l=%d images=%d image_cap=%d lane=%s", turn.Scope, failedBodyChars, l, initialImages, imageCap, lane)
	confirmFull := func() (bool, error) {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		answer := s.probePipelineFullContext(r, turn, feedback)
		if answer.err != nil {
			if errors.Is(answer.err, errProbeImageLimit) {
				imageLimited = true
				if imageCap > 1 {
					if imageAscending && imageLastGood > 0 {
						imageCap = imageLastGood
						imageFrozen = true
					} else {
						imageCap /= 2
						if imageCap < 1 {
							imageCap = 1
						}
						imageFrozen = false
					}
					imageAscending = false
					imageLastGood = 0
					s.logf("[overflow] image-limit-full scope=%s image_cap=%d frozen=%v lane=%s", turn.Scope, imageCap, imageFrozen, lane)
					return false, nil
				}
			}
			return false, answer.err
		}
		if len(answer.ranges) == 0 {
			s.logf("[overflow] done scope=%s batches=%d reason=probe-full-context lane=%s", turn.Scope, batches, lane)
			return true, nil
		}
		committedNow, applyErr := s.applyPipelineOverflowBatch(ctx, turn, []pipelineOverflowProbeAnswer{answer})
		if committedNow > 0 {
			committed += committedNow
			return false, nil
		}
		if applyErr != nil {
			return false, applyErr
		}
		return false, fmt.Errorf("overflow: full-context probe returned ranges that did not commit")
	}
	for {
		if err := ctx.Err(); err != nil {
			return committed, err
		}
		view := &turn.Pipeline.View
		// A request rejected for its image count only needs enough folds to bring
		// the visible view back under the provider's item cap.
		if imageLimited && imageFrozen && pipelineViewImageCount(*view) <= imageCap {
			s.logf("[overflow] done scope=%s batches=%d reason=image-limit images=%d image_cap=%d lane=%s", turn.Scope, batches, pipelineViewImageCount(*view), imageCap, lane)
			return committed, nil
		}
		end := pipelineProtectedEnd(*view)
		start := 0
		if !pipelineRangeHasUnit(*view, start, end) {
			stop, err := confirmFull()
			if stop {
				return committed, nil
			}
			if err != nil {
				return committed, err
			}
			continue
		}
		maxCount := safePipelineWindowEnd(*view, start, end, end, lane)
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
		windows := splitPipelineOverflowWindows(*view, start, maxCount, l, imageCap, 0, lane)
		if len(windows) > 0 {
			kept := windows[:0]
			for _, w := range windows {
				if pipelineWindowHasUnit(*view, w) {
					kept = append(kept, w)
				}
			}
			windows = kept
		}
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
		maxWindowImages := 0
		for _, w := range windows {
			if count := pipelineWindowImages(*view, w); count > maxWindowImages {
				maxWindowImages = count
			}
		}
		s.logf("[overflow] batch scope=%s n=%d windows=%d window=%d..%d l=%d image_cap=%d max_window_images=%d lane=%s", turn.Scope, batches, len(windows), start, maxCount, l, imageCap, maxWindowImages, lane)
		answers := s.probePipelineOverflowWindows(ctx, r, turn, windows, l, feedback)
		if err := ctx.Err(); err != nil {
			return committed, err
		}
		ordinaryFailed := false
		contextOverflow := false
		imageLimitFailed := false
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
			if errors.Is(answer.err, errProbeImageLimit) {
				imageLimitFailed = true
				s.logf("[overflow] probe-image-limit scope=%s n=%d window=%d..%d l=%d image_cap=%d err=%v lane=%s", turn.Scope, batches, answer.window.start, answer.window.count, l, imageCap, answer.err, lane)
				continue
			}
			if errors.Is(answer.err, errProbeContextOverflow) {
				contextOverflow = true
				s.logf("[overflow] probe-too-long scope=%s n=%d window=%d..%d l=%d err=%v lane=%s", turn.Scope, batches, answer.window.start, answer.window.count, l, answer.err, lane)
				continue
			}
			ordinaryFailed = true
			if failureErr == nil {
				failureErr = answer.err
			}
			if errors.Is(answer.err, errProbeTerminal) && terminalErr == nil {
				terminalErr = answer.err
			}
			s.logf("[overflow] probe-failed scope=%s n=%d window=%d..%d l=%d err=%v lane=%s", turn.Scope, batches, answer.window.start, answer.window.count, l, answer.err, lane)
		}
		committedNow, applyErr := s.applyPipelineOverflowBatch(ctx, turn, answers)
		if applyErr != nil {
			ordinaryFailed = true
			if failureErr == nil {
				failureErr = applyErr
			}
			s.logf("[overflow] invalid scope=%s n=%d committed=%d err=%v lane=%s", turn.Scope, batches, committedNow, applyErr, lane)
		}
		if committedNow > 0 {
			committed += committedNow
			failures = 0
		}
		if terminalErr != nil {
			return committed, terminalErr
		}
		if imageLimitFailed {
			imageLimited = true
			adapted := false
			if imageCap > 1 {
				if !imageFrozen && imageAscending && imageLastGood > 0 {
					imageCap = imageLastGood
					imageFrozen = true
					adapted = true
				} else if !imageFrozen {
					imageCap /= 2
					if imageCap < 1 {
						imageCap = 1
					}
					adapted = true
				} else {
					// The frozen cap was contradicted by an image rejection;
					// resume the exponential search from a smaller value.
					imageFrozen = false
					imageCap /= 2
					if imageCap < 1 {
						imageCap = 1
					}
					adapted = true
				}
				imageAscending = false
				imageLastGood = 0
				s.logf("[overflow] image-limit-shrink scope=%s image_cap=%d frozen=%v lane=%s", turn.Scope, imageCap, imageFrozen, lane)
			}
			if adapted {
				if committedNow > 0 {
					failures = 0
				}
				if contextOverflow {
					l = shrinkOverflowBudget(l)
				}
				if !ordinaryFailed {
					feedback = ""
					s.logf("[overflow] image-limit-next scope=%s batches=%d image_cap=%d lane=%s", turn.Scope, batches, imageCap, lane)
					continue
				}
			}
			if !adapted {
				ordinaryFailed = true
				if failureErr == nil {
					failureErr = fmt.Errorf("%w: image limit", errProbeImageLimit)
				}
			}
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
		if !imageFrozen && initialImages > 0 {
			if maxWindowImages >= imageCap {
				imageLastGood = imageCap
				imageAscending = true
				imageCap++
				s.logf("[overflow] image-limit-rise scope=%s image_cap=%d lane=%s", turn.Scope, imageCap, lane)
			} else if imageAscending && imageLastGood > 0 {
				imageCap = imageLastGood
				imageFrozen = true
				imageAscending = false
				s.logf("[overflow] image-limit-fixed scope=%s image_cap=%d lane=%s", turn.Scope, imageCap, lane)
			}
		}
		l = growOverflowBudget(l, l*2)
	}
}

func pipelineProbeStatusError(status int, respBody []byte) error {
	if isImageLimitError(respBody) {
		return fmt.Errorf("%w: status %d", errProbeImageLimit, status)
	}
	if isContextOverflow(status, respBody) {
		return fmt.Errorf("%w: status %d", errProbeContextOverflow, status)
	}
	if terminalProbeStatus(status, respBody) {
		return fmt.Errorf("%w: probe status %d: %s", errProbeTerminal, status, pipelineTruncateForLog(string(respBody), 300))
	}
	return fmt.Errorf("probe status %d: %s", status, pipelineTruncateForLog(string(respBody), 300))
}

// probePipelineFullContext sends the entire current context as the final normal
// check. The emergency loop stops only when this full-context probe is accepted
// with no further compress ranges.
func (s *Server) probePipelineFullContext(r *http.Request, turn *preparedTurn, feedback string) pipelineOverflowProbeAnswer {
	if turn == nil || turn.Pipeline == nil {
		return pipelineOverflowProbeAnswer{err: fmt.Errorf("overflow: no turn for full-context probe")}
	}
	view := turn.Pipeline.View
	answer := pipelineOverflowProbeAnswer{window: pipelineOverflowWindow{start: 0, count: len(view.Elements)}}
	allowedEnd := pipelineProtectedEnd(view)
	answer.window.refs = pipelineVisibleRefMap(view, 0, allowedEnd)
	protocolName := pipelineProtocolName(turn)
	body, err := buildPipelineProbeBody(turn.Pipeline, protocolName, 0, len(view.Elements), true, feedback, 0, allowedEnd)
	if err != nil {
		answer.err = err
		return answer
	}
	status, respBody, err := s.postPipelineEmergencyProbe(r, body, protocolName)
	if err != nil {
		answer.err = fmt.Errorf("probe transport: %w", err)
		return answer
	}
	if status < 200 || status >= 300 {
		answer.err = pipelineProbeStatusError(status, respBody)
		return answer
	}
	text, err := pipelineProbeAnswerText(protocolName, respBody)
	if err != nil {
		answer.err = fmt.Errorf("decode probe: %w", err)
		return answer
	}
	parsed, err := parsePipelineOverflowAnswer(text)
	if err != nil {
		answer.err = err
		return answer
	}
	answer.ranges = parsed.ranges
	return answer
}

// probePipelineOverflowWindows runs one probe per window concurrently with no
// concurrency cap and returns answers in window order. Each probe reports the
// window it actually used (the longest prefix that fits the character budget).
func (s *Server) probePipelineOverflowWindows(ctx context.Context, r *http.Request, turn *preparedTurn, windows []pipelineOverflowWindow, budget int, feedback string) []pipelineOverflowProbeAnswer {
	answers := make([]pipelineOverflowProbeAnswer, len(windows))
	if len(windows) == 0 {
		return answers
	}
	protocolName := pipelineProtocolName(turn)
	var wg sync.WaitGroup
	for i := range windows {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			w := windows[i]
			answer := pipelineOverflowProbeAnswer{window: w}
			probeCtx, cancel := context.WithTimeout(r.Context(), overflowParallelProbeTimeout)
			defer cancel()
			if err := ctx.Err(); err != nil {
				answer.err = err
				answers[i] = answer
				return
			}
			probeReq := r.WithContext(probeCtx)
			count, body, err := s.longestPipelineProbe(turn, w.start, w.count, budget, feedback)
			if err != nil {
				answer.err = err
				answers[i] = answer
				return
			}
			if count <= w.start || len(body) == 0 {
				answer.err = errProbeBudgetTooSmall
				answers[i] = answer
				return
			}
			w.count = count
			view := turn.Pipeline.View
			w.refs = pipelineVisibleRefMap(view, w.start, count)
			answer.window = w
			status, respBody, err := s.postPipelineEmergencyProbe(probeReq, body, protocolName)
			if err != nil {
				answer.err = fmt.Errorf("probe transport: %w", err)
				answers[i] = answer
				return
			}
			if status < 200 || status >= 300 {
				answer.err = pipelineProbeStatusError(status, respBody)
				answers[i] = answer
				return
			}
			text, err := pipelineProbeAnswerText(protocolName, respBody)
			if err != nil {
				answer.err = fmt.Errorf("decode probe: %w", err)
				answers[i] = answer
				return
			}
			parsed, err := parsePipelineOverflowAnswer(text)
			if err != nil {
				answer.err = err
				answers[i] = answer
				return
			}
			answer.ranges = parsed.ranges
			answers[i] = answer
		}(i)
	}
	wg.Wait()
	return answers
}

// longestPipelineProbe binary-searches the longest safe element prefix whose
// encoded probe body fits limit. A prefix always ends on a view element and
// never cuts a merged wire run for lanes that merge adjacent roles.
func (s *Server) longestPipelineProbe(turn *preparedTurn, start, end, limit int, feedback string) (int, []byte, error) {
	if turn == nil || turn.Pipeline == nil {
		return 0, nil, fmt.Errorf("overflow: no pipeline session for this probe")
	}
	if start < 0 {
		start = 0
	}
	view := turn.Pipeline.View
	if end > len(view.Elements) {
		end = len(view.Elements)
	}
	protocolName := pipelineProtocolName(turn)
	bestCount := start
	var bestBody []byte
	lo, hi := start+1, end
	for lo <= hi {
		mid := (lo + hi) / 2
		count := safePipelineWindowEnd(view, start, mid, end, protocolName)
		if count <= start {
			lo = mid + 1
			continue
		}
		body, err := buildPipelineProbeBody(turn.Pipeline, protocolName, start, count, false, feedback, start, count)
		if err != nil {
			if protocolName == "google" {
				hi = mid - 1
				continue
			}
			return 0, nil, err
		}
		if utf8.RuneCount(body) <= limit {
			if protocolName == "google" && pipelineWindowUserRefCount(view, start, end) > 0 && pipelineWindowUserRefCount(view, start, count) < 1 {
				lo = mid + 1
				continue
			}
			if len(pipelineVisibleRefList(view, start, count)) < 1 {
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

// applyPipelineOverflowBatch commits every accepted range from a set of parallel
// probe answers against ONE local view snapshot. The refs in a window refer to
// the view the probe was built from, so the batch resolves every range before
// replacing any of them and never re-matches the ledger.
func (s *Server) applyPipelineOverflowBatch(ctx context.Context, turn *preparedTurn, answers []pipelineOverflowProbeAnswer) (int, error) {
	if turn == nil || turn.Pipeline == nil {
		return 0, nil
	}
	sess := turn.Pipeline
	type acceptedRange struct {
		spec        pipelineRangeSpec
		first, last int
	}
	accepted := make([]acceptedRange, 0, len(answers))
	var firstErr error
	for _, answer := range answers {
		if answer.err != nil {
			if errors.Is(answer.err, errProbeContextOverflow) || errors.Is(answer.err, errProbeBudgetTooSmall) {
				continue
			}
			if firstErr == nil {
				firstErr = answer.err
			}
			continue
		}
		for _, spec := range answer.ranges {
			startRef := strings.TrimSpace(spec.StartRef)
			endRef := strings.TrimSpace(spec.EndRef)
			if startRef == "" || !answer.window.refs[startRef] {
				if firstErr == nil {
					firstErr = fmt.Errorf("range %s is not visible in this window", startRef)
				}
				continue
			}
			if endRef != "" && !answer.window.refs[endRef] {
				if firstErr == nil {
					firstErr = fmt.Errorf("range end %s is not visible in this window", endRef)
				}
				continue
			}
			first, ok := sess.View.ElementOfRef(startRef)
			if !ok {
				if firstErr == nil {
					firstErr = fmt.Errorf("range %s: not a visible mNNNNN unit or bN block", startRef)
				}
				continue
			}
			last := first
			if endRef != "" {
				parsed, ok := sess.View.ElementOfRef(endRef)
				if !ok {
					if firstErr == nil {
						firstErr = fmt.Errorf("range end %s: not a visible mNNNNN unit or bN block", endRef)
					}
					continue
				}
				last = parsed
			}
			if last < first {
				if firstErr == nil {
					firstErr = fmt.Errorf("range %s\u2013%s: the range ends before it starts", startRef, endRef)
				}
				continue
			}
			overlap := false
			for _, prev := range accepted {
				if !(last < prev.first || first > prev.last) {
					overlap = true
					break
				}
			}
			if overlap {
				if firstErr == nil {
					firstErr = fmt.Errorf("compress range %s\u2013%s overlaps another range in this batch", startRef, endRef)
				}
				continue
			}
			accepted = append(accepted, acceptedRange{spec: spec, first: first, last: last})
		}
	}
	if len(accepted) == 0 {
		return 0, firstErr
	}
	specs := make([]session.EmergencyRange, 0, len(accepted))
	for _, item := range accepted {
		specs = append(specs, session.EmergencyRange{
			StartRef: item.spec.StartRef,
			EndRef:   item.spec.EndRef,
			Summary:  item.spec.Summary,
		})
	}
	committed, err := sess.CompressEmergencyRanges(ctx, specs)
	if err != nil && firstErr == nil {
		firstErr = err
	}
	return committed, firstErr
}
