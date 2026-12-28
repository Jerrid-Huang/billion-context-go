//go:build bili_timing

package server

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"sync/atomic"
	"time"
)

const timingEnabled = true

func timingNow() time.Time                      { return time.Now() }
func timingSince(start time.Time) time.Duration { return time.Since(start) }

func withRequestTiming(r *http.Request) *http.Request {
	timing := &requestTiming{start: time.Now()}
	return r.WithContext(context.WithValue(r.Context(), timingKey{}, timing))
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

// logTiming writes the single per-request timing line with all phases. It is
// called when the handler returns and also covers requests that reached the
// match/render stage but were stopped before an upstream send.
func (s *Server) logTiming(r *http.Request) {
	timing := requestTimingOf(r)
	if timing == nil || (timing.round == 0 && timing.prepared == 0 && timing.checkEmergency == 0) {
		return
	}
	elapsed := time.Since(timing.start)
	accounted := timing.read + phaseValue(timing.parsed, timing.read) + timing.checkEmergency + timing.tools + timing.session + timing.match + timing.render + timing.meta + timing.emergency + timing.write
	other := elapsed - accounted
	if other < 0 {
		other = 0
	}
	s.logf("[timing] scope=%s rounds=%d read=%s parse=%s check_emergency=%s tools=%s session=%s match=%s render=%s meta=%s emergency=%s write=%s other=%s handoff=%s upload=%s headers=%s total=%s body_bytes=%d in_bytes=%d",
		scopeFromRequest(r), timing.round,
		phaseAt(timing.read),
		phaseDelta(timing.parsed, timing.read),
		stageDuration(timing.checkEmergency),
		stageDuration(timing.tools),
		stageDuration(timing.session),
		stageDuration(timing.match),
		stageDuration(timing.render),
		stageDuration(timing.meta),
		stageDuration(timing.emergency),
		stageDuration(timing.write),
		other.Round(time.Millisecond),
		phaseAt(timing.handoff),
		phaseAt(timing.upload),
		phaseAt(timing.headers),
		elapsed.Round(time.Millisecond),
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

type outboundTiming struct {
	r       *http.Request
	clock   *uploadClock
	handoff time.Time
}

func beginOutbound(r *http.Request, body []byte) (io.Reader, *outboundTiming) {
	clock := &uploadClock{reader: bytes.NewReader(body)}
	return clock, &outboundTiming{r: r, clock: clock}
}

func (o *outboundTiming) BeforeSend() {
	o.handoff = time.Now()
}

func (o *outboundTiming) AfterSend(bodyLen int) {
	timing := requestTimingOf(o.r)
	if timing == nil {
		return
	}
	first := timing.round == 0
	timing.round++
	if first {
		timing.handoff = o.handoff.Sub(timing.start)
		timing.upload = time.Since(o.handoff)
		if finished := o.clock.finishedAt(); !finished.IsZero() {
			timing.upload = finished.Sub(o.handoff)
		}
		timing.headers = time.Since(timing.start)
		timing.bodyBytes = bodyLen
	}
}
