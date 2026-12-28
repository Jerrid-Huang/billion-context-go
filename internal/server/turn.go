package server

import (
	"net/http"
	"strings"

	"billioncontext/internal/pipeline/session"
)

// preparedTurn is one compressed, wire-independent turn.
type preparedTurn struct {
	Scope           string
	Lane            string
	Protocol        string
	MatchedBlocks   int
	CoveredMessages int
	// Pipeline is the raw-hash pipeline session for this request.
	Pipeline *session.Session
	// request carries the downstream request for timing instrumentation.
	request *http.Request
	// PluginMode marks a request from a host that registered the ACP tools
	// natively: the standing prompt still rides the wire, but the proxy does
	// not inject tool declarations and does not intercept proxy-named calls.
	// The host executes them through POST /__bili/plugin/tool
	// (src/server/handle.ts pluginMode).
	PluginMode bool
}

// scopeFromRequest names the compression scope. The host plugin sends the
// conversation id on every request; direct proxy users share "default".

// laneFromRequest names the plugin lane that owns compression for this
// request. Only a lane with traffic evidence of a durable carrier shape gets
// its carriers pinned, so an unknown or missing header disables the classifier.
// pluginModeFromRequest reports whether this request belongs to the host's ACP
// tool loop. Only agent mode hands the loop over; a plugin header is still
// required, and an explicit compression:"proxy" override keeps wire injection
// (a host that registered the tools but cannot execute them). Proxy mode
// answers false for every request: there the proxy always owns the loop.
func (s *Server) pluginModeFromRequest(r *http.Request) bool {
	if s == nil || !s.agentEnabled() || r == nil {
		return false
	}
	if strings.TrimSpace(r.Header.Get("x-bili-plugin")) == "" {
		return false
	}
	if strings.EqualFold(strings.TrimSpace(r.Header.Get("x-bili-plugin-compression")), "proxy") {
		return false
	}
	return true
}

// acpMatcher returns the per-turn proxy-tool classifier. Plugin-mode requests
// never intercept proxy-named calls: the host owns the tool loop and forwards
// them to /__bili/plugin/tool.
func (s *Server) acpMatcher(turn *preparedTurn) func(string) bool {
	if turn != nil && turn.PluginMode {
		return func(string) bool { return false }
	}
	return s.isAcpCall
}

func laneFromRequest(r *http.Request) string {
	if r == nil {
		return ""
	}
	return strings.TrimSpace(r.Header.Get("x-bili-plugin"))
}

func scopeFromRequest(r *http.Request) string {
	if r == nil {
		return "default"
	}
	for _, header := range []string{"x-bili-plugin-conversation", "x-bili-session", "x-bili-conversation"} {
		if value := strings.TrimSpace(r.Header.Get(header)); value != "" {
			return value
		}
	}
	return "default"
}
