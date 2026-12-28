package server

import (
	"fmt"
	"io"
	"net/http"
	"strings"

	"billioncontext/internal/jsonkit"
)

// modeProxy and modeAgent name the two owners of the ACP tool loop. Proxy mode
// keeps the loop here: the lanes inject the declarations, intercept the calls in
// the upstream stream and apply them before the next round. Agent mode hands the
// loop to the host plugin: declarations come from the client and every call is
// forwarded back to /__bili/plugin/tool. /__bili/mode switches at runtime.
const (
	modeProxy = "proxy"
	modeAgent = "agent"
)

// agentEnabled reports the live mode. Every request reads it, so a switch
// applies from the next request (or the next ACP call) without disturbing the
// lanes already in flight.
func (s *Server) agentEnabled() bool {
	return s != nil && s.agentMode.Load()
}

// modeName is the wire name of the live mode.
func (s *Server) modeName() string {
	if s.agentEnabled() {
		return modeAgent
	}
	return modeProxy
}

// setMode switches the tool-loop owner. Retained views are dropped on every
// switch: a view kept under the old owner must not be committed under the new one,
// and proxy mode has no ACP endpoint at all.
func (s *Server) setMode(mode string) error {
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case modeProxy:
		s.agentMode.Store(false)
	case modeAgent:
		s.agentMode.Store(true)
	default:
		return fmt.Errorf("unknown mode %q (expected \"proxy\" or \"agent\")", mode)
	}
	s.retainedMu.Lock()
	retained := s.retained
	s.retained = nil
	s.retainedMu.Unlock()
	for _, entry := range retained {
		if entry != nil && entry.pipeline != nil {
			entry.pipeline.Cleanup()
		}
	}
	if s.logf != nil {
		s.logf("[mode] switched to %s (retention=%s)", s.modeName(), s.agentRetention())
	}
	return nil
}

// serveMode reads and switches the live mode. GET /__bili/mode answers
// {ok,mode,retentionMs}; POST {"mode":"agent"} switches it. The switch is
// process-wide and lasts until restart (the config file is not rewritten).
func (s *Server) serveMode(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		writeJSON(w, http.StatusOK, s.modePayload())
	case http.MethodPost:
		raw, err := io.ReadAll(io.LimitReader(r.Body, 1<<12))
		if err != nil {
			writeError(w, http.StatusBadRequest, "invalid_request_error", "cannot read request body")
			return
		}
		var body struct {
			Mode string `json:"mode"`
		}
		if err := jsonkit.Unmarshal(raw, &body); err != nil {
			writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid JSON: "+err.Error())
			return
		}
		if err := s.setMode(body.Mode); err != nil {
			writeError(w, http.StatusBadRequest, "invalid_request_error", err.Error())
			return
		}
		writeJSON(w, http.StatusOK, s.modePayload())
	default:
		w.Header().Set("Allow", "GET, POST")
		writeError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method not allowed")
	}
}

// modePayload is the shared GET/POST answer.
func (s *Server) modePayload() map[string]any {
	return map[string]any{
		"ok":          true,
		"mode":        s.modeName(),
		"retentionMs": s.agentRetention().Milliseconds(),
	}
}
