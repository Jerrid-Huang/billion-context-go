package server

import (
	"net/http"
	"strings"

	"billioncontext/internal/jsonkit"
	"billioncontext/internal/wire/google"
)

// googleLane is the Gemini binding of the shared turn driver: it parses nothing
// itself (ServeGoogle does that), and only renders the contents view, encodes
// and posts the body, decodes one response and relays it.
type googleLane struct {
	s             *Server
	rawBody       map[string]jsonkit.RawMessage
	model         string
	clientSystem  string
	staticSystem  string
	upstreamPath  string
	upstreamQuery string
	contents      []google.GoogleContent
	headLen       int
	streamed      bool
	last          *google.GoogleContent
	// streaming state
	writer     *googleStreamWriter
	lastStream googleStreamRound
}

func (l *googleLane) name() string  { return "google" }
func (l *googleLane) Streams() bool { return l.streamed }

func (l *googleLane) Stream(w http.ResponseWriter, r *http.Request, turn *preparedTurn) {
	l.upstreamPath = googleStreamUpstreamPath(l.upstreamPath)
	l.upstreamQuery = googleEnsureSSE(l.upstreamQuery)
	l.s.serveStreamLoop(w, r, l, l, turn)
}

// StreamBody encodes the current view as a streaming Gemini request.
func (l *googleLane) StreamBody(turn *preparedTurn) ([]byte, error) {
	return l.s.buildGoogleOutboundBody(l.rawBody, l.contents, l.clientSystem, l.staticSystem, turn.PluginMode)
}

// Open posts the streaming body upstream.
func (l *googleLane) Open(r *http.Request, body []byte) (*http.Response, error) {
	return l.s.postUpstreamPathQuery(r, body, l.upstreamPath, l.upstreamQuery)
}

// Start opens the array or SSE writer.
func (l *googleLane) Start(w http.ResponseWriter, r *http.Request) http.Flusher {
	l.writer = newGoogleStreamWriter(w, strings.EqualFold(r.URL.Query().Get("alt"), "sse"))
	l.writer.start()
	return l.writer.flusher
}

// Round reads and relays one Gemini round.
func (l *googleLane) Round(w http.ResponseWriter, flusher http.Flusher, resp *http.Response, turn *preparedTurn, first bool) streamRound {
	res := l.s.readGoogleStreamRound(l.writer, resp, l.s.acpMatcher(turn))
	l.lastStream = res
	l.s.recordGoogleUsage(res.tail)
	if res.compat || !res.seen {
		l.writer.end()
		return streamRound{Stop: true}
	}
	l.s.logf("[stream] google round calls=%d client_tool=%v tail_bytes=%d", len(res.calls), res.clientTool, len(res.tail))
	return streamRound{Calls: res.calls, ClientTool: res.clientTool}
}

// Finish writes the held tail frame and closes the stream.
func (l *googleLane) Finish(w http.ResponseWriter, flusher http.Flusher, turn *preparedTurn) {
	l.writer.frame(l.lastStream.tail)
	l.writer.end()
}

// FinishLimit writes the max-rounds fallback frame.
func (l *googleLane) FinishLimit(w http.ResponseWriter, flusher http.Flusher, turn *preparedTurn) {
	if limited, err := googleLimitResponse(l.s.maxRounds); err == nil {
		l.writer.frame(limited)
	}
	l.writer.end()
}

// Fail writes an error frame and closes the stream.
func (l *googleLane) Fail(w http.ResponseWriter, flusher http.Flusher, message string) {
	frame, _ := jsonkit.Marshal(map[string]any{"error": map[string]any{"code": 500, "message": message, "status": "INTERNAL"}})
	l.writer.frame(frame)
	l.writer.end()
}

func (l *googleLane) Render(turn *preparedTurn) (*preparedTurn, error) {
	turn = l.s.refreshPreparedTurn(turn)
	fresh := l.s.renderGoogleContents(turn, l.model)
	tail := l.contents[l.headLen:]
	l.contents = append(fresh, tail...)
	l.headLen = len(fresh)
	return turn, nil
}

func (l *googleLane) Body(turn *preparedTurn) ([]byte, error) {
	return l.s.buildGoogleOutboundBody(l.rawBody, l.contents, l.clientSystem, l.staticSystem, turn.PluginMode)
}

func (l *googleLane) Release([]byte) {}

func (l *googleLane) Post(r *http.Request, body []byte) (*http.Response, error) {
	return l.s.postUpstreamPathQuery(r, body, l.upstreamPath, l.upstreamQuery)
}

func (l *googleLane) Decode(body []byte, match func(string) bool) (laneRound, error) {
	l.s.recordGoogleUsage(body)
	content, calls, clientTool, err := l.s.inspectGoogleResponse(body, match)
	if err != nil {
		return laneRound{}, err
	}
	l.last = content
	return laneRound{Calls: calls, ClientTool: clientTool}, nil
}

func (l *googleLane) Strip(body []byte, match func(string) bool) []byte {
	return stripGoogleACPParts(body, match)
}

func (l *googleLane) Limit(turn *preparedTurn) ([]byte, error) {
	return googleLimitResponse(l.s.maxRounds)
}

func (l *googleLane) Relay(w http.ResponseWriter, status int, header http.Header, body []byte) {
	relayBytes(w, status, header, body)
}

func (l *googleLane) Emergency(w http.ResponseWriter, r *http.Request, turn *preparedTurn, failedChars, status int) {
	l.s.triggerGoogleEmergency(w, r, turn, l.rawBody, l.model, l.clientSystem, l.staticSystem, failedChars, status)
}

func (l *googleLane) Fold(r *http.Request, turn *preparedTurn, failedChars int) (int, error) {
	return l.s.foldGoogle(r, turn, l.rawBody, l.model, l.clientSystem, l.staticSystem, failedChars)
}

func (l *googleLane) Replay(turn *preparedTurn, calls []acpCall) (*preparedTurn, bool, error) {
	if l.last != nil {
		l.contents = append(l.contents, googleContentForReplay(l.last))
	}
	parts := make([]google.GooglePart, 0, len(calls))
	for _, call := range calls {
		text, _, image := l.s.executeTurnTool(call, turn)
		parts = append(parts, googleFunctionResponsePart(call.Name, text))
		if image != nil {
			parts = append(parts, googleImagePart(image))
		}
	}
	l.contents = append(l.contents, google.GoogleContent{
		Role:         googleStrPtr("user"),
		Parts:        parts,
		PartsPresent: true,
	})
	return turn, true, nil
}
