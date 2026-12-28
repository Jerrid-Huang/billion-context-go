package server

import (
	"fmt"
	"io"
	"net/http"

	"billioncontext/internal/jsonkit"
)

// openAILane owns the OpenAI chat-completions wire response path for the
// pipeline session: it encodes and posts the rendered body, decodes one
// completion and relays it. The round loop, the ACP interception and the
// failure accounting are shared.
type openAILane struct {
	s       *Server
	model   string
	streams bool
	last    openAIUpstreamResponse
	// streaming state
	header        openAIStreamHeader
	nextToolIndex int
	lastFinish    string
	lastUsage     jsonkit.RawMessage
	compat        bool
}

func (l *openAILane) name() string { return "openai" }

func (l *openAILane) Streams() bool { return l.streams }

func (l *openAILane) Stream(w http.ResponseWriter, r *http.Request, turn *preparedTurn) {
	l.s.serveStreamLoop(w, r, l, l, turn)
}

// StreamBody encodes the current view as a streaming completion request.
func (l *openAILane) StreamBody(turn *preparedTurn) ([]byte, error) {
	return l.s.pipelinePrepareBody(turn)
}

// Open posts the streaming body upstream.
func (l *openAILane) Open(r *http.Request, body []byte) (*http.Response, error) {
	return l.s.postUpstreamPath(r, body, wirePath(r, openAIChatPath))
}

// Start writes the SSE response headers.
func (l *openAILane) Start(w http.ResponseWriter, r *http.Request) http.Flusher {
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Del("Content-Length")
	w.WriteHeader(http.StatusOK)
	flusher, _ := w.(http.Flusher)
	return flusher
}

// Round reads and relays one chunked round.
func (l *openAILane) Round(w http.ResponseWriter, flusher http.Flusher, resp *http.Response, turn *preparedTurn, first bool) streamRound {
	res := l.s.readOpenAIStreamRound(w, flusher, resp, l.s.acpMatcher(turn), &l.header, first, &l.nextToolIndex)
	if len(res.usage) > 0 {
		l.s.recordUsage("openai", res.usage)
		l.lastUsage = res.usage
	}
	l.lastFinish = res.finish
	l.compat = res.compat
	if len(res.errBody) > 0 {
		return streamRound{ErrBody: res.errBody, Err: "upstream stream error"}
	}
	if res.compat {
		return streamRound{Done: true}
	}
	if res.readErr != nil {
		l.s.logf("[stream] read: %v", res.readErr)
		if streamClientDisconnected(resp, res.readErr) {
			return streamRound{Stop: true}
		}
		return streamRound{Err: "failed to read upstream stream"}
	}
	if !res.seen {
		if streamClientDisconnected(resp, nil) {
			return streamRound{Stop: true}
		}
		return streamRound{Err: "upstream stream ended before any content"}
	}
	if l.header.id == "" {
		l.header.id = fmt.Sprintf("chatcmpl-%d", l.header.created)
	}
	callNames := make([]string, 0, len(res.ordered))
	for _, call := range res.ordered {
		callNames = append(callNames, call.Function.Name)
	}
	acpNames := make([]string, 0, len(res.acpCalls))
	for _, call := range res.acpCalls {
		acpNames = append(acpNames, call.Name)
	}
	l.s.logf("[stream] calls=%d call_names=%v acp_calls=%d acp_names=%v client_tool=%v finish=%q", len(res.ordered), callNames, len(res.acpCalls), acpNames, res.clientTool, res.finish)
	acpOnly := len(res.acpCalls) > 0 && !res.clientTool
	return streamRound{Calls: res.acpCalls, ClientTool: res.clientTool, Done: !acpOnly}
}

// Finish emits the closing chunk and the [DONE] sentinel.
func (l *openAILane) Finish(w http.ResponseWriter, flusher http.Flusher, turn *preparedTurn) {
	if !l.compat {
		l.s.writeOpenAIStreamFinish(w, flusher, l.header, l.lastFinish, l.lastUsage)
	}
	if flusher != nil {
		flusher.Flush()
	}
}

// FinishLimit emits the max-rounds fallback and closes the completion.
func (l *openAILane) FinishLimit(w http.ResponseWriter, flusher http.Flusher, turn *preparedTurn) {
	limitText := fmt.Sprintf("The compression tool loop reached its %d-round limit; returning control to the client.", l.s.maxRounds)
	openAIStreamSend(w, flusher, openAIChunk(l.header, map[string]any{"content": limitText}, nil))
	l.s.writeOpenAIStreamFinish(w, flusher, l.header, "stop", l.lastUsage)
	if flusher != nil {
		flusher.Flush()
	}
}

// Fail emits an error chunk and closes the completion.
func (l *openAILane) Fail(w http.ResponseWriter, flusher http.Flusher, message string) {
	payload, _ := jsonkit.Marshal(map[string]any{"error": map[string]any{"type": "compression_loop_failed", "message": message}})
	openAIStreamSendRaw(w, flusher, payload)
	_, _ = io.WriteString(w, "data: [DONE]\n\n")
	if flusher != nil {
		flusher.Flush()
	}
}

func (l *openAILane) Render(turn *preparedTurn) (*preparedTurn, error) {
	return l.s.pipelineRematchRender(turn)
}

func (l *openAILane) Body(turn *preparedTurn) ([]byte, error) {
	return l.s.pipelinePrepareBody(turn)
}

func (l *openAILane) Release(body []byte) {}

func (l *openAILane) Post(r *http.Request, body []byte) (*http.Response, error) {
	return l.s.postUpstreamPath(r, body, wirePath(r, openAIChatPath))
}

func (l *openAILane) Decode(body []byte, match func(string) bool) (laneRound, error) {
	if err := jsonkit.Unmarshal(body, &l.last); err != nil {
		return laneRound{}, err
	}
	if len(l.last.Choices) == 0 {
		return laneRound{}, fmt.Errorf("openai response has no choices")
	}
	l.s.recordUsage("openai", l.last.Usage)
	calls, clientTool := openAIToolCallSplit(l.last.Choices[0].Message, match)
	return laneRound{Calls: calls, ClientTool: clientTool}, nil
}

func (l *openAILane) Strip(body []byte, match func(string) bool) []byte {
	return stripOpenAIAcpToolCalls(body, match)
}

func (l *openAILane) Limit(turn *preparedTurn) ([]byte, error) {
	text := fmt.Sprintf("The compression loop reached its %d-round limit before the model stopped requesting ACP tools. No further tool calls were executed; the conversation state has been saved. Continue with your current task.", l.s.maxRounds)
	return openAILoopLimitBody(l.last, l.model, text)
}

func (l *openAILane) Relay(w http.ResponseWriter, status int, header http.Header, body []byte) {
	relayBytes(w, status, header, body)
}
