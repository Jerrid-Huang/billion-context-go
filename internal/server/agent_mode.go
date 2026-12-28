package server

import (
	"net/http"
	"strings"
	"time"

	"billioncontext/internal/jsonkit"
	"billioncontext/internal/pipeline/session"
)

// agentRetentionDefault is how long one finished request stays addressable by
// the ACP endpoint. The harness executes the model's compress/decompress/
// delete/search_context calls itself and sends them here right after the
// response, so the window only has to cover that gap; a later call re-arms it.
const agentRetentionDefault = 30 * time.Second

// agentDecompressTextLimit caps the decompressed content one agent-mode
// decompress returns in its tool result.
const agentDecompressTextLimit = 200000

// agentCallWaitTimeout bounds how long one ACP call is parked while its
// conversation is still requesting upstream.
const agentCallWaitTimeout = 2 * time.Minute

// retainedTurn is one finished request's view, kept in memory so the ACP
// endpoint can resolve the mNNNNN/bN refs the model just saw. Refs are numbered
// per request and never stored, so the request itself is the only way to map
// them back onto the ledger.
type retainedTurn struct {
	// session is a private copy of the request's view. The parsed strings of a
	// request alias the pooled client-body buffer, which the next request
	// overwrites, so a view that outlives its request must own its text.
	pipeline *session.Session
	lane     string
	expires  time.Time
}

// retainTurn publishes the prepared turn for the ACP endpoint when agent mode is
// on. Proxy mode never stores request state.
func (s *Server) retainTurn(turn *preparedTurn) {
	if s == nil || !s.agentEnabled() || turn == nil {
		return
	}
	now := time.Now()
	s.retainedMu.Lock()
	defer s.retainedMu.Unlock()
	if s.retained == nil {
		s.retained = make(map[string]*retainedTurn, 4)
	}
	for scope, entry := range s.retained {
		if !now.Before(entry.expires) {
			if entry.pipeline != nil {
				entry.pipeline.Cleanup()
			}
			delete(s.retained, scope)
		}
	}
	if turn.Pipeline != nil {
		if previous, ok := s.retained[turn.Scope]; ok && previous.pipeline != nil && previous.pipeline != turn.Pipeline {
			previous.pipeline.Cleanup()
		}
		s.retained[turn.Scope] = &retainedTurn{pipeline: turn.Pipeline, lane: turn.Lane, expires: now.Add(s.agentRetention())}
	}
}

// touchRetained re-arms the window once the response is done: the clock starts
// at the end of handling, or a long stream would spend the whole window before
// the harness could call back.
func (s *Server) touchRetained(scope string) {
	if s == nil || !s.agentEnabled() || scope == "" {
		return
	}
	s.retainedMu.Lock()
	defer s.retainedMu.Unlock()
	if entry, ok := s.retained[scope]; ok {
		entry.expires = time.Now().Add(s.agentRetention())
	}
}

// lookupRetained returns the view retained for one scope, dropping it when the
// window has passed.
func (s *Server) lookupRetained(scope string) *retainedTurn {
	if s == nil || !s.agentEnabled() || scope == "" {
		return nil
	}
	s.retainedMu.Lock()
	defer s.retainedMu.Unlock()
	entry, ok := s.retained[scope]
	if !ok {
		return nil
	}
	if !time.Now().Before(entry.expires) {
		if entry.pipeline != nil {
			entry.pipeline.Cleanup()
		}
		delete(s.retained, scope)
		return nil
	}
	return entry
}

// waitRetained parks one ACP call until the conversation leaves the pipeline and
// its view is addressable again. A call issued while the response is still
// streaming would otherwise race the deferred touchRetained, which only re-arms
// the window once the handler returns.
func (s *Server) waitRetained(scope string) *retainedTurn {
	deadline := time.Now().Add(agentCallWaitTimeout)
	waiting := false
	for s.inflightCount(scope) > 0 {
		if !waiting {
			waiting = true
			s.logf("[agent] scope=%s parked until the response finishes", scope)
		}
		if !time.Now().Before(deadline) {
			return nil
		}
		time.Sleep(25 * time.Millisecond)
	}
	if waiting {
		// The handler's deferred touchRetained runs right after it returns, so
		// give the window a moment to re-arm before reading it.
		time.Sleep(50 * time.Millisecond)
	}
	return s.lookupRetained(scope)
}

// retainedCount reports how many views the endpoint can still serve.
func (s *Server) retainedCount() int {
	s.retainedMu.Lock()
	defer s.retainedMu.Unlock()
	return len(s.retained)
}

// servePluginTool executes one ACP call forwarded by the harness. The body is
// the cooperative plugin call ({conversationId, tool, args}); only a request
// whose view is still retained can be served, which is what keeps refs honest.
func (s *Server) servePluginTool(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false, "error": "method not allowed"})
		return
	}
	if !s.agentEnabled() {
		writeJSON(w, http.StatusNotFound, map[string]any{"ok": false, "error": "agent mode is disabled: this proxy intercepts compress/decompress/delete/search_context in its wire lanes"})
		return
	}
	raw, err := readClientBody(r)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "cannot read request body"})
		return
	}
	var body struct {
		ConversationID string             `json:"conversationId"`
		Tool           string             `json:"tool"`
		Args           jsonkit.RawMessage `json:"args"`
		ToolCallID     string             `json:"toolCallId"`
	}
	if err := jsonkit.Unmarshal(raw, &body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "invalid JSON body"})
		return
	}
	scope := strings.TrimSpace(body.ConversationID)
	tool := strings.TrimSpace(body.Tool)
	if scope == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "conversationId is required"})
		return
	}
	if _, ok := s.acpNames[tool]; !ok {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "unknown tool " + jsonString(tool)})
		return
	}
	// One ACP call at a time per conversation: a second call queues behind the
	// first, and the console shows the scope as in flight while it waits.
	unlock := s.lockScope(scope)
	defer unlock()
	// A call that lands while the conversation still requests upstream is parked
	// and served after the switch, with the view the finished request retained.
	entry := s.lookupRetained(scope)
	if s.inflightCount(scope) > 0 {
		entry = s.waitRetained(scope)
	}
	if entry == nil {
		s.logf("[agent] scope=%s tool=%s miss in_flight=%d retained=%d", scope, tool, s.inflightCount(scope), s.retainedCount())
		writeJSON(w, http.StatusNotFound, map[string]any{"ok": false, "error": "no request for this conversation is retained (agent mode keeps one finished request's view for " + s.agentRetention().String() + "); send the conversation through the proxy first, or set BILI_AGENT_RETENTION_MS higher"})
		return
	}
	call := acpCall{ID: strings.TrimSpace(body.ToolCallID), Name: tool, Input: body.Args}
	if len(call.Input) == 0 {
		call.Input = jsonkit.RawMessage("{}")
	}
	if entry.pipeline == nil {
		writeJSON(w, http.StatusNotFound, map[string]any{"ok": false, "error": "retained turn has no pipeline session"})
		return
	}
	appendixStart := len(entry.pipeline.Appendix)
	text, failed, handled := s.executePipelineTool(entry.pipeline, call)
	if !handled {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "unknown tool " + jsonString(tool)})
		return
	}
	if tool == "decompress" && !failed {
		end := len(entry.pipeline.Appendix)
		if end > appendixStart {
			// The final appendix entry is the decompress receipt; the expanded
			// content entries precede it and are the only part returned here.
			end--
		}
		expanded := pipelineAppendixTextRange(entry.pipeline, appendixStart, end, agentDecompressTextLimit)
		if expanded != "" {
			text = strings.TrimSpace(text) + "\n\n" + expanded
		}
	}
	entry.pipeline.Cleanup()
	outcome := "committed"
	if failed {
		outcome = "refused"
	}
	s.logf("[agent] scope=%s tool=%s outcome=%s result_bytes=%d", scope, tool, outcome, len(text))
	s.touchRetained(scope)
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":             true,
		"tool":           tool,
		"conversationId": scope,
		"result":         text,
		"outcome":        outcome,
	})
}

// jsonString quotes a value for an error message.
func jsonString(value string) string {
	raw, err := jsonkit.Marshal(value)
	if err != nil {
		return "\"\""
	}
	return string(raw)
}
