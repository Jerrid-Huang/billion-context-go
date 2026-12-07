package server

import (
	"net/http"

	"fmt"

	"billioncontext/internal/jsonkit"
	"billioncontext/internal/wire/anthropic"
)

// anthropicLane owns the Anthropic wire: it renders the wire messages, encodes
// and posts the body, decodes one message and relays it. The round loop, the ACP
// interception and the overflow fold are shared.
type anthropicLane struct {
	s             *Server
	req           *anthropic.AnthropicRequestBody
	rawBody       map[string]jsonkit.RawMessage
	systemOut     jsonkit.RawMessage
	cacheControls map[string]jsonkit.RawMessage
	tools         []jsonkit.RawMessage
	messages      []anthropic.AnthropicWireMessage
	last          upstreamMessage
	// streaming state
	nextLocal   int
	lastRound   anthropicStreamRound
	lastUsage   jsonkit.RawMessage
	totalOutput int64
}

func (l *anthropicLane) name() string { return "anthropic" }

func (l *anthropicLane) Streams() bool {
	return l.req.Stream != nil && *l.req.Stream
}

func (l *anthropicLane) Stream(w http.ResponseWriter, r *http.Request, turn *preparedTurn) {
	l.s.serveStreamLoop(w, r, l, l, turn)
}

// StreamBody encodes the current view as a streaming request.
func (l *anthropicLane) StreamBody(turn *preparedTurn) ([]byte, error) {
	return buildOutboundBodyStream(l.rawBody, l.systemOut, l.tools, l.messages)
}

// Open posts the streaming body upstream.
func (l *anthropicLane) Open(r *http.Request, body []byte) (*http.Response, error) {
	return l.s.postUpstream(r, body)
}

// Start writes the SSE response headers.
func (l *anthropicLane) Start(w http.ResponseWriter, r *http.Request) http.Flusher {
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Del("Content-Length")
	w.WriteHeader(http.StatusOK)
	flusher, _ := w.(http.Flusher)
	return flusher
}

// Round reads and relays one SSE round.
func (l *anthropicLane) Round(w http.ResponseWriter, flusher http.Flusher, resp *http.Response, turn *preparedTurn, first bool) streamRound {
	res := l.s.readAnthropicStreamRound(w, flusher, resp, l.s.acpMatcher(turn), first, &l.nextLocal)
	l.lastRound = res
	if len(res.usage) > 0 {
		l.s.recordUsage("anthropic", res.usage)
		l.lastUsage = res.usage
		l.totalOutput += usageOutputTokens(res.usage)
	}
	if res.aborted || !res.messageSeen {
		return streamRound{Stop: true}
	}
	if res.readErr != nil && res.finishRaw == nil {
		l.s.logf("[server] streaming upstream: %v", res.readErr)
		sseError(w, flusher, "api_error", "upstream stream ended before a finish reason")
		return streamRound{Stop: true}
	}
	acpOnly := len(res.acpCalls) > 0 && !res.clientTool
	return streamRound{Calls: res.acpCalls, ClientTool: res.clientTool, Done: !acpOnly}
}

// Finish emits the closing message_delta of a normal end.
func (l *anthropicLane) Finish(w http.ResponseWriter, flusher http.Flusher, turn *preparedTurn) {
	reason := l.lastRound.synthetic
	if l.lastRound.finishRaw != nil {
		var payload struct {
			Delta struct {
				StopReason string `json:"stop_reason"`
			} `json:"delta"`
		}
		_ = jsonkit.Unmarshal(l.lastRound.finishRaw, &payload)
		if payload.Delta.StopReason != "" {
			reason = payload.Delta.StopReason
		}
	}
	if reason == "" {
		reason = "end_turn"
	}
	emitMessageDelta(w, flusher, reason, withOutputTokens(l.lastUsage, l.totalOutput))
}

// FinishLimit emits the max-rounds fallback text.
func (l *anthropicLane) FinishLimit(w http.ResponseWriter, flusher http.Flusher, turn *preparedTurn) {
	text := fmt.Sprintf("The compression tool loop reached its %d-round limit; returning control to the client.", l.s.maxRounds)
	emitOneBlock(w, flusher, l.nextLocal, contentBlock{Type: "text", Text: text}, nil)
	l.nextLocal++
	emitMessageDelta(w, flusher, "end_turn", withOutputTokens(l.lastUsage, l.totalOutput))
}

// Fail emits an error frame and ends the stream.
func (l *anthropicLane) Fail(w http.ResponseWriter, flusher http.Flusher, message string) {
	sseError(w, flusher, "compression_loop_failed", message)
}

func (l *anthropicLane) Render(turn *preparedTurn) (*preparedTurn, error) {
	turn = l.s.refreshPreparedTurn(turn)
	l.messages = l.s.renderAnthropicMessages(turn, l.cacheControls)
	return turn, nil
}

func (l *anthropicLane) Body(turn *preparedTurn) ([]byte, error) {
	return buildOutboundBody(l.rawBody, l.systemOut, l.tools, l.messages)
}

func (l *anthropicLane) Release(body []byte) { anthropic.ReleaseRequestBody(body) }

func (l *anthropicLane) Post(r *http.Request, body []byte) (*http.Response, error) {
	return l.s.postUpstream(r, body)
}

func (l *anthropicLane) Decode(body []byte, match func(string) bool) (laneRound, error) {
	var message upstreamMessage
	if err := jsonkit.Unmarshal(body, &message); err != nil {
		return laneRound{}, err
	}
	l.last = message
	l.s.recordUsage("anthropic", message.Usage)
	return laneRound{
		Calls:      findACPCalls(message.Content, match),
		ClientTool: hasNonACPToolUse(message.Content, match),
	}, nil
}

func (l *anthropicLane) Strip(body []byte, match func(string) bool) []byte {
	if stripped, ok := stripProxyToolUse(l.last, match); ok {
		return stripped
	}
	return body
}

func (l *anthropicLane) Limit(turn *preparedTurn) ([]byte, error) {
	return jsonkit.Marshal(limitResponse(l.last, l.s.maxRounds))
}

func (l *anthropicLane) Relay(w http.ResponseWriter, status int, header http.Header, body []byte) {
	relayBytes(w, status, header, body)
}

func (l *anthropicLane) Emergency(w http.ResponseWriter, r *http.Request, turn *preparedTurn, failedChars, status int) {
	l.s.triggerAnthropicEmergency(w, r, turn, l.rawBody, l.req.System, l.cacheControls, failedChars, status)
}

func (l *anthropicLane) Fold(r *http.Request, turn *preparedTurn, failedChars int) (int, error) {
	return l.s.anthropicFold(r, turn, l.rawBody, l.systemOut, l.cacheControls, failedChars)
}

// Replay is a no-op: without a flat session there is nothing to fold, and the
// driver counts the round as a failure.
func (l *anthropicLane) Replay(turn *preparedTurn, calls []acpCall) (*preparedTurn, bool, error) {
	return turn, false, nil
}
