package server

import (
	"net/http"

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
}

func (l *anthropicLane) name() string { return "anthropic" }

func (l *anthropicLane) Streams() bool {
	return l.req.Stream != nil && *l.req.Stream
}

func (l *anthropicLane) Stream(w http.ResponseWriter, r *http.Request, turn *preparedTurn) {
	l.s.serveAnthropicStream(w, r, l.rawBody, l.systemOut, l.tools, l.messages, l.cacheControls, turn)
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
