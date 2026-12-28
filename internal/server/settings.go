package server

import (
	"fmt"
	"io"
	"net/http"
	"time"

	"billioncontext/internal/config"
	"billioncontext/internal/jsonkit"
)

const (
	// settingsRetentionMinMS and settingsRetentionMaxMS bound the agent retention
	// the console accepts. The floor keeps the harness able to call back right
	// after a response; the ceiling keeps a stale view from outliving a session.
	settingsRetentionMinMS = 1000
	settingsRetentionMaxMS = 600000
)

// agentRetention is the live agent-mode retention window.
func (s *Server) agentRetention() time.Duration {
	if s == nil {
		return agentRetentionDefault
	}
	if ns := s.agentRetentionNS.Load(); ns > 0 {
		return time.Duration(ns)
	}
	return agentRetentionDefault
}

// setAgentRetention replaces the retention window; the next finished request
// keeps its view for this long.
func (s *Server) setAgentRetention(window time.Duration) {
	if window <= 0 {
		window = agentRetentionDefault
	}
	s.agentRetentionNS.Store(int64(window))
}

// settingsPayload is the shared GET/POST answer.
func (s *Server) settingsPayload() map[string]any {
	return map[string]any{
		"ok":               true,
		"agentRetentionMs": s.agentRetention().Milliseconds(),
		"path":             s.settingsPath,
	}
}

// serveSettings reads and writes the two user knobs. GET answers the live
// values and the file they are stored in; POST validates, persists to the user
// config directory and applies the new values without a restart.
func (s *Server) serveSettings(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		writeJSON(w, http.StatusOK, s.settingsPayload())
	case http.MethodPost:
		raw, err := io.ReadAll(io.LimitReader(r.Body, 1<<12))
		if err != nil {
			writeError(w, http.StatusBadRequest, "invalid_request_error", "cannot read request body")
			return
		}
		var body struct {
			AgentRetentionMS *int `json:"agentRetentionMs"`
		}
		if err := jsonkit.Unmarshal(raw, &body); err != nil {
			writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid JSON: "+err.Error())
			return
		}
		retentionMS := int(s.agentRetention().Milliseconds())
		if body.AgentRetentionMS != nil {
			retentionMS = *body.AgentRetentionMS
		}
		if retentionMS < settingsRetentionMinMS || retentionMS > settingsRetentionMaxMS {
			writeError(w, http.StatusBadRequest, "invalid_request_error", fmt.Sprintf("agentRetentionMs must be between %d and %d", settingsRetentionMinMS, settingsRetentionMaxMS))
			return
		}
		if err := s.persistSettings(retentionMS); err != nil {
			writeError(w, http.StatusInternalServerError, "server_error", "cannot write "+s.settingsPath+": "+err.Error())
			return
		}
		s.setAgentRetention(time.Duration(retentionMS) * time.Millisecond)
		if s.logf != nil {
			path := s.settingsPath
			if path == "" {
				path = "(not persisted: no user config directory)"
			}
			s.logf("[settings] agentRetention=%dms path=%s", retentionMS, path)
		}
		writeJSON(w, http.StatusOK, s.settingsPayload())
	default:
		w.Header().Set("Allow", "GET, POST")
		writeError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method not allowed")
	}
}

// persistSettings writes the user settings file. An empty path means the OS has
// no user config directory; the change still applies to this process.
func (s *Server) persistSettings(retentionMS int) error {
	if s.settingsPath == "" {
		return nil
	}
	s.settingsMu.Lock()
	defer s.settingsMu.Unlock()
	return config.SaveSettings(s.settingsPath, config.Settings{
		AgentRetentionMS: retentionMS,
	})
}
