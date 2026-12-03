package server

import (
	"billioncontext/internal/jsonkit"
	"context"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"billioncontext/internal/core"
)

const (
	// overflowParallelProbes bounds how many chunk probes are in flight. The
	// upstream is shared with live traffic, so this stays small on purpose.
	overflowParallelProbes = 4
	// overflowParallelMinWindow is the smallest successful probe we are willing
	// to reuse as a chunk size; below this the bookkeeping costs more than the
	// parallelism saves.
	overflowParallelMinWindow = 32
	// overflowParallelProbeTimeout caps one chunk probe. Without it a stalled
	// upstream call blocks the whole batch, because the batch is applied at once.
	overflowParallelProbeTimeout = 3 * time.Minute
	// overflowParallelMaxWindows keeps one batch to a bounded number of upstream
	// calls even for a transcript with hundreds of chunks.
	overflowParallelMaxWindows = 32
)

// overflowWindow is one disjoint slice of the compressible prefix that can be
// probed on its own: refs are the mNNNNN tags visible inside it.
type overflowWindow struct {
	start, count int
	refs         map[string]bool
}

type overflowWindowAnswer struct {
	window overflowWindow
	calls  core.CompressCall
	err    error
}

// probeOverflowWindows runs one probe per window with a bounded worker pool and
// returns the answers in window order. Each probe reports the window it actually
// used (a probe may trim the slice to the character budget).
func (s *Server) probeOverflowWindows(windows []overflowWindow, probe func(overflowWindow) overflowWindowAnswer) []overflowWindowAnswer {
	answers := make([]overflowWindowAnswer, len(windows))
	if len(windows) == 0 {
		return answers
	}
	sem := make(chan struct{}, overflowParallelProbes)
	var wg sync.WaitGroup
	for i := range windows {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			answers[i] = probe(windows[i])
		}(i)
	}
	wg.Wait()
	return answers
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
			if firstErr == nil {
				firstErr = answer.err
			}
			continue
		}
		for _, spec := range answer.calls.Ranges {
			startRef := strings.TrimSpace(spec.StartRef)
			endRef := strings.TrimSpace(spec.EndRef)
			if startRef == "" || !answer.window.refs[startRef] {
				continue
			}
			if endRef != "" && !answer.window.refs[endRef] {
				continue
			}
			ranges = append(ranges, flatRange{StartRef: startRef, EndRef: endRef, Summary: spec.Summary})
		}
	}
	if len(ranges) == 0 {
		return 0, firstErr
	}
	applied, errs := turn.Flat.CompressRanges(ctx, ranges)
	for _, err := range errs {
		if firstErr == nil {
			firstErr = err
		}
	}
	return applied, firstErr
}

// parallelOpenAIOverflowRemainder splits the still-compressible prefix into
// chunks that each fit the character budget that just worked, probes them
// concurrently and commits every accepted range in one batch. It is the
// wall-clock accelerator for very large transcripts: one successful probe
// establishes a safe size, the rest of the history is folded in parallel
// instead of one window at a time.
func (s *Server) parallelOpenAIOverflowRemainder(r *http.Request, turn *preparedTurn, rawBody map[string]jsonkit.RawMessage, systemText string, window, charLimit int) (int, error) {
	if turn == nil || turn.Flat == nil || window < overflowParallelMinWindow {
		return 0, nil
	}
	if charLimit <= 0 {
		charLimit = 1 << 20
	}
	end := turn.ProtectedAt
	if end > len(turn.Messages) {
		end = len(turn.Messages)
	}
	start := 0
	for start < end && !compressibleAt(turn.Compressible, start) {
		start++
	}
	if start >= end || end-start <= 2*window {
		return 0, nil
	}
	// Leave room for the system prompt, the instruction and JSON scaffolding;
	// the estimate is conservative so a chunk never becomes a second overflow.
	budget := charLimit - 8192
	budget = budget * 4 / 5
	if budget < 4096 {
		budget = 4096
	}
	windows := splitOverflowWindows(turn.Messages, turn.Compressible, start, end, budget, overflowParallelMaxWindows)
	if len(windows) < 2 {
		return 0, nil
	}
	s.logf("[overflow] parallel scope=%s windows=%d char_budget=%d char_limit=%d", turn.Scope, len(windows), budget, charLimit)
	answers := s.probeOverflowWindows(windows, func(w overflowWindow) overflowWindowAnswer {
		ctx, cancel := context.WithTimeout(r.Context(), overflowParallelProbeTimeout)
		defer cancel()
		probeReq := r.WithContext(ctx)
		body, err := s.buildOpenAIProbe(rawBody, turn, w.start, w.count, systemText, "")
		if err != nil {
			return overflowWindowAnswer{window: w, err: err}
		}
		if len(body) > charLimit {
			// The estimate under-counted (escaping, images). Trim this chunk and let
			// the next batch re-split the uncovered tail.
			count, trimmed, trimErr := s.longestOpenAIProbe(rawBody, turn, w.start, w.count, systemText, charLimit, "")
			if trimErr != nil || count <= w.start || len(trimmed) == 0 {
				return overflowWindowAnswer{window: w, err: fmt.Errorf("chunk %d..%d exceeds %d chars", w.start, w.count, charLimit)}
			}
			body = trimmed
			w = overflowWindow{start: w.start, count: count, refs: overflowVisibleRefs(turn.Messages, turn.Compressible, w.start, count)}
		}
		status, respBody, err := s.postProbe(probeReq, body, wirePath(r, openAIChatPath))
		if err != nil {
			return overflowWindowAnswer{window: w, err: err}
		}
		if status < 200 || status >= 300 {
			return overflowWindowAnswer{window: w, err: fmt.Errorf("probe status %d", status)}
		}
		text, err := openAIProbeText(respBody)
		if err != nil {
			return overflowWindowAnswer{window: w, err: err}
		}
		answer, err := parseOverflowAnswer(text)
		if err != nil {
			return overflowWindowAnswer{window: w, err: err}
		}
		return overflowWindowAnswer{window: w, calls: core.CompressCall{Ranges: answer.Calls.Ranges}}
	})
	applied, err := s.applyOverflowWindowBatch(r.Context(), turn, answers)
	if applied > 0 {
		*turn = *s.refreshPreparedTurn(turn)
	}
	return applied, err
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
	for pos := start; pos < end && len(windows) < maxWindows; {
		aligned := alignProbeStart(messages, pos)
		if aligned < start {
			aligned = start
		}
		used := 0
		next := aligned
		for next < end {
			size := overflowMessageChars(messages[next])
			if used+size > charBudget && next > aligned {
				break
			}
			used += size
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
