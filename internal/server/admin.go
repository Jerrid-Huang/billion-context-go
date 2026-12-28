package server

import (
	"billioncontext/internal/jsonkit"
	"net/http"
	"time"

	"billioncontext/internal/storage"
)

// serverVersion is reported by the management endpoints.
const serverVersion = "0.1.2"

// ServeManagement routes the process-level management surface.
func (s *Server) ServeManagement(w http.ResponseWriter, r *http.Request) {
	switch r.URL.Path {
	case "/__bili", "/__bili/":
		s.serveConsole(w, r)
	case "/__bili/health":
		s.serveHealth(w, r)
	case "/__bili/stats":
		s.serveStats(w, r)
	case "/__bili/upstreams":
		s.serveUpstreams(w, r)
	case "/__bili/mode":
		s.serveMode(w, r)
	case "/__bili/settings":
		s.serveSettings(w, r)
	case "/__bili/ws":
		s.serveConsoleWS(w, r)
	case "/__bili/memory":
		s.serveMemory(w, r)
	case "/__bili/logs":
		s.serveLogs(w, r)
	case pluginManifestPath:
		s.servePluginManifest(w, r)
	case pluginStatusPath:
		s.servePluginStatus(w, r)
	case pluginToolPath:
		s.servePluginTool(w, r)
	case pluginTurnPath:
		servePluginTurn(w, r)
	case pluginRuntimeInfoPath, pluginAttributionPath, pluginCompactPath, pluginSessionNamePath:
		servePluginReport(w, r)
	case watcherPath:
		serveWatcher(w, r)
	default:
		http.NotFound(w, r)
	}
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = jsonkit.NewEncoder(w).Encode(value)
}

func methodGet(w http.ResponseWriter, r *http.Request) bool {
	if r.Method == http.MethodGet {
		return true
	}
	w.Header().Set("Allow", http.MethodGet)
	writeError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method not allowed")
	return false
}

func (s *Server) serveHealth(w http.ResponseWriter, r *http.Request) {
	if !methodGet(w, r) {
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "version": serverVersion})
}

func (s *Server) serveStats(w http.ResponseWriter, r *http.Request) {
	if !methodGet(w, r) {
		return
	}
	totals := s.stats.snapshot()
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":              true,
		"version":         serverVersion,
		"mode":            s.modeName(),
		"modeRetentionMs": s.agentRetention().Milliseconds(),
		"totals":          totals,
		"metrics":         statsMetrics(totals),
		"emergency":       s.emergencyJobs(),
		"requests":        s.requestsReport(),
	})
}

// emergencyJobs lists the new pipeline's running background emergency jobs.
func (s *Server) emergencyJobs() []map[string]any {
	views := s.pipelineEmergencyJobs.snapshot()
	now := time.Now()
	out := make([]map[string]any, 0, len(views))
	for _, view := range views {
		age := int(now.Sub(view.Started).Seconds())
		if age < 0 {
			age = 0
		}
		out = append(out, map[string]any{
			"scope":      view.Scope,
			"key":        view.Key,
			"started":    view.Started.UTC().Format(time.RFC3339Nano),
			"ageSeconds": age,
			"inflight":   s.inflightCount(view.Scope),
		})
	}
	return out
}

func statsMetrics(totals storage.Stats) map[string]any {
	return map[string]any{
		"input":          totals.InputTokens,
		"inputTokens":    totals.InputTokens,
		"cached":         totals.CachedTokens,
		"cachedTokens":   totals.CachedTokens,
		"uncached":       totals.UncachedTokens(),
		"uncachedTokens": totals.UncachedTokens(),
		"output":         totals.OutputTokens,
		"outputTokens":   totals.OutputTokens,
		"cacheHitPct":    cacheHitPct(totals.InputTokens, totals.CachedTokens),
	}
}
