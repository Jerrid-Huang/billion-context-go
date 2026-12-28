package server

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"billioncontext/internal/acp"
	"billioncontext/internal/identity"
	"billioncontext/internal/jsonkit"
	"billioncontext/internal/pipeline"
	"billioncontext/internal/pipeline/protocol"
	newanthropic "billioncontext/internal/pipeline/protocol/anthropic"
	newgoogle "billioncontext/internal/pipeline/protocol/google"
	newopenai "billioncontext/internal/pipeline/protocol/openai"
	newresponses "billioncontext/internal/pipeline/protocol/responses"
	"billioncontext/internal/pipeline/rawjson"
	"billioncontext/internal/pipeline/session"
)

// pipelineRender refreshes the turn's view counters without encoding the
// request body. The lane encodes the body exactly once when it posts a round;
// initial handlers call Match explicitly and pipelineRematchRender is the only
// path that re-checks rematch after a tool round.
func (s *Server) pipelineRender(turn *preparedTurn) (*preparedTurn, error) {
	if turn == nil || turn.Pipeline == nil {
		return turn, nil
	}
	turn.MatchedBlocks = len(turn.Pipeline.View.Blocks)
	turn.CoveredMessages = turn.Pipeline.View.CoveredUnits
	return turn, nil
}

// pipelineCheckEmergencyTimed is the only timed entry to the emergency marker
// check. timingNow/timingSince are no-ops in the default build.
func (s *Server) pipelineCheckEmergencyTimed(w http.ResponseWriter, r *http.Request, req protocol.Request) bool {
	start := timingNow()
	handled := s.pipelineBeingCompressed(w, r, req)
	recordCheckEmergency(r, timingSince(start))
	return handled
}

func (s *Server) pipelineMatchTimed(r *http.Request, turn *preparedTurn) error {
	start := timingNow()
	err := turn.Pipeline.Match()
	recordMatch(r, timingSince(start))
	return err
}

func (s *Server) pipelineRenderTimed(r *http.Request, turn *preparedTurn) (*preparedTurn, error) {
	return s.pipelineRender(turn)
}

// pipelineRematchRender is the post-handle_tool rematch check allowed by the
// rematch protocol. It re-matches before rendering if a tool or another request
// requested a fresh view.
func (s *Server) pipelineRematchRender(turn *preparedTurn) (*preparedTurn, error) {
	if turn == nil || turn.Pipeline == nil {
		return turn, nil
	}
	if turn.Pipeline.Rematch() {
		if err := turn.Pipeline.Match(); err != nil {
			return turn, err
		}
	}
	return s.pipelineRender(turn)
}

func (s *Server) pipelinePrepareBody(turn *preparedTurn) ([]byte, error) {
	if turn == nil || turn.Pipeline == nil {
		return nil, fmt.Errorf("pipeline: no session")
	}
	start := timingNow()
	body, err := turn.Pipeline.Render()
	if turn.request != nil {
		recordRender(turn.request, timingSince(start))
	}
	if err != nil {
		return nil, err
	}
	return body, nil
}

func pipelineRequestField(req protocol.Request, key string) ([]byte, bool) {
	if req == nil {
		return nil, false
	}
	var out []byte
	found := false
	for _, field := range req.Fields() {
		if field.Key == key {
			out = field.ValueRaw
			found = true
		}
	}
	return out, found
}

func pipelineRequestString(req protocol.Request, key string) string {
	raw, ok := pipelineRequestField(req, key)
	if !ok {
		return ""
	}
	var value string
	if jsonkit.Unmarshal(raw, &value) != nil {
		return ""
	}
	return value
}

func pipelineRequestBool(req protocol.Request, key string) bool {
	raw, ok := pipelineRequestField(req, key)
	if !ok {
		return false
	}
	return bytes.Equal(bytes.TrimSpace(raw), []byte("true"))
}

func encodeRawArray(items [][]byte) []byte {
	out := make([]byte, 0, 2+len(items)*64)
	out = append(out, '[')
	first := true
	for _, item := range items {
		if !first {
			out = append(out, ',')
		}
		first = false
		out = append(out, item...)
	}
	out = append(out, ']')
	return out
}

func rawMessageArray(raw []byte) ([]jsonkit.RawMessage, bool) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil, true
	}
	items, err := rawjson.ArrayItems(raw)
	if err != nil {
		return nil, false
	}
	out := make([]jsonkit.RawMessage, len(items))
	for i := range items {
		out[i] = jsonkit.RawMessage(items[i])
	}
	return out, true
}

func (s *Server) pipelineBeingCompressed(w http.ResponseWriter, r *http.Request, req protocol.Request) bool {
	if s == nil || s.pipelineEmergency == nil || req == nil {
		return false
	}
	hunits := req.Hunits()
	hashes := make([][32]byte, len(hunits))
	for i := range hunits {
		hashes[i] = hunits[i].Hash
	}
	if !s.pipelineEmergency.Check(hashes) {
		return false
	}
	s.logf("[emergency] busy scope=%s retry_after=%ds", scopeFromRequest(r), emergencyBusyAfter)
	writeEmergencyResponse(w, http.StatusServiceUnavailable, emergencyBusyAfter, "being_compressed", "beingCompressed: this conversation is being compressed; retry after 30 seconds")
	return true
}

// pipelineOutboundTools merges the lane's ACP declarations into the client's
// raw tool array. It returns nil,false in plugin mode.
const emergencyBusyAfter = 30

func writeEmergencyResponse(w http.ResponseWriter, status, retryAfter int, kind, message string) {
	w.Header().Set("Retry-After", strconv.Itoa(retryAfter))
	w.Header().Set("X-Bili-Emergency", "compression")
	writeError(w, status, kind, message)
}

// parseBlockIDArg decodes a {blockId} argument and parses the bN number.
func parseBlockIDArg(input jsonkit.RawMessage, tool string) (int, error) {
	var body struct {
		BlockID string `json:"blockId"`
	}
	if err := jsonkit.Unmarshal(input, &body); err != nil {
		return 0, fmt.Errorf("invalid %s input: %w", tool, err)
	}
	return blockNumber(body.BlockID)
}

// blockNumber parses a bN reference from a tool argument.
func blockNumber(value string) (int, error) {
	trimmed := strings.TrimSpace(value)
	if len(trimmed) > 1 && (trimmed[0] == 'b' || trimmed[0] == 'B') {
		trimmed = trimmed[1:]
	}
	number, err := strconv.Atoi(trimmed)
	if err != nil || number < 0 {
		return 0, fmt.Errorf("block id %q is not a bN reference", value)
	}
	return number, nil
}

func oneLine(text string, limit int) string {
	collapsed := strings.Join(strings.Fields(strings.ReplaceAll(text, "\n", " ")), " ")
	if len(collapsed) <= limit {
		return collapsed
	}
	return collapsed[:limit] + "\u2026"
}

func (s *Server) pipelineOutboundTools(lane string, req protocol.Request, plugin bool) ([]byte, bool, error) {
	if plugin {
		return nil, false, nil
	}
	raw, hasTools := pipelineRequestField(req, "tools")
	var clientTools []jsonkit.RawMessage
	if hasTools {
		var ok bool
		clientTools, ok = rawMessageArray(raw)
		if !ok {
			return nil, false, fmt.Errorf("invalid tools array")
		}
	}
	switch lane {
	case "google":
		var rawTools jsonkit.RawMessage
		if hasTools {
			rawTools = jsonkit.RawMessage(raw)
		}
		encoded, err := s.googleOutboundTools(rawTools)
		if err != nil {
			return nil, false, err
		}
		return []byte(encoded), true, nil
	case "openai":
		out := make([][]byte, 0, len(clientTools)+4)
		names := make([]string, 0, len(clientTools))
		for _, item := range clientTools {
			var header struct {
				Name     string `json:"name"`
				Function struct {
					Name string `json:"name"`
				} `json:"function"`
			}
			_ = jsonkit.Unmarshal(item, &header)
			name := header.Name
			if name == "" {
				name = header.Function.Name
			}
			if isAcpToolName(name) || isRetiredACPToolName(name) {
				continue
			}
			names = append(names, name)
			out = append(out, item)
		}
		for _, tool := range acp.OpenAIFor(acp.NoteMode(names)) {
			encoded, err := jsonkit.Marshal(tool)
			if err != nil {
				return nil, false, err
			}
			out = append(out, encoded)
		}
		return encodeRawArray(out), true, nil
	case "anthropic":
		tools, err := s.outboundTools(clientTools)
		if err != nil {
			return nil, false, err
		}
		out := make([][]byte, len(tools))
		for i := range tools {
			out[i] = tools[i]
		}
		return encodeRawArray(out), true, nil
	case "responses":
		tools, err := s.responsesOutboundTools(clientTools)
		if err != nil {
			return nil, false, err
		}
		out := make([][]byte, len(tools))
		for i := range tools {
			out[i] = tools[i]
		}
		return encodeRawArray(out), true, nil
	default:
		return nil, false, nil
	}
}

func (s *Server) preparePipelineTurn(scope, lane, protocolName string, req protocol.Request, plugin bool) (*preparedTurn, error) {
	if s.pipelineStore == nil {
		return nil, fmt.Errorf("pipeline store is not initialized")
	}
	sess := session.New(req, s.pipelineStore, s.pipelineRematch, s.staticSystem)
	turn := &preparedTurn{
		Scope:      scope,
		Lane:       lane,
		Protocol:   protocolName,
		Pipeline:   sess,
		PluginMode: plugin,
	}
	return turn, nil
}

func (s *Server) pipelineOutboundToolsTimed(r *http.Request, lane string, req protocol.Request, plugin bool) ([]byte, bool, error) {
	start := timingNow()
	tools, ok, err := s.pipelineOutboundTools(lane, req, plugin)
	recordTools(r, timingSince(start))
	return tools, ok, err
}

func (s *Server) preparePipelineTurnTimed(r *http.Request, scope, lane, protocolName string, req protocol.Request, plugin bool) (*preparedTurn, error) {
	start := timingNow()
	turn, err := s.preparePipelineTurn(scope, lane, protocolName, req, plugin)
	recordSession(r, timingSince(start))
	return turn, err
}

// finishPipelineTurn ends a non-ACP turn: request mappings are dropped before
// the finished view is offered to the agent-mode retention pool.
func (s *Server) finishPipelineTurn(turn *preparedTurn) {
	if turn == nil || turn.Pipeline == nil {
		return
	}
	turn.request = nil
	turn.Pipeline.Cleanup()
	s.retainTurn(turn)
}

// executePipelineTool is the single-call plugin-mode entry point. It mirrors
// applyPipelineRound but returns one result text and failure flag to the host.
func (s *Server) executePipelineTool(sess *session.Session, call acpCall) (string, bool, bool) {
	if sess == nil {
		return "no pipeline sess for this request", true, true
	}
	turn := &preparedTurn{Pipeline: sess}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	switch call.Name {
	case "compress":
		if sess.Rematch() {
			if err := sess.Match(); err != nil {
				return "pipeline rematch failed: " + err.Error(), true, true
			}
		}
		specs, err := pipelineCompressSpecs(call.Input)
		if err != nil {
			return "invalid compress input: " + err.Error(), true, true
		}
		if len(specs) == 0 {
			return "compress needs at least one range", true, true
		}
		var receipts []string
		var failures []string
		covered := make(map[int]bool)
		sess.BeginBatch()
		batchOpen := true
		flushBatch := func() {
			if batchOpen {
				sess.EndBatch()
				batchOpen = false
			}
		}
		defer flushBatch()
		for _, spec := range specs {
			label := spec.StartRef
			if spec.EndRef != "" && spec.EndRef != spec.StartRef {
				label += "\u2013" + spec.EndRef
			}
			first, ok := sess.View.ElementOfRef(spec.StartRef)
			last := first
			if spec.EndRef != "" {
				if end, endOK := sess.View.ElementOfRef(spec.EndRef); endOK {
					last = end
				} else {
					ok = false
				}
			}
			if ok && last >= first {
				overlap := false
				for i := first; i <= last; i++ {
					if covered[i] {
						overlap = true
						break
					}
				}
				if overlap {
					failures = append(failures, label+": overlaps another compress range in this round")
					continue
				}
			}
			if _, err := sess.Compress(ctx, spec.StartRef, spec.EndRef, spec.Summary); err != nil {
				if errors.Is(err, session.ErrRematchRequired) {
					flushBatch()
					return "pipeline rematch required before compress", true, true
				}
				failures = append(failures, label+": "+err.Error())
				continue
			}
			for i := first; i <= last; i++ {
				covered[i] = true
			}
			receipts = append(receipts, fmt.Sprintf("[Compressed %s.]", label))
		}
		flushBatch()
		if len(receipts) > 0 {
			if err := sess.Match(); err != nil {
				failures = append(failures, "rematch after compress: "+err.Error())
			}
		}
		text := strings.Join(receipts, "\n")
		if len(failures) > 0 {
			if text != "" {
				text += "\n"
			}
			text += "rejected " + strings.Join(failures, "\n")
		}
		if text != "" {
			s.appendPipelineAppendix(turn, text)
		}
		return text, len(failures) > 0, true
	case "delete":
		if sess.Rematch() {
			if err := sess.Match(); err != nil {
				return "pipeline rematch failed: " + err.Error(), true, true
			}
		}
		number, err := parseBlockIDArg(call.Input, "delete")
		if err != nil {
			return "invalid delete input: " + err.Error(), true, true
		}
		if _, err := sess.Delete(ctx, number); err != nil {
			if errors.Is(err, session.ErrRematchRequired) {
				return "pipeline rematch required before delete", true, true
			}
			text := fmt.Sprintf("rejected delete b%d: %v", number, err)
			s.appendPipelineAppendix(turn, text)
			return text, true, true
		}
		text := fmt.Sprintf("[Deleted b%d permanently. It no longer folds; its content is inline again.]", number)
		if err := sess.Match(); err != nil {
			text += "\npipeline rematch failed: " + err.Error()
			s.appendPipelineAppendix(turn, text)
			return text, true, true
		}
		s.appendPipelineAppendix(turn, text)
		return text, false, true
	case "decompress":
		if sess.Rematch() {
			if err := sess.Match(); err != nil {
				return "pipeline rematch failed: " + err.Error(), true, true
			}
		}
		number, err := pipelineDecompressBlock(call.Input)
		if err != nil {
			return "invalid decompress input: " + err.Error(), true, true
		}
		if _, err := sess.Decompress(number); err != nil {
			text := fmt.Sprintf("rejected decompress b%d: %v", number, err)
			s.appendPipelineAppendix(turn, text)
			return text, true, true
		}
		text := fmt.Sprintf("[Decompressed b%d: its content is appended to the end of this request; the ledger is unchanged.]", number)
		s.appendPipelineAppendix(turn, text)
		return text, false, true
	case "search_context":
		text, failed := s.pipelineSearch(turn, call.Input)
		s.appendPipelineAppendix(turn, text)
		return text, failed, true
	default:
		return "unknown ACP tool: " + call.Name, true, false
	}
}

func pipelineAppendixText(session *session.Session, start, limit int) string {
	if session == nil {
		return ""
	}
	return pipelineAppendixTextRange(session, start, len(session.Appendix), limit)
}

func pipelineAppendixTextRange(session *session.Session, start, end, limit int) string {
	if session == nil {
		return ""
	}
	if start < 0 || start > len(session.Appendix) {
		start = 0
	}
	if end < start || end > len(session.Appendix) {
		end = len(session.Appendix)
	}
	var out strings.Builder
	for _, message := range session.Appendix[start:end] {
		if message.ToolCall != nil && len(message.ToolCall.Raw) > 0 {
			if out.Len() > 0 {
				out.WriteString("\n")
			}
			out.WriteString("[tool call: " + oneLine(string(message.ToolCall.Raw), 400) + "]")
		}
		for _, part := range message.Parts {
			if part.Text != "" {
				if out.Len() > 0 {
					out.WriteString("\n")
				}
				out.WriteString(part.Text)
				continue
			}
			if text := pipelineAppendixPart(pipeline.ContentPart{Raw: part.Raw, Kind: part.Kind}); text != "" {
				if out.Len() > 0 {
					out.WriteString("\n")
				}
				out.WriteString(text)
			}
		}
		if out.Len() >= limit {
			out.WriteString("\n\n[... decompressed content truncated ...]")
			break
		}
	}
	return strings.TrimSpace(out.String())
}

func pipelineMediaLabel(s string) string {
	if s == "" {
		return ""
	}
	if strings.HasPrefix(s, "data:") {
		const max = 120
		if len(s) > max {
			return "[image data URL: " + s[:max] + "...]"
		}
		return "[image: " + s + "]"
	}
	if strings.HasPrefix(s, "http://") || strings.HasPrefix(s, "https://") || strings.HasPrefix(s, "gs://") {
		return "[image: " + s + "]"
	}
	if len(s) > 120 {
		return "[image content: " + s[:120] + "...]"
	}
	return "[image content: " + s + "]"
}

func pipelineAppendixPart(part pipeline.ContentPart) string {
	return strings.Join(pipelinePartStrings(part, 0, false), "\n")
}

var pipelinePlainTextKeys = map[string]bool{
	"text": true, "content": true, "reasoning_content": true,
	"thinking": true, "output": true,
}

var pipelineMediaKeys = map[string]bool{
	"image_url": true, "url": true, "fileUri": true, "file_uri": true,
	"file_id": true, "data": true, "b64_json": true,
}

var pipelineDisplayKeys = []string{
	"content", "text", "reasoning_content", "thinking", "output",
	"image_url", "url", "fileUri", "file_uri", "file_id", "data", "b64_json",
	"source", "inlineData", "inline_data", "fileData", "file_data",
	"functionResponse", "function_response", "response", "parts",
}

func pipelinePartStrings(part pipeline.ContentPart, depth int, labelString bool) []string {
	raw := bytes.TrimSpace(part.Raw)
	if len(raw) == 0 || depth > 6 {
		return nil
	}
	kind := part.Kind
	if kind == "" {
		if raw[0] == '"' {
			kind = pipeline.ContentKindString
		} else {
			kind = pipeline.ContentKindObject
		}
	}
	switch kind {
	case pipeline.ContentKindThoughtSignature:
		return nil
	case pipeline.ContentKindField:
		wrapped := make([]byte, 0, len(raw)+2)
		wrapped = append(wrapped, '{')
		wrapped = append(wrapped, raw...)
		wrapped = append(wrapped, '}')
		fields, err := rawjson.ObjectFields(wrapped)
		if err != nil || len(fields) == 0 {
			return nil
		}
		return pipelineFieldStrings(fields[0], depth+1, labelString)
	case pipeline.ContentKindString:
		var s string
		if jsonkit.Unmarshal(raw, &s) != nil {
			return nil
		}
		return []string{pipelineDisplayString(s, labelString)}
	case pipeline.ContentKindObject:
		values := pipelineValueStrings(raw, "", depth+1, labelString)
		if len(values) == 0 && depth == 0 {
			return []string{"[part: " + oneLine(string(raw), 200) + "]"}
		}
		return values
	default:
		return nil
	}
}

func pipelineDisplayString(s string, labelString bool) string {
	if labelString || strings.HasPrefix(s, "data:") || strings.HasPrefix(s, "http://") || strings.HasPrefix(s, "https://") || strings.HasPrefix(s, "gs://") {
		return pipelineMediaLabel(s)
	}
	return s
}

func pipelineFieldStrings(field rawjson.Field, depth int, labelString bool) []string {
	key := field.Key
	if key == "thoughtSignature" {
		return nil
	}
	value := bytes.TrimSpace(field.ValueRaw)
	if len(value) == 0 {
		return nil
	}
	if pipelinePlainTextKeys[key] {
		if value[0] == '"' {
			var s string
			if jsonkit.Unmarshal(value, &s) == nil {
				return []string{s}
			}
			return nil
		}
		return pipelineValueStrings(value, key, depth+1, labelString)
	}
	if pipelineMediaKeys[key] {
		if value[0] == '"' {
			var s string
			if jsonkit.Unmarshal(value, &s) == nil {
				return []string{pipelineMediaLabel(s)}
			}
			return nil
		}
		return pipelineValueStrings(value, key, depth+1, labelString)
	}
	for _, displayKey := range pipelineDisplayKeys {
		if key == displayKey {
			return pipelineValueStrings(value, key, depth+1, labelString)
		}
	}
	return nil
}

func pipelineValueStrings(raw []byte, key string, depth int, labelString bool) []string {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || depth > 6 {
		return nil
	}
	switch raw[0] {
	case '"':
		var s string
		if jsonkit.Unmarshal(raw, &s) != nil {
			return nil
		}
		if pipelineKeyIsPlainText(key) {
			return []string{s}
		}
		if pipelineMediaKeys[key] {
			return []string{pipelineMediaLabel(s)}
		}
		return []string{pipelineDisplayString(s, labelString)}
	case '{':
		fields, err := rawjson.ObjectFields(raw)
		if err != nil {
			return nil
		}
		for _, displayKey := range pipelineDisplayKeys {
			for _, field := range fields {
				if field.Key != displayKey {
					continue
				}
				if values := pipelineFieldStrings(field, depth+1, labelString); len(values) > 0 {
					return values
				}
			}
		}
		// Unknown structured payloads (for example Google response maps) are
		// still shown in a useful textual form without dumping identity fields.
		var out []string
		for _, field := range fields {
			switch field.Key {
			case "role", "type", "id", "name", "tool_call_id", "tool_use_id", "call_id",
				"mimeType", "media_type", "format", "filename", "thoughtSignature":
				continue
			}
			out = append(out, pipelineValueStrings(field.ValueRaw, field.Key, depth+1, labelString)...)
		}
		return out
	case '[':
		items, err := rawjson.ArrayItems(raw)
		if err != nil {
			return nil
		}
		var out []string
		for _, item := range items {
			out = append(out, pipelineValueStrings(item, key, depth+1, labelString)...)
		}
		return out
	default:
		return nil
	}
}

func pipelineKeyIsPlainText(key string) bool {
	return pipelinePlainTextKeys[key]
}

// ServePipelineOpenAI is the new raw-hash pipeline entry for Chat Completions.
func (s *Server) ServeOpenAI(w http.ResponseWriter, r *http.Request) {
	s.ServePipelineOpenAI(w, r)
}

func (s *Server) handleMessages(w http.ResponseWriter, r *http.Request) {
	s.ServePipelineAnthropic(w, r)
}

func (s *Server) ServeResponses(w http.ResponseWriter, r *http.Request) {
	s.ServePipelineResponses(w, r)
}

func (s *Server) ServeGoogle(w http.ResponseWriter, r *http.Request) {
	s.ServePipelineGoogle(w, r)
}

func (s *Server) ServePipelineOpenAI(w http.ResponseWriter, r *http.Request) {
	body, err := readClientBody(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "failed to read request body")
		return
	}
	markRead(r, len(body))
	req, err := newopenai.Parse(body)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request_error", err.Error())
		return
	}
	markParsed(r)
	if s.pipelineCheckEmergencyTimed(w, r, req) {
		return
	}
	plugin := s.pluginModeFromRequest(r)
	if tools, ok, err := s.pipelineOutboundToolsTimed(r, "openai", req, plugin); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request_error", err.Error())
		return
	} else if ok {
		req.SetTools(tools)
	}
	turn, err := s.preparePipelineTurnTimed(r, scopeFromRequest(r), laneFromRequest(r), "openai", req, plugin)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "api_error", "failed to prepare pipeline request")
		return
	}
	defer turn.Pipeline.Cleanup()
	markCore(r)
	if err := s.pipelineMatchTimed(r, turn); err != nil {
		writeError(w, http.StatusInternalServerError, "api_error", "failed to match pipeline request")
		return
	}
	turn, err = s.pipelineRenderTimed(r, turn)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "api_error", "failed to render the request")
		return
	}
	markPrepared(r)
	metaStart := timingNow()
	stream := pipelineRequestBool(req, "stream")
	model := pipelineRequestString(req, "model")
	recordMeta(r, timingSince(metaStart))
	lane := &openAILane{s: s, model: model, streams: stream}
	s.serveTurnLoop(w, r, lane, turn)
}

// ServePipelineAnthropic is the new raw-hash pipeline entry for Messages.
func (s *Server) ServePipelineAnthropic(w http.ResponseWriter, r *http.Request) {
	body, err := readClientBody(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "failed to read request body")
		return
	}
	markRead(r, len(body))
	req, err := newanthropic.Parse(body)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request_error", err.Error())
		return
	}
	markParsed(r)
	if s.pipelineCheckEmergencyTimed(w, r, req) {
		return
	}
	plugin := s.pluginModeFromRequest(r)
	if tools, ok, err := s.pipelineOutboundToolsTimed(r, "anthropic", req, plugin); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request_error", err.Error())
		return
	} else if ok {
		req.SetTools(tools)
	}
	turn, err := s.preparePipelineTurnTimed(r, scopeFromRequest(r), laneFromRequest(r), "anthropic", req, plugin)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "api_error", "failed to prepare pipeline request")
		return
	}
	defer turn.Pipeline.Cleanup()
	markCore(r)
	if err := s.pipelineMatchTimed(r, turn); err != nil {
		writeError(w, http.StatusInternalServerError, "api_error", "failed to match pipeline request")
		return
	}
	turn, err = s.pipelineRenderTimed(r, turn)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "api_error", "failed to render the request")
		return
	}
	markPrepared(r)
	metaStart := timingNow()
	stream := pipelineRequestBool(req, "stream")
	recordMeta(r, timingSince(metaStart))
	lane := &anthropicLane{s: s, streams: stream}
	s.serveTurnLoop(w, r, lane, turn)
}

// ServePipelineResponses is the new raw-hash pipeline entry for Responses.
func (s *Server) ServePipelineResponses(w http.ResponseWriter, r *http.Request) {
	body, err := readClientBody(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "failed to read request body")
		return
	}
	markRead(r, len(body))
	// Responses with a bare string input are a raw byte passthrough: no parse,
	// compression, matching, ledger, retention, emergency handling, or response
	// rewriting. The request and upstream response travel socket-to-socket.
	if pipelineResponsesInputIsString(body) {
		s.serveRawResponsesPassthrough(w, r, body)
		return
	}
	req, err := newresponses.Parse(body)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request_error", err.Error())
		return
	}
	markParsed(r)
	if _, ok := pipelineRequestField(req, "previous_response_id"); ok {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "previous_response_id is not supported; send the full input without previous_response_id")
		return
	}
	if s.pipelineCheckEmergencyTimed(w, r, req) {
		return
	}
	plugin := s.pluginModeFromRequest(r)
	if tools, ok, err := s.pipelineOutboundToolsTimed(r, "responses", req, plugin); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request_error", err.Error())
		return
	} else if ok {
		req.SetTools(tools)
	}
	turn, err := s.preparePipelineTurnTimed(r, scopeFromRequest(r), laneFromRequest(r), "responses", req, plugin)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "api_error", "failed to prepare pipeline request")
		return
	}
	defer turn.Pipeline.Cleanup()
	markCore(r)
	if err := s.pipelineMatchTimed(r, turn); err != nil {
		writeError(w, http.StatusInternalServerError, "api_error", "failed to match pipeline request")
		return
	}
	turn, err = s.pipelineRenderTimed(r, turn)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "api_error", "failed to render the request")
		return
	}
	markPrepared(r)
	metaStart := timingNow()
	streamed := pipelineRequestBool(req, "stream")
	recordMeta(r, timingSince(metaStart))
	lane := &responsesLane{s: s, streamed: streamed}
	s.serveTurnLoop(w, r, lane, turn)
}

// pipelineResponsesInputIsString reports whether the last top-level Responses
// `input` field is a JSON string. It is a tolerant byte scanner rather than a
// protocol parse: no allocations for values, no full-body validation, and a
// malformed trailing body still bypasses once a string input was located. The
// raw request bytes are forwarded unchanged to the upstream.
func pipelineResponsesInputIsString(body []byte) bool {
	i := responsesSkipSpace(body, 0)
	if i >= len(body) || body[i] != '{' {
		return false
	}
	i++
	foundString := false
	for {
		i = responsesSkipSpace(body, i)
		if i >= len(body) {
			return foundString
		}
		if body[i] == '}' {
			return foundString
		}
		if body[i] != '"' {
			return foundString
		}
		keyStart := i
		keyEnd, ok := responsesLooseStringEnd(body, i)
		if !ok {
			return foundString
		}
		isInput := false
		inner := body[keyStart+1 : keyEnd-1]
		if bytes.IndexByte(inner, '\\') < 0 {
			isInput = bytes.Equal(inner, []byte("input"))
		} else if key, err := identity.DecodeStringToken(body[keyStart:keyEnd]); err == nil {
			isInput = key == "input"
		}
		i = responsesSkipSpace(body, keyEnd)
		if i >= len(body) || body[i] != ':' {
			return foundString
		}
		i = responsesSkipSpace(body, i+1)
		if i >= len(body) {
			return foundString
		}
		if isInput {
			foundString = body[i] == '"'
		}
		valueEnd, ok := responsesLooseValueEnd(body, i)
		if !ok {
			return foundString
		}
		i = responsesSkipSpace(body, valueEnd)
		if i >= len(body) {
			return foundString
		}
		if body[i] == ',' {
			i++
			continue
		}
		if body[i] == '}' {
			return foundString
		}
		return foundString
	}
}

func responsesSkipSpace(b []byte, i int) int {
	for i < len(b) {
		switch b[i] {
		case ' ', '\t', '\n', '\r':
			i++
		default:
			return i
		}
	}
	return i
}

func responsesLooseStringEnd(b []byte, i int) (int, bool) {
	if i >= len(b) || b[i] != '"' {
		return i, false
	}
	for i++; i < len(b); i++ {
		switch b[i] {
		case '\\':
			i++
			if i >= len(b) {
				return i, false
			}
		case '"':
			return i + 1, true
		}
	}
	return i, false
}

func responsesLooseValueEnd(b []byte, i int) (int, bool) {
	if i >= len(b) {
		return i, false
	}
	switch b[i] {
	case '"':
		return responsesLooseStringEnd(b, i)
	case '{', '[':
		stack := make([]byte, 0, 8)
		if b[i] == '{' {
			stack = append(stack, '}')
		} else {
			stack = append(stack, ']')
		}
		i++
		for i < len(b) {
			c := b[i]
			if c == '"' {
				end, ok := responsesLooseStringEnd(b, i)
				if !ok {
					return end, false
				}
				i = end
				continue
			}
			if c == '{' {
				stack = append(stack, '}')
			} else if c == '[' {
				stack = append(stack, ']')
			} else if c == '}' || c == ']' {
				if len(stack) == 0 || stack[len(stack)-1] != c {
					return i, false
				}
				stack = stack[:len(stack)-1]
				i++
				if len(stack) == 0 {
					return i, true
				}
				continue
			}
			i++
		}
		return i, false
	default:
		start := i
		for i < len(b) {
			switch b[i] {
			case ',', '}', ']', ' ', '\t', '\n', '\r':
				return i, i > start
			}
			i++
		}
		return i, i > start
	}
}

// serveRawResponsesPassthrough forwards the original request body upstream and
// relays the upstream response bytes and status without pipeline processing.
func (s *Server) serveRawResponsesPassthrough(w http.ResponseWriter, r *http.Request, body []byte) {
	resp, err := s.postUpstream(r, body)
	if err != nil {
		s.writeUpstreamFailure(w, err)
		return
	}
	defer func() { _ = resp.Body.Close() }()
	copyResponseHeaders(w.Header(), resp.Header)
	w.WriteHeader(resp.StatusCode)
	flusher, _ := w.(http.Flusher)
	if flusher != nil {
		flusher.Flush()
	}
	buf := make([]byte, 32*1024)
	for {
		n, readErr := resp.Body.Read(buf)
		if n > 0 {
			if _, writeErr := w.Write(buf[:n]); writeErr != nil {
				return
			}
			if flusher != nil {
				flusher.Flush()
			}
		}
		if readErr != nil {
			return
		}
	}
}

// ServePipelineGoogle is the new raw-hash pipeline entry for Gemini.
func (s *Server) ServePipelineGoogle(w http.ResponseWriter, r *http.Request) {
	body, err := readClientBody(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "failed to read request body")
		return
	}
	markRead(r, len(body))
	req, err := newgoogle.Parse(body)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request_error", err.Error())
		return
	}
	markParsed(r)
	if s.pipelineCheckEmergencyTimed(w, r, req) {
		return
	}
	plugin := s.pluginModeFromRequest(r)
	if tools, ok, err := s.pipelineOutboundToolsTimed(r, "google", req, plugin); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request_error", err.Error())
		return
	} else if ok {
		req.SetTools(tools)
	}
	turn, err := s.preparePipelineTurnTimed(r, scopeFromRequest(r), laneFromRequest(r), "google", req, plugin)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "api_error", "failed to prepare pipeline request")
		return
	}
	defer turn.Pipeline.Cleanup()
	markCore(r)
	if err := s.pipelineMatchTimed(r, turn); err != nil {
		writeError(w, http.StatusInternalServerError, "api_error", "failed to match pipeline request")
		return
	}
	turn, err = s.pipelineRenderTimed(r, turn)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "api_error", "failed to render the request")
		return
	}
	markPrepared(r)
	lane := &googleLane{
		s:             s,
		upstreamPath:  googleUpstreamPath(r.URL.Path),
		upstreamQuery: googleUpstreamQuery(r.URL.Query()),
		streamed:      googleClientStreams(r),
	}
	s.serveTurnLoop(w, r, lane, turn)
}

// applyPipelineRound executes one ACP round against the new session and appends
// the tool results / expanded content to the current request's appendix.
func (s *Server) applyPipelineRound(turn *preparedTurn, calls []acpCall) (bool, []string) {
	if turn == nil || turn.Pipeline == nil {
		return false, nil
	}
	turn.Pipeline.BeginBatch()
	defer turn.Pipeline.EndBatch()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	progress := false
	covered := make(map[int]bool)
	for _, call := range calls {
		switch call.Name {
		case "compress":
			specs, err := pipelineCompressSpecs(call.Input)
			if err != nil {
				s.appendPipelineAppendix(turn, "rejected compress: "+err.Error())
				continue
			}
			if len(specs) == 0 {
				s.appendPipelineAppendix(turn, "rejected compress: compress needs at least one range")
				continue
			}
			for _, spec := range specs {
				label := spec.StartRef
				if spec.EndRef != "" && spec.EndRef != spec.StartRef {
					label += "\u2013" + spec.EndRef
				}
				first, ok := turn.Pipeline.View.ElementOfRef(spec.StartRef)
				last := first
				if spec.EndRef != "" {
					if end, endOK := turn.Pipeline.View.ElementOfRef(spec.EndRef); endOK {
						last = end
					} else {
						ok = false
					}
				}
				if ok && last >= first {
					overlap := false
					for i := first; i <= last; i++ {
						if covered[i] {
							overlap = true
							break
						}
					}
					if overlap {
						s.appendPipelineAppendix(turn, "rejected compress "+label+": overlaps another compress range in this round")
						continue
					}
				}
				if _, err := turn.Pipeline.Compress(ctx, spec.StartRef, spec.EndRef, spec.Summary); err != nil {
					if errors.Is(err, session.ErrRematchRequired) {
						return true, nil
					}
					s.appendPipelineAppendix(turn, "rejected compress "+label+": "+err.Error())
					continue
				}
				progress = true
				for i := first; i <= last; i++ {
					covered[i] = true
				}
				s.appendPipelineAppendix(turn, fmt.Sprintf("[Compressed %s.]", label))
			}
		case "delete":
			number, err := parseBlockIDArg(call.Input, "delete")
			if err != nil {
				s.appendPipelineAppendix(turn, "rejected delete: "+err.Error())
				continue
			}
			if _, err := turn.Pipeline.Delete(ctx, number); err != nil {
				if errors.Is(err, session.ErrRematchRequired) {
					return true, nil
				}
				s.appendPipelineAppendix(turn, fmt.Sprintf("rejected delete b%d: %v", number, err))
				continue
			}
			progress = true
			s.appendPipelineAppendix(turn, fmt.Sprintf("[Deleted b%d permanently. It no longer folds; its content is inline again.]", number))
		case "decompress":
			number, err := pipelineDecompressBlock(call.Input)
			if err != nil {
				s.appendPipelineAppendix(turn, "rejected decompress: "+err.Error())
				continue
			}
			if _, err := turn.Pipeline.Decompress(number); err != nil {
				if errors.Is(err, session.ErrRematchRequired) {
					return true, nil
				}
				s.appendPipelineAppendix(turn, fmt.Sprintf("rejected decompress b%d: %v", number, err))
				continue
			}
			progress = true
			s.appendPipelineAppendix(turn, fmt.Sprintf("[Decompressed b%d: its content is appended to the end of this request; the ledger is unchanged.]", number))
		case "search_context":
			text, failed := s.pipelineSearch(turn, call.Input)
			s.appendPipelineAppendix(turn, text)
			if !failed {
				progress = true
			}
		default:
			s.appendPipelineAppendix(turn, "unknown ACP tool: "+call.Name)
		}
	}
	return progress, nil
}

type pipelineRangeSpec struct {
	StartRef string
	EndRef   string
	Summary  string
}

func pipelineCompressSpecs(input jsonkit.RawMessage) ([]pipelineRangeSpec, error) {
	var args any
	if len(input) > 0 {
		if err := jsonkit.Unmarshal(input, &args); err != nil {
			return nil, err
		}
	}
	parsed, err := parsePipelineCompressArgs(args)
	if err != nil {
		return nil, err
	}
	out := make([]pipelineRangeSpec, 0, len(parsed))
	for _, rangeSpec := range parsed {
		out = append(out, pipelineRangeSpec{
			StartRef: strings.TrimSpace(rangeSpec.StartRef),
			EndRef:   strings.TrimSpace(rangeSpec.EndRef),
			Summary:  rangeSpec.Summary,
		})
	}
	return out, nil
}

func pipelineDecompressBlock(input jsonkit.RawMessage) (int, error) {
	var body map[string]jsonkit.RawMessage
	if err := jsonkit.Unmarshal(input, &body); err != nil {
		return 0, fmt.Errorf("invalid decompress input: %w", err)
	}
	for key := range body {
		if key != "blockId" {
			return 0, fmt.Errorf("invalid decompress input: unsupported parameter %q", key)
		}
	}
	raw, ok := body["blockId"]
	if !ok {
		return 0, fmt.Errorf("invalid decompress input: blockId is required")
	}
	var blockID string
	if err := jsonkit.Unmarshal(raw, &blockID); err != nil {
		return 0, fmt.Errorf("invalid decompress input: blockId must be a string: %w", err)
	}
	if strings.TrimSpace(blockID) == "" {
		return 0, fmt.Errorf("invalid decompress input: blockId is required")
	}
	return blockNumber(blockID)
}

func (s *Server) appendPipelineAppendix(turn *preparedTurn, text string) {
	if turn == nil || turn.Pipeline == nil || text == "" {
		return
	}
	turn.Pipeline.Appendix = append(turn.Pipeline.Appendix, protocol.RenderMessage{
		Role:  "user",
		Type:  pipeline.MessageTypeMessage,
		Parts: []protocol.RenderPart{{Text: text}},
	})
}

func pipelinePartText(part pipeline.ContentPart) string {
	return pipelineAppendixPart(part)
}

func (s *Server) pipelineSearch(turn *preparedTurn, input jsonkit.RawMessage) (string, bool) {
	var body struct {
		Query string `json:"query"`
		Limit int    `json:"limit"`
	}
	if err := jsonkit.Unmarshal(input, &body); err != nil {
		return "invalid search_context input: " + err.Error(), true
	}
	query := strings.ToLower(strings.TrimSpace(body.Query))
	if query == "" {
		return "invalid search_context input: query is required", true
	}
	limit := body.Limit
	if limit <= 0 || limit > 10 {
		limit = 5
	}
	type hit struct{ label, text string }
	hits := make([]hit, 0, limit)
	view := &turn.Pipeline.View
	for _, block := range view.Blocks {
		if strings.Contains(strings.ToLower(block.Block.Summary), query) {
			hits = append(hits, hit{label: fmt.Sprintf("b%d", block.Number), text: block.Block.Summary})
		}
	}
	for unitIndex := range view.Hunits {
		if len(hits) >= limit {
			break
		}
		if unitIndex >= len(view.UnitElementAt) || view.UnitElementAt[unitIndex] < 0 {
			continue
		}
		unit := view.Hunits[unitIndex].Unit
		if unit == nil || unit.Body == nil {
			continue
		}
		var b strings.Builder
		for _, part := range unit.Body.Parts {
			b.WriteString(pipelinePartText(part))
		}
		text := b.String()
		if strings.TrimSpace(text) == "" || !strings.Contains(strings.ToLower(text), query) {
			continue
		}
		hits = append(hits, hit{label: fmt.Sprintf("m%d", unitIndex), text: text})
	}
	if len(hits) == 0 {
		return "no unit or compressed block matches " + body.Query, false
	}
	if len(hits) > limit {
		hits = hits[:limit]
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%d match(es) for %q:\n", len(hits), body.Query)
	for _, item := range hits {
		fmt.Fprintf(&b, "- %s: %s\n", item.label, oneLine(item.text, 240))
	}
	return b.String(), false
}
