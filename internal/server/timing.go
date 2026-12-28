package server

import (
	"net/http"
	"time"
)

type timingKey struct{}

// requestTiming is one downstream request's timing record. Detailed fields are
// filled only in the bili_timing build; the default build records just total:
// the elapsed time from the downstream body being fully read to the outbound
// request being ready to send.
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
	// the JSON decode, core is the wire-to-core conversion,
	// prepared is prepareTurn (unit table, ledger match, render).
	read     time.Duration
	parsed   time.Duration
	core     time.Duration
	prepared time.Duration
	// total is the default-build measurement (inbound complete -> ready to send).
	total time.Duration
	ready bool
	// Detailed-build stage durations for the preparation path.
	checkEmergency time.Duration
	tools          time.Duration
	session        time.Duration
	match          time.Duration
	render         time.Duration
	meta           time.Duration
	emergency      time.Duration
	write          time.Duration
}

func recordCheckEmergency(r *http.Request, d time.Duration) {
	if t := requestTimingOf(r); t != nil && t.checkEmergency == 0 {
		t.checkEmergency = d
	}
}

func recordMatch(r *http.Request, d time.Duration) {
	if t := requestTimingOf(r); t != nil && t.match == 0 {
		t.match = d
	}
}

func recordTools(r *http.Request, d time.Duration) {
	if t := requestTimingOf(r); t != nil && t.tools == 0 {
		t.tools = d
	}
}

func recordSession(r *http.Request, d time.Duration) {
	if t := requestTimingOf(r); t != nil && t.session == 0 {
		t.session = d
	}
}

func recordRender(r *http.Request, d time.Duration) {
	if t := requestTimingOf(r); t != nil && t.render == 0 {
		t.render = d
	}
}

func recordMeta(r *http.Request, d time.Duration) {
	if t := requestTimingOf(r); t != nil && t.meta == 0 {
		t.meta = d
	}
}

func recordEmergency(r *http.Request, d time.Duration) {
	if t := requestTimingOf(r); t != nil && t.emergency == 0 {
		t.emergency = d
	}
}

func recordWrite(r *http.Request, d time.Duration) {
	if t := requestTimingOf(r); t != nil && t.write == 0 {
		t.write = d
	}
}

// phaseDelta renders b-a, or "-" when a mark was never taken.
func phaseDelta(a, b time.Duration) string {
	d := phaseValue(a, b)
	if d <= 0 {
		return "-"
	}
	return d.Round(time.Millisecond).String()
}

func phaseValue(a, b time.Duration) time.Duration {
	if a <= 0 || b <= 0 || a < b {
		return 0
	}
	return a - b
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

func requestTimingOf(r *http.Request) *requestTiming {
	timing, _ := r.Context().Value(timingKey{}).(*requestTiming)
	return timing
}
