package server

import (
	"billioncontext/internal/jsonkit"
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"billioncontext/internal/acp"
	"billioncontext/internal/wire/responses"
)

const responsesUpstreamPath = "/v1/responses"

// responsesEnvelope is the subset of an upstream Responses API response the
// lane needs in order to decide whether another ACP tool round is required.
type responsesEnvelope struct {
	ID        string               `json:"id"`
	Object    string               `json:"object"`
	CreatedAt int64                `json:"created_at"`
	Model     string               `json:"model"`
	Status    string               `json:"status"`
	Output    []jsonkit.RawMessage `json:"output"`
}

// responsesEnvelopeItem is a single entry of the upstream "output" array.
type responsesEnvelopeItem struct {
	Type      string             `json:"type"`
	ID        string             `json:"id"`
	Role      string             `json:"role"`
	CallID    string             `json:"call_id"`
	Name      string             `json:"name"`
	Arguments jsonkit.RawMessage `json:"arguments"`
	Content   jsonkit.RawMessage `json:"content"`
}

type responsesContentPart struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

// ServeResponses implements the OpenAI Responses API compression lane.
func (s *Server) ServeResponses(w http.ResponseWriter, r *http.Request) {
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

	req, rawBody, err := responses.DecodeRequest(body)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid JSON body: "+err.Error())
		return
	}
	markParsed(r)

	projection := responses.ResponsesToCore(req)
	system := strings.Join(projection.SystemParts, "\n\n")
	normalized := normalizeMessages(projection.Msgs)
	textTokens := normalized.MessageTokens + countLaneTokens(nil, system, req.Tools)
	tokenCount := textTokens + s.imageTokenCost("responses", body, normalized.HasImages)
	markCore(r)

	turn := s.prepareTurn(scopeFromRequest(r), laneFromRequest(r), s.judgeContextLimitFor(r, req.Model, rawBody), projection.Msgs, tokenCount)
	markPrepared(r)
	turn.PluginMode = s.pluginModeFromRequest(r)
	s.serveResponsesTurn(w, r, req, rawBody, projection, turn)
}

func (s *Server) serveResponsesTurn(w http.ResponseWriter, r *http.Request, req *responses.ResponsesRequestBody, rawBody map[string]jsonkit.RawMessage, projection responses.ResponsesProjection, turn *preparedTurn) {
	if s.asyncEmergency && s.emergencyBusy(w, turn) {
		return
	}
	if s.beingCompressed(w, turn) {
		return
	}
	if s.asyncEmergency && (turn.overContext() || turn.overDirectEmergency()) {
		s.triggerResponsesEmergency(w, r, turn, rawBody, emergencyFailedChars(turn), http.StatusRequestEntityTooLarge)
		return
	}
	match := s.acpMatcher(turn)
	items, err := s.renderResponsesItems(turn, projection)
	if err != nil {
		s.logf("[server] responses rebuild input: %v", err)
		writeError(w, http.StatusInternalServerError, "api_error", "failed to rebuild response input")
		return
	}
	headLen := len(items)

	tools := req.Tools
	if !turn.PluginMode {
		// The host may declare the ACP tools natively; then its table is
		// forwarded verbatim instead of merging the proxy's declarations.
		merged, err := s.responsesOutboundTools(req.Tools)
		if err != nil {
			s.logf("[server] responses outbound tools: %v", err)
			writeError(w, http.StatusInternalServerError, "api_error", "failed to build outbound tools")
			return
		}
		tools = merged
	}

	clientStreams := req.Stream != nil && *req.Stream
	if clientStreams {
		s.serveResponsesStream(w, r, rawBody, tools, turn, projection, items)
		return
	}

	var finalBody []byte
	var finalStatus int
	var finalHeader http.Header
	overflowAttempts := 0
	failedRounds := 0

	for round := 1; ; round++ {
		roundBody, err := buildResponsesOutboundBody(rawBody, responsesItemsJSON(items), tools, false)
		if err != nil {
			s.logf("[server] responses outbound body: %v", err)
			writeError(w, http.StatusInternalServerError, "api_error", "failed to build upstream request")
			return
		}
		upstream, err := s.postUpstreamPath(r, roundBody, wirePath(r, responsesUpstreamPath))
		if err != nil {
			s.logf("[server] responses upstream request: %v", err)
			s.writeUpstreamFailure(w, err)
			return
		}
		responseBody, readErr := io.ReadAll(upstream.Body)
		_ = upstream.Body.Close()
		if readErr != nil {
			s.logf("[server] responses upstream read: %v", readErr)
			writeError(w, http.StatusBadGateway, "api_error", "failed to read upstream response")
			return
		}
		if upstream.StatusCode < 200 || upstream.StatusCode >= 300 {
			if s.asyncEmergency && emergencyStatus(upstream.StatusCode, responseBody) {
				s.triggerResponsesEmergency(w, r, turn, rawBody, utf8.RuneCount(roundBody), upstream.StatusCode)
				return
			}
			if isContextOverflow(upstream.StatusCode, responseBody) && overflowAttempts < overflowRetryLimit {
				applied, oerr := s.foldResponses(r, turn, rawBody, projection, utf8.RuneCount(roundBody))
				if oerr != nil {
					s.logf("[overflow] responses recovery: %v", oerr)
				}
				if applied > 0 {
					if head, rerr := s.renderResponsesItems(turn, projection); rerr == nil {
						tail := items[headLen:]
						items = append(head, tail...)
						headLen = len(head)
						overflowAttempts++
						continue
					}
				}
			}
			relayBytes(w, upstream.StatusCode, upstream.Header, responseBody)
			return
		}

		var envelope responsesEnvelope
		decodeErr := jsonkit.Unmarshal(responseBody, &envelope)
		if decodeErr == nil {
			var usageResponse map[string]jsonkit.RawMessage
			if jsonkit.Unmarshal(responseBody, &usageResponse) == nil {
				s.recordResponsesUsage(usageResponse)
			}
		}
		calls, clientTool := s.responsesACPCalls(envelope.Output, match)
		if decodeErr != nil {
			finalBody = responseBody
			finalStatus = upstream.StatusCode
			finalHeader = upstream.Header
			break
		}
		if turn.Flat != nil && clientTool && len(calls) > 0 {
			_, _ = s.applyFlatRound(turn, calls)
			responseBody = stripResponsesACPCalls(responseBody, match)
		}
		if clientTool || len(calls) == 0 || round >= s.maxRounds {
			finalBody = responseBody
			finalStatus = upstream.StatusCode
			finalHeader = upstream.Header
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
			items, err = s.renderResponsesItems(turn, projection)
			if err != nil {
				s.logf("[server] responses rebuild input: %v", err)
				writeError(w, http.StatusInternalServerError, "api_error", "failed to rebuild response input")
				return
			}
			headLen = len(items)
			continue
		}

		results := make([]toolResult, 0, len(calls))
		for _, call := range calls {
			text, isError, image := s.executeTurnTool(call, turn)
			results = append(results, toolResult{id: call.ID, text: text, isError: isError, image: image})
		}
		items = append(items, envelope.Output...)
		for _, result := range results {
			items = append(items, responsesFunctionCallOutput(result))
			if result.image != nil {
				items = append(items, responsesImageCarrier(result.id, result.text, result.image))
			}
		}
	}

	if clientStreams {
		writeResponsesSSE(w, finalBody)
	} else {
		relayBytes(w, finalStatus, finalHeader, finalBody)
	}
}

// recordResponsesUsage feeds one completed response envelope into the stats
// counters. Every upstream round is recorded, including rounds that only carry
// ACP function calls.
func (s *Server) recordResponsesUsage(response map[string]jsonkit.RawMessage) {
	if len(response) == 0 {
		return
	}
	s.recordUsage("responses", response["usage"])
}

// responsesOutboundTools keeps the client's tools and appends the Responses
// flavoured ACP tool definitions, skipping names that are already present.
func (s *Server) responsesOutboundTools(clientTools []jsonkit.RawMessage) ([]jsonkit.RawMessage, error) {
	acpTools := acp.ResponsesFor(noteModeFromRawTools(clientTools))
	tools := make([]jsonkit.RawMessage, 0, len(clientTools)+len(acpTools))
	seen := make(map[string]bool, len(clientTools)+len(acpTools))
	for _, raw := range clientTools {
		var tool struct {
			Name string `json:"name"`
		}
		_ = jsonkit.Unmarshal(raw, &tool)
		if tool.Name != "" {
			if isAcpToolName(tool.Name) || isRetiredACPToolName(tool.Name) {
				continue
			}
			if seen[tool.Name] {
				continue
			}
			seen[tool.Name] = true
		}
		tools = append(tools, raw)
	}
	for _, tool := range acpTools {
		var entry struct {
			Name string `json:"name"`
		}
		raw, err := jsonkit.Marshal(tool)
		if err != nil {
			return nil, err
		}
		if err := jsonkit.Unmarshal(raw, &entry); err == nil && entry.Name != "" {
			if seen[entry.Name] {
				continue
			}
			seen[entry.Name] = true
		}
		tools = append(tools, raw)
	}
	if tools == nil {
		tools = []jsonkit.RawMessage{}
	}
	return tools, nil
}

// buildResponsesOutboundBody starts from the client's raw JSON so unrelated
// fields survive, then overrides only the lane-owned keys.
func buildResponsesOutboundBody(rawBody map[string]jsonkit.RawMessage, input jsonkit.RawMessage, tools []jsonkit.RawMessage, stream bool) ([]byte, error) {
	return responses.EncodeRequestBody(rawBody, input, tools, stream)
}

// responsesACPCalls partitions a response's output into proxy-owned function
// calls and reports whether it also carries a client-owned call. A round may
// mix both: the ACP calls are applied locally and stripped from the response,
// while the client's own calls are handed back to the host.
func (s *Server) responsesACPCalls(output []jsonkit.RawMessage, isACP func(string) bool) ([]acpCall, bool) {
	calls := make([]acpCall, 0, len(output))
	clientTool := false
	for _, raw := range output {
		var item responsesEnvelopeItem
		if err := jsonkit.Unmarshal(raw, &item); err != nil {
			continue
		}
		switch item.Type {
		case "function_call":
			if !isACP(item.Name) {
				clientTool = true
				continue
			}
			callID := item.CallID
			if callID == "" {
				callID = item.ID
			}
			calls = append(calls, acpCall{ID: callID, Name: item.Name, Input: decodeResponsesArguments(item.Arguments)})
		case "custom_tool_call":
			clientTool = true
		}
	}
	return calls, clientTool
}

// stripResponsesACPCalls removes proxy-owned function_call items from a
// non-streaming response body, preserving the rest of the output.
func stripResponsesACPCalls(body []byte, isACP func(string) bool) []byte {
	var doc map[string]jsonkit.RawMessage
	if jsonkit.Unmarshal(body, &doc) != nil {
		return body
	}
	var output []jsonkit.RawMessage
	if jsonkit.Unmarshal(doc["output"], &output) != nil {
		return body
	}
	kept := make([]jsonkit.RawMessage, 0, len(output))
	changed := false
	for _, raw := range output {
		var item responsesEnvelopeItem
		if jsonkit.Unmarshal(raw, &item) == nil && item.Type == "function_call" && isACP(item.Name) {
			changed = true
			continue
		}
		kept = append(kept, raw)
	}
	if !changed {
		return body
	}
	encodedOutput, err := jsonkit.Marshal(kept)
	if err != nil {
		return body
	}
	doc["output"] = encodedOutput
	encoded, err := jsonkit.Marshal(doc)
	if err != nil {
		return body
	}
	return encoded
}

// decodeResponsesArguments unwraps the JSON-encoded argument string carried by
// Responses function_call items into the raw JSON object executeTool expects.
func decodeResponsesArguments(raw jsonkit.RawMessage) jsonkit.RawMessage {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return jsonkit.RawMessage("{}")
	}
	var text string
	if err := jsonkit.Unmarshal(trimmed, &text); err == nil {
		arguments := bytes.TrimSpace([]byte(text))
		if len(arguments) > 0 && arguments[0] == '{' && jsonkit.Valid(arguments) {
			return jsonkit.RawMessage(arguments)
		}
		return jsonkit.RawMessage("{}")
	}
	if len(trimmed) > 0 && trimmed[0] == '{' && jsonkit.Valid(trimmed) {
		return jsonkit.RawMessage(trimmed)
	}
	return jsonkit.RawMessage("{}")
}

func responsesFunctionCallOutput(result toolResult) jsonkit.RawMessage {
	data, err := jsonkit.Marshal(map[string]any{
		"type":    "function_call_output",
		"call_id": result.id,
		"output":  result.text,
	})
	if err != nil {
		return jsonkit.RawMessage(`{"type":"function_call_output","call_id":"","output":""}`)
	}
	return data
}

func responsesItemsJSON(items []jsonkit.RawMessage) jsonkit.RawMessage {
	if items == nil {
		items = []jsonkit.RawMessage{}
	}
	data, err := jsonkit.Marshal(items)
	if err != nil {
		return jsonkit.RawMessage("[]")
	}
	return data
}

// writeResponsesSSE synthesizes a Responses API event stream for a client that
// asked for streaming while the upstream request stayed non-streaming.
func writeResponsesSSE(w http.ResponseWriter, body []byte) {
	var envelope responsesEnvelope
	_ = jsonkit.Unmarshal(body, &envelope)

	base := make(map[string]jsonkit.RawMessage)
	if err := jsonkit.Unmarshal(body, &base); err != nil || base == nil {
		base = make(map[string]jsonkit.RawMessage)
	}

	id := envelope.ID
	if id == "" {
		var value string
		if raw, ok := base["id"]; ok && jsonkit.Unmarshal(raw, &value) == nil {
			id = value
		}
	}
	if id == "" {
		id = fmt.Sprintf("resp_%d", time.Now().UnixNano())
	}
	createdAt := envelope.CreatedAt
	if createdAt == 0 {
		createdAt = time.Now().Unix()
	}
	model := envelope.Model
	if model == "" {
		var value string
		if raw, ok := base["model"]; ok && jsonkit.Unmarshal(raw, &value) == nil {
			model = value
		}
	}

	header := w.Header()
	header.Set("Content-Type", "text/event-stream; charset=utf-8")
	header.Set("Cache-Control", "no-cache")
	header.Set("X-Accel-Buffering", "no")
	header.Del("Content-Length")
	w.WriteHeader(http.StatusOK)
	flusher, _ := w.(http.Flusher)
	stream := &responsesSSE{w: w, flusher: flusher}

	responseMeta := func(status string) map[string]jsonkit.RawMessage {
		response := make(map[string]jsonkit.RawMessage, len(base)+6)
		for key, value := range base {
			response[key] = value
		}
		response["id"] = mustRawJSON(id)
		response["object"] = jsonkit.RawMessage(`"response"`)
		response["created_at"] = mustRawJSON(createdAt)
		response["model"] = mustRawJSON(model)
		response["status"] = mustRawJSON(status)
		return response
	}

	created := responseMeta("in_progress")
	created["output"] = jsonkit.RawMessage("[]")
	stream.send("response.created", map[string]any{"type": "response.created", "response": created})

	for index, raw := range envelope.Output {
		var item responsesEnvelopeItem
		if err := jsonkit.Unmarshal(raw, &item); err != nil {
			continue
		}
		itemID := item.ID
		if itemID == "" {
			itemID = fmt.Sprintf("item_%d", index)
		}
		switch item.Type {
		case "message":
			stream.send("response.output_item.added", map[string]any{
				"type":         "response.output_item.added",
				"output_index": index,
				"item":         responsesMessageAddedItem(raw),
			})
			var parts []responsesContentPart
			_ = jsonkit.Unmarshal(item.Content, &parts)
			for contentIndex, part := range parts {
				if part.Type != "output_text" {
					continue
				}
				stream.send("response.output_text.delta", map[string]any{
					"type":          "response.output_text.delta",
					"item_id":       itemID,
					"output_index":  index,
					"content_index": contentIndex,
					"delta":         part.Text,
					"logprobs":      []any{},
				})
				stream.send("response.output_text.done", map[string]any{
					"type":          "response.output_text.done",
					"item_id":       itemID,
					"output_index":  index,
					"content_index": contentIndex,
					"text":          part.Text,
					"logprobs":      []any{},
				})
			}
			stream.send("response.output_item.done", map[string]any{
				"type":         "response.output_item.done",
				"output_index": index,
				"item":         raw,
			})
		case "function_call":
			stream.send("response.output_item.added", map[string]any{
				"type":         "response.output_item.added",
				"output_index": index,
				"item":         responsesFunctionCallAddedItem(raw),
			})
			var arguments string
			if err := jsonkit.Unmarshal(item.Arguments, &arguments); err == nil && arguments != "" {
				stream.send("response.function_call_arguments.delta", map[string]any{
					"type":         "response.function_call_arguments.delta",
					"item_id":      itemID,
					"output_index": index,
					"delta":        arguments,
				})
				stream.send("response.function_call_arguments.done", map[string]any{
					"type":         "response.function_call_arguments.done",
					"item_id":      itemID,
					"output_index": index,
					"arguments":    arguments,
				})
			}
			stream.send("response.output_item.done", map[string]any{
				"type":         "response.output_item.done",
				"output_index": index,
				"item":         raw,
			})
		default:
			stream.send("response.output_item.added", map[string]any{
				"type":         "response.output_item.added",
				"output_index": index,
				"item":         raw,
			})
			stream.send("response.output_item.done", map[string]any{
				"type":         "response.output_item.done",
				"output_index": index,
				"item":         raw,
			})
		}
	}

	completed := responseMeta("completed")
	if envelope.Output != nil {
		encoded, err := jsonkit.Marshal(envelope.Output)
		if err == nil {
			completed["output"] = encoded
		}
	} else if raw, ok := base["output"]; ok {
		completed["output"] = raw
	} else {
		completed["output"] = jsonkit.RawMessage("[]")
	}
	stream.send("response.completed", map[string]any{"type": "response.completed", "response": completed})
}

type responsesSSE struct {
	w        http.ResponseWriter
	flusher  http.Flusher
	sequence int
}

func (s *responsesSSE) send(event string, payload map[string]any) {
	payload["sequence_number"] = s.sequence
	s.sequence++
	data, err := jsonkit.MarshalNoEscapeHTML(payload)
	if err != nil {
		return
	}
	_, _ = fmt.Fprintf(s.w, "event: %s\ndata: %s\n\n", event, data)
	if s.flusher != nil {
		s.flusher.Flush()
	}
}

func responsesMessageAddedItem(raw jsonkit.RawMessage) jsonkit.RawMessage {
	var object map[string]jsonkit.RawMessage
	if err := jsonkit.Unmarshal(raw, &object); err != nil {
		return raw
	}
	if content, ok := object["content"]; ok {
		var parts []map[string]jsonkit.RawMessage
		if err := jsonkit.Unmarshal(content, &parts); err == nil && len(parts) > 0 {
			for _, part := range parts {
				if _, exists := part["text"]; exists {
					part["text"] = jsonkit.RawMessage(`""`)
				}
			}
			if encoded, err := jsonkit.Marshal(parts); err == nil {
				object["content"] = encoded
			}
		}
	}
	object["status"] = jsonkit.RawMessage(`"in_progress"`)
	encoded, err := jsonkit.Marshal(object)
	if err != nil {
		return raw
	}
	return encoded
}

func responsesFunctionCallAddedItem(raw jsonkit.RawMessage) jsonkit.RawMessage {
	var object map[string]jsonkit.RawMessage
	if err := jsonkit.Unmarshal(raw, &object); err != nil {
		return raw
	}
	object["arguments"] = jsonkit.RawMessage(`""`)
	encoded, err := jsonkit.Marshal(object)
	if err != nil {
		return raw
	}
	return encoded
}

func mustRawJSON(value any) jsonkit.RawMessage {
	data, err := jsonkit.Marshal(value)
	if err != nil {
		return jsonkit.RawMessage("null")
	}
	return data
}
