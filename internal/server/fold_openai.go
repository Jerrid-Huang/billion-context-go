package server

import (
	"net/http"

	"billioncontext/internal/jsonkit"
)

// foldOpenAI binds the OpenAI chat lane to the shared emergency loop: it only
// supplies the non-streaming probe request and the answer decoder.
func (s *Server) foldOpenAI(r *http.Request, turn *preparedTurn, rawBody map[string]jsonkit.RawMessage, systemText string, failedBodyChars int) (int, error) {
	return s.foldEmergency(r, turn, foldLane{
		name: "openai",
		full: func(t *preparedTurn, start, maxCount int, feedback string) ([]byte, error) {
			return s.buildOpenAIProbe(rawBody, t, start, maxCount, systemText, feedback)
		},
		window: func(t *preparedTurn, start, maxCount, budget int, feedback string) (int, []byte, error) {
			return s.longestOpenAIProbe(rawBody, t, start, maxCount, systemText, budget, feedback)
		},
		post: func(req *http.Request, body []byte) (int, []byte, error) {
			return s.postProbe(req, body, wirePath(req, openAIChatPath))
		},
		answer: openAIProbeText,
	}, failedBodyChars)
}
