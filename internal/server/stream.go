package server

import (
	"billioncontext/internal/jsonkit"
	"bufio"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"unicode/utf8"

	"billioncontext/internal/wire/anthropic"
)

// streamingBlock accumulates one Anthropic content block from SSE deltas so the
// loop can rebuild the assistant message it must send back on the next round.
type streamingBlock struct {
	index     int
	kind      string
	id        string
	name      string
	text      strings.Builder
	thinking  strings.Builder
	signature strings.Builder
	input     strings.Builder
	start     map[string]jsonkit.RawMessage
	acp       bool
}

// raw reconstructs the final block JSON used in the next request's assistant
// message. Blocks other than text/thinking/tool_use keep their start payload.
func (b *streamingBlock) raw() jsonkit.RawMessage {
	switch b.kind {
	case "text":
		payload := map[string]any{"type": "text", "text": b.text.String()}
		encoded, _ := jsonkit.Marshal(payload)
		return encoded
	case "thinking":
		payload := map[string]any{"type": "thinking", "thinking": b.thinking.String()}
		if b.signature.Len() > 0 {
			payload["signature"] = b.signature.String()
		}
		encoded, _ := jsonkit.Marshal(payload)
		return encoded
	case "tool_use":
		input := jsonkit.RawMessage("{}")
		if b.input.Len() > 0 && jsonkit.Valid([]byte(b.input.String())) {
			input = jsonkit.RawMessage(b.input.String())
		}
		payload := map[string]any{"type": "tool_use", "id": b.id, "name": b.name, "input": input}
		encoded, _ := jsonkit.Marshal(payload)
		return encoded
	default:
		if b.start != nil {
			encoded, _ := jsonkit.Marshal(b.start)
			return encoded
		}
		return jsonkit.RawMessage("{}")
	}
}

func newStreamingBlock(start map[string]jsonkit.RawMessage, isACP func(string) bool) *streamingBlock {
	block := &streamingBlock{start: start}
	_ = jsonkit.Unmarshal(start["index"], &block.index)
	var content struct {
		Type      string             `json:"type"`
		ID        string             `json:"id"`
		Name      string             `json:"name"`
		Text      string             `json:"text"`
		Thinking  string             `json:"thinking"`
		Signature string             `json:"signature"`
		Input     jsonkit.RawMessage `json:"input"`
	}
	_ = jsonkit.Unmarshal(start["content_block"], &content)
	block.kind = content.Type
	block.id = content.ID
	block.name = content.Name
	block.text.WriteString(content.Text)
	block.thinking.WriteString(content.Thinking)
	block.signature.WriteString(content.Signature)
	if content.Type == "tool_use" && len(content.Input) > 0 && string(content.Input) != "{}" {
		block.input.Write(content.Input)
	}
	block.acp = content.Type == "tool_use" && isACP(block.name)
	return block
}

// readSSEEvent reads one Server-Sent Event and returns its event name and data.
// The raw framing is not preserved: callers rebuild the events they forward.
func readSSEEvent(reader *bufio.Reader) (string, []byte, error) {
	var event string
	var data []string
	for {
		line, err := reader.ReadString('\n')
		if err != nil {
			if errors.Is(err, io.EOF) && (event != "" || len(data) > 0) {
				return event, []byte(strings.Join(data, "\n")), nil
			}
			return "", nil, err
		}
		line = strings.TrimRight(line, "\r\n")
		if line == "" {
			if event != "" || len(data) > 0 {
				return event, []byte(strings.Join(data, "\n")), nil
			}
			continue
		}
		if strings.HasPrefix(line, ":") {
			continue
		}
		if strings.HasPrefix(line, "event:") {
			event = strings.TrimSpace(strings.TrimPrefix(line, "event:"))
			continue
		}
		if strings.HasPrefix(line, "data:") {
			data = append(data, strings.TrimPrefix(line, "data:"))
		}
	}
}

func sseWrite(w http.ResponseWriter, flusher http.Flusher, event string, payload any) {
	if event == "" {
		return
	}
	data, err := jsonkit.MarshalNoEscapeHTML(payload)
	if err != nil {
		return
	}
	_, _ = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event, data)
	if flusher != nil {
		flusher.Flush()
	}
}

func sseWriteRaw(w http.ResponseWriter, flusher http.Flusher, event string, data []byte) {
	if event == "" {
		event = "message"
	}
	_, _ = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event, strings.TrimSpace(string(data)))
	if flusher != nil {
		flusher.Flush()
	}
}

// serveAnthropicStream relays a native Anthropic SSE response. Visible blocks
// are forwarded as they arrive; ACP tool_use blocks are swallowed so the proxy
// can execute them and continue the exchange. Once a round asks for ACP work,
// later rounds are buffered (non-streaming) and appended to the same client
// message, which keeps the visible transcript identical to the non-streaming
// loop.
func (s *Server) serveAnthropicStream(w http.ResponseWriter, r *http.Request, rawBody map[string]jsonkit.RawMessage, system jsonkit.RawMessage, tools []jsonkit.RawMessage, messages []anthropic.AnthropicWireMessage, cacheControls map[string]jsonkit.RawMessage, turn *preparedTurn) {
	if s.asyncEmergency && s.emergencyBusy(w, turn) {
		return
	}
	if s.asyncEmergency && (turn.overContext() || turn.overDirectEmergency()) {
		s.triggerAnthropicEmergency(w, r, turn, rawBody, system, cacheControls, emergencyFailedChars(turn), http.StatusRequestEntityTooLarge)
		return
	}
	match := s.acpMatcher(turn)
	var (
		resp      *http.Response
		roundBody []byte
		err       error
	)
	headLen := len(messages)
	overflowAttempts := 0
	for {
		roundBody, err = buildOutboundBodyStream(rawBody, system, tools, messages)
		if err != nil {
			s.logf("[server] build streaming outbound body: %v", err)
			writeError(w, http.StatusInternalServerError, "api_error", "failed to build outbound request")
			return
		}
		resp, err = s.postUpstream(r, roundBody)
		if err != nil {
			s.logf("[server] streaming upstream request: %v", err)
			s.writeUpstreamFailure(w, err)
			return
		}
		if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			break
		}
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if s.asyncEmergency && emergencyStatus(resp.StatusCode, body) {
			s.triggerAnthropicEmergency(w, r, turn, rawBody, system, cacheControls, utf8.RuneCount(roundBody), resp.StatusCode)
			return
		}
		if isContextOverflow(resp.StatusCode, body) && overflowAttempts < overflowRetryLimit {
			updated, applied, oerr := s.anthropicOverflowCompress(r, turn, rawBody, system, cacheControls, utf8.RuneCount(roundBody))
			if oerr != nil {
				s.logf("[overflow] compress failed: %v", oerr)
			} else if applied {
				overflowAttempts++
				tail := messages[headLen:]
				messages = append(updated, tail...)
				headLen = len(updated)
				s.logf("[overflow] retry scope=%s attempts=%d head=%d tail=%d lane=anthropic-stream", turn.Scope, overflowAttempts, headLen, len(tail))
				continue
			}
		}
		relayBytes(w, resp.StatusCode, resp.Header, body)
		return
	}
	defer func() { _ = resp.Body.Close() }()
	if !strings.Contains(strings.ToLower(resp.Header.Get("Content-Type")), "text/event-stream") {
		// Some compatible providers ignore stream=true. Re-frame their JSON
		// response as SSE so the client still receives a well-formed stream.
		body, readErr := io.ReadAll(resp.Body)
		if readErr != nil {
			writeError(w, http.StatusBadGateway, "api_error", "failed to read upstream response")
			return
		}
		var message upstreamMessage
		if err := jsonkit.Unmarshal(body, &message); err != nil {
			writeError(w, http.StatusBadGateway, "api_error", "invalid upstream response")
			return
		}
		writeSSE(w, message)
		s.recordUsage("anthropic", message.Usage)
		return
	}

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Del("Content-Length")
	w.WriteHeader(http.StatusOK)
	flusher, _ := w.(http.Flusher)

	reader := bufio.NewReaderSize(resp.Body, 64*1024)
	var (
		messageID   string
		model       string
		usage       jsonkit.RawMessage
		messageSeen bool
		blocks      []*streamingBlock
		byIndex     = map[int]*streamingBlock{}
		nextLocal   int
		acpCalls    []acpCall
		nonACP      bool
		finishRaw   []byte
		finishEvent string
		done        bool
	)

	for !done {
		event, data, readErr := readSSEEvent(reader)
		if readErr != nil {
			s.logf("[server] streaming upstream: %v", readErr)
			// Some Anthropic-compatible upstreams send message_delta and then
			// close the socket without message_stop. The client still needs the
			// finish_reason, otherwise it reports "Stream ended without
			// finish_reason". Replay the held delta and synthesize the stop.
			if finishRaw != nil {
				sseWriteRaw(w, flusher, finishEvent, finishRaw)
				_, _ = io.WriteString(w, "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
				if flusher != nil {
					flusher.Flush()
				}
				s.recordUsage("anthropic", usage)
				return
			}
			frame, _ := jsonkit.Marshal(map[string]any{
				"type": "error",
				"error": map[string]any{
					"type":    "api_error",
					"message": "upstream stream ended before a finish reason",
				},
			})
			sseWriteRaw(w, flusher, "error", frame)
			return
		}
		if event == "" && len(data) == 0 {
			continue
		}
		switch event {
		case "message_start":
			var payload struct {
				Message struct {
					ID    string             `json:"id"`
					Model string             `json:"model"`
					Usage jsonkit.RawMessage `json:"usage"`
				} `json:"message"`
			}
			_ = jsonkit.Unmarshal(data, &payload)
			messageID = payload.Message.ID
			model = payload.Message.Model
			if len(payload.Message.Usage) > 0 {
				usage = payload.Message.Usage
			}
			messageSeen = true
			sseWriteRaw(w, flusher, event, data)
		case "content_block_start":
			var payload map[string]jsonkit.RawMessage
			if err := jsonkit.Unmarshal(data, &payload); err != nil {
				continue
			}
			block := newStreamingBlock(payload, match)
			byIndex[block.index] = block
			blocks = append(blocks, block)
			if block.acp {
				continue
			}
			payload["index"] = mustJSON(nextLocal)
			nextLocal++
			sseWrite(w, flusher, event, rawMapToPayload(payload))
		case "content_block_delta":
			var payload map[string]jsonkit.RawMessage
			if err := jsonkit.Unmarshal(data, &payload); err != nil {
				continue
			}
			var index int
			_ = jsonkit.Unmarshal(payload["index"], &index)
			block := byIndex[index]
			if block == nil {
				continue
			}
			var delta struct {
				Type        string `json:"type"`
				Text        string `json:"text"`
				Thinking    string `json:"thinking"`
				Signature   string `json:"signature"`
				PartialJSON string `json:"partial_json"`
			}
			_ = jsonkit.Unmarshal(payload["delta"], &delta)
			switch delta.Type {
			case "text_delta":
				block.text.WriteString(delta.Text)
			case "thinking_delta":
				block.thinking.WriteString(delta.Thinking)
			case "signature_delta":
				block.signature.WriteString(delta.Signature)
			case "input_json_delta":
				block.input.WriteString(delta.PartialJSON)
			}
			if block.acp {
				continue
			}
			if local, ok := localIndexFor(blocks, block); ok && local != block.index {
				payload["index"] = mustJSON(local)
			}
			sseWrite(w, flusher, event, rawMapToPayload(payload))
		case "content_block_stop":
			var payload map[string]jsonkit.RawMessage
			if err := jsonkit.Unmarshal(data, &payload); err != nil {
				continue
			}
			var index int
			_ = jsonkit.Unmarshal(payload["index"], &index)
			block := byIndex[index]
			if block == nil {
				continue
			}
			if block.acp {
				acpCalls = append(acpCalls, acpCall{ID: block.id, Name: block.name, Input: block.rawInput()})
				continue
			}
			if block.kind == "tool_use" {
				nonACP = true
			}
			if local, ok := localIndexFor(blocks, block); ok && local != block.index {
				payload["index"] = mustJSON(local)
			}
			sseWrite(w, flusher, event, rawMapToPayload(payload))
		case "message_delta":
			finishEvent, finishRaw = event, data
			var payload struct {
				Usage jsonkit.RawMessage `json:"usage"`
			}
			if err := jsonkit.Unmarshal(data, &payload); err == nil && len(payload.Usage) > 0 {
				usage = mergeUsage(usage, payload.Usage)
			}
		case "message_stop":
			done = true
		case "ping":
			sseWriteRaw(w, flusher, event, data)
		case "error":
			sseWriteRaw(w, flusher, event, data)
			return
		default:
			sseWriteRaw(w, flusher, event, data)
		}
	}

	if !messageSeen {
		return
	}
	stopFrame, _ := jsonkit.Marshal(map[string]string{"type": "message_stop"})
	if len(acpCalls) == 0 || nonACP {
		// A mixed round carries a client tool call and ACP calls: the ACP
		// blocks were already suppressed from the stream, so apply them
		// before handing the client tool call back.
		if nonACP && len(acpCalls) > 0 && turn.Flat != nil {
			_, _ = s.applyFlatRound(turn, acpCalls)
		}
		if finishRaw != nil {
			sseWriteRaw(w, flusher, finishEvent, finishRaw)
		}
		sseWriteRaw(w, flusher, "message_stop", stopFrame)
		s.recordUsage("anthropic", usage)
		return
	}

	// ACP-only round: the client has seen the visible blocks. Apply the calls
	// and continue the same assistant message; no tool_use/tool_result pair is
	// added to the upstream conversation.
	s.recordUsage("anthropic", usage)
	assistant := upstreamMessage{ID: messageID, Type: "message", Model: model, Role: "assistant", StopReason: "tool_use", Usage: usage}
	for _, block := range blocks {
		assistant.Content = append(assistant.Content, block.raw())
	}
	nextCalls := acpCalls
	failedRounds := 0
	var notes []string
	for round := 2; ; round++ {
		if turn.Flat != nil {
			progress, roundNotes := s.applyFlatRound(turn, nextCalls)
			notes = roundNotes
			if !progress {
				failedRounds++
			} else {
				failedRounds = 0
			}
			if failedRounds >= acpFailureLimit {
				frame, _ := jsonkit.Marshal(map[string]any{"type": "error", "error": map[string]any{"type": "compression_loop_failed", "message": acpGiveUpMessage}})
				sseWriteRaw(w, flusher, "error", frame)
				return
			}
			turn.Notes = notes
			turn = s.refreshPreparedTurn(turn)
			messages = s.renderAnthropicMessages(turn, cacheControls)
		} else {
			var results []toolResult
			for _, call := range nextCalls {
				text, isError, image := s.executeTurnTool(call, turn)
				results = append(results, toolResult{id: call.ID, text: text, isError: isError, image: image})
			}
			messages = append(messages, assistantWireMessage(assistant), toolResultWireMessage(results))
		}

		body, buildErr := buildOutboundBody(rawBody, system, tools, messages)
		if buildErr != nil {
			s.logf("[server] build loop body: %v", buildErr)
			return
		}
		resp, reqErr := s.postUpstream(r, body)
		if reqErr != nil {
			s.logf("[server] loop upstream: %v", reqErr)
			return
		}
		bodyBytes, readErr := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if readErr != nil {
			s.logf("[server] read loop upstream: %v", readErr)
			return
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			if s.asyncEmergency && emergencyStatus(resp.StatusCode, bodyBytes) {
				started := s.startAnthropicEmergencyJob(r, turn, rawBody, system, cacheControls, utf8.RuneCount(body))
				message := "context is too long; emergency compression is running in the background; retry after 60 seconds"
				if !started {
					message = "an equivalent request is already being emergency-compressed; retry after 30 seconds"
				}
				frame, _ := jsonkit.Marshal(map[string]any{"type": "error", "error": map[string]any{"type": "invalid_request_error", "message": message}})
				sseWriteRaw(w, flusher, "error", frame)
				return
			}
			if isContextOverflow(resp.StatusCode, bodyBytes) && overflowAttempts < overflowRetryLimit {
				updated, applied, oerr := s.anthropicOverflowCompress(r, turn, rawBody, system, cacheControls, utf8.RuneCount(body))
				if oerr != nil {
					s.logf("[overflow] compress failed: %v", oerr)
				} else if applied {
					overflowAttempts++
					messages = updated
					s.logf("[overflow] retry scope=%s round=%d attempts=%d lane=anthropic-stream", turn.Scope, round, overflowAttempts)
					continue
				}
			}
			sseWriteRaw(w, flusher, "error", bodyBytes)
			return
		}
		var message upstreamMessage
		if err := jsonkit.Unmarshal(bodyBytes, &message); err != nil {
			s.logf("[server] decode loop upstream: %v", err)
			return
		}
		s.recordUsage("anthropic", message.Usage)
		calls := findACPCalls(message.Content, match)
		clientTool := hasNonACPToolUse(message.Content, match)
		if clientTool || len(calls) == 0 {
			if clientTool && len(calls) > 0 && turn.Flat != nil {
				_, _ = s.applyFlatRound(turn, calls)
			}
			nextLocal = emitBlockContinuation(w, flusher, message, nextLocal, calls)
			reason := message.StopReason
			if reason == "" {
				reason = "end_turn"
			}
			emitMessageDelta(w, flusher, reason, message.Usage)
			return
		}
		if round >= s.maxRounds {
			message = limitResponse(message, s.maxRounds)
			nextLocal = emitBlockContinuation(w, flusher, message, nextLocal, nil)
			emitMessageDelta(w, flusher, "end_turn", message.Usage)
			return
		}
		nextCalls = calls
		assistant = message
	}
}

func (b *streamingBlock) rawInput() jsonkit.RawMessage {
	if b.input.Len() > 0 && jsonkit.Valid([]byte(b.input.String())) {
		return jsonkit.RawMessage(b.input.String())
	}
	return jsonkit.RawMessage("{}")
}

// localIndexFor returns the client-facing index for a block. Visible blocks are
// numbered in start order; suppressed ACP blocks do not consume an index.
func localIndexFor(blocks []*streamingBlock, target *streamingBlock) (int, bool) {
	local := 0
	for _, block := range blocks {
		if block.acp {
			continue
		}
		if block == target {
			return local, true
		}
		local++
	}
	return 0, false
}

func mergeUsage(base, extra jsonkit.RawMessage) jsonkit.RawMessage {
	baseMap := map[string]jsonkit.RawMessage{}
	if len(base) > 0 {
		_ = jsonkit.Unmarshal(base, &baseMap)
	}
	extraMap := map[string]jsonkit.RawMessage{}
	_ = jsonkit.Unmarshal(extra, &extraMap)
	for key, value := range extraMap {
		baseMap[key] = value
	}
	encoded, err := jsonkit.Marshal(baseMap)
	if err != nil {
		return extra
	}
	return encoded
}

func rawMapToPayload(raw map[string]jsonkit.RawMessage) map[string]any {
	out := make(map[string]any, len(raw))
	for key, value := range raw {
		var decoded any
		if err := jsonkit.Unmarshal(value, &decoded); err == nil {
			out[key] = decoded
		}
	}
	return out
}

func mustJSON(value any) jsonkit.RawMessage {
	encoded, _ := jsonkit.Marshal(value)
	return encoded
}

// emitBlockContinuation appends a buffered non-streaming message to the SSE
// stream that is already open, skipping ACP tool calls.
func emitBlockContinuation(w http.ResponseWriter, flusher http.Flusher, message upstreamMessage, next int, calls []acpCall) int {
	skip := map[string]bool{}
	for _, call := range calls {
		skip[call.ID] = true
	}
	for _, raw := range message.Content {
		var block contentBlock
		if err := jsonkit.Unmarshal(raw, &block); err != nil {
			continue
		}
		if block.Type == "tool_use" && skip[block.ID] {
			continue
		}
		emitOneBlock(w, flusher, next, block, raw)
		next++
	}
	return next
}

func emitOneBlock(w http.ResponseWriter, flusher http.Flusher, index int, block contentBlock, raw jsonkit.RawMessage) {
	switch block.Type {
	case "text":
		sseWrite(w, flusher, "content_block_start", map[string]any{
			"type": "content_block_start", "index": index,
			"content_block": map[string]any{"type": "text", "text": ""},
		})
		if block.Text != "" {
			sseWrite(w, flusher, "content_block_delta", map[string]any{
				"type": "content_block_delta", "index": index,
				"delta": map[string]any{"type": "text_delta", "text": block.Text},
			})
		}
	case "thinking":
		sseWrite(w, flusher, "content_block_start", map[string]any{
			"type": "content_block_start", "index": index,
			"content_block": map[string]any{"type": "thinking", "thinking": ""},
		})
		if block.Thinking != "" {
			sseWrite(w, flusher, "content_block_delta", map[string]any{
				"type": "content_block_delta", "index": index,
				"delta": map[string]any{"type": "thinking_delta", "thinking": block.Thinking},
			})
		}
		if block.Signature != "" {
			sseWrite(w, flusher, "content_block_delta", map[string]any{
				"type": "content_block_delta", "index": index,
				"delta": map[string]any{"type": "signature_delta", "signature": block.Signature},
			})
		}
	case "tool_use":
		sseWrite(w, flusher, "content_block_start", map[string]any{
			"type": "content_block_start", "index": index,
			"content_block": map[string]any{"type": "tool_use", "id": block.ID, "name": block.Name, "input": map[string]any{}},
		})
		if len(block.Input) > 0 && string(block.Input) != "{}" {
			sseWrite(w, flusher, "content_block_delta", map[string]any{
				"type": "content_block_delta", "index": index,
				"delta": map[string]any{"type": "input_json_delta", "partial_json": string(block.Input)},
			})
		}
	default:
		var payload map[string]any
		if err := jsonkit.Unmarshal(raw, &payload); err != nil {
			return
		}
		sseWrite(w, flusher, "content_block_start", map[string]any{
			"type": "content_block_start", "index": index, "content_block": payload,
		})
	}
	sseWrite(w, flusher, "content_block_stop", map[string]any{
		"type": "content_block_stop", "index": index,
	})
}

func emitMessageDelta(w http.ResponseWriter, flusher http.Flusher, reason string, usage jsonkit.RawMessage) {
	usagePayload := map[string]any{"output_tokens": 0}
	if len(usage) > 0 {
		_ = jsonkit.Unmarshal(usage, &usagePayload)
	}
	sseWrite(w, flusher, "message_delta", map[string]any{
		"type":  "message_delta",
		"delta": map[string]any{"stop_reason": reason, "stop_sequence": nil},
		"usage": usagePayload,
	})
	sseWrite(w, flusher, "message_stop", map[string]any{"type": "message_stop"})
}
