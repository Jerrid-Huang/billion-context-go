package server

import (
	"fmt"
	"io"
	"net/http"

	"billioncontext/internal/jsonkit"
	"billioncontext/internal/wire/openai"
)

// openAILane owns the OpenAI chat-completions wire: it renders the messages with
// their tool-exchange tail, encodes and posts the body, decodes one completion
// and relays it. The round loop, the ACP interception and the overflow fold are
// shared.
type openAILane struct {
	s        *Server
	req      *openai.OpenAIRequestBody
	rawBody  map[string]jsonkit.RawMessage
	system   string
	tools    []jsonkit.RawMessage
	messages []openai.OpenAIMessage
	headLen  int
	streams  bool
	last     openAIUpstreamResponse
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
	return openai.EncodeRequestBody(l.rawBody, l.messages, l.tools, true)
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
	if res.compat {
		return streamRound{Done: true}
	}
	if res.readErr != nil {
		l.s.logf("[stream] read: %v", res.readErr)
	}
	if !res.seen {
		return streamRound{Stop: true}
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
	_, _ = io.WriteString(w, "data: [DONE]\n\n")
	if flusher != nil {
		flusher.Flush()
	}
}

// FinishLimit emits the max-rounds fallback and closes the completion.
func (l *openAILane) FinishLimit(w http.ResponseWriter, flusher http.Flusher, turn *preparedTurn) {
	limitText := fmt.Sprintf("The compression tool loop reached its %d-round limit; returning control to the client.", l.s.maxRounds)
	openAIStreamSend(w, flusher, openAIChunk(l.header, map[string]any{"content": limitText}, nil))
	l.s.writeOpenAIStreamFinish(w, flusher, l.header, "stop", l.lastUsage)
	_, _ = io.WriteString(w, "data: [DONE]\n\n")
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
	l.messages, l.headLen, turn = l.s.rerenderOpenAIWithTail(turn, l.system, l.messages, l.headLen)
	return turn, nil
}

func (l *openAILane) Body(turn *preparedTurn) ([]byte, error) {
	return openai.EncodeRequestBody(l.rawBody, l.messages, l.tools, false)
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
	return openAILoopLimitBody(l.last, l.req.Model, text)
}

func (l *openAILane) Relay(w http.ResponseWriter, status int, header http.Header, body []byte) {
	relayBytes(w, status, header, body)
}

func (l *openAILane) Emergency(w http.ResponseWriter, r *http.Request, turn *preparedTurn, failedChars, status int) {
	l.s.triggerOpenAIEmergency(w, r, turn, l.rawBody, l.system, failedChars, status)
}

func (l *openAILane) Fold(r *http.Request, turn *preparedTurn, failedChars int) (int, error) {
	return l.s.foldOpenAI(r, turn, l.rawBody, l.system, failedChars)
}

// Replay appends a tool round to the degraded (non-flat) view, exactly as the
// old lane loop did: the assistant echo, one tool/function message per call and
// any image carrier, then a fresh head keeps the tail.
func (l *openAILane) Replay(turn *preparedTurn, calls []acpCall) (*preparedTurn, bool, error) {
	message := l.last.Choices[0].Message
	results := make([]string, 0, len(calls))
	images := make([]*toolImage, 0, len(calls))
	for _, call := range calls {
		text, _, image := l.s.executeTurnTool(call, turn)
		results = append(results, text)
		images = append(images, image)
	}
	l.messages = append(l.messages, openAIAssistantEcho(message))
	if len(message.ToolCalls) > 0 {
		for i, call := range message.ToolCalls {
			text := ""
			if i < len(results) {
				text = results[i]
			}
			l.messages = append(l.messages, openai.OpenAIMessage{
				Role:       "tool",
				ToolCallID: call.ID,
				Content:    openAIStringContent(text),
			})
		}
	} else if message.FunctionCall != nil {
		text := ""
		if len(results) > 0 {
			text = results[0]
		}
		l.messages = append(l.messages, openai.OpenAIMessage{
			Role:    "function",
			Name:    message.FunctionCall.Name,
			Content: openAIStringContent(text),
		})
	}
	for i, image := range images {
		if image != nil && i < len(results) {
			l.messages = append(l.messages, openAIImageCarrier(results[i], image))
		}
	}
	l.messages, l.headLen, turn = l.s.rerenderOpenAIWithTail(turn, l.system, l.messages, l.headLen)
	return turn, true, nil
}
