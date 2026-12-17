package server

import (
	"bytes"
	"net/http"
	"strings"
	"time"

	"billioncontext/internal/core"
	"billioncontext/internal/jsonkit"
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
	session      *flatSession
	contextLimit int
	lane         string
	expires      time.Time
}

// retainTurn publishes the prepared turn for the ACP endpoint when agent mode is
// on. Proxy mode never stores request state.
func (s *Server) retainTurn(turn *preparedTurn) {
	if s == nil || !s.agentEnabled() || turn == nil || turn.Flat == nil {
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
			delete(s.retained, scope)
		}
	}
	session := turn.Flat.Owned()
	if session == nil {
		return
	}
	s.retained[turn.Scope] = &retainedTurn{session: session, contextLimit: turn.ContextLimit, lane: turn.Lane, expires: now.Add(s.agentRetention())}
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
	appendixStart := entry.session.appendixLen()
	text, failed, handled := s.executeFlatTool(entry.session, entry.contextLimit, entry.lane, call)
	if !handled {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "unknown tool " + jsonString(tool)})
		return
	}
	if tool == "decompress" && !failed {
		if expanded := entry.session.appendixTextFrom(appendixStart, agentDecompressTextLimit); expanded != "" {
			text = strings.TrimSpace(text) + "\n\n" + expanded
		}
	}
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

// Owned returns a copy of the session that owns every string it holds. The
// parser decodes into the pooled client body (strings alias it), and a retained
// view outlives that buffer: without this copy the next request would rewrite
// the text under the refs the model just saw and every compress would hash
// garbage.
func (s *flatSession) Owned() *flatSession {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	source := make([]core.CoreMessage, len(s.source))
	for i, message := range s.source {
		source[i] = cloneCoreMessage(message)
	}
	sig := s.sig
	store := s.store
	table := s.table
	unitTokens := s.unitTokens
	sourceTokens := s.sourceTokens
	numbering := s.numbering.clone()
	decompressed := make(map[int]bool, len(s.decompressed))
	for number, done := range s.decompressed {
		decompressed[number] = done
	}
	s.mu.Unlock()
	clone := &flatSession{
		source:       source,
		sig:          sig,
		store:        store,
		table:        table,
		unitTokens:   unitTokens,
		sourceTokens: sourceTokens,
		numbering:    numbering,
		decompressed: decompressed,
	}
	if err := clone.renderLocked(); err != nil {
		return nil
	}
	return clone
}

// cloneCoreMessage copies every string and raw slice of one message so the copy
// no longer aliases the buffer it was decoded from.
func cloneCoreMessage(m core.CoreMessage) core.CoreMessage {
	// Role/ContentType are strings too, and the decoder aliases them to the
	// request body exactly like the text; a retained message whose role still
	// points into a recycled buffer hashes differently on every re-render.
	m.Role = core.MessageRole(strings.Clone(string(m.Role)))
	m.ContentType = core.MessageContentType(strings.Clone(string(m.ContentType)))
	m.Text = cloneString(m.Text)
	m.ToolName = cloneString(m.ToolName)
	m.ToolCallID = cloneString(m.ToolCallID)
	m.RawUnchangedText = cloneString(m.RawUnchangedText)
	m.CanonicalArgs = strings.Clone(m.CanonicalArgs)
	m.ACPPrefix = strings.Clone(m.ACPPrefix)
	m.ThinkingSignature = strings.Clone(m.ThinkingSignature)
	m.GoogleThoughtSignature = strings.Clone(m.GoogleThoughtSignature)
	m.ReasoningContent = strings.Clone(m.ReasoningContent)
	m.OriginalRole = strings.Clone(m.OriginalRole)
	m.ImageMediaType = strings.Clone(m.ImageMediaType)
	m.ImageBase64 = strings.Clone(m.ImageBase64)
	m.MediaRefs = append([]string(nil), m.MediaRefs...)
	m.MediaSeeds = append([]string(nil), m.MediaSeeds...)
	m.RawUnchangedBlock = bytes.Clone(m.RawUnchangedBlock)
	m.RawAnthropicBlock = bytes.Clone(m.RawAnthropicBlock)
	m.RawAnthropicMessage = bytes.Clone(m.RawAnthropicMessage)
	m.RawOpenaiContent = bytes.Clone(m.RawOpenaiContent)
	m.RawResponsesItem = bytes.Clone(m.RawResponsesItem)
	m.RawOpenaiContentParts = cloneRawMessages(m.RawOpenaiContentParts)
	m.RawGoogleParts = cloneRawMessages(m.RawGoogleParts)
	return m
}

func cloneString(value *string) *string {
	if value == nil {
		return nil
	}
	text := strings.Clone(*value)
	return &text
}

func cloneRawMessages(values []jsonkit.RawMessage) []jsonkit.RawMessage {
	if len(values) == 0 {
		return nil
	}
	out := make([]jsonkit.RawMessage, len(values))
	for i, raw := range values {
		out[i] = bytes.Clone(raw)
	}
	return out
}

// clone copies the per-request bNN table so a retained view keeps the numbers
// the model saw even if the live request mutates its own.
func (n *flatNumbering) clone() *flatNumbering {
	if n == nil {
		return newFlatNumbering()
	}
	out := &flatNumbering{next: n.next, ids: make(map[flatNumberingKey]int, len(n.ids))}
	for id, number := range n.ids {
		out.ids[id] = number
	}
	return out
}

// appendixLen reports how many messages this request has decompressed so far.
func (s *flatSession) appendixLen() int {
	if s == nil {
		return 0
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.appendix)
}

// appendixTextFrom renders the decompressed messages appended after start as
// plain text. Agent mode delivers a decompress through its tool result, because
// there is no next upstream round of this request to append to.
func (s *flatSession) appendixTextFrom(start, limit int) string {
	if s == nil {
		return ""
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if start < 0 || start > len(s.appendix) {
		start = 0
	}
	var out strings.Builder
	for _, message := range s.appendix[start:] {
		text := strings.TrimSpace(message.TextBody())
		if text == "" {
			continue
		}
		if out.Len() > 0 {
			out.WriteString("\n\n")
		}
		out.WriteString(text)
		if out.Len() > limit {
			out.WriteString("\n\n[... decompressed content truncated ...]")
			break
		}
	}
	return out.String()
}

// jsonString quotes a value for an error message.
func jsonString(value string) string {
	raw, err := jsonkit.Marshal(value)
	if err != nil {
		return "\"\""
	}
	return string(raw)
}
