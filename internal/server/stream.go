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
	local     int // client-visible index, assigned once per visible block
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

// anthropicStreamRound is the outcome of one streamed upstream round.
type anthropicStreamRound struct {
	messageID   string
	model       string
	usage       jsonkit.RawMessage
	blocks      []*streamingBlock
	acpCalls    []acpCall
	clientTool  bool
	finishRaw   []byte
	finishEvent string
	messageSeen bool
	complete    bool
	aborted     bool
	readErr     error
	synthetic   string
}

// readAnthropicStreamRound forwards one upstream round's visible content to the
// client as it arrives, suppresses proxy-owned tool calls, and reports what the
// round contained. emitStart is false for continuation rounds so the client sees
// a single message_start for the whole exchange.
func (s *Server) readAnthropicStreamRound(w http.ResponseWriter, flusher http.Flusher, resp *http.Response, match func(string) bool, emitStart bool, nextLocal *int) anthropicStreamRound {
	round := anthropicStreamRound{}
	if !strings.Contains(strings.ToLower(resp.Header.Get("Content-Type")), "text/event-stream") {
		// Some compatible providers ignore stream=true. Treat their JSON body as
		// one already-finished round and re-frame its blocks as SSE.
		raw, readErr := io.ReadAll(resp.Body)
		if readErr != nil {
			round.readErr = readErr
			return round
		}
		var message upstreamMessage
		if err := jsonkit.Unmarshal(raw, &message); err != nil {
			round.readErr = err
			return round
		}
		round.messageSeen = true
		round.complete = true
		round.messageID = message.ID
		round.model = message.Model
		round.usage = message.Usage
		round.synthetic = message.StopReason
		for _, rawBlock := range message.Content {
			var block contentBlock
			if err := jsonkit.Unmarshal(rawBlock, &block); err != nil {
				continue
			}
			if block.Type == "tool_use" && acpName(match, block.Name) {
				round.acpCalls = append(round.acpCalls, acpCall{ID: block.ID, Name: block.Name, Input: block.Input})
				continue
			}
			if block.Type == "tool_use" {
				round.clientTool = true
			}
			emitOneBlock(w, flusher, *nextLocal, block, rawBlock)
			*nextLocal = *nextLocal + 1
		}
		return round
	}

	reader := bufio.NewReaderSize(resp.Body, 64*1024)
	byIndex := map[int]*streamingBlock{}
	blocks := make([]*streamingBlock, 0, 4)
	for {
		event, data, readErr := readSSEEvent(reader)
		if readErr != nil {
			round.readErr = readErr
			break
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
			round.messageID = payload.Message.ID
			round.model = payload.Message.Model
			if len(payload.Message.Usage) > 0 {
				round.usage = payload.Message.Usage
			}
			round.messageSeen = true
			if emitStart {
				sseWriteRaw(w, flusher, event, data)
			}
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
			block.local = *nextLocal
			*nextLocal = *nextLocal + 1
			payload["index"] = mustJSON(block.local)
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
			payload["index"] = mustJSON(block.local)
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
				round.acpCalls = append(round.acpCalls, acpCall{ID: block.id, Name: block.name, Input: block.rawInput()})
				continue
			}
			if block.kind == "tool_use" {
				round.clientTool = true
			}
			payload["index"] = mustJSON(block.local)
			sseWrite(w, flusher, event, rawMapToPayload(payload))
		case "message_delta":
			round.finishEvent = event
			round.finishRaw = append([]byte(nil), data...)
			var payload struct {
				Usage jsonkit.RawMessage `json:"usage"`
			}
			if err := jsonkit.Unmarshal(data, &payload); err == nil && len(payload.Usage) > 0 {
				round.usage = mergeUsage(round.usage, payload.Usage)
			}
		case "message_stop":
			round.complete = true
		case "ping":
			sseWriteRaw(w, flusher, event, data)
		case "error":
			sseWriteRaw(w, flusher, event, data)
			round.aborted = true
			round.blocks = blocks
			return round
		default:
			sseWriteRaw(w, flusher, event, data)
		}
		if round.complete {
			break
		}
	}
	round.blocks = blocks
	return round
}

// acpName reports whether name is one of the proxy-owned tool names.
func acpName(match func(string) bool, name string) bool {
	return match != nil && name != "" && match(name)
}

// sseError emits an in-stream error event; once the SSE response has started
// the status line is fixed, so protocol-level errors are the only way out.
func sseError(w http.ResponseWriter, flusher http.Flusher, kind, message string) {
	frame, _ := jsonkit.Marshal(map[string]any{"type": "error", "error": map[string]any{"type": kind, "message": message}})
	sseWriteRaw(w, flusher, "error", frame)
}

// usageOutputTokens reads output_tokens from a usage object.
func usageOutputTokens(raw jsonkit.RawMessage) int64 {
	if len(raw) == 0 || string(raw) == "null" {
		return 0
	}
	var payload struct {
		OutputTokens int64 `json:"output_tokens"`
	}
	if jsonkit.Unmarshal(raw, &payload) != nil {
		return 0
	}
	return payload.OutputTokens
}

// withOutputTokens reports the final round's prompt usage with the output
// tokens summed over every round, which is what the client consumed in total.
// Input and cache fields stay those of the last request: summing them would
// inflate the context size the client uses for its own budgeting.
func withOutputTokens(raw jsonkit.RawMessage, total int64) jsonkit.RawMessage {
	if len(raw) == 0 || string(raw) == "null" {
		return mustJSON(map[string]any{"output_tokens": total})
	}
	payload := map[string]jsonkit.RawMessage{}
	if jsonkit.Unmarshal(raw, &payload) != nil {
		return raw
	}
	payload["output_tokens"] = mustJSON(total)
	encoded, err := jsonkit.Marshal(payload)
	if err != nil {
		return raw
	}
	return encoded
}

// serveAnthropicStream relays a native Anthropic SSE response. Visible blocks
// are forwarded the moment they arrive and proxy-owned tool_use blocks are
// swallowed so the proxy can execute them and continue the exchange. Every
// round is streamed and every round's visible content is forwarded immediately,
// so the client never sees a delayed burst at the end.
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
			applied, oerr := s.anthropicFold(r, turn, rawBody, system, cacheControls, utf8.RuneCount(roundBody))
			if oerr != nil {
				s.logf("[overflow] compress failed: %v", oerr)
			} else if applied > 0 {
				overflowAttempts++
				tail := messages[headLen:]
				rendered := s.renderAnthropicMessages(turn, cacheControls)
				messages = append(rendered, tail...)
				headLen = len(rendered)
				s.logf("[overflow] retry scope=%s attempts=%d head=%d tail=%d lane=anthropic-stream", turn.Scope, overflowAttempts, headLen, len(tail))
				continue
			}
		}
		relayBytes(w, resp.StatusCode, resp.Header, body)
		return
	}

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Del("Content-Length")
	w.WriteHeader(http.StatusOK)
	flusher, _ := w.(http.Flusher)

	nextLocal := 0
	var lastUsage jsonkit.RawMessage
	var totalOutput int64
	failedRounds := 0
	for round := 1; ; round++ {
		res := s.readAnthropicStreamRound(w, flusher, resp, match, round == 1, &nextLocal)
		_ = resp.Body.Close()
		if len(res.usage) > 0 {
			s.recordUsage("anthropic", res.usage)
			lastUsage = res.usage
			totalOutput += usageOutputTokens(res.usage)
		}
		if res.aborted {
			return
		}
		if !res.messageSeen {
			return
		}
		if res.readErr != nil && res.finishRaw == nil {
			s.logf("[server] streaming upstream: %v", res.readErr)
			sseError(w, flusher, "api_error", "upstream stream ended before a finish reason")
			return
		}
		acpOnly := len(res.acpCalls) > 0 && !res.clientTool
		if !acpOnly {
			if res.clientTool && len(res.acpCalls) > 0 && turn.Flat != nil {
				// A mixed round carries a client tool call and proxy-owned calls: the
				// ACP blocks were already suppressed, so run them before handing the
				// client tool call back.
				_, _ = s.applyFlatRound(turn, res.acpCalls)
			}
			reason := res.synthetic
			if res.finishRaw != nil {
				var payload struct {
					Delta struct {
						StopReason string `json:"stop_reason"`
					} `json:"delta"`
				}
				_ = jsonkit.Unmarshal(res.finishRaw, &payload)
				if payload.Delta.StopReason != "" {
					reason = payload.Delta.StopReason
				}
			}
			if reason == "" {
				reason = "end_turn"
			}
			emitMessageDelta(w, flusher, reason, withOutputTokens(lastUsage, totalOutput))
			return
		}
		if round >= s.maxRounds {
			text := fmt.Sprintf("The compression tool loop reached its %d-round limit; returning control to the client.", s.maxRounds)
			emitOneBlock(w, flusher, nextLocal, contentBlock{Type: "text", Text: text}, nil)
			nextLocal++
			emitMessageDelta(w, flusher, "end_turn", withOutputTokens(lastUsage, totalOutput))
			return
		}
		if turn.Flat != nil {
			progress, roundNotes := s.applyFlatRound(turn, res.acpCalls)
			if !progress {
				failedRounds++
			} else {
				failedRounds = 0
			}
			if failedRounds >= acpFailureLimit {
				sseError(w, flusher, "compression_loop_failed", acpGiveUpMessage)
				return
			}
			turn.Notes = roundNotes
			turn = s.refreshPreparedTurn(turn)
			messages = s.renderAnthropicMessages(turn, cacheControls)
		} else {
			assistant := upstreamMessage{ID: res.messageID, Type: "message", Model: res.model, Role: "assistant", StopReason: "tool_use", Usage: res.usage}
			for _, block := range res.blocks {
				assistant.Content = append(assistant.Content, block.raw())
			}
			results := make([]toolResult, 0, len(res.acpCalls))
			for _, call := range res.acpCalls {
				text, isError, image := s.executeTurnTool(call, turn)
				results = append(results, toolResult{id: call.ID, text: text, isError: isError, image: image})
			}
			messages = append(messages, assistantWireMessage(assistant), toolResultWireMessage(results))
		}

		// Post the next round as a stream: the client keeps receiving visible
		// content as the model produces it, including after ACP work.
		for {
			body, buildErr := buildOutboundBodyStream(rawBody, system, tools, messages)
			if buildErr != nil {
				s.logf("[server] build loop body: %v", buildErr)
				sseError(w, flusher, "api_error", "failed to build outbound request")
				return
			}
			nextResp, reqErr := s.postUpstream(r, body)
			if reqErr != nil {
				s.logf("[server] loop upstream: %v", reqErr)
				sseError(w, flusher, "api_error", "upstream request failed")
				return
			}
			if nextResp.StatusCode >= 200 && nextResp.StatusCode < 300 {
				resp = nextResp
				break
			}
			errBody, _ := io.ReadAll(nextResp.Body)
			_ = nextResp.Body.Close()
			if s.asyncEmergency && emergencyStatus(nextResp.StatusCode, errBody) {
				started := s.startAnthropicEmergencyJob(r, turn, rawBody, system, cacheControls, utf8.RuneCount(body))
				message := "context is too long; emergency compression is running in the background; retry after 60 seconds"
				if !started {
					message = "an equivalent request is already being emergency-compressed; retry after 30 seconds"
				}
				sseError(w, flusher, "invalid_request_error", message)
				return
			}
			if isContextOverflow(nextResp.StatusCode, errBody) && overflowAttempts < overflowRetryLimit {
				applied, oerr := s.anthropicFold(r, turn, rawBody, system, cacheControls, utf8.RuneCount(body))
				if oerr != nil {
					s.logf("[overflow] compress failed: %v", oerr)
				} else if applied > 0 {
					overflowAttempts++
					messages = s.renderAnthropicMessages(turn, cacheControls)
					s.logf("[overflow] retry scope=%s round=%d attempts=%d lane=anthropic-stream", turn.Scope, round, overflowAttempts)
					continue
				}
			}
			sseWriteRaw(w, flusher, "error", errBody)
			return
		}
	}
}

func (b *streamingBlock) rawInput() jsonkit.RawMessage {
	if b.input.Len() > 0 && jsonkit.Valid([]byte(b.input.String())) {
		return jsonkit.RawMessage(b.input.String())
	}
	return jsonkit.RawMessage("{}")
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
