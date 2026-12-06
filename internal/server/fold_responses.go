package server

import (
	"net/http"

	"billioncontext/internal/jsonkit"
	"billioncontext/internal/wire/responses"
)

// foldResponses binds the Responses lane to the shared emergency loop.
func (s *Server) foldResponses(r *http.Request, turn *preparedTurn, rawBody map[string]jsonkit.RawMessage, projection responses.ResponsesProjection, failedBodyChars int) (int, error) {
	return s.foldEmergency(r, turn, foldLane{
		name: "responses",
		full: func(t *preparedTurn, start, maxCount int, feedback string) ([]byte, error) {
			return s.buildResponsesProbe(rawBody, t, projection, start, maxCount, feedback)
		},
		window: func(t *preparedTurn, start, maxCount, budget int, feedback string) (int, []byte, error) {
			return s.longestResponsesProbe(rawBody, t, projection, start, maxCount, budget, feedback)
		},
		post: func(req *http.Request, body []byte) (int, []byte, error) {
			return s.postProbe(req, body, wirePath(req, responsesUpstreamPath))
		},
		answer: responsesProbeText,
	}, failedBodyChars)
}
