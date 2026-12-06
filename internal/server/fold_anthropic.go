package server

import (
	"net/http"

	"billioncontext/internal/jsonkit"
)

// anthropicFold binds the Anthropic lane to the shared emergency loop: it only
// supplies the non-streaming probe request and the answer decoder.
func (s *Server) anthropicFold(r *http.Request, turn *preparedTurn, rawBody map[string]jsonkit.RawMessage, system jsonkit.RawMessage, cacheControls map[string]jsonkit.RawMessage, failedBodyChars int) (int, error) {
	return s.foldEmergency(r, turn, foldLane{
		name: "anthropic",
		full: func(t *preparedTurn, start, maxCount int, feedback string) ([]byte, error) {
			return s.buildAnthropicProbe(rawBody, t, start, maxCount, system, cacheControls, feedback)
		},
		window: func(t *preparedTurn, start, maxCount, budget int, feedback string) (int, []byte, error) {
			return s.longestAnthropicProbe(rawBody, t, start, maxCount, system, cacheControls, budget, feedback)
		},
		post: func(req *http.Request, body []byte) (int, []byte, error) {
			return s.postProbe(req, body, wirePath(req, messagesPath))
		},
		answer: anthropicProbeText,
	}, failedBodyChars)
}
