package server

import (
	"net/http"
	"strings"

	"billioncontext/internal/acp"
)

const (
	pluginManifestPath    = "/__bili/plugin/manifest"
	pluginToolPath        = "/__bili/plugin/tool"
	pluginStatusPath      = "/__bili/plugin/status"
	pluginRuntimeInfoPath = "/__bili/plugin/runtime-info"
	pluginAttributionPath = "/__bili/plugin/attribution"
	pluginCompactPath     = "/__bili/plugin/compact"
	pluginSessionNamePath = "/__bili/plugin/session-name"
	pluginTurnPath        = "/__bili/plugin/turn"
	watcherPath           = "/__bili/watcher"

	// pluginProtocolVersion is the cooperative plugin protocol revision.
	// The reference proxy serves v2; this server implements the same v1/v2
	// manifest shape (the extra fork capability is not advertised because
	// there is no fork endpoint in the Go store).
	pluginProtocolVersion = 2
	// pluginManifestVersion is what hosts compare before attaching. It reports
	// the wire-compatible reference version (not this build's 0.1.0-go) so an
	// explicit attach target is adopted instead of rotated out; the "go"
	// commit makes parseSemVer fail, which fetchProxyVersion treats as
	// "attach" (src/agent/shared.ts).
	pluginManifestVersion = "0.1.216"
	pluginManifestCommit  = "go"
)

// pluginManifestHeaders mirrors the host protocol header names (src/plugin.ts).
var pluginManifestHeaders = map[string]string{
	"agent":               "x-bili-plugin",
	"conversation":        "x-bili-plugin-conversation",
	"contextWindow":       "x-bili-plugin-context-window",
	"maxOutput":           "x-bili-plugin-max-output",
	"model":               "x-bili-plugin-model",
	"instructionsMutable": "x-bili-plugin-instructions-mutable",
	"compression":         "x-bili-plugin-compression",
}

// servePluginManifest serves the native-tool registration contract. The ACP
// descriptions carry the binding calling-convention note so a code-mode host
// can render them as its run_code SDK docs (src/plugin.ts:1077-1088).
func (s *Server) servePluginManifest(w http.ResponseWriter, r *http.Request) {
	if !methodGet(w, r) {
		return
	}
	// Proxy mode keeps the ACP loop inside the proxy, so there is no tool
	// endpoint to advertise and a host must not register (and then own) the
	// tools. Agent mode advertises one: the host executes the calls it
	// intercepts and posts them back here.
	mode := "proxy"
	payload := map[string]any{
		"ok":              true,
		"protocolVersion": pluginProtocolVersion,
		"proxy":           "billion-context",
		"version":         pluginManifestVersion,
		"commit":          pluginManifestCommit,
		"mode":            mode,
		"toolNames":       s.pluginToolNames(),
		"tools": map[string]any{
			"anthropic": s.pluginManifestTools("anthropic"),
			"openai":    s.pluginManifestTools("openai"),
			"responses": s.pluginManifestTools("responses"),
		},
		"headers":             pluginManifestHeaders,
		"statusEndpoint":      pluginStatusPath,
		"runtimeInfoEndpoint": pluginRuntimeInfoPath,
		"capabilities":        map[string]any{},
	}
	payload["mode"] = s.modeName()
	if s.agentEnabled() {
		payload["toolEndpoint"] = pluginToolPath
		payload["toolRetentionMs"] = s.agentRetention().Milliseconds()
		payload["capabilities"] = map[string]any{"agentMode": true}
	}
	writeJSON(w, http.StatusOK, payload)
}

// pluginManifestTools renders one wire's declarations, filtered to the tools
// this instance actually executes and with the image tool appended last.
func (s *Server) pluginManifestTools(kind string) []any {
	// Agent mode registers the tools natively in the host, so they carry the
	// plain description: the host executes a direct call, nothing is intercepted
	// behind the model's back. Proxy mode keeps the proxy-calling convention note.
	note := "proxy"
	if s.agentEnabled() {
		note = ""
	}
	var all []any
	switch kind {
	case "anthropic":
		all = acp.AnthropicFor(note)
	case "openai":
		all = acp.OpenAIFor(note)
	case "responses":
		all = acp.ResponsesFor(note)
	default:
		return []any{}
	}
	out := make([]any, 0, len(all))
	for _, declaration := range all {
		name := manifestToolName(declaration)
		if _, ok := s.acpNames[name]; !ok {
			continue
		}
		out = append(out, declaration)
	}
	return out
}

// manifestToolName reads the flat (Anthropic/Responses) or nested (OpenAI)
// declaration name.
func manifestToolName(declaration any) string {
	entry, ok := declaration.(map[string]any)
	if !ok {
		return ""
	}
	if name, ok := entry["name"].(string); ok && name != "" {
		return name
	}
	if function, ok := entry["function"].(map[string]any); ok {
		if name, ok := function["name"].(string); ok {
			return name
		}
	}
	return ""
}

// servePluginStatus answers the host panel probe. The panel is optional; an
// unknown conversation still answers ok so the host renders "armed, no request
// yet" instead of an error.
func (s *Server) servePluginStatus(w http.ResponseWriter, r *http.Request) {
	if !methodGet(w, r) {
		return
	}
	w.Header().Set("Access-Control-Allow-Origin", "*")
	conversationID := strings.TrimSpace(r.URL.Query().Get("conversationId"))
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":             true,
		"version":        serverVersion,
		"conversationId": conversationID,
		"sessionId":      conversationID,
		"phase":          "idle",
	})
}

// servePluginReport accepts the fire-and-forget runtime/attribution reports.
// The proxy does not act on them today; acknowledging keeps the host bridge
// quiet.
func servePluginReport(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false, "error": "method not allowed"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// servePluginTurn answers the host's incremental-turn probe. This proxy always
// accepts the full resent history, so incremental turns stay off and the host
// falls back to its normal full-resend path.
func servePluginTurn(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false, "error": "method not allowed"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "enabled": false})
}

// serveWatcher acknowledges the host's owner-heartbeat registration. The Go
// proxy does not tie its lifetime to a host process, so the watcher is
// advisory; a 2xx is all the host bridge needs to stop probing/reporting.
func serveWatcher(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false, "error": "method not allowed"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// pluginToolNames lists the tools this instance executes locally.
func (s *Server) pluginToolNames() []string {
	names := make([]string, 0, len(s.acpNames))
	for _, name := range acp.Names {
		if _, ok := s.acpNames[name]; ok {
			names = append(names, name)
		}
	}
	return names
}
