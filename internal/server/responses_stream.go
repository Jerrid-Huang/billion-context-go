package server

import (
	"billioncontext/internal/jsonkit"
	"net/http"
	"sort"
)

// responsesBufferedCall holds one function_call item until the stream reports
// whether the call is proxy-owned and can be executed locally.
type responsesBufferedCall struct {
	item jsonkit.RawMessage
	args string
}

// responsesStreamRun tracks one client-visible Responses stream across the
// upstream rounds needed to execute ACP tools.
type responsesStreamRun struct {
	stream       *responsesSSE
	nextIndex    int
	indexes      map[int]int
	aggregated   map[int]jsonkit.RawMessage
	buffered     map[int]*responsesBufferedCall
	observed     map[int]jsonkit.RawMessage
	created      map[string]jsonkit.RawMessage
	lastResponse map[string]jsonkit.RawMessage
	output       []jsonkit.RawMessage
	isACP        func(string) bool
	errBody      []byte

	// suppressCreated drops response.created and response.in_progress from
	// upstream rounds after the first, which already opened the response.
	suppressCreated bool
}

func newResponsesStreamRun(stream *responsesSSE, isACP func(string) bool) *responsesStreamRun {
	return &responsesStreamRun{
		stream:     stream,
		isACP:      isACP,
		indexes:    map[int]int{},
		aggregated: map[int]jsonkit.RawMessage{},
		buffered:   map[int]*responsesBufferedCall{},
		observed:   map[int]jsonkit.RawMessage{},
	}
}

// resetRound clears the per-upstream-round index bookkeeping while preserving
// the client-visible output indexes accumulated across rounds.
func (run *responsesStreamRun) resetRound() {
	run.indexes = map[int]int{}
	run.buffered = map[int]*responsesBufferedCall{}
	run.observed = map[int]jsonkit.RawMessage{}
}

func (run *responsesStreamRun) localIndex(upstream int) int {
	if index, ok := run.indexes[upstream]; ok {
		return index
	}
	index := run.nextIndex
	run.nextIndex++
	run.indexes[upstream] = index
	return index
}

func responsesEventIndex(payload map[string]jsonkit.RawMessage) (int, bool) {
	raw, ok := payload["output_index"]
	if !ok {
		return 0, false
	}
	var index int
	if err := jsonkit.Unmarshal(raw, &index); err != nil {
		return 0, false
	}
	return index, true
}

func responsesRawPayload(payload map[string]jsonkit.RawMessage) map[string]any {
	out := make(map[string]any, len(payload))
	for key, value := range payload {
		out[key] = value
	}
	return out
}

func (run *responsesStreamRun) handle(event string, data []byte) {
	if event == "error" || event == "response.error" || event == "response.failed" {
		run.errBody = append([]byte(nil), data...)
		return
	}
	var payload map[string]jsonkit.RawMessage
	if err := jsonkit.Unmarshal(data, &payload); err != nil {
		return
	}
	if rawErr, ok := upstreamErrorPayload(data); ok {
		run.errBody = rawErr
		return
	}
	switch event {
	case "response.created", "response.in_progress":
		if event == "response.created" && run.created == nil {
			var response map[string]jsonkit.RawMessage
			if err := jsonkit.Unmarshal(payload["response"], &response); err == nil {
				run.created = response
			}
		}
		if !run.suppressCreated {
			run.stream.send(event, responsesRawPayload(payload))
		}
	case "response.output_item.added":
		upstream, ok := responsesEventIndex(payload)
		if !ok {
			run.stream.send(event, responsesRawPayload(payload))
			return
		}
		var item responsesEnvelopeItem
		_ = jsonkit.Unmarshal(payload["item"], &item)
		if item.Type == "function_call" {
			run.buffered[upstream] = &responsesBufferedCall{item: payload["item"]}
			return
		}
		payload["output_index"] = mustRawJSON(run.localIndex(upstream))
		run.stream.send(event, responsesRawPayload(payload))
	case "response.function_call_arguments.delta", "response.function_call_arguments.done":
		upstream, ok := responsesEventIndex(payload)
		if !ok {
			run.stream.send(event, responsesRawPayload(payload))
			return
		}
		call := run.buffered[upstream]
		if call == nil {
			call = &responsesBufferedCall{}
			run.buffered[upstream] = call
		}
		var fragment string
		if raw := payload["delta"]; event == "response.function_call_arguments.delta" {
			_ = jsonkit.Unmarshal(raw, &fragment)
			call.args += fragment
		} else {
			_ = jsonkit.Unmarshal(payload["arguments"], &fragment)
			call.args = fragment
		}
	case "response.output_item.done":
		upstream, ok := responsesEventIndex(payload)
		if !ok {
			run.stream.send(event, responsesRawPayload(payload))
			return
		}
		var item responsesEnvelopeItem
		_ = jsonkit.Unmarshal(payload["item"], &item)
		if item.Type == "function_call" {
			call := run.buffered[upstream]
			if call == nil {
				call = &responsesBufferedCall{}
				run.buffered[upstream] = call
			}
			call.item = payload["item"]
			if len(item.Arguments) > 0 {
				var args string
				if err := jsonkit.Unmarshal(item.Arguments, &args); err == nil && args != "" {
					call.args = args
				}
			}
			run.observed[upstream] = payload["item"]
			return
		}
		run.observed[upstream] = payload["item"]
		payload["output_index"] = mustRawJSON(run.localIndex(upstream))
		run.stream.send(event, responsesRawPayload(payload))
	case "response.completed":
		var response map[string]jsonkit.RawMessage
		if err := jsonkit.Unmarshal(payload["response"], &response); err != nil {
			return
		}
		run.lastResponse = response
		var envelope responsesEnvelope
		if err := jsonkit.Unmarshal(payload["response"], &envelope); err == nil {
			run.output = envelope.Output
		}
	default:
		if upstream, ok := responsesEventIndex(payload); ok {
			payload["output_index"] = mustRawJSON(run.localIndex(upstream))
		}
		run.stream.send(event, responsesRawPayload(payload))
	}
}

// finishOutput restores the ordered output when the upstream omitted the
// terminal response.completed event.
func (run *responsesStreamRun) finishOutput() {
	seen := make(map[int]bool, len(run.output))
	for index, raw := range run.output {
		_ = raw
		seen[index] = true
	}
	keys := make([]int, 0, len(run.observed))
	for key := range run.observed {
		if !seen[key] {
			keys = append(keys, key)
		}
	}
	sort.Ints(keys)
	for _, key := range keys {
		run.output = append(run.output, run.observed[key])
	}
}

func (run *responsesStreamRun) ensureOutput(raw jsonkit.RawMessage, upstream int) int {
	index := run.localIndex(upstream)
	if _, exists := run.aggregated[index]; !exists {
		run.aggregated[index] = raw
	}
	return index
}

// emitRound forwards items that were not streamed yet and records the client
// visible output array. excludeACP removes proxy-owned function calls.
func (run *responsesStreamRun) emitRound(output []jsonkit.RawMessage, first, excludeACP bool) {
	for upstream, raw := range output {
		var item responsesEnvelopeItem
		if err := jsonkit.Unmarshal(raw, &item); err != nil {
			continue
		}
		if excludeACP && item.Type == "function_call" && run.isACP != nil && run.isACP(item.Name) {
			continue
		}
		if first && item.Type != "function_call" {
			run.ensureOutput(raw, upstream)
			continue
		}
		index := run.localIndex(upstream)
		run.emitItem(raw, index)
		run.aggregated[index] = raw
	}
}

func (run *responsesStreamRun) emitItem(raw jsonkit.RawMessage, index int) {
	var item responsesEnvelopeItem
	if err := jsonkit.Unmarshal(raw, &item); err != nil {
		return
	}
	switch item.Type {
	case "message":
		run.stream.send("response.output_item.added", map[string]any{
			"type":         "response.output_item.added",
			"output_index": index,
			"item":         responsesMessageAddedItem(raw),
		})
		var parts []responsesContentPart
		_ = jsonkit.Unmarshal(item.Content, &parts)
		for _, part := range parts {
			if part.Type != "output_text" {
				continue
			}
			run.stream.send("response.output_text.delta", map[string]any{
				"type":          "response.output_text.delta",
				"output_index":  index,
				"content_index": 0,
				"delta":         part.Text,
			})
			run.stream.send("response.output_text.done", map[string]any{
				"type":          "response.output_text.done",
				"output_index":  index,
				"content_index": 0,
				"text":          part.Text,
			})
		}
		run.stream.send("response.output_item.done", map[string]any{
			"type":         "response.output_item.done",
			"output_index": index,
			"item":         raw,
		})
	case "function_call":
		run.stream.send("response.output_item.added", map[string]any{
			"type":         "response.output_item.added",
			"output_index": index,
			"item":         responsesFunctionCallAddedItem(raw),
		})
		var args string
		if len(item.Arguments) > 0 {
			_ = jsonkit.Unmarshal(item.Arguments, &args)
		}
		if args != "" {
			run.stream.send("response.function_call_arguments.delta", map[string]any{
				"type":         "response.function_call_arguments.delta",
				"output_index": index,
				"delta":        args,
			})
		}
		run.stream.send("response.function_call_arguments.done", map[string]any{
			"type":         "response.function_call_arguments.done",
			"output_index": index,
			"arguments":    args,
		})
		run.stream.send("response.output_item.done", map[string]any{
			"type":         "response.output_item.done",
			"output_index": index,
			"item":         raw,
		})
	default:
		run.stream.send("response.output_item.added", map[string]any{
			"type":         "response.output_item.added",
			"output_index": index,
			"item":         raw,
		})
		run.stream.send("response.output_item.done", map[string]any{
			"type":         "response.output_item.done",
			"output_index": index,
			"item":         raw,
		})
	}
}

func (run *responsesStreamRun) complete() {
	keys := make([]int, 0, len(run.aggregated))
	for key := range run.aggregated {
		keys = append(keys, key)
	}
	sort.Ints(keys)
	output := make([]jsonkit.RawMessage, 0, len(keys))
	for _, key := range keys {
		output = append(output, run.aggregated[key])
	}
	response := make(map[string]jsonkit.RawMessage)
	for key, value := range run.created {
		response[key] = value
	}
	if len(response) == 0 {
		for key, value := range run.lastResponse {
			response[key] = value
		}
	}
	if len(response) == 0 {
		response = map[string]jsonkit.RawMessage{
			"id":     mustRawJSON("resp_billion_context"),
			"object": mustRawJSON("response"),
			"model":  mustRawJSON("billion-context"),
		}
	}
	response["status"] = mustRawJSON("completed")
	response["output"] = mustRawJSON(output)
	if usage, ok := run.lastResponse["usage"]; ok {
		response["usage"] = usage
	}
	delete(response, "error")
	run.stream.send("response.completed", map[string]any{
		"type":     "response.completed",
		"response": response,
	})
}

func (s *Server) startResponsesStream(w http.ResponseWriter, isACP func(string) bool) *responsesStreamRun {
	header := w.Header()
	header.Set("Content-Type", "text/event-stream")
	header.Set("Cache-Control", "no-cache")
	header.Set("Connection", "keep-alive")
	header.Set("X-Accel-Buffering", "no")
	header.Del("Content-Length")
	w.WriteHeader(http.StatusOK)
	flusher, _ := w.(http.Flusher)
	return newResponsesStreamRun(&responsesSSE{w: w, flusher: flusher}, isACP)
}

// serveResponsesStream mirrors the Responses API streaming protocol, holding
// proxy-owned function calls back and continuing the same client response.
// Every round is requested as a stream, so visible items are forwarded as they
// arrive instead of being replayed from a buffered body.
