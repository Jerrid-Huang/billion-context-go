package server

import (
	"net/http"

	"billioncontext/internal/jsonkit"
)

// foldGoogle binds the Gemini lane to the shared emergency loop.
func (s *Server) foldGoogle(r *http.Request, turn *preparedTurn, rawBody map[string]jsonkit.RawMessage, model, clientSystem, staticSystem string, failedBodyChars int) (int, error) {
	path := googleUpstreamPath(r.URL.Path)
	query := googleUpstreamQuery(r.URL.Query())
	return s.foldEmergency(r, turn, foldLane{
		name: "google",
		full: func(t *preparedTurn, start, maxCount int, feedback string) ([]byte, error) {
			return s.buildGoogleProbe(rawBody, t, model, clientSystem, staticSystem, start, maxCount, feedback)
		},
		window: func(t *preparedTurn, start, maxCount, budget int, feedback string) (int, []byte, error) {
			count, body := s.longestGoogleProbe(rawBody, t, model, clientSystem, staticSystem, start, maxCount, budget, feedback)
			return count, body, nil
		},
		post: func(req *http.Request, body []byte) (int, []byte, error) {
			return s.postProbeQuery(req, body, path, query)
		},
		answer: func(body []byte) (string, error) { return googleProbeText(body), nil },
	}, failedBodyChars)
}
