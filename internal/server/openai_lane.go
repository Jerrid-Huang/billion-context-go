package server

import (
	"billioncontext/internal/jsonkit"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"billioncontext/internal/acp"
	"billioncontext/internal/wire/openai"
)

// openAIChatPath is the upstream path for OpenAI Chat Completions.
const openAIChatPath = "/v1/chat/completions"

// openAIUpstreamFunction is the function payload of a tool call.
type openAIUpstreamFunction struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

// openAIUpstreamToolCall is one tool call returned by the upstream model.
type openAIUpstreamToolCall struct {
	ID       string                 `json:"id"`
	Type     string                 `json:"type"`
	Function openAIUpstreamFunction `json:"function"`
}

// openAIUpstreamFunctionCall is the legacy single-function-call field.
type openAIUpstreamFunctionCall struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

// openAIUpstreamMessage is choices[0].message.
type openAIUpstreamMessage struct {
	Role             string                      `json:"role"`
	Content          jsonkit.RawMessage          `json:"content"`
	ReasoningContent *string                     `json:"reasoning_content"`
	ToolCalls        []openAIUpstreamToolCall    `json:"tool_calls"`
	FunctionCall     *openAIUpstreamFunctionCall `json:"function_call"`
}

// openAIUpstreamChoice is one entry of the upstream choices array.
type openAIUpstreamChoice struct {
	Index        int                   `json:"index"`
	Message      openAIUpstreamMessage `json:"message"`
	FinishReason string                `json:"finish_reason"`
}

// openAIUpstreamResponse is a non-streaming chat completion response.
type openAIUpstreamResponse struct {
	ID      string                 `json:"id"`
	Object  string                 `json:"object"`
	Created int64                  `json:"created"`
	Model   string                 `json:"model"`
	Choices []openAIUpstreamChoice `json:"choices"`
	Usage   jsonkit.RawMessage     `json:"usage"`
}

// ServeOpenAI handles OpenAI Chat Completions requests.
func (s *Server) ServeOpenAI(w http.ResponseWriter, r *http.Request) {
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

	req, rawBody, err := openai.DecodeRequest(body)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid JSON body: "+err.Error())
		return
	}
	markParsed(r)

	flat := openai.OpenAIToCore(req)
	normalized := normalizeMessages(flat.Msgs)
	textTokens := normalized.MessageTokens + countLaneTokens(nil, flat.SystemText, req.Tools)
	tokenCount := textTokens + s.imageTokenCost("openai", body, normalized.HasImages)
	markCore(r)
	turn := s.prepareTurn(scopeFromRequest(r), laneFromRequest(r), s.judgeContextLimitFor(r, req.Model, rawBody), flat.Msgs, tokenCount)
	markPrepared(r)
	turn.PluginMode = pluginModeFromRequest(r)

	s.serveOpenAITurn(w, r, req, rawBody, flat.SystemText, turn)
}

// serveOpenAITurn builds the outbound request, runs the ACP tool loop, and
// relays or synthesizes the client response.
func (s *Server) serveOpenAITurn(w http.ResponseWriter, r *http.Request, req *openai.OpenAIRequestBody, rawBody map[string]jsonkit.RawMessage, systemText string, turn *preparedTurn) {
	if s.asyncEmergency && s.emergencyBusy(w, turn) {
		return
	}
	if s.beingCompressed(w, turn) {
		return
	}
	if s.asyncEmergency && (turn.overContext() || turn.overDirectEmergency()) {
		s.triggerOpenAIEmergency(w, r, turn, rawBody, systemText, emergencyFailedChars(turn), http.StatusRequestEntityTooLarge)
		return
	}
	match := s.acpMatcher(turn)
	clientStreams := openAIClientStreams(req, rawBody)
	s.logf("[turn] scope=%s source=%d messages=%d source_tokens=%d tokens=%d limit=%d blocks=%d matched=%d unmatched=%d covered=%d stream=%v", turn.Scope, len(turn.Source), len(turn.Messages), turn.SourceTokens, turn.TokenCount, turn.ContextLimit, turn.MatchedBlocks+turn.UnmatchedBlocks, turn.MatchedBlocks, turn.UnmatchedBlocks, turn.CoveredMessages, clientStreams)

	head, _ := s.rerenderOpenAIHead(turn, systemText)
	messages := head
	headLen := len(head)

	var tools []jsonkit.RawMessage
	if !turn.PluginMode {
		merged, err := s.openAIOutboundTools(req.Tools)
		if err != nil {
			s.logf("[server] merge OpenAI tools: %v", err)
			writeError(w, http.StatusInternalServerError, "api_error", "failed to build outbound tools")
			return
		}
		tools = merged
	}

	if clientStreams {
		s.serveOpenAIStream(w, r, req, rawBody, messages, tools, turn, systemText)
		return
	}

	overflowAttempts := 0
	failedRounds := 0
	for round := 1; ; {
		outbound, err := openai.EncodeRequestBody(rawBody, messages, tools, false)
		if err != nil {
			s.logf("[server] build outbound body: %v", err)
			writeError(w, http.StatusInternalServerError, "api_error", "failed to build outbound request")
			return
		}
		resp, err := s.postUpstreamPath(r, outbound, wirePath(r, openAIChatPath))
		if err != nil {
			s.logf("[server] upstream request: %v", err)
			s.writeUpstreamFailure(w, err)
			return
		}
		respBody, readErr := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if readErr != nil {
			s.logf("[server] read upstream response: %v", readErr)
			writeError(w, http.StatusBadGateway, "api_error", "failed to read upstream response")
			return
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			if s.asyncEmergency && emergencyStatus(resp.StatusCode, respBody) {
				s.triggerOpenAIEmergency(w, r, turn, rawBody, systemText, utf8.RuneCount(outbound), resp.StatusCode)
				return
			}
			if isContextOverflow(resp.StatusCode, respBody) && overflowAttempts < 3 {
				applied, oerr := s.openAIOverflowCompress(r, turn, rawBody, systemText, utf8.RuneCount(outbound))
				if oerr != nil {
					s.logf("[overflow] scope=%s status=%d failed: %v", turn.Scope, resp.StatusCode, oerr)
				} else if applied {
					overflowAttempts++
					messages, headLen, turn = s.rerenderOpenAIWithTail(turn, systemText, messages, headLen)
					s.logf("[overflow] scope=%s retry=%d status=%d", turn.Scope, overflowAttempts, resp.StatusCode)
					continue
				} else {
					s.logf("[overflow] scope=%s status=%d no compression applied", turn.Scope, resp.StatusCode)
				}
			}
			relayBytes(w, resp.StatusCode, resp.Header, respBody)
			return
		}

		var parsed openAIUpstreamResponse
		if err := jsonkit.Unmarshal(respBody, &parsed); err != nil || len(parsed.Choices) == 0 {
			s.logf("[server] decode upstream response: %v", err)
			writeError(w, http.StatusBadGateway, "api_error", "invalid upstream response")
			return
		}
		s.recordUsage("openai", parsed.Usage)
		message := parsed.Choices[0].Message

		calls, clientTool := openAIToolCallSplit(message, match)
		if turn.Flat != nil && clientTool && len(calls) > 0 {
			// Mixed round: run the proxy-owned calls, then hand the client
			// tool call back without the blocks the host cannot execute.
			_, _ = s.applyFlatRound(turn, calls)
			respBody = stripOpenAIAcpToolCalls(respBody, match)
		}
		if clientTool || len(calls) == 0 {
			relayBytes(w, resp.StatusCode, resp.Header, respBody)
			return
		}

		if round >= s.maxRounds {
			limitText := fmt.Sprintf("The compression loop reached its %d-round limit before the model stopped requesting ACP tools. No further tool calls were executed; the conversation state has been saved. Continue with your current task.", s.maxRounds)
			limitBody, err := openAILoopLimitBody(parsed, req.Model, limitText)
			if err != nil {
				writeError(w, http.StatusInternalServerError, "api_error", "failed to encode loop-limit response")
				return
			}
			relayBytes(w, http.StatusOK, resp.Header, limitBody)
			return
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
			// No tool echo: the calls already took effect in the ledger, and the
			// next request is a fresh render of the inbound conversation.
			turn.Notes = roundNotes
			messages, headLen, turn = s.rerenderOpenAIWithTail(turn, systemText, messages, len(messages))
			round++
			continue
		}

		results := make([]string, 0, len(calls))
		images := make([]*toolImage, 0, len(calls))
		for _, call := range calls {
			text, _, image := s.executeTurnTool(call, turn)
			results = append(results, text)
			images = append(images, image)
		}

		messages = append(messages, openAIAssistantEcho(message))
		if len(message.ToolCalls) > 0 {
			for i, call := range message.ToolCalls {
				text := ""
				if i < len(results) {
					text = results[i]
				}
				messages = append(messages, openai.OpenAIMessage{
					Role:       "tool",
					ToolCallID: call.ID,
					Content:    openAIStringContent(text),
				})
			}
		} else if message.FunctionCall != nil {
			text := ""
			if len(results) > 0 {
				text = results[0]
			}
			messages = append(messages, openai.OpenAIMessage{
				Role:    "function",
				Name:    message.FunctionCall.Name,
				Content: openAIStringContent(text),
			})
		}
		for i, image := range images {
			if image != nil && i < len(results) {
				messages = append(messages, openAIImageCarrier(results[i], image))
			}
		}

		// TS re-renders the history on every round of the tool loop, so a
		// compress executed above already shrinks the next upstream request of
		// THIS turn. Replaying the inbound request against the updated state
		// keeps the head fresh while the tool exchanges stay appended.
		messages, headLen, turn = s.rerenderOpenAIWithTail(turn, systemText, messages, headLen)
		round++
	}
}

// rerenderOpenAIWithTail rebuilds the rendered head against the current session
// state and re-appends the tool exchange accumulated during this turn. It is
// used both after an ACP tool round and after overflow recovery compressed the
// history mid-turn.
func (s *Server) rerenderOpenAIWithTail(turn *preparedTurn, systemText string, messages []openai.OpenAIMessage, headLen int) ([]openai.OpenAIMessage, int, *preparedTurn) {
	messages = openai.HardenAssistantContent(messages)
	freshHead, freshTurn := s.rerenderOpenAIHead(turn, systemText)
	if len(freshHead) == 0 || freshTurn == nil || headLen < 0 || headLen > len(messages) {
		return messages, headLen, turn
	}
	tail := append([]openai.OpenAIMessage(nil), messages[headLen:]...)
	return append(freshHead, tail...), len(freshHead), freshTurn
}

// rerenderOpenAIHead renders this turn's inbound history against the CURRENT
// session state. The tool loop calls it between rounds so a compress executed
// inside the loop applies immediately: the kernel re-renders every round, and
// waiting for the client's next request would resend the folded history once
// more.
func (s *Server) rerenderOpenAIHead(turn *preparedTurn, systemText string) ([]openai.OpenAIMessage, *preparedTurn) {
	if turn == nil {
		return nil, turn
	}
	fresh := s.refreshPreparedTurn(turn)
	messages := openai.HardenAssistantContent(openai.CoreToOpenAI(s.rescaleOutboundLane(fresh.Messages, fresh.Source, fresh.Lane)))
	systemParts := make([]string, 0, 2)
	if fresh.System != "" {
		systemParts = append(systemParts, fresh.System+SystemBoundaryNote)
	}
	if systemText != "" {
		systemParts = append(systemParts, systemText)
	}
	messages = openai.InjectOpenAISystem(messages, systemParts)
	return messages, fresh
}

// openAIOutboundTools keeps the client declarations and appends the ACP and
// image tool surfaces for the OpenAI wire.
func (s *Server) openAIOutboundTools(clientTools []openai.OpenAITool) ([]jsonkit.RawMessage, error) {
	out := make([]jsonkit.RawMessage, 0, len(clientTools)+len(acp.Names)+1)
	for _, tool := range clientTools {
		if isAcpToolName(tool.Function.Name) || isRetiredACPToolName(tool.Function.Name) {
			continue
		}
		encoded, err := jsonkit.Marshal(tool)
		if err != nil {
			return nil, err
		}
		out = append(out, encoded)
	}
	names := make([]string, 0, len(clientTools))
	for _, tool := range clientTools {
		names = append(names, tool.Function.Name)
	}
	for _, tool := range acp.OpenAIFor(acp.NoteMode(names)) {
		encoded, err := jsonkit.Marshal(tool)
		if err != nil {
			return nil, err
		}
		out = append(out, encoded)
	}
	return out, nil
}

func openAIClientStreams(req *openai.OpenAIRequestBody, rawBody map[string]jsonkit.RawMessage) bool {
	if req != nil && req.Stream != nil {
		return *req.Stream
	}
	raw, ok := rawBody["stream"]
	if !ok {
		return false
	}
	var value bool
	if err := jsonkit.Unmarshal(raw, &value); err != nil {
		return false
	}
	return value
}

func openAIContentText(raw jsonkit.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var content openai.OpenAIContent
	if err := jsonkit.Unmarshal(raw, &content); err != nil {
		return ""
	}
	switch {
	case content.IsString:
		return content.Str
	case content.IsArray:
		var b strings.Builder
		for _, part := range content.Parts {
			if part.Text != nil {
				b.WriteString(*part.Text)
			}
		}
		return b.String()
	default:
		return ""
	}
}

func openAIStringContent(text string) openai.OpenAIContent {
	return openai.OpenAIContent{IsString: true, Str: text}
}

// openAIToolCallSplit partitions one response's calls into proxy-owned ACP
// calls and reports whether the message also carries a client-owned call. A
// round may mix both: the ACP calls are applied locally and stripped from the
// response, while the client call is handed back to the host.
func openAIToolCallSplit(message openAIUpstreamMessage, isACP func(string) bool) ([]acpCall, bool) {
	calls := make([]acpCall, 0, len(message.ToolCalls)+1)
	clientTool := false
	for _, call := range message.ToolCalls {
		if !isACP(call.Function.Name) {
			clientTool = true
			continue
		}
		calls = append(calls, acpCall{
			ID:    call.ID,
			Name:  call.Function.Name,
			Input: openAIArguments(call.Function.Arguments),
		})
	}
	if message.FunctionCall != nil {
		if isACP(message.FunctionCall.Name) {
			calls = append(calls, acpCall{Name: message.FunctionCall.Name, Input: openAIArguments(message.FunctionCall.Arguments)})
		} else {
			clientTool = true
		}
	}
	return calls, clientTool
}

// stripOpenAIAcpToolCalls removes proxy-owned tool calls from a non-streaming
// chat completion body, preserving every other field.
func stripOpenAIAcpToolCalls(body []byte, isACP func(string) bool) []byte {
	var doc map[string]jsonkit.RawMessage
	if jsonkit.Unmarshal(body, &doc) != nil {
		return body
	}
	var choices []map[string]jsonkit.RawMessage
	if jsonkit.Unmarshal(doc["choices"], &choices) != nil || len(choices) == 0 {
		return body
	}
	var message map[string]jsonkit.RawMessage
	if jsonkit.Unmarshal(choices[0]["message"], &message) != nil {
		return body
	}
	changed := false
	if raw, ok := message["tool_calls"]; ok {
		var calls []map[string]jsonkit.RawMessage
		if jsonkit.Unmarshal(raw, &calls) == nil {
			kept := make([]map[string]jsonkit.RawMessage, 0, len(calls))
			for _, call := range calls {
				var function map[string]jsonkit.RawMessage
				_ = jsonkit.Unmarshal(call["function"], &function)
				var name string
				_ = jsonkit.Unmarshal(function["name"], &name)
				if isACP(name) {
					changed = true
					continue
				}
				kept = append(kept, call)
			}
			if changed {
				if len(kept) == 0 {
					delete(message, "tool_calls")
				} else if encoded, err := jsonkit.Marshal(kept); err == nil {
					message["tool_calls"] = encoded
				}
			}
		}
	}
	if raw, ok := message["function_call"]; ok {
		var function map[string]jsonkit.RawMessage
		_ = jsonkit.Unmarshal(raw, &function)
		var name string
		_ = jsonkit.Unmarshal(function["name"], &name)
		if isACP(name) {
			delete(message, "function_call")
			changed = true
		}
	}
	if !changed {
		return body
	}
	encodedMessage, err := jsonkit.Marshal(message)
	if err != nil {
		return body
	}
	choices[0]["message"] = encodedMessage
	encodedChoices, err := jsonkit.Marshal(choices)
	if err != nil {
		return body
	}
	doc["choices"] = encodedChoices
	encoded, err := jsonkit.Marshal(doc)
	if err != nil {
		return body
	}
	return encoded
}

// filterOpenAIClientToolCalls keeps only the client-owned calls of a buffered
// completion that is replayed to the client after a mixed round.
func filterOpenAIClientToolCalls(calls []openAIUpstreamToolCall, isACP func(string) bool) []openAIUpstreamToolCall {
	kept := make([]openAIUpstreamToolCall, 0, len(calls))
	for _, call := range calls {
		if isACP(call.Function.Name) {
			continue
		}
		kept = append(kept, call)
	}
	return kept
}

func openAIArguments(raw string) jsonkit.RawMessage {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		trimmed = "{}"
	}
	return jsonkit.RawMessage(trimmed)
}

func openAIAssistantEcho(message openAIUpstreamMessage) openai.OpenAIMessage {
	var content openai.OpenAIContent
	if len(message.Content) > 0 {
		_ = jsonkit.Unmarshal(message.Content, &content)
	}
	echo := openai.OpenAIMessage{
		Role:             "assistant",
		Content:          content,
		ReasoningContent: message.ReasoningContent,
	}
	if len(message.ToolCalls) > 0 {
		calls := make([]openai.OpenAIToolCall, 0, len(message.ToolCalls))
		for _, call := range message.ToolCalls {
			kind := call.Type
			if kind == "" {
				kind = "function"
			}
			calls = append(calls, openai.OpenAIToolCall{
				ID:       call.ID,
				Type:     kind,
				Function: openai.OpenAIToolCallFunction{Name: call.Function.Name, Arguments: call.Function.Arguments},
			})
		}
		echo.ToolCalls = calls
	} else if message.FunctionCall != nil {
		encoded, err := jsonkit.Marshal(map[string]string{
			"name":      message.FunctionCall.Name,
			"arguments": message.FunctionCall.Arguments,
		})
		if err == nil {
			echo.Extra = map[string]jsonkit.RawMessage{"function_call": encoded}
		}
	}
	return echo
}

func openAILoopLimitBody(parsed openAIUpstreamResponse, fallbackModel, text string) ([]byte, error) {
	model := parsed.Model
	if model == "" {
		model = fallbackModel
	}
	return jsonkit.Marshal(map[string]any{
		"id":      "chatcmpl-loop-limit",
		"object":  "chat.completion",
		"created": time.Now().Unix(),
		"model":   model,
		"choices": []any{map[string]any{
			"index": 0,
			"message": map[string]any{
				"role":    "assistant",
				"content": text,
			},
			"finish_reason": "stop",
		}},
	})
}

// writeOpenAIStream synthesizes a chat.completion.chunk SSE response from an
// already-complete upstream completion.
func (s *Server) writeOpenAIStream(w http.ResponseWriter, req *openai.OpenAIRequestBody, parsed openAIUpstreamResponse, content string, toolCalls []openAIUpstreamToolCall, functionCall *openAIUpstreamFunctionCall) {
	header := w.Header()
	header.Set("Content-Type", "text/event-stream")
	header.Set("Cache-Control", "no-cache")
	w.WriteHeader(http.StatusOK)
	flusher, _ := w.(http.Flusher)

	id := parsed.ID
	if id == "" {
		id = fmt.Sprintf("chatcmpl-%d", time.Now().UnixNano())
	}
	created := parsed.Created
	if created == 0 {
		created = time.Now().Unix()
	}
	model := parsed.Model
	if model == "" && req != nil {
		model = req.Model
	}

	send := func(payload map[string]any) {
		data, err := jsonkit.Marshal(payload)
		if err != nil {
			return
		}
		_, _ = fmt.Fprintf(w, "data: %s\n\n", data)
		if flusher != nil {
			flusher.Flush()
		}
	}
	chunk := func(delta map[string]any, finishReason any) map[string]any {
		return map[string]any{
			"id":      id,
			"object":  "chat.completion.chunk",
			"created": created,
			"model":   model,
			"choices": []any{map[string]any{
				"index":         0,
				"delta":         delta,
				"finish_reason": finishReason,
			}},
		}
	}

	first := true
	emitDelta := func(delta map[string]any) {
		if first {
			delta["role"] = "assistant"
			first = false
		}
		send(chunk(delta, nil))
	}

	if content != "" {
		emitDelta(map[string]any{"content": content})
	}
	for i, call := range toolCalls {
		kind := call.Type
		if kind == "" {
			kind = "function"
		}
		emitDelta(map[string]any{
			"tool_calls": []any{map[string]any{
				"index": i,
				"id":    call.ID,
				"type":  kind,
				"function": map[string]any{
					"name":      call.Function.Name,
					"arguments": call.Function.Arguments,
				},
			}},
		})
	}
	if functionCall != nil && len(toolCalls) == 0 {
		emitDelta(map[string]any{
			"function_call": map[string]any{
				"name":      functionCall.Name,
				"arguments": functionCall.Arguments,
			},
		})
	}
	if first {
		emitDelta(map[string]any{"content": ""})
	}

	send(chunk(map[string]any{}, "stop"))
	_, _ = io.WriteString(w, "data: [DONE]\n\n")
	if flusher != nil {
		flusher.Flush()
	}
}
