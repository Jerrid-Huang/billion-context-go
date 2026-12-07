package server

import (
	"io"
	"net/http"
	"strings"

	"billioncontext/internal/jsonkit"
	"billioncontext/internal/wire/responses"
)

// responsesLane is the Responses binding of the shared turn driver.
type responsesLane struct {
	s          *Server
	rawBody    map[string]jsonkit.RawMessage
	projection responses.ResponsesProjection
	tools      []jsonkit.RawMessage
	items      []jsonkit.RawMessage
	headLen    int
	streamed   bool
	last       responsesEnvelope
	lastBody   []byte
	// streaming state
	match func(string) bool
	run   *responsesStreamRun
	round int
}

func (l *responsesLane) name() string  { return "responses" }
func (l *responsesLane) Streams() bool { return l.streamed }

func (l *responsesLane) Stream(w http.ResponseWriter, r *http.Request, turn *preparedTurn) {
	l.match = l.s.acpMatcher(turn)
	l.s.serveStreamLoop(w, r, l, l, turn)
}

// StreamBody encodes the current input as a streaming request.
func (l *responsesLane) StreamBody(turn *preparedTurn) ([]byte, error) {
	return buildResponsesOutboundBody(l.rawBody, responsesItemsJSON(l.items), l.tools, true)
}

// Open posts the streaming body upstream.
func (l *responsesLane) Open(r *http.Request, body []byte) (*http.Response, error) {
	return l.s.postUpstreamPath(r, body, wirePath(r, responsesUpstreamPath))
}

// Start opens the client-visible event stream.
func (l *responsesLane) Start(w http.ResponseWriter, r *http.Request) http.Flusher {
	l.run = l.s.startResponsesStream(w, l.match)
	return l.run.stream.flusher
}

// Round consumes one upstream round, relays its events and reports the ACP
// calls it carried.
func (l *responsesLane) Round(w http.ResponseWriter, flusher http.Flusher, resp *http.Response, turn *preparedTurn, first bool) streamRound {
	l.round++
	if first && !strings.Contains(strings.ToLower(resp.Header.Get("Content-Type")), "text/event-stream") {
		return l.consumeJSON(resp)
	}
	if l.round > 1 {
		l.run.resetRound()
	}
	l.consume(resp)
	if l.run.created == nil {
		l.run.created = map[string]jsonkit.RawMessage{
			"id":     mustRawJSON("resp_billion_context"),
			"object": mustRawJSON("response"),
			"model":  mustRawJSON("billion-context"),
		}
		l.run.stream.send("response.created", map[string]any{"type": "response.created", "response": l.run.created})
	}
	l.run.suppressCreated = true
	calls, clientTool := l.s.responsesACPCalls(l.run.output, l.match)
	if clientTool || len(calls) == 0 {
		hideACP := false
		if clientTool && len(calls) > 0 && turn.Flat != nil {
			_, _ = l.s.applyFlatRound(turn, calls)
			hideACP = true
		}
		l.run.emitRound(l.run.output, true, hideACP)
		l.run.complete()
		return streamRound{Done: true}
	}
	l.run.emitRound(l.run.output, true, true)
	if l.round >= l.s.maxRounds {
		l.run.complete()
		return streamRound{Done: true}
	}
	return streamRound{Calls: calls, ClientTool: clientTool}
}

// consume reads one round's SSE events into the run.
func (l *responsesLane) consume(resp *http.Response) {
	reader := newBufioReader(resp.Body)
	for {
		event, data, readErr := readSSEEvent(reader)
		if readErr != nil {
			break
		}
		if event == "" && string(data) == "[DONE]" {
			break
		}
		l.run.handle(event, data)
	}
	l.run.finishOutput()
	l.s.recordResponsesUsage(l.run.lastResponse)
}

// consumeJSON handles an upstream that ignored stream=true.
func (l *responsesLane) consumeJSON(resp *http.Response) streamRound {
	body, readErr := io.ReadAll(resp.Body)
	if readErr != nil {
		l.run.stream.send("error", map[string]any{"type": "error", "error": map[string]any{"type": "api_error", "message": "failed to read upstream response"}})
		return streamRound{Stop: true}
	}
	var envelope responsesEnvelope
	if err := jsonkit.Unmarshal(body, &envelope); err != nil {
		l.run.stream.send("error", map[string]any{"type": "error", "error": map[string]any{"type": "api_error", "message": "invalid upstream response"}})
		return streamRound{Stop: true}
	}
	var response map[string]jsonkit.RawMessage
	_ = jsonkit.Unmarshal(body, &response)
	created := make(map[string]jsonkit.RawMessage, len(response)+2)
	for key, value := range response {
		created[key] = value
	}
	created["status"] = mustRawJSON("in_progress")
	created["output"] = jsonkit.RawMessage("[]")
	l.run.created = created
	l.run.lastResponse = response
	l.run.stream.send("response.created", map[string]any{"type": "response.created", "response": created})
	l.run.emitRound(envelope.Output, false, false)
	l.run.complete()
	l.s.recordResponsesUsage(response)
	return streamRound{Done: true}
}

// Finish is a no-op: Round already completes the client stream.
func (l *responsesLane) Finish(w http.ResponseWriter, flusher http.Flusher, turn *preparedTurn) {}

// FinishLimit closes the stream at the round limit.
func (l *responsesLane) FinishLimit(w http.ResponseWriter, flusher http.Flusher, turn *preparedTurn) {
	l.run.emitRound(l.run.output, true, false)
	l.run.complete()
}

// Fail emits an error event and ends the stream.
func (l *responsesLane) Fail(w http.ResponseWriter, flusher http.Flusher, message string) {
	l.run.stream.send("error", map[string]any{"type": "error", "error": map[string]any{"type": "compression_loop_failed", "message": message}})
}

func (l *responsesLane) Render(turn *preparedTurn) (*preparedTurn, error) {
	turn = l.s.refreshPreparedTurn(turn)
	head, err := l.s.renderResponsesItems(turn, l.projection)
	if err != nil {
		return turn, err
	}
	tail := l.items[l.headLen:]
	l.items = append(head, tail...)
	l.headLen = len(head)
	return turn, nil
}

func (l *responsesLane) Body(turn *preparedTurn) ([]byte, error) {
	return buildResponsesOutboundBody(l.rawBody, responsesItemsJSON(l.items), l.tools, false)
}

func (l *responsesLane) Release([]byte) {}

func (l *responsesLane) Post(r *http.Request, body []byte) (*http.Response, error) {
	return l.s.postUpstreamPath(r, body, wirePath(r, responsesUpstreamPath))
}

func (l *responsesLane) Decode(body []byte, match func(string) bool) (laneRound, error) {
	l.lastBody = body
	var envelope responsesEnvelope
	if err := jsonkit.Unmarshal(body, &envelope); err != nil {
		// Not a response envelope: relay it unchanged.
		return laneRound{ClientTool: true}, nil
	}
	l.last = envelope
	var usageResponse map[string]jsonkit.RawMessage
	if jsonkit.Unmarshal(body, &usageResponse) == nil {
		l.s.recordResponsesUsage(usageResponse)
	}
	calls, clientTool := l.s.responsesACPCalls(envelope.Output, match)
	return laneRound{Calls: calls, ClientTool: clientTool}, nil
}

func (l *responsesLane) Strip(body []byte, match func(string) bool) []byte {
	return stripResponsesACPCalls(body, match)
}

func (l *responsesLane) Limit(turn *preparedTurn) ([]byte, error) { return l.lastBody, nil }

func (l *responsesLane) Relay(w http.ResponseWriter, status int, header http.Header, body []byte) {
	relayBytes(w, status, header, body)
}

func (l *responsesLane) Emergency(w http.ResponseWriter, r *http.Request, turn *preparedTurn, failedChars, status int) {
	l.s.triggerResponsesEmergency(w, r, turn, l.rawBody, failedChars, status)
}

func (l *responsesLane) Fold(r *http.Request, turn *preparedTurn, failedChars int) (int, error) {
	return l.s.foldResponses(r, turn, l.rawBody, l.projection, failedChars)
}

func (l *responsesLane) Replay(turn *preparedTurn, calls []acpCall) (*preparedTurn, bool, error) {
	results := make([]toolResult, 0, len(calls))
	for _, call := range calls {
		text, isError, image := l.s.executeTurnTool(call, turn)
		results = append(results, toolResult{id: call.ID, text: text, isError: isError, image: image})
	}
	l.items = append(l.items, l.last.Output...)
	for _, result := range results {
		l.items = append(l.items, responsesFunctionCallOutput(result))
		if result.image != nil {
			l.items = append(l.items, responsesImageCarrier(result.id, result.text, result.image))
		}
	}
	return turn, true, nil
}
