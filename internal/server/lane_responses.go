package server

import (
	"net/http"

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
}

func (l *responsesLane) name() string  { return "responses" }
func (l *responsesLane) Streams() bool { return l.streamed }

func (l *responsesLane) Stream(w http.ResponseWriter, r *http.Request, turn *preparedTurn) {
	l.s.serveResponsesStream(w, r, l.rawBody, l.tools, turn, l.projection, l.items)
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
