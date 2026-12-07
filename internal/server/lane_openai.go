package server

import (
	"fmt"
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
}

func (l *openAILane) name() string { return "openai" }

func (l *openAILane) Streams() bool { return l.streams }

func (l *openAILane) Stream(w http.ResponseWriter, r *http.Request, turn *preparedTurn) {
	l.s.serveOpenAIStream(w, r, l.req, l.rawBody, l.messages, l.tools, turn, l.system)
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
