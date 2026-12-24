package server

import (
	"context"
	"io"
	"net/http"
	"sync/atomic"
	"time"
)

type timingKey struct{}

// requestTiming is one downstream request's clock. start is taken when the
// router sees the request, round counts the upstream posts of the request
// (tool loops post more than once). It rides the request context so every lane
// reports the same numbers from the single egress funnel.
type requestTiming struct {
	start time.Time
	round int
	// First-round phases, recorded by the egress funnel and reported once when
	// the handler returns: handoff is local work (parse, render, encode), upload
	// is the transport writing the body to the provider, headers adds the
	// provider round trip and prefill.
	handoff   time.Duration
	upload    time.Duration
	headers   time.Duration
	bodyBytes int
	inBytes   int
	// Phase marks inside handoff: read is the client body upload, parsed adds
	// the JSON decode, core is the wire-to-core conversion and token counting,
	// prepared is prepareTurn (unit table, ledger match, render).
	read     time.Duration
	parsed   time.Duration
	core     time.Duration
	prepared time.Duration
	// Prepare breakdown, measured on the first request preparation:
	// split is unit grouping, hash is unit identity hashing, match is the
	// ledger snapshot/index/render pass, and render is flat view assembly.
	split         time.Duration
	hash          time.Duration
	match         time.Duration
	render        time.Duration
	canonicalize  time.Duration
	canonicalText time.Duration
	normText      time.Duration
	stripMarkup   time.Duration
	canonImage    time.Duration
	stripSpace    time.Duration
	segmentHash   time.Duration
	outerHash     time.Duration
}

// prepareStages carries the prepare breakdown from the flat session into the
// request timing record.
type prepareStages struct {
	split         time.Duration
	hash          time.Duration
	match         time.Duration
	render        time.Duration
	canonicalize  time.Duration
	canonicalText time.Duration
	normText      time.Duration
	stripMarkup   time.Duration
	canonImage    time.Duration
	stripSpace    time.Duration
	segmentHash   time.Duration
	outerHash     time.Duration
}

func markRead(r *http.Request, n int) {
	if t := requestTimingOf(r); t != nil && t.read == 0 {
		t.read = time.Since(t.start)
		t.inBytes = n
	}
}

func markParsed(r *http.Request) {
	if t := requestTimingOf(r); t != nil && t.parsed == 0 {
		t.parsed = time.Since(t.start)
	}
}

func markCore(r *http.Request) {
	if t := requestTimingOf(r); t != nil && t.core == 0 {
		t.core = time.Since(t.start)
	}
}

func markPrepared(r *http.Request) {
	if t := requestTimingOf(r); t != nil && t.prepared == 0 {
		t.prepared = time.Since(t.start)
	}
}

// phaseDelta renders b-a, or "-" when a mark was never taken.
func phaseDelta(a, b time.Duration) string {
	if a <= 0 || b <= 0 || a < b {
		return "-"
	}
	return (a - b).Round(time.Millisecond).String()
}

// phaseAt renders an absolute mark, or "-" when it was never taken.
func phaseAt(a time.Duration) string {
	if a <= 0 {
		return "-"
	}
	return a.Round(time.Millisecond).String()
}

// stageDuration renders a fine-grained prepare phase. Microsecond rounding
// keeps sub-millisecond matching/rendering work visible without noisy digits.
func stageDuration(d time.Duration) string {
	if d <= 0 {
		return "-"
	}
	return d.Round(time.Microsecond).String()
}

func withRequestTiming(r *http.Request) *http.Request {
	timing := &requestTiming{start: time.Now()}
	return r.WithContext(context.WithValue(r.Context(), timingKey{}, timing))
}

func requestTimingOf(r *http.Request) *requestTiming {
	timing, _ := r.Context().Value(timingKey{}).(*requestTiming)
	return timing
}

// logTiming writes the single per-request timing line. It is called when the
// handler returns, so total is the end-to-end time the client waited for the
// full response, and nothing is written for requests that never reached
// upstream (a rejected body, a busy scope).
func (s *Server) logTiming(r *http.Request) {
	timing := requestTimingOf(r)
	if timing == nil || timing.round == 0 {
		return
	}
	s.logf("[timing] scope=%s rounds=%d read=%s parse=%s core=%s prepare=%s split=%s hash=%s canon=%s canon_text=%s norm_text=%s strip_markup=%s canon_image=%s strip_space=%s seg_hash=%s outer_hash=%s match=%s render=%s encode=%s handoff=%s upload=%s headers=%s total=%s body_bytes=%d in_bytes=%d",
		scopeFromRequest(r), timing.round,
		phaseAt(timing.read),
		phaseDelta(timing.parsed, timing.read),
		phaseDelta(timing.core, timing.parsed),
		phaseDelta(timing.prepared, timing.core),
		stageDuration(timing.split),
		stageDuration(timing.hash),
		stageDuration(timing.canonicalize),
		stageDuration(timing.canonicalText),
		stageDuration(timing.normText),
		stageDuration(timing.stripMarkup),
		stageDuration(timing.canonImage),
		stageDuration(timing.stripSpace),
		stageDuration(timing.segmentHash),
		stageDuration(timing.outerHash),
		stageDuration(timing.match),
		stageDuration(timing.render),
		phaseDelta(timing.handoff, timing.prepared),
		phaseAt(timing.handoff),
		phaseAt(timing.upload),
		phaseAt(timing.headers),
		time.Since(timing.start).Round(time.Millisecond),
		timing.bodyBytes,
		timing.inBytes)
}

// uploadClock reports when the transport finished reading the outbound body,
// which is the moment the upstream request is fully handed off. When the
// upstream answers before reading the whole body (an early 4xx), the clock is
// never armed and the caller falls back to the handoff time.
type uploadClock struct {
	reader io.Reader
	done   atomic.Int64
}

func (c *uploadClock) Read(p []byte) (int, error) {
	n, err := c.reader.Read(p)
	if err == io.EOF {
		c.done.CompareAndSwap(0, time.Now().UnixNano())
	}
	return n, err
}

func (c *uploadClock) finishedAt() time.Time {
	nanos := c.done.Load()
	if nanos == 0 {
		return time.Time{}
	}
	return time.Unix(0, nanos)
}
