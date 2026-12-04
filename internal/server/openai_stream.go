package server

import (
	"billioncontext/internal/jsonkit"
	"bufio"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"unicode/utf8"

	"billioncontext/internal/wire/openai"
)

// openAIStreamCall accumulates one streamed tool_call across delta chunks.
type openAIStreamCall struct {
	id        string
	kind      string
	name      string
	arguments strings.Builder
}

// openAIStreamState is the client-visible accumulation of one streamed
// completion. ACP tool calls are tracked but never forwarded.
type openAIStreamState struct {
	id      string
	model   string
	created int64
	text    strings.Builder
	calls   map[int]*openAIStreamCall
	acp     map[int]bool
	local   map[int]int
}

func (st *openAIStreamState) ordered() []openAIUpstreamToolCall {
	indexes := make([]int, 0, len(st.calls))
	for index := range st.calls {
		indexes = append(indexes, index)
	}
	sort.Ints(indexes)
	out := make([]openAIUpstreamToolCall, 0, len(indexes))
	for _, index := range indexes {
		call := st.calls[index]
		kind := call.kind
		if kind == "" {
			kind = "function"
		}
		out = append(out, openAIUpstreamToolCall{
			ID:   call.id,
			Type: kind,
			Function: openAIUpstreamFunction{
				Name:      call.name,
				Arguments: call.arguments.String(),
			},
		})
	}
	return out
}

func (st *openAIStreamState) hasNonACP() bool {
	for index, call := range st.calls {
		if !st.acp[index] && call.name != "" {
			return true
		}
	}
	return false
}

// localOf maps an upstream tool_call index onto the client-visible index space,
// which keeps counting across the rounds of one completion.
func (st *openAIStreamState) localOf(index int, next *int) int {
	if st.local == nil {
		st.local = map[int]int{}
	}
	if local, ok := st.local[index]; ok {
		return local
	}
	local := *next
	*next = *next + 1
	st.local[index] = local
	return local
}

// openAIStreamHeader is the completion identity repeated by every forwarded
// chunk. Rounds after the first reuse the identity of round one.
type openAIStreamHeader struct {
	id      string
	model   string
	created int64
	known   bool
}

// openAIStreamRound is the client-visible view of one upstream round.
type openAIStreamRound struct {
	text       string
	ordered    []openAIUpstreamToolCall
	acpCalls   []acpCall
	clientTool bool
	finish     string
	usage      jsonkit.RawMessage
	seen       bool
	compat     bool
	readErr    error
}

// serveOpenAIStream relays a native chat.completion.chunk stream. Visible text
// is forwarded immediately; ACP tool_call fragments are swallowed so the proxy
// can execute them and continue the same completion. Every round is requested
// as a stream, so visible content never has to be replayed from a buffer.
func (s *Server) serveOpenAIStream(w http.ResponseWriter, r *http.Request, req *openai.OpenAIRequestBody, rawBody map[string]jsonkit.RawMessage, messages []openai.OpenAIMessage, tools []jsonkit.RawMessage, turn *preparedTurn, systemText string) {
	match := s.acpMatcher(turn)
	headLen := len(messages)
	names := make([]string, 0, len(tools))
	for _, raw := range tools {
		var tool struct {
			Function struct {
				Name string `json:"name"`
			} `json:"function"`
		}
		if jsonkit.Unmarshal(raw, &tool) == nil && tool.Function.Name != "" {
			names = append(names, tool.Function.Name)
		}
	}
	s.logf("[stream] scope=%s messages=%d tools=%d tool_names=%v", turn.Scope, len(messages), len(tools), names)
	var resp *http.Response
	var err error
	overflowAttempts := 0
	for {
		outbound, buildErr := openai.EncodeRequestBody(rawBody, messages, tools, true)
		if buildErr != nil {
			s.logf("[server] build streaming body: %v", buildErr)
			writeError(w, http.StatusInternalServerError, "api_error", "failed to build outbound request")
			return
		}
		resp, err = s.postUpstreamPath(r, outbound, wirePath(r, openAIChatPath))
		if err != nil {
			s.logf("[server] streaming upstream: %v", err)
			s.writeUpstreamFailure(w, err)
			return
		}
		if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			break
		}
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if s.asyncEmergency && emergencyStatus(resp.StatusCode, body) {
			s.triggerOpenAIEmergency(w, r, turn, rawBody, systemText, utf8.RuneCount(outbound), resp.StatusCode)
			return
		}
		if isContextOverflow(resp.StatusCode, body) && overflowAttempts < 3 {
			applied, oerr := s.openAIOverflowCompress(r, turn, rawBody, systemText, utf8.RuneCount(outbound))
			if oerr != nil {
				s.logf("[overflow] scope=%s status=%d failed: %v", turn.Scope, resp.StatusCode, oerr)
			} else if applied {
				overflowAttempts++
				messages, headLen, turn = s.rerenderOpenAIWithTail(turn, systemText, messages, headLen)
				continue
			}
		}
		relayBytes(w, resp.StatusCode, resp.Header, body)
		return
	}
	defer func() { _ = resp.Body.Close() }()

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Del("Content-Length")
	flusher, _ := w.(http.Flusher)
	w.WriteHeader(http.StatusOK)

	end := func() {
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
		if flusher != nil {
			flusher.Flush()
		}
	}
	fail := func(payload string) {
		openAIStreamSendRaw(w, flusher, []byte(payload))
		end()
	}

	header := openAIStreamHeader{}
	nextToolIndex := 0
	failedRounds := 0
	for round := 1; ; round++ {
		res := s.readOpenAIStreamRound(w, flusher, resp, match, &header, round == 1, &nextToolIndex)
		_ = resp.Body.Close()
		if len(res.usage) > 0 {
			s.recordUsage("openai", res.usage)
		}
		if res.compat {
			end()
			return
		}
		if res.readErr != nil {
			s.logf("[stream] round=%d read: %v", round, res.readErr)
		}
		if !res.seen {
			return
		}
		if header.id == "" {
			header.id = fmt.Sprintf("chatcmpl-%d", header.created)
		}
		callNames := make([]string, 0, len(res.ordered))
		for _, call := range res.ordered {
			callNames = append(callNames, call.Function.Name)
		}
		acpNames := make([]string, 0, len(res.acpCalls))
		for _, call := range res.acpCalls {
			acpNames = append(acpNames, call.Name)
		}
		s.logf("[stream] round=%d calls=%d call_names=%v acp_calls=%d acp_names=%v client_tool=%v finish=%q", round, len(res.ordered), callNames, len(res.acpCalls), acpNames, res.clientTool, res.finish)
		if len(res.acpCalls) == 0 || res.clientTool {
			if res.clientTool && len(res.acpCalls) > 0 && turn.Flat != nil {
				// Mixed round: proxy-owned calls were suppressed from the streamed
				// chunks already; run them before ending the completion.
				_, _ = s.applyFlatRound(turn, res.acpCalls)
			}
			s.writeOpenAIStreamFinish(w, flusher, header, res.finish, res.usage)
			return
		}
		if round >= s.maxRounds {
			limitText := fmt.Sprintf("The compression tool loop reached its %d-round limit; returning control to the client.", s.maxRounds)
			openAIStreamSend(w, flusher, openAIChunk(header, map[string]any{"content": limitText}, nil))
			s.writeOpenAIStreamFinish(w, flusher, header, "stop", res.usage)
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
				fail(`{"error":{"type":"compression_loop_failed","message":"` + acpGiveUpMessage + `"}}`)
				return
			}
			turn.Notes = roundNotes
			messages, headLen, turn = s.rerenderOpenAIWithTail(turn, systemText, messages, len(messages))
		} else {
			results := make([]string, 0, len(res.acpCalls))
			images := make([]*toolImage, 0, len(res.acpCalls))
			for _, call := range res.acpCalls {
				text, failed, image := s.executeTurnTool(call, turn)
				preview := text
				if len(preview) > 160 {
					preview = preview[:160] + "..."
				}
				s.logf("[stream] tool=%s failed=%v result_bytes=%d preview=%q", call.Name, failed, len(text), preview)
				results = append(results, text)
				images = append(images, image)
			}
			messages = append(messages, openAIUpstreamAssistantEcho(res.ordered, res.text))
			for i, call := range res.ordered {
				text := ""
				if i < len(results) {
					text = results[i]
				}
				messages = append(messages, openai.OpenAIMessage{Role: "tool", ToolCallID: call.ID, Content: openAIStringContent(text)})
			}
			for i, image := range images {
				if image != nil && i < len(results) {
					messages = append(messages, openAIImageCarrier(results[i], image))
				}
			}
		}

		overflowAttempts = 0
		for {
			messages = openai.HardenAssistantContent(messages)
			if freshHead, freshTurn := s.rerenderOpenAIHead(turn, systemText); len(freshHead) > 0 && headLen <= len(messages) {
				tail := append([]openai.OpenAIMessage(nil), messages[headLen:]...)
				messages = append(freshHead, tail...)
				headLen = len(freshHead)
				*turn = *freshTurn
			}
			body, buildErr := openai.EncodeRequestBody(rawBody, messages, tools, true)
			if buildErr != nil {
				s.logf("[server] build loop body: %v", buildErr)
				fail(`{"error":{"message":"failed to build outbound request"}}`)
				return
			}
			loopResp, reqErr := s.postUpstreamPath(r, body, wirePath(r, openAIChatPath))
			if reqErr != nil {
				s.logf("[server] loop upstream: %v", reqErr)
				fail(`{"error":{"message":"upstream request failed"}}`)
				return
			}
			if loopResp.StatusCode >= 200 && loopResp.StatusCode < 300 {
				resp = loopResp
				break
			}
			buffered, readErr := io.ReadAll(loopResp.Body)
			_ = loopResp.Body.Close()
			if readErr != nil {
				fail(`{"error":{"message":"upstream read failed"}}`)
				return
			}
			if s.asyncEmergency && emergencyStatus(loopResp.StatusCode, buffered) {
				started := s.startOpenAIEmergencyJob(r, turn, rawBody, systemText, len(body))
				message := "context is too long; emergency compression is running in the background; retry after 60 seconds"
				if !started {
					message = "an equivalent request is already being emergency-compressed; retry after 30 seconds"
				}
				fail(`{"error":{"type":"context_length_exceeded","message":"` + message + `"}}`)
				return
			}
			if isContextOverflow(loopResp.StatusCode, buffered) && overflowAttempts < 3 {
				applied, oerr := s.openAIOverflowCompress(r, turn, rawBody, systemText, len(body))
				if oerr != nil {
					s.logf("[overflow] scope=%s status=%d failed: %v", turn.Scope, loopResp.StatusCode, oerr)
				} else if applied {
					overflowAttempts++
					messages, headLen, turn = s.rerenderOpenAIWithTail(turn, systemText, messages, headLen)
					continue
				}
			}
			openAIStreamSendRaw(w, flusher, buffered)
			end()
			return
		}
	}
}

// readOpenAIStreamRound reads one upstream round of a chat.completion.chunk
// stream and forwards its client-visible parts as they arrive. ACP tool_call
// fragments are collected instead of written, and the finish reason plus usage
// are held back for the round that ends the completion.
func (s *Server) readOpenAIStreamRound(w http.ResponseWriter, flusher http.Flusher, resp *http.Response, match func(string) bool, header *openAIStreamHeader, first bool, nextToolIndex *int) openAIStreamRound {
	var round openAIStreamRound
	if !strings.Contains(strings.ToLower(resp.Header.Get("Content-Type")), "text/event-stream") {
		buffered, readErr := io.ReadAll(resp.Body)
		if readErr != nil {
			round.readErr = readErr
			return round
		}
		var parsed openAIUpstreamResponse
		if err := jsonkit.Unmarshal(buffered, &parsed); err != nil || len(parsed.Choices) == 0 {
			openAIStreamSendRaw(w, flusher, buffered)
			round.seen = true
			round.compat = true
			return round
		}
		if !header.known {
			header.id, header.model, header.created = parsed.ID, parsed.Model, parsed.Created
			header.known = parsed.ID != "" || parsed.Model != ""
		}
		if header.id == "" {
			header.id = fmt.Sprintf("chatcmpl-%d", header.created)
		}
		round.seen = true
		choice := parsed.Choices[0]
		message := choice.Message
		round.text = openAIContentText(message.Content)
		round.finish = choice.FinishReason
		round.usage = parsed.Usage
		if round.text != "" {
			openAIStreamSend(w, flusher, openAIChunk(*header, map[string]any{"role": "assistant", "content": round.text}, nil))
		}
		for i, call := range message.ToolCalls {
			round.ordered = append(round.ordered, call)
			if match != nil && match(call.Function.Name) {
				round.acpCalls = append(round.acpCalls, acpCall{ID: call.ID, Name: call.Function.Name, Input: openAIArguments(call.Function.Arguments)})
				continue
			}
			round.clientTool = true
			openAIStreamSend(w, flusher, openAIToolCallChunk(*header, i, call))
		}
		if message.FunctionCall != nil {
			legacy := openAIUpstreamToolCall{Function: openAIUpstreamFunction{Name: message.FunctionCall.Name, Arguments: message.FunctionCall.Arguments}}
			round.ordered = append(round.ordered, legacy)
			if match != nil && match(legacy.Function.Name) {
				round.acpCalls = append(round.acpCalls, acpCall{Name: legacy.Function.Name, Input: openAIArguments(legacy.Function.Arguments)})
			} else {
				round.clientTool = true
				openAIStreamSend(w, flusher, openAIChunk(*header, map[string]any{"function_call": map[string]any{
					"name": legacy.Function.Name, "arguments": legacy.Function.Arguments,
				}}, nil))
			}
		}
		return round
	}

	state := &openAIStreamState{calls: map[int]*openAIStreamCall{}, acp: map[int]bool{}}
	var heldFinish []byte
	var heldUsage []byte
	reader := bufio.NewReaderSize(resp.Body, 64*1024)
	for {
		_, data, readErr := readSSEEvent(reader)
		if readErr != nil {
			if readErr != io.EOF {
				round.readErr = readErr
			}
			break
		}
		trimmed := strings.TrimSpace(string(data))
		if trimmed == "" {
			continue
		}
		if trimmed == "[DONE]" {
			break
		}
		var chunk map[string]jsonkit.RawMessage
		if err := jsonkit.Unmarshal(data, &chunk); err != nil {
			openAIStreamSendRaw(w, flusher, data)
			round.seen = true
			continue
		}
		if !header.known {
			_ = jsonkit.Unmarshal(chunk["id"], &header.id)
			_ = jsonkit.Unmarshal(chunk["model"], &header.model)
			_ = jsonkit.Unmarshal(chunk["created"], &header.created)
			header.known = header.id != "" || header.model != ""
		}
		if usage, ok := chunk["usage"]; ok && len(usage) > 0 && string(usage) != "null" {
			heldUsage = append([]byte(nil), data...)
		}
		var choices []map[string]jsonkit.RawMessage
		_ = jsonkit.Unmarshal(chunk["choices"], &choices)
		if len(choices) == 0 {
			continue
		}
		round.seen = true
		choice := choices[0]
		if reason, ok := choice["finish_reason"]; ok && len(reason) > 0 && string(reason) != "null" {
			heldFinish = append([]byte(nil), data...)
		}
		var delta map[string]jsonkit.RawMessage
		_ = jsonkit.Unmarshal(choice["delta"], &delta)
		if content, ok := delta["content"]; ok {
			var text string
			if jsonkit.Unmarshal(content, &text) == nil {
				state.text.WriteString(text)
			}
		}
		var toolCalls []map[string]jsonkit.RawMessage
		_ = jsonkit.Unmarshal(delta["tool_calls"], &toolCalls)
		if len(toolCalls) == 0 {
			// The chunk that ends the round is held back: the client must only
			// see one finish reason, on the round that ends the completion.
			if reason, ok := choice["finish_reason"]; ok && len(reason) > 0 && string(reason) != "null" {
				continue
			}
			forwardOpenAIChunk(w, flusher, chunk, *header, first)
			continue
		}
		kept := make([]map[string]jsonkit.RawMessage, 0, len(toolCalls))
		for _, fragment := range toolCalls {
			var index int
			_ = jsonkit.Unmarshal(fragment["index"], &index)
			call := state.calls[index]
			if call == nil {
				call = &openAIStreamCall{}
				state.calls[index] = call
			}
			var id, kind string
			_ = jsonkit.Unmarshal(fragment["id"], &id)
			_ = jsonkit.Unmarshal(fragment["type"], &kind)
			if id != "" {
				call.id = id
			}
			if kind != "" {
				call.kind = kind
			}
			var function map[string]jsonkit.RawMessage
			_ = jsonkit.Unmarshal(fragment["function"], &function)
			var name, arguments string
			_ = jsonkit.Unmarshal(function["name"], &name)
			_ = jsonkit.Unmarshal(function["arguments"], &arguments)
			if name != "" {
				call.name = name
				state.acp[index] = match(name)
			}
			call.arguments.WriteString(arguments)
			if verdict, known := state.acp[index]; known && verdict {
				continue
			}
			fragment["index"] = mustJSON(state.localOf(index, nextToolIndex))
			kept = append(kept, fragment)
		}
		if len(kept) == 0 {
			continue
		}
		delta["tool_calls"] = mustJSON(kept)
		choice["delta"] = mustJSON(delta)
		choices[0] = choice
		chunk["choices"] = mustJSON(choices)
		forwardOpenAIChunk(w, flusher, chunk, *header, first)
	}
	round.text = state.text.String()
	round.ordered = state.ordered()
	round.acpCalls = openAIAcpCallsFromStream(state)
	round.clientTool = state.hasNonACP()
	round.finish = openAIStreamFinishReason(heldFinish)
	round.usage = openAIStreamUsage(heldUsage)
	return round
}

// forwardOpenAIChunk re-encodes one upstream chunk, rewriting the completion
// identity on rounds after the first so the client sees one completion.
func forwardOpenAIChunk(w http.ResponseWriter, flusher http.Flusher, chunk map[string]jsonkit.RawMessage, header openAIStreamHeader, first bool) {
	if !first {
		if header.id != "" {
			chunk["id"] = mustJSON(header.id)
		}
		if header.model != "" {
			chunk["model"] = mustJSON(header.model)
		}
		if header.created != 0 {
			chunk["created"] = mustJSON(header.created)
		}
	}
	encoded, err := jsonkit.Marshal(chunk)
	if err != nil {
		return
	}
	openAIStreamSendRaw(w, flusher, encoded)
}

// openAIStreamSend writes one data frame of the relayed SSE stream.
func openAIStreamSend(w http.ResponseWriter, flusher http.Flusher, payload any) {
	data, err := jsonkit.Marshal(payload)
	if err != nil {
		return
	}
	openAIStreamSendRaw(w, flusher, data)
}

func openAIStreamSendRaw(w http.ResponseWriter, flusher http.Flusher, data []byte) {
	_, _ = fmt.Fprintf(w, "data: %s\n\n", strings.TrimSpace(string(data)))
	if flusher != nil {
		flusher.Flush()
	}
}

// openAIChunk builds one chat.completion.chunk frame around a delta.
func openAIChunk(header openAIStreamHeader, delta map[string]any, finish any) map[string]any {
	id := header.id
	if id == "" {
		id = fmt.Sprintf("chatcmpl-%d", header.created)
	}
	return map[string]any{
		"id": id, "object": "chat.completion.chunk", "created": header.created, "model": header.model,
		"choices": []any{map[string]any{"index": 0, "delta": delta, "finish_reason": finish}},
	}
}

func openAIToolCallChunk(header openAIStreamHeader, index int, call openAIUpstreamToolCall) map[string]any {
	kind := call.Type
	if kind == "" {
		kind = "function"
	}
	return openAIChunk(header, map[string]any{"tool_calls": []any{map[string]any{
		"index": index, "id": call.ID, "type": kind,
		"function": map[string]any{"name": call.Function.Name, "arguments": call.Function.Arguments},
	}}}, nil)
}

// writeOpenAIStreamFinish closes the completion once the last round is known.
func (s *Server) writeOpenAIStreamFinish(w http.ResponseWriter, flusher http.Flusher, header openAIStreamHeader, reason string, usage jsonkit.RawMessage) {
	if reason == "" {
		reason = "stop"
	}
	openAIStreamSend(w, flusher, openAIChunk(header, map[string]any{}, reason))
	if len(usage) > 0 && string(usage) != "null" {
		var usagePayload map[string]any
		if jsonkit.Unmarshal(usage, &usagePayload) == nil {
			id := header.id
			if id == "" {
				id = fmt.Sprintf("chatcmpl-%d", header.created)
			}
			openAIStreamSend(w, flusher, map[string]any{
				"id": id, "object": "chat.completion.chunk", "created": header.created, "model": header.model,
				"choices": []any{}, "usage": usagePayload,
			})
		}
	}
	_, _ = io.WriteString(w, "data: [DONE]\n\n")
	if flusher != nil {
		flusher.Flush()
	}
}

// openAIStreamFinishReason pulls the finish reason out of the chunk that held it.
func openAIStreamFinishReason(chunk jsonkit.RawMessage) string {
	if len(chunk) == 0 {
		return ""
	}
	var payload struct {
		Choices []struct {
			FinishReason string `json:"finish_reason"`
		} `json:"choices"`
	}
	if jsonkit.Unmarshal(chunk, &payload) != nil || len(payload.Choices) == 0 {
		return ""
	}
	return payload.Choices[0].FinishReason
}

// openAIStreamUsage pulls the usage object out of the final data chunk that
// carries it; the chunk also has choices and ids, which the ledger ignores.
func openAIStreamUsage(chunk jsonkit.RawMessage) jsonkit.RawMessage {
	if len(chunk) == 0 {
		return nil
	}
	var payload map[string]jsonkit.RawMessage
	if err := jsonkit.Unmarshal(chunk, &payload); err != nil {
		return nil
	}
	return payload["usage"]
}

func openAIAcpCallsFromStream(state *openAIStreamState) []acpCall {
	calls := make([]acpCall, 0, len(state.calls))
	indexes := make([]int, 0, len(state.calls))
	for index := range state.calls {
		indexes = append(indexes, index)
	}
	sort.Ints(indexes)
	for _, index := range indexes {
		if !state.acp[index] {
			continue
		}
		call := state.calls[index]
		arguments := call.arguments.String()
		if arguments == "" {
			arguments = "{}"
		}
		calls = append(calls, acpCall{ID: call.id, Name: call.name, Input: jsonkit.RawMessage(arguments)})
	}
	return calls
}

func openAIUpstreamAssistantEcho(calls []openAIUpstreamToolCall, text string) openai.OpenAIMessage {
	converted := make([]openai.OpenAIToolCall, 0, len(calls))
	for _, call := range calls {
		converted = append(converted, openai.OpenAIToolCall{
			ID: call.ID, Type: call.Type,
			Function: openai.OpenAIToolCallFunction{Name: call.Function.Name, Arguments: call.Function.Arguments},
		})
	}
	return openai.OpenAIMessage{Role: "assistant", ToolCalls: converted, Content: openAIStringContent(text)}
}
