package server

import (
	"errors"
	"io"
	"net/http"
	"strings"

	"billioncontext/internal/jsonkit"
)

// responsesLane is the Responses binding of the shared turn driver.
type responsesLane struct {
	s        *Server
	streamed bool
	last     responsesEnvelope
	lastBody []byte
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
	return l.s.pipelinePrepareBody(turn)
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
	if l.round > 1 {
		l.run.resetRound()
	}
	if !strings.Contains(strings.ToLower(resp.Header.Get("Content-Type")), "text/event-stream") {
		return l.consumeJSON(resp)
	}
	readErr, seen := l.consume(resp)
	if len(l.run.errBody) > 0 {
		return streamRound{ErrBody: l.run.errBody, Err: "upstream stream error"}
	}
	if readErr != nil {
		if streamClientDisconnected(resp, readErr) {
			return streamRound{Stop: true}
		}
		return streamRound{Err: "failed to read upstream stream"}
	}
	if !seen {
		if streamClientDisconnected(resp, nil) {
			return streamRound{Stop: true}
		}
		return streamRound{Err: "upstream stream ended before any content"}
	}
	if l.run.created == nil {
		l.run.created = map[string]jsonkit.RawMessage{
			"id":     mustRawJSON("resp_billion_context"),
			"object": mustRawJSON("response"),
			"model":  mustRawJSON("billion-context"),
		}
		l.run.stream.send("response.created", map[string]any{"type": "response.created", "response": l.run.created})
	}
	l.run.suppressCreated = true
	return l.finishRound(true)
}

// finishRound partitions the round's output into proxy-owned ACP calls and
// client-visible items, relays what the client may see and reports what the
// shared loop must execute next. streamed reports whether the round's visible
// items were already forwarded live (SSE) or still need to be emitted (JSON
// fallback).
func (l *responsesLane) finishRound(streamed bool) streamRound {
	calls, clientTool := l.s.responsesACPCalls(l.run.output, l.match)
	if clientTool || len(calls) == 0 {
		// A round that mixes ACP calls with a client-owned tool call ends the
		// turn without executing any ACP call; hide the proxy-owned calls from
		// the client just like the non-streaming Strip path does.
		hideACP := len(calls) > 0
		l.run.emitRound(l.run.output, streamed, hideACP)
		l.run.complete()
		return streamRound{Done: true}
	}
	l.run.emitRound(l.run.output, streamed, true)
	if l.round >= l.s.maxRounds {
		l.run.complete()
		return streamRound{Done: true}
	}
	return streamRound{Calls: calls, ClientTool: clientTool}
}

// consume reads one round's SSE events into the run and reports any read error
// plus whether the stream carried at least one event.
func (l *responsesLane) consume(resp *http.Response) (error, bool) {
	reader := newBufioReader(resp.Body)
	seen := false
	var readErr error
	for {
		event, data, err := readSSEEvent(reader)
		if err != nil {
			if !errors.Is(err, io.EOF) {
				readErr = err
			}
			break
		}
		if event == "" && string(data) == "[DONE]" {
			seen = true
			break
		}
		seen = true
		l.run.handle(event, data)
		if len(l.run.errBody) > 0 {
			break
		}
	}
	l.run.finishOutput()
	l.s.recordResponsesUsage(l.run.lastResponse)
	return readErr, seen
}

// consumeJSON handles an upstream that ignored stream=true.
func (l *responsesLane) consumeJSON(resp *http.Response) streamRound {
	body, readErr := io.ReadAll(resp.Body)
	if readErr != nil {
		if streamClientDisconnected(resp, readErr) {
			return streamRound{Stop: true}
		}
		return streamRound{Err: "failed to read upstream response"}
	}
	if rawErr, ok := upstreamErrorPayload(body); ok {
		return streamRound{ErrBody: rawErr, Err: "upstream response error"}
	}
	var envelope responsesEnvelope
	if err := jsonkit.Unmarshal(body, &envelope); err != nil {
		return streamRound{Err: "invalid upstream response"}
	}
	var response map[string]jsonkit.RawMessage
	_ = jsonkit.Unmarshal(body, &response)
	l.run.lastResponse = response
	if l.run.created == nil {
		created := make(map[string]jsonkit.RawMessage, len(response)+2)
		for key, value := range response {
			created[key] = value
		}
		created["status"] = mustRawJSON("in_progress")
		created["output"] = jsonkit.RawMessage("[]")
		l.run.created = created
		l.run.stream.send("response.created", map[string]any{"type": "response.created", "response": created})
	}
	l.run.suppressCreated = true
	l.run.output = envelope.Output
	l.s.recordResponsesUsage(response)
	return l.finishRound(false)
}

// Finish is a no-op: Round already completes the client stream.
func (l *responsesLane) Finish(w http.ResponseWriter, flusher http.Flusher, turn *preparedTurn) {}

// FinishLimit closes the stream at the round limit.
func (l *responsesLane) FinishLimit(w http.ResponseWriter, flusher http.Flusher, turn *preparedTurn) {
	l.run.emitRound(l.run.output, true, true)
	l.run.complete()
}

// Fail emits an error event and ends the stream.
func (l *responsesLane) Fail(w http.ResponseWriter, flusher http.Flusher, message string) {
	l.run.stream.send("error", map[string]any{"type": "error", "error": map[string]any{"type": "compression_loop_failed", "message": message}})
}

func (l *responsesLane) Render(turn *preparedTurn) (*preparedTurn, error) {
	return l.s.pipelineRematchRender(turn)
}

func (l *responsesLane) Body(turn *preparedTurn) ([]byte, error) {
	return l.s.pipelinePrepareBody(turn)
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
