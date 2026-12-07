package server

import (
	"io"
	"net/http"
	"unicode/utf8"
)

// laneRound is one decoded upstream round, wire-independent.
type laneRound struct {
	// Calls are the proxy-owned tool calls the model asked for.
	Calls []acpCall
	// ClientTool reports that the round ends a client-visible tool turn, so its
	// body must be relayed instead of folded.
	ClientTool bool
	// Body is the response body to relay for a client-visible round.
	Body []byte
}

// laneWire is the protocol surface of the request path. A lane owns exactly the
// request parse (its serveX entry), the view render, the body encode, the
// upstream post, the response decode and the client relay. Everything else -
// the guards, the round loop, the ACP interception, the overflow fold, the
// failure accounting and the limit response - is shared by serveTurnLoop.
type laneWire interface {
	name() string
	// Streams reports whether the client asked for a stream.
	Streams() bool
	// Stream runs the streaming lane (the relay has to happen inside the SSE
	// reader, so the lane still owns that loop for now).
	Stream(w http.ResponseWriter, r *http.Request, turn *preparedTurn)
	// Render refreshes the turn and rebuilds the outbound view from it; it
	// returns the refreshed turn the next round must post.
	Render(turn *preparedTurn) (*preparedTurn, error)
	// Body encodes the current view as the upstream request body.
	Body(turn *preparedTurn) ([]byte, error)
	// Release returns a body buffer to the lane pool.
	Release(body []byte)
	// Post sends the body upstream.
	Post(r *http.Request, body []byte) (*http.Response, error)
	// Decode turns one complete response into a round and records its usage.
	Decode(body []byte, match func(string) bool) (laneRound, error)
	// Strip removes the proxy-owned calls from a body that also ends a client
	// tool turn.
	Strip(body []byte, match func(string) bool) []byte
	// Limit builds the max-rounds fallback body.
	Limit(turn *preparedTurn) ([]byte, error)
	// Relay writes a response to the client.
	Relay(w http.ResponseWriter, status int, header http.Header, body []byte)
	// Emergency starts the asynchronous compression for this lane.
	Emergency(w http.ResponseWriter, r *http.Request, turn *preparedTurn, failedChars, status int)
	// Fold runs the lane's emergency fold synchronously.
	Fold(r *http.Request, turn *preparedTurn, failedChars int) (int, error)
	// Replay appends a tool round to a degraded (non-flat) view.
	Replay(turn *preparedTurn, calls []acpCall) (*preparedTurn, bool, error)
}

// serveTurnLoop is the one request driver: guards, rounds, ACP interception,
// overflow fold, failure accounting and the final relay. A lane never repeats
// it.
func (s *Server) serveTurnLoop(w http.ResponseWriter, r *http.Request, lane laneWire, turn *preparedTurn) {
	if s.asyncEmergency && s.emergencyBusy(w, turn) {
		return
	}
	if s.beingCompressed(w, turn) {
		return
	}
	if s.asyncEmergency && (turn.overContext() || turn.overDirectEmergency()) {
		lane.Emergency(w, r, turn, emergencyFailedChars(turn), http.StatusRequestEntityTooLarge)
		return
	}
	if lane.Streams() {
		lane.Stream(w, r, turn)
		return
	}
	match := s.acpMatcher(turn)
	var (
		finalBody   []byte
		finalStatus int
		finalHeader http.Header
		notes       []string
	)
	overflowAttempts := 0
	failedRounds := 0
	for round := 1; ; round++ {
		body, err := lane.Body(turn)
		if err != nil {
			s.logf("[server] build outbound body: %v", err)
			writeError(w, http.StatusInternalServerError, "api_error", "failed to build outbound request")
			return
		}
		resp, err := lane.Post(r, body)
		if err != nil {
			lane.Release(body)
			s.logf("[server] upstream request: %v", err)
			s.writeUpstreamFailure(w, err)
			return
		}
		respBody, readErr := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		failedChars := utf8.RuneCount(body)
		lane.Release(body)
		if readErr != nil {
			s.logf("[server] read upstream response: %v", readErr)
			writeError(w, http.StatusBadGateway, "api_error", "failed to read upstream response")
			return
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			if s.asyncEmergency && emergencyStatus(resp.StatusCode, respBody) {
				lane.Emergency(w, r, turn, failedChars, resp.StatusCode)
				return
			}
			if isContextOverflow(resp.StatusCode, respBody) && overflowAttempts < overflowRetryLimit {
				applied, oerr := lane.Fold(r, turn, failedChars)
				if oerr != nil {
					s.logf("[overflow] compress failed: %v", oerr)
				} else if applied > 0 {
					overflowAttempts++
					rendered, rerr := lane.Render(turn)
					if rerr != nil {
						s.logf("[server] re-render after fold: %v", rerr)
						writeError(w, http.StatusInternalServerError, "api_error", "failed to re-render the request")
						return
					}
					turn = rendered
					notes = notes[:0]
					s.logf("[overflow] retry scope=%s round=%d attempts=%d body_chars=%d", turn.Scope, round, overflowAttempts, failedChars)
					continue
				}
			}
			lane.Relay(w, resp.StatusCode, resp.Header, respBody)
			return
		}
		rnd, err := lane.Decode(respBody, match)
		if err != nil {
			s.logf("[server] decode upstream response: %v", err)
			writeError(w, http.StatusBadGateway, "api_error", "invalid upstream response")
			return
		}
		rnd.Body = respBody
		if turn.Flat != nil && rnd.ClientTool && len(rnd.Calls) > 0 {
			_, _ = s.applyFlatRound(turn, rnd.Calls)
			if stripped := lane.Strip(respBody, match); stripped != nil {
				rnd.Body = stripped
			}
		}
		if rnd.ClientTool || len(rnd.Calls) == 0 {
			finalBody, finalStatus, finalHeader = rnd.Body, resp.StatusCode, resp.Header
			break
		}
		if round >= s.maxRounds {
			limit, lerr := lane.Limit(turn)
			if lerr != nil {
				s.logf("[server] encode loop-limit response: %v", lerr)
				writeError(w, http.StatusInternalServerError, "api_error", "failed to encode loop-limit response")
				return
			}
			finalBody, finalStatus, finalHeader = limit, http.StatusOK, resp.Header
			break
		}
		if turn.Flat != nil {
			progress, roundNotes := s.applyFlatRound(turn, rnd.Calls)
			notes = roundNotes
			if !progress {
				failedRounds++
			} else {
				failedRounds = 0
			}
			if failedRounds >= acpFailureLimit {
				s.logf("[loop] scope=%s round=%d gave up after %d rounds without an applied call", turn.Scope, round, failedRounds)
				writeError(w, http.StatusInternalServerError, "compression_loop_failed", acpGiveUpMessage)
				return
			}
			turn.Notes = notes
			rendered, rerr := lane.Render(turn)
			if rerr != nil {
				s.logf("[server] re-render after round: %v", rerr)
				writeError(w, http.StatusInternalServerError, "api_error", "failed to re-render the request")
				return
			}
			turn = rendered
			continue
		}
		replayed, handled, rerr := lane.Replay(turn, rnd.Calls)
		if rerr != nil {
			s.logf("[server] replay tool round: %v", rerr)
			writeError(w, http.StatusInternalServerError, "api_error", "failed to replay the tool round")
			return
		}
		turn = replayed
		if !handled {
			failedRounds++
		} else {
			failedRounds = 0
		}
		if failedRounds >= acpFailureLimit {
			writeError(w, http.StatusInternalServerError, "compression_loop_failed", acpGiveUpMessage)
			return
		}
	}
	lane.Relay(w, finalStatus, finalHeader, finalBody)
}
