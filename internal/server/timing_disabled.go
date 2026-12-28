//go:build !bili_timing

package server

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"time"
)

const timingEnabled = false

func timingNow() time.Time                { return time.Time{} }
func timingSince(time.Time) time.Duration { return 0 }

func withRequestTiming(r *http.Request) *http.Request {
	timing := &requestTiming{}
	return r.WithContext(context.WithValue(r.Context(), timingKey{}, timing))
}

// markRead starts the only default-build timing measurement: immediately after
// the downstream request body has been fully read.
func markRead(r *http.Request, n int) {
	if t := requestTimingOf(r); t != nil && t.start.IsZero() {
		t.start = time.Now()
		t.inBytes = n
	}
}

func markParsed(*http.Request)   {}
func markCore(*http.Request)     {}
func markPrepared(*http.Request) {}

// logTiming writes the single default-build timing line with only the elapsed
// time from full inbound to ready-to-send outbound.
func (s *Server) logTiming(r *http.Request) {
	timing := requestTimingOf(r)
	if timing == nil || !timing.ready {
		return
	}
	s.logf("[timing] scope=%s total=%s", scopeFromRequest(r), timing.total.Round(time.Millisecond))
}

type outboundTiming struct {
	r *http.Request
}

func beginOutbound(r *http.Request, body []byte) (io.Reader, *outboundTiming) {
	return bytes.NewReader(body), &outboundTiming{r: r}
}

// BeforeSend closes the default-build measurement right before the first
// upstream request is handed to the HTTP client.
func (o *outboundTiming) BeforeSend() {
	timing := requestTimingOf(o.r)
	if timing == nil || timing.start.IsZero() || timing.ready {
		return
	}
	timing.total = time.Since(timing.start)
	timing.ready = true
}

func (o *outboundTiming) AfterSend(int) {}
