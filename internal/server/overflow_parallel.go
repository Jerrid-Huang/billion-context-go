package server

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"billioncontext/internal/core"
)

const (
	// overflowParallelProbeTimeout caps one chunk probe. Without it a stalled
	// upstream call blocks the whole batch, because the batch is committed at once.
	overflowParallelProbeTimeout = 15 * time.Minute
)

// overflowWindow is one disjoint slice of the compressible prefix that can be
// probed on its own: refs are the mNNNNN tags visible inside it.
type overflowWindow struct {
	start, count int
	refs         map[string]bool
}

type overflowWindowAnswer struct {
	window  overflowWindow
	calls   core.CompressCall
	nextErr error
	err     error
}

// probeOverflowWindows runs one probe per window concurrently with no
// concurrency cap and returns the answers in window order. Each probe reports
// the window it actually used (a probe may trim the slice to the character
// budget).
func (s *Server) probeOverflowWindows(windows []overflowWindow, probe func(overflowWindow) overflowWindowAnswer) []overflowWindowAnswer {
	answers := make([]overflowWindowAnswer, len(windows))
	if len(windows) == 0 {
		return answers
	}
	var wg sync.WaitGroup
	for i := range windows {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			answers[i] = probe(windows[i])
		}(i)
	}
	wg.Wait()
	return answers
}

// probeOverflowFoldWindows runs every chunk of one adaptive batch concurrently.
// The requests are real compression requests: each carries its own visible
// window and asks the model to fold whatever it can see, so no separate
// calibration probe is needed. The caller adapts the shared character budget
// from the whole batch result.
func (s *Server) probeOverflowFoldWindows(r *http.Request, turn *preparedTurn, lane foldLane, windows []overflowWindow, budget int, feedback string) []overflowWindowAnswer {
	return s.probeOverflowWindows(windows, func(w overflowWindow) overflowWindowAnswer {
		ctx, cancel := context.WithTimeout(r.Context(), overflowParallelProbeTimeout)
		defer cancel()
		probeReq := r.WithContext(ctx)
		count, body, err := lane.window(turn, w.start, w.count, budget, feedback)
		if err != nil {
			return overflowWindowAnswer{window: w, err: err}
		}
		if count <= w.start || len(body) == 0 {
			return overflowWindowAnswer{window: w, err: errProbeBudgetTooSmall}
		}
		w.count = count
		w.refs = overflowVisibleRefs(turn.Messages, turn.Compressible, w.start, count)
		status, respBody, err := lane.post(probeReq, body)
		if err != nil {
			return overflowWindowAnswer{window: w, err: fmt.Errorf("probe transport: %w", err)}
		}
		if status < 200 || status >= 300 {
			if isContextOverflow(status, respBody) {
				return overflowWindowAnswer{window: w, err: fmt.Errorf("%w: status %d", errProbeContextOverflow, status)}
			}
			if terminalProbeStatus(status, respBody) {
				return overflowWindowAnswer{window: w, err: fmt.Errorf("%w: probe status %d: %s", errProbeTerminal, status, truncateForLog(string(respBody), 300))}
			}
			return overflowWindowAnswer{window: w, err: fmt.Errorf("probe status %d: %s", status, truncateForLog(string(respBody), 300))}
		}
		text, err := lane.answer(respBody)
		if err != nil {
			return overflowWindowAnswer{window: w, err: fmt.Errorf("decode probe: %w", err)}
		}
		answer, err := parseOverflowAnswer(text)
		if err != nil {
			return overflowWindowAnswer{window: w, err: err}
		}
		return overflowWindowAnswer{window: w, calls: answer.Calls, nextErr: answer.NextErr}
	})
}

// overflowChunkBudget converts the probe body character budget into the
// message-window budget used to split a batch. It keeps room for the system
// prompt, the compression instruction and JSON scaffolding.
func overflowChunkBudget(charLimit int) int {
	budget := charLimit - 8192
	budget = budget * 4 / 5
	if budget < 4096 {
		budget = 4096
	}
	return budget
}

// applyOverflowWindowBatch commits every accepted range from a set of parallel
// probe answers against ONE view snapshot. The refs in a window refer to the
// view the probe was built from, so the batch must not re-render between
// ranges; flatSession.CompressRanges does exactly that and renders once.
func (s *Server) applyOverflowWindowBatch(ctx context.Context, turn *preparedTurn, answers []overflowWindowAnswer) (int, error) {
	if turn == nil || turn.Flat == nil {
		return 0, nil
	}
	ranges := make([]flatRange, 0, len(answers))
	firstErr := error(nil)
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
		if answer.nextErr != nil && firstErr == nil {
			firstErr = answer.nextErr
		}
		for _, spec := range answer.calls.Ranges {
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
			ranges = append(ranges, flatRange{StartRef: startRef, EndRef: endRef, Summary: spec.Summary})
		}
	}
	if len(ranges) == 0 {
		return 0, firstErr
	}
	committed, errs := turn.Flat.CompressRanges(ctx, ranges)
	for _, err := range errs {
		if firstErr == nil {
			firstErr = err
		}
	}
	return committed, firstErr
}

// overflowMessageChars estimates one message's encoded size. The JSON encoder
// adds scaffolding and escaping; the caller keeps a safety margin.
func overflowMessageChars(message core.CoreMessage) int {
	size := len(message.ACPPrefix) + len(message.TextBody()) + 64
	if message.ImageBase64 != "" {
		size += len(message.ImageBase64) + 32
	}
	return size
}

// splitOverflowWindows packs messages into contiguous chunks whose estimated
// encoded size stays under charBudget. Every boundary is aligned to a
// compression unit, and the chunks together cover [start,end) without gaps.
func splitOverflowWindows(messages []core.CoreMessage, compressible []bool, start, end, charBudget, maxWindows int) []overflowWindow {
	if charBudget < 1 {
		charBudget = 1
	}
	if start < 0 {
		start = 0
	}
	if end > len(messages) {
		end = len(messages)
	}
	windows := make([]overflowWindow, 0, 8)
	for pos := start; pos < end && (maxWindows <= 0 || len(windows) < maxWindows); {
		aligned := alignProbeStart(messages, pos)
		if aligned < start {
			aligned = start
		}
		used := 0
		images := 0
		next := aligned
		for next < end {
			size := overflowMessageChars(messages[next])
			if used+size > charBudget && next > aligned {
				break
			}
			// Every probe is itself an upstream request: keep each window under
			// the image cap so a probe can fold the images it names instead of
			// failing the same image-limit check it is trying to repair.
			msgImages := messageImageCount(messages[next])
			if images+msgImages > maxRequestImages && next > aligned {
				break
			}
			used += size
			images += msgImages
			next++
		}
		count := safeMessagePrefix(messages, aligned, next, end)
		if count <= aligned {
			count = aligned + 1
			if count > end {
				break
			}
		}
		refs := overflowVisibleRefs(messages, compressible, aligned, count)
		if len(refs) > 0 {
			windows = append(windows, overflowWindow{start: aligned, count: count, refs: refs})
		}
		if count <= pos {
			break
		}
		pos = count
	}
	return windows
}
