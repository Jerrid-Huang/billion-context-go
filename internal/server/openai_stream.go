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
	last    int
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

// serveOpenAIStream relays a native chat.completion.chunk stream. Visible text
// is forwarded immediately; ACP tool_call fragments are swallowed so the proxy
// can execute them and continue the same completion.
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
	writeRaw := func(data []byte) {
		_, _ = fmt.Fprintf(w, "data: %s\n\n", strings.TrimSpace(string(data)))
		if flusher != nil {
			flusher.Flush()
		}
	}
	writeDone := func() {
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
		if flusher != nil {
			flusher.Flush()
		}
	}

	if !strings.Contains(strings.ToLower(resp.Header.Get("Content-Type")), "text/event-stream") {
		buffered, _ := io.ReadAll(resp.Body)
		var parsed openAIUpstreamResponse
		if err := jsonkit.Unmarshal(buffered, &parsed); err != nil || len(parsed.Choices) == 0 {
			writeRaw(buffered)
			writeDone()
			return
		}
		message := parsed.Choices[0].Message
		s.recordUsage("openai", parsed.Usage)
		s.writeOpenAIStream(w, req, parsed, openAIContentText(message.Content), message.ToolCalls, message.FunctionCall)
		return
	}
	w.WriteHeader(http.StatusOK)

	state := &openAIStreamState{calls: map[int]*openAIStreamCall{}, acp: map[int]bool{}, last: -1}
	var heldFinish []byte
	var heldUsage []byte
	finished := false

	reader := bufio.NewReaderSize(resp.Body, 64*1024)
	for !finished {
		_, data, readErr := readSSEEvent(reader)
		if readErr != nil {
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
			writeRaw(data)
			continue
		}
		if state.id == "" {
			_ = jsonkit.Unmarshal(chunk["id"], &state.id)
			_ = jsonkit.Unmarshal(chunk["model"], &state.model)
			_ = jsonkit.Unmarshal(chunk["created"], &state.created)
		}
		if usage, ok := chunk["usage"]; ok && len(usage) > 0 && string(usage) != "null" {
			heldUsage = append([]byte(nil), data...)
		}
		var choices []map[string]jsonkit.RawMessage
		_ = jsonkit.Unmarshal(chunk["choices"], &choices)
		if len(choices) == 0 {
			continue
		}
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
			state.last = index
		}
		if len(toolCalls) > 0 {
			index := state.last
			verdict, known := state.acp[index]
			if !known {
				verdict = false
			}
			if !verdict {
				writeRaw(data)
			}
			continue
		}
		if len(delta) > 0 {
			writeRaw(data)
		}
	}

	if state.id == "" {
		return
	}
	calls := openAIAcpCallsFromStream(state)
	allACP := len(calls) > 0
	for index := range state.calls {
		if !state.acp[index] && state.calls[index].name != "" {
			allACP = false
		}
	}
	s.recordUsage("openai", openAIStreamUsage(heldUsage))
	allNames := make([]string, 0, len(state.calls))
	for index := range state.calls {
		if name := state.calls[index].name; name != "" {
			allNames = append(allNames, name)
		}
	}
	callNames := make([]string, 0, len(calls))
	for _, call := range calls {
		callNames = append(callNames, call.Name)
	}
	s.logf("[stream] calls=%d all_names=%v acp_calls=%d acp_names=%v all_acp=%v", len(state.calls), allNames, len(calls), callNames, allACP)
	if !allACP {
		if len(calls) > 0 && turn.Flat != nil {
			// Mixed round: proxy-owned calls were suppressed from the streamed
			// chunks already; run them before replaying the rest.
			_, _ = s.applyFlatRound(turn, calls)
		}
		if len(heldFinish) > 0 {
			writeRaw(heldFinish)
		}
		if len(heldUsage) > 0 && string(heldUsage) != string(heldFinish) {
			writeRaw(heldUsage)
		}
		writeDone()
		return
	}

	failedRounds := 0
	if turn.Flat != nil {
		progress, roundNotes := s.applyFlatRound(turn, calls)
		if !progress {
			failedRounds++
		}
		if failedRounds >= acpFailureLimit {
			writeRaw([]byte(`{"error":{"type":"compression_loop_failed","message":"` + acpGiveUpMessage + `"}}`))
			writeDone()
			return
		}
		turn.Notes = roundNotes
		messages, headLen, turn = s.rerenderOpenAIWithTail(turn, systemText, messages, len(messages))
	} else {
		results := make([]string, 0, len(calls))
		images := make([]*toolImage, 0, len(calls))
		for _, call := range calls {
			text, failed, image := s.executeTurnTool(call, turn)
			preview := text
			if len(preview) > 160 {
				preview = preview[:160] + "..."
			}
			s.logf("[stream] tool=%s failed=%v result_bytes=%d preview=%q", call.Name, failed, len(text), preview)
			results = append(results, text)
			images = append(images, image)
		}
		messages = append(messages, openAIUpstreamAssistantEcho(state.ordered(), state.text.String()))
		for i, call := range state.ordered() {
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
	for round := 2; ; {
		messages = openai.HardenAssistantContent(messages)
		if freshHead, freshTurn := s.rerenderOpenAIHead(turn, systemText); len(freshHead) > 0 && headLen <= len(messages) {
			tail := append([]openai.OpenAIMessage(nil), messages[headLen:]...)
			messages = append(freshHead, tail...)
			headLen = len(freshHead)
			*turn = *freshTurn
		}
		body, buildErr := openai.EncodeRequestBody(rawBody, messages, tools, false)
		if buildErr != nil {
			s.logf("[server] build loop body: %v", buildErr)
			return
		}
		loopResp, reqErr := s.postUpstreamPath(r, body, wirePath(r, openAIChatPath))
		if reqErr != nil {
			s.logf("[server] loop upstream: %v", reqErr)
			writeRaw([]byte(`{"error":{"message":"upstream request failed"}}`))
			writeDone()
			return
		}
		buffered, readErr := io.ReadAll(loopResp.Body)
		_ = loopResp.Body.Close()
		if readErr != nil {
			writeRaw([]byte(`{"error":{"message":"upstream read failed"}}`))
			writeDone()
			return
		}
		if loopResp.StatusCode < 200 || loopResp.StatusCode >= 300 {
			if s.asyncEmergency && emergencyStatus(loopResp.StatusCode, buffered) {
				started := s.startOpenAIEmergencyJob(r, turn, rawBody, systemText, len(body))
				message := "context is too long; emergency compression is running in the background; retry after 60 seconds"
				if !started {
					message = "an equivalent request is already being emergency-compressed; retry after 30 seconds"
				}
				writeRaw([]byte(`{"error":{"type":"context_length_exceeded","message":"` + message + `"}}`))
				writeDone()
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
			writeRaw(buffered)
			writeDone()
			return
		}
		var parsed openAIUpstreamResponse
		if err := jsonkit.Unmarshal(buffered, &parsed); err != nil || len(parsed.Choices) == 0 {
			writeRaw(buffered)
			writeDone()
			return
		}
		s.recordUsage("openai", parsed.Usage)
		choice := parsed.Choices[0]
		message := choice.Message
		nextCalls, nextClient := openAIToolCallSplit(message, match)
		if len(nextCalls) == 0 || nextClient {
			if nextClient && len(nextCalls) > 0 && turn.Flat != nil {
				_, _ = s.applyFlatRound(turn, nextCalls)
			}
			writeOpenAIContinuation(w, flusher, state.id, state.model, state.created, openAIContentText(message.Content), filterOpenAIClientToolCalls(message.ToolCalls, match), choice.FinishReason, parsed.Usage)
			return
		}
		if round >= s.maxRounds {
			limitText := fmt.Sprintf("The compression tool loop reached its %d-round limit; returning control to the client.", s.maxRounds)
			writeOpenAIContinuation(w, flusher, state.id, state.model, state.created, limitText, nil, "stop", parsed.Usage)
			return
		}
		if turn.Flat != nil {
			progress, roundNotes := s.applyFlatRound(turn, nextCalls)
			if !progress {
				failedRounds++
			} else {
				failedRounds = 0
			}
			if failedRounds >= acpFailureLimit {
				writeRaw([]byte(`{"error":{"type":"compression_loop_failed","message":"` + acpGiveUpMessage + `"}}`))
				writeDone()
				return
			}
			turn.Notes = roundNotes
			messages, headLen, turn = s.rerenderOpenAIWithTail(turn, systemText, messages, len(messages))
			round++
			continue
		}

		roundResults := make([]string, 0, len(nextCalls))
		roundImages := make([]*toolImage, 0, len(nextCalls))
		for _, call := range nextCalls {
			text, _, image := s.executeTurnTool(call, turn)
			roundResults = append(roundResults, text)
			roundImages = append(roundImages, image)
		}
		messages = append(messages, openAIAssistantEcho(message))
		if len(message.ToolCalls) > 0 {
			for i, call := range message.ToolCalls {
				text := ""
				if i < len(roundResults) {
					text = roundResults[i]
				}
				messages = append(messages, openai.OpenAIMessage{Role: "tool", ToolCallID: call.ID, Content: openAIStringContent(text)})
			}
		} else if message.FunctionCall != nil {
			text := ""
			if len(roundResults) > 0 {
				text = roundResults[0]
			}
			messages = append(messages, openai.OpenAIMessage{Role: "function", Name: message.FunctionCall.Name, Content: openAIStringContent(text)})
		}
		for i, image := range roundImages {
			if image != nil && i < len(roundResults) {
				messages = append(messages, openAIImageCarrier(roundResults[i], image))
			}
		}
		round++
	}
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

// writeOpenAIContinuation appends a buffered completion to an already-open
// chunk stream without repeating the assistant role chunk.
func writeOpenAIContinuation(w http.ResponseWriter, flusher http.Flusher, id, model string, created int64, content string, toolCalls []openAIUpstreamToolCall, finishReason string, usage jsonkit.RawMessage) {
	if id == "" {
		id = fmt.Sprintf("chatcmpl-%d", created)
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
	chunk := func(delta map[string]any, finish any) map[string]any {
		return map[string]any{
			"id": id, "object": "chat.completion.chunk", "created": created, "model": model,
			"choices": []any{map[string]any{"index": 0, "delta": delta, "finish_reason": finish}},
		}
	}
	if content != "" {
		send(chunk(map[string]any{"content": content}, nil))
	}
	for i, call := range toolCalls {
		kind := call.Type
		if kind == "" {
			kind = "function"
		}
		send(chunk(map[string]any{"tool_calls": []any{map[string]any{
			"index": i, "id": call.ID, "type": kind,
			"function": map[string]any{"name": call.Function.Name, "arguments": call.Function.Arguments},
		}}}, nil))
	}
	if finishReason == "" {
		finishReason = "stop"
	}
	send(chunk(map[string]any{}, finishReason))
	if len(usage) > 0 && string(usage) != "null" {
		var usagePayload map[string]any
		if jsonkit.Unmarshal(usage, &usagePayload) == nil {
			send(map[string]any{
				"id": id, "object": "chat.completion.chunk", "created": created, "model": model,
				"choices": []any{}, "usage": usagePayload,
			})
		}
	}
	_, _ = io.WriteString(w, "data: [DONE]\n\n")
	if flusher != nil {
		flusher.Flush()
	}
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
