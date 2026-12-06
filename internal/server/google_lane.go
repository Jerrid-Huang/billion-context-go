package server

import (
	"billioncontext/internal/jsonkit"
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"unicode/utf8"

	"billioncontext/internal/acp"
	"billioncontext/internal/wire/google"
)

// ServeGoogle handles Gemini generateContent and streamGenerateContent
// requests, applying the summary planner and synthesizing the wire format the
// client asked for.
func (s *Server) ServeGoogle(w http.ResponseWriter, r *http.Request) {
	body, err := readClientBody(r)
	if err != nil {
		var maxBytes *http.MaxBytesError
		if errors.As(err, &maxBytes) {
			writeError(w, http.StatusRequestEntityTooLarge, "request_too_large", "request body exceeds 100 MiB")
			return
		}
		writeError(w, http.StatusBadRequest, "invalid_request_error", "failed to read request body")
		return
	}

	markRead(r, len(body))
	defer releaseClientBody(body)

	// DecodeRequest parses the body once; the returned Raw slices alias body.
	req, rawBody, err := google.DecodeRequest(body)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid JSON body: "+err.Error())
		return
	}
	markParsed(r)

	model := googleModelFromPath(r.URL.Path)
	flat := google.GoogleToCore(req)
	normalized := normalizeMessages(flat.Msgs)
	textTokens := normalized.MessageTokens + countLaneTokens(nil, flat.SystemText, req.Tools)
	tokenCount := textTokens + s.imageTokenCost("google", body, normalized.HasImages)
	markCore(r)
	turn := s.prepareTurn(scopeFromRequest(r), laneFromRequest(r), s.judgeContextLimitFor(r, model, rawBody), flat.Msgs, tokenCount)
	markPrepared(r)
	turn.PluginMode = s.pluginModeFromRequest(r)

	s.serveGoogleTurn(w, r, turn, rawBody, model, flat.SystemText)
}

// serveGoogleTurn rebuilds the outbound Gemini request, runs the ACP tool loop
// against the non-streaming upstream endpoint, and renders the final reply in
// the shape the client requested.
func (s *Server) serveGoogleTurn(w http.ResponseWriter, r *http.Request, turn *preparedTurn, rawBody map[string]jsonkit.RawMessage, model, clientSystem string) {
	if s.asyncEmergency && s.emergencyBusy(w, turn) {
		return
	}
	if s.beingCompressed(w, turn) {
		return
	}
	match := s.acpMatcher(turn)
	contents := google.CoreToGoogle(s.rescaleOutboundLane(turn.Messages, turn.Source, turn.Lane), model)
	headLen := len(contents)
	overflowAttempts := 0
	failedRounds := 0

	staticSystem := turn.System
	if s.asyncEmergency && (turn.overContext() || turn.overDirectEmergency()) {
		s.triggerGoogleEmergency(w, r, turn, rawBody, model, clientSystem, staticSystem, emergencyFailedChars(turn), http.StatusRequestEntityTooLarge)
		return
	}
	upstreamPath := googleUpstreamPath(r.URL.Path)
	upstreamQuery := googleUpstreamQuery(r.URL.Query())

	if googleClientStreams(r) {
		s.serveGoogleStream(w, r, rawBody, contents, clientSystem, staticSystem, model, upstreamPath, upstreamQuery, turn)
		return
	}

	var (
		finalBody   []byte
		finalStatus int
		finalHeader http.Header
	)

	for round := 1; ; round++ {
		roundBody, err := s.buildGoogleOutboundBody(rawBody, contents, clientSystem, staticSystem, turn.PluginMode)
		if err != nil {
			s.logf("[server] build outbound google body: %v", err)
			writeError(w, http.StatusInternalServerError, "api_error", "failed to build outbound request")
			return
		}

		resp, err := s.postUpstreamPathQuery(r, roundBody, upstreamPath, upstreamQuery)
		if err != nil {
			s.logf("[server] upstream google request: %v", err)
			s.writeUpstreamFailure(w, err)
			return
		}
		respBody, readErr := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if readErr != nil {
			s.logf("[server] read upstream google response: %v", readErr)
			writeError(w, http.StatusBadGateway, "api_error", "failed to read upstream response")
			return
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			if s.asyncEmergency && emergencyStatus(resp.StatusCode, respBody) {
				s.triggerGoogleEmergency(w, r, turn, rawBody, model, clientSystem, staticSystem, utf8.RuneCount(roundBody), resp.StatusCode)
				return
			}
			if isContextOverflow(resp.StatusCode, respBody) && overflowAttempts < overflowRetryLimit {
				applied, oerr := s.foldGoogle(r, turn, rawBody, model, clientSystem, staticSystem, utf8.RuneCount(roundBody))
				if oerr != nil {
					s.logf("[overflow] google recovery: %v", oerr)
				}
				if applied > 0 {
					fresh := s.renderGoogleContents(turn, model)
					tail := contents[headLen:]
					contents = append(fresh, tail...)
					headLen = len(fresh)
					overflowAttempts++
					continue
				}
			}
			relayBytes(w, resp.StatusCode, resp.Header, respBody)
			return
		}

		s.recordGoogleUsage(respBody)
		content, calls, clientTool, err := s.inspectGoogleResponse(respBody, match)
		if err != nil {
			s.logf("[server] decode upstream google response: %v", err)
			writeError(w, http.StatusBadGateway, "api_error", "invalid upstream response")
			return
		}
		if turn.Flat != nil && clientTool && len(calls) > 0 {
			_, _ = s.applyFlatRound(turn, calls)
			respBody = stripGoogleACPParts(respBody, match)
		}
		if clientTool || len(calls) == 0 {
			finalBody, finalStatus, finalHeader = respBody, resp.StatusCode, resp.Header
			break
		}
		if round >= s.maxRounds {
			limited, err := googleLimitResponse(s.maxRounds)
			if err != nil {
				writeError(w, http.StatusInternalServerError, "api_error", "failed to encode loop-limit response")
				return
			}
			finalBody, finalStatus, finalHeader = limited, http.StatusOK, resp.Header
			break
		}

		if turn.Flat != nil {
			progress, roundNotes := s.applyFlatRound(turn, calls)
			if !progress {
				failedRounds++
			} else {
				failedRounds = 0
			}
			if failedRounds >= acpFailureLimit {
				s.logf("[loop] scope=%s round=%d gave up after %d rounds without an applied call", turn.Scope, round, failedRounds)
				writeError(w, http.StatusInternalServerError, "compression_loop_failed", acpGiveUpMessage)
				return
			}
			turn.Notes = roundNotes
			turn = s.refreshPreparedTurn(turn)
			contents = google.CoreToGoogle(s.rescaleOutboundLane(turn.Messages, turn.Source, turn.Lane), model)
			headLen = len(contents)
			continue
		}

		contents = append(contents, googleContentForReplay(content))
		parts := make([]google.GooglePart, 0, len(calls))
		for _, call := range calls {
			text, _, image := s.executeTurnTool(call, turn)
			parts = append(parts, googleFunctionResponsePart(call.Name, text))
			if image != nil {
				parts = append(parts, googleImagePart(image))
			}
		}
		contents = append(contents, google.GoogleContent{
			Role:         googleStrPtr("user"),
			Parts:        parts,
			PartsPresent: true,
		})
	}

	if !googleClientStreams(r) {
		relayBytes(w, finalStatus, finalHeader, finalBody)
		return
	}

	// The upstream reply is a single JSON object. Synthesize the streaming
	// shape the client asked for: SSE frames when alt=sse, otherwise a JSON
	// array with one element.
	compact := bytes.Buffer{}
	if err := jsonkit.Compact(&compact, finalBody); err != nil {
		compact.Reset()
		compact.Write(finalBody)
	}
	copyResponseHeaders(w.Header(), finalHeader)
	flusher, _ := w.(http.Flusher)
	if strings.EqualFold(r.URL.Query().Get("alt"), "sse") {
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("data: "))
		_, _ = w.Write(compact.Bytes())
		_, _ = w.Write([]byte("\n\n"))
		if flusher != nil {
			flusher.Flush()
		}
	} else {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("["))
		_, _ = w.Write(compact.Bytes())
		_, _ = w.Write([]byte("]"))
	}
}

// buildGoogleOutboundBody starts from the client's raw body so unrelated fields
// (generationConfig, safetySettings, metadata, ...) survive untouched, then
// overrides only contents, systemInstruction, and tools. The encoder writes the
// request straight out, so the raw body is never unescaped or re-marshalled as
// a whole, and the streaming options are dropped because the upstream request
// always targets the non-streaming endpoint.
func (s *Server) buildGoogleOutboundBody(rawBody map[string]jsonkit.RawMessage, contents []google.GoogleContent, clientSystem, staticSystem string, pluginMode bool) ([]byte, error) {
	var systemInstruction, tools jsonkit.RawMessage
	if system := googleSystemText(clientSystem, staticSystem); system != "" {
		encoded, err := jsonkit.Marshal(map[string]any{
			"parts": []any{map[string]any{"text": system}},
		})
		if err != nil {
			return nil, err
		}
		systemInstruction = encoded
	}
	if !pluginMode {
		encoded, err := s.googleOutboundTools(rawBody["tools"])
		if err != nil {
			return nil, err
		}
		tools = encoded
	}
	return google.EncodeRequestBody(rawBody, contents, systemInstruction, tools)
}

// googleSystemText joins the client system text (first) with the static
// compression prompt (second).
func googleSystemText(clientSystem, staticSystem string) string {
	if staticSystem == "" {
		return clientSystem
	}
	combined := staticSystem + SystemBoundaryNote
	if clientSystem == "" {
		return combined
	}
	return combined + "\n\n" + clientSystem
}

// recordGoogleUsage feeds one completed Gemini response into the stats.
func (s *Server) recordGoogleUsage(body []byte) {
	if len(body) == 0 {
		return
	}
	var payload map[string]jsonkit.RawMessage
	if err := jsonkit.Unmarshal(body, &payload); err != nil {
		return
	}
	s.recordUsage("google", payload["usageMetadata"])
}

// googleOutboundTools preserves the client's declared tools and appends the
// Google ACP function declarations as one extra tool object.
func (s *Server) googleOutboundTools(raw jsonkit.RawMessage) (jsonkit.RawMessage, error) {
	tools := make([]jsonkit.RawMessage, 0, 2)
	var clientTools []jsonkit.RawMessage
	if len(bytes.TrimSpace(raw)) > 0 {
		if err := jsonkit.Unmarshal(raw, &clientTools); err != nil {
			return nil, fmt.Errorf("decode client tools: %w", err)
		}
		for _, tool := range clientTools {
			trimmed := bytes.TrimSpace(tool)
			if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
				continue
			}
			filtered, keep := stripRetiredGoogleDeclarations(tool)
			if !keep {
				continue
			}
			tools = append(tools, filtered)
		}
	}
	declarations := acp.GoogleFor(noteModeFromRawTools(clientTools))
	acp, err := jsonkit.Marshal(map[string]any{"functionDeclarations": declarations})
	if err != nil {
		return nil, err
	}
	tools = append(tools, acp)
	return jsonkit.Marshal(tools)
}

// stripRetiredGoogleDeclarations removes retired proxy-owned names from one
// client tool object. keep is false when the object held nothing else.
func stripRetiredGoogleDeclarations(raw jsonkit.RawMessage) (jsonkit.RawMessage, bool) {
	var entry map[string]jsonkit.RawMessage
	if err := jsonkit.Unmarshal(raw, &entry); err != nil {
		return raw, true
	}
	declsRaw, ok := entry["functionDeclarations"]
	if !ok {
		return raw, true
	}
	var declarations []jsonkit.RawMessage
	if err := jsonkit.Unmarshal(declsRaw, &declarations); err != nil {
		return raw, true
	}
	kept := make([]jsonkit.RawMessage, 0, len(declarations))
	changed := false
	for _, declaration := range declarations {
		var header struct {
			Name string `json:"name"`
		}
		_ = jsonkit.Unmarshal(declaration, &header)
		if isRetiredACPToolName(header.Name) {
			changed = true
			continue
		}
		kept = append(kept, declaration)
	}
	if !changed {
		return raw, true
	}
	if len(kept) == 0 {
		return nil, false
	}
	encoded, err := jsonkit.Marshal(kept)
	if err != nil {
		return raw, true
	}
	entry["functionDeclarations"] = encoded
	out, err := jsonkit.Marshal(entry)
	if err != nil {
		return raw, true
	}
	return out, true
}

// googleResponseContent is the subset of a Gemini response that the lane
// needs for tool-loop decisions.
type googleResponseContent struct {
	Candidates []struct {
		Content *google.GoogleContent `json:"content"`
	} `json:"candidates"`
}

// inspectGoogleResponse extracts the first candidate's content and the ACP
// calls it contains. clientTool reports a function call the lane must not
// execute locally; both kinds may appear in one response.
func (s *Server) inspectGoogleResponse(body []byte, isACP func(string) bool) (*google.GoogleContent, []acpCall, bool, error) {
	var parsed googleResponseContent
	if err := jsonkit.Unmarshal(body, &parsed); err != nil {
		return nil, nil, false, err
	}
	if len(parsed.Candidates) == 0 || parsed.Candidates[0].Content == nil {
		return nil, nil, false, nil
	}
	content := parsed.Candidates[0].Content
	calls := make([]acpCall, 0)
	clientTool := false
	for _, part := range content.Parts {
		if part.FunctionCall == nil {
			continue
		}
		name := ""
		if part.FunctionCall.Name != nil {
			name = *part.FunctionCall.Name
		}
		if name == "" || !isACP(name) {
			clientTool = true
			continue
		}
		input := part.FunctionCall.Args
		if len(bytes.TrimSpace(input)) == 0 {
			input = jsonkit.RawMessage("{}")
		}
		id := ""
		if part.FunctionCall.ID != nil {
			id = *part.FunctionCall.ID
		}
		calls = append(calls, acpCall{ID: id, Name: name, Input: input})
	}
	return content, calls, clientTool, nil
}

// stripGoogleACPParts removes proxy-owned function calls from a non-streaming
// Gemini response body, preserving the rest of the candidate.
func stripGoogleACPParts(body []byte, isACP func(string) bool) []byte {
	var doc map[string]jsonkit.RawMessage
	if jsonkit.Unmarshal(body, &doc) != nil {
		return body
	}
	var candidates []map[string]jsonkit.RawMessage
	if jsonkit.Unmarshal(doc["candidates"], &candidates) != nil || len(candidates) == 0 {
		return body
	}
	var content map[string]jsonkit.RawMessage
	if jsonkit.Unmarshal(candidates[0]["content"], &content) != nil {
		return body
	}
	var parts []map[string]jsonkit.RawMessage
	if jsonkit.Unmarshal(content["parts"], &parts) != nil {
		return body
	}
	kept := make([]map[string]jsonkit.RawMessage, 0, len(parts))
	changed := false
	for _, part := range parts {
		var call map[string]jsonkit.RawMessage
		if jsonkit.Unmarshal(part["functionCall"], &call) == nil {
			var name string
			_ = jsonkit.Unmarshal(call["name"], &name)
			if isACP(name) {
				changed = true
				continue
			}
		}
		kept = append(kept, part)
	}
	if !changed {
		return body
	}
	encodedParts, err := jsonkit.Marshal(kept)
	if err != nil {
		return body
	}
	content["parts"] = encodedParts
	encodedContent, err := jsonkit.Marshal(content)
	if err != nil {
		return body
	}
	candidates[0]["content"] = encodedContent
	encodedCandidates, err := jsonkit.Marshal(candidates)
	if err != nil {
		return body
	}
	doc["candidates"] = encodedCandidates
	encoded, err := jsonkit.Marshal(doc)
	if err != nil {
		return body
	}
	return encoded
}

// googleContentForReplay copies the upstream model content into a fresh
// content so the lane can append it to the outbound conversation.
func googleContentForReplay(content *google.GoogleContent) google.GoogleContent {
	return google.GoogleContent{
		Role:         googleStrPtr("model"),
		Parts:        content.Parts,
		PartsPresent: true,
		Extra:        content.Extra,
	}
}

// googleFunctionResponsePart renders one executed tool result as a Gemini
// functionResponse part.
func googleFunctionResponsePart(name, text string) google.GooglePart {
	response, err := jsonkit.Marshal(map[string]string{"result": text})
	if err != nil {
		response = jsonkit.RawMessage(`{"result":"tool execution failed"}`)
	}
	return google.GooglePart{
		FunctionResponse: &google.GoogleFunctionResponse{
			Name:     googleStrPtr(name),
			Response: response,
		},
		FunctionResponsePresent: true,
	}
}

// googleLimitResponse builds a synthetic Gemini response for the round limit.
func googleLimitResponse(rounds int) ([]byte, error) {
	text := fmt.Sprintf("The compression loop reached its %d-round limit before the model stopped requesting ACP tools. No further tool calls were executed; the conversation state has been saved. Continue with your current task.", rounds)
	return jsonkit.Marshal(map[string]any{
		"candidates": []any{
			map[string]any{
				"content": map[string]any{
					"role":  "model",
					"parts": []any{map[string]any{"text": text}},
				},
				"finishReason": "STOP",
				"index":        0,
			},
		},
	})
}

// googleModelFromPath extracts the model name from
// .../models/<model>:generateContent style paths.
func googleModelFromPath(path string) string {
	const marker = "/models/"
	var rest string
	switch {
	case strings.Contains(path, marker):
		rest = path[strings.LastIndex(path, marker)+len(marker):]
	case strings.HasPrefix(path, "models/"):
		rest = strings.TrimPrefix(path, "models/")
	default:
		return ""
	}
	if colon := strings.IndexByte(rest, ':'); colon >= 0 {
		rest = rest[:colon]
	}
	return rest
}

// googleUpstreamPath maps the streaming entrypoint onto its non-streaming
// counterpart. The query string is preserved by postUpstreamPath.
func googleUpstreamPath(path string) string {
	return strings.Replace(path, ":streamGenerateContent", ":generateContent", 1)
}

// googleUpstreamQuery strips alt=sse from the client query. The lane always
// asks the non-streaming endpoint for one JSON body, and Gemini would otherwise
// honor alt=sse and answer with SSE even on :generateContent. Other parameters
// (notably key) are preserved.
func googleUpstreamQuery(values url.Values) string {
	cloned := make(url.Values, len(values))
	for key, value := range values {
		if key == "alt" {
			continue
		}
		cloned[key] = append([]string(nil), value...)
	}
	return cloned.Encode()
}

// googleClientStreams reports whether the client expects a synthesized stream.
func googleClientStreams(r *http.Request) bool {
	if strings.Contains(r.URL.Path, ":streamGenerateContent") {
		return true
	}
	return strings.EqualFold(r.URL.Query().Get("alt"), "sse")
}

func googleStrPtr(value string) *string {
	return &value
}
