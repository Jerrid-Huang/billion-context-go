package server

import (
	"net/http"
	"strings"
)

type laneKind int

const (
	laneNone laneKind = iota
	laneAnthropic
	laneOpenAI
	laneResponses
	laneGoogle
)

// compressionLane classifies a request path by the wire protocol it targets.
func compressionLane(path string) laneKind {
	switch {
	case strings.HasSuffix(path, "/v1/messages"), strings.HasSuffix(path, "/messages"):
		return laneAnthropic
	case strings.HasSuffix(path, "/chat/completions"):
		return laneOpenAI
	case strings.HasSuffix(path, "/responses"):
		return laneResponses
	case strings.Contains(path, ":streamGenerateContent"), strings.Contains(path, ":generateContent"):
		return laneGoogle
	default:
		return laneNone
	}
}

// Match reports whether the request belongs to a compression lane.
func (s *Server) Match(r *http.Request) bool {
	return r.Method == http.MethodPost && compressionLane(r.URL.Path) != laneNone
}

// ServeHTTP dispatches a model request to its wire lane.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/__bili" || strings.HasPrefix(r.URL.Path, "/__bili/") {
		s.ServeManagement(w, r)
		return
	}
	r = withRequestTiming(r)
	defer s.logTiming(r)
	if s.agentEnabled() {
		// The ACP window starts when the response is done, not when the request
		// was prepared (a long stream must not spend it).
		defer s.touchRetained(scopeFromRequest(r))
	}
	lane := compressionLane(r.URL.Path)
	if lane == laneNone {
		http.NotFound(w, r)
		return
	}
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		writeError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method not allowed")
		return
	}
	proc := s.beginInflight(scopeFromRequest(r), laneName(lane))
	defer s.endInflight(proc)
	r.Body = http.MaxBytesReader(w, r.Body, maxRequestBody)
	switch lane {
	case laneAnthropic:
		s.handleMessages(w, r)
	case laneOpenAI:
		s.ServeOpenAI(w, r)
	case laneResponses:
		s.ServeResponses(w, r)
	case laneGoogle:
		s.ServeGoogle(w, r)
	}
}
