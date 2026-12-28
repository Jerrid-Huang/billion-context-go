package server

import (
	"context"
	"errors"
	"io"
	"net/http"

	"billioncontext/internal/pipeline/protocol"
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

// laneWire is the protocol surface of the pipeline request path. A lane owns
// exactly the request body encode, the upstream post, the response decode and
// the client relay. Everything else - the guards, the round loop, the ACP
// interception, the failure accounting and the limit response - is shared by
// serveTurnLoop.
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
}

// logRenderedTurn records the rendered view summary: source and message counts,
// images, request byte limit, and ledger block coverage.
func (s *Server) logRenderedTurn(turn *preparedTurn) {
	if turn == nil {
		return
	}
	blocks := 0
	if turn.Pipeline != nil {
		blocks = len(turn.Pipeline.View.Blocks)
	}
	s.logf("[turn] scope=%s lane=%s protocol=%s blocks=%d matched=%d covered=%d",
		turn.Scope, turn.Lane, turn.Protocol, blocks, turn.MatchedBlocks, turn.CoveredMessages)
}

// serveTurnLoop is the one request driver: guards, rounds, ACP interception,
// failure accounting and the final relay. A lane never repeats it.
func (s *Server) serveTurnLoop(w http.ResponseWriter, r *http.Request, lane laneWire, turn *preparedTurn) {
	if turn != nil {
		turn.request = r
	}
	s.logRenderedTurn(turn)
	if lane.Streams() {
		lane.Stream(w, r, turn)
		return
	}
	match := s.acpMatcher(turn)
	var (
		finalBody   []byte
		finalStatus int
		finalHeader http.Header
	)
	failedRounds := 0
	overflowAttempts := 0
	for round := 1; ; round++ {
		body, err := lane.Body(turn)
		failedBodyLen := 0
		if err != nil {
			if errors.Is(err, protocol.ErrOutboundTooLarge) {
				failedBodyLen = pipelineMaxOutboundBytes + 1
			} else {
				s.logf("[server] build outbound body: %v", err)
				writeError(w, http.StatusInternalServerError, "api_error", "failed to build outbound request")
				return
			}
		} else {
			failedBodyLen = len(body)
		}
		if pipelineOutboundTooLarge(failedBodyLen) {
			if s.asyncEmergency {
				emergencyStart := timingNow()
				started := s.startPipelineEmergency(r, turn, failedBodyLen, "outbound body limit")
				recordEmergency(r, timingSince(emergencyStart))
				if !started {
					lane.Release(body)
					writeStart := timingNow()
					writeError(w, http.StatusRequestEntityTooLarge, "request_too_large", "outbound request exceeds 8 MiB and cannot be compressed")
					recordWrite(r, timingSince(writeStart))
					return
				}
				lane.Release(body)
				writeStart := timingNow()
				writeEmergencyResponse(w, http.StatusServiceUnavailable, emergencyBusyAfter, "being_compressed", "beingCompressed: this conversation is being compressed; retry after 30 seconds")
				recordWrite(r, timingSince(writeStart))
				return
			}
			if overflowAttempts >= overflowRetryLimit {
				lane.Release(body)
				writeEmergencyResponse(w, http.StatusServiceUnavailable, emergencyBusyAfter, "being_compressed", "beingCompressed: this conversation is being compressed; retry after 30 seconds")
				return
			}
			emergencyStart := timingNow()
			committed, foldErr := s.runSyncPipelineEmergency(r, turn, failedBodyLen)
			recordEmergency(r, timingSince(emergencyStart))
			if foldErr != nil {
				s.logf("[overflow] compress failed: %v", foldErr)
			}
			lane.Release(body)
			if committed == 0 {
				writeEmergencyResponse(w, http.StatusServiceUnavailable, emergencyBusyAfter, "being_compressed", "beingCompressed: this conversation is being compressed; retry after 30 seconds")
				return
			}
			overflowAttempts++
			rendered, rerr := s.pipelineRender(turn)
			if rerr != nil {
				s.logf("[server] re-render after outbound-limit fold: %v", rerr)
				writeError(w, http.StatusInternalServerError, "api_error", "failed to re-render the request")
				return
			}
			turn = rendered
			continue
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
		failedChars := len(body)
		lane.Release(body)
		if readErr != nil {
			s.logf("[server] read upstream response: %v", readErr)
			writeError(w, http.StatusBadGateway, "api_error", "failed to read upstream response")
			return
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			if s.maybeStartPipelineEmergency(r, turn, resp.StatusCode, respBody, failedChars) {
				writeEmergencyResponse(w, http.StatusServiceUnavailable, emergencyBusyAfter, "being_compressed", "beingCompressed: this conversation is being compressed; retry after 30 seconds")
				return
			}
			if !s.asyncEmergency && resp.StatusCode != http.StatusTooManyRequests && isContextOverflow(resp.StatusCode, respBody) && overflowAttempts < overflowRetryLimit {
				committed, foldErr := s.runSyncPipelineEmergency(r, turn, failedChars)
				if foldErr != nil {
					s.logf("[overflow] compress failed: %v", foldErr)
				} else if committed > 0 {
					overflowAttempts++
					rendered, rerr := s.pipelineRender(turn)
					if rerr != nil {
						s.logf("[server] re-render after fold: %v", rerr)
						writeError(w, http.StatusInternalServerError, "api_error", "failed to re-render the request")
						return
					}
					turn = rendered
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
		if rnd.ClientTool || len(rnd.Calls) == 0 {
			if rnd.ClientTool && len(rnd.Calls) > 0 && turn != nil && turn.Pipeline != nil {
				if stripped := lane.Strip(respBody, match); stripped != nil {
					rnd.Body = stripped
				}
			}
			s.finishPipelineTurn(turn)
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
			s.finishPipelineTurn(turn)
			finalBody, finalStatus, finalHeader = limit, http.StatusOK, resp.Header
			break
		}
		if turn == nil || turn.Pipeline == nil {
			s.logf("[loop] scope=%s round=%d missing pipeline session", turnScope(turn), round)
			writeError(w, http.StatusInternalServerError, "api_error", "request has no pipeline session")
			return
		}
		progress, _ := s.applyPipelineRound(turn, rnd.Calls)
		if !progress {
			failedRounds++
		} else {
			failedRounds = 0
		}
		if failedRounds >= acpFailureLimit {
			s.logf("[loop] scope=%s round=%d gave up after %d rounds without an committed call", turn.Scope, round, failedRounds)
			writeError(w, http.StatusInternalServerError, "compression_loop_failed", acpGiveUpMessage)
			return
		}
		rendered, rerr := lane.Render(turn)
		if rerr != nil {
			s.logf("[server] re-render after round: %v", rerr)
			writeError(w, http.StatusInternalServerError, "api_error", "failed to re-render the request")
			return
		}
		turn = rendered
	}
	lane.Relay(w, finalStatus, finalHeader, finalBody)
}

func turnScope(turn *preparedTurn) string {
	if turn == nil {
		return ""
	}
	return turn.Scope
}

// streamRound is one upstream round of a streaming lane, reduced to what the
// shared driver needs.
type streamRound struct {
	// Calls are the proxy-owned tool calls the model asked for.
	Calls []acpCall
	// ClientTool reports that the round also ends a client-visible tool turn.
	ClientTool bool
	// Done means the model ended its turn: the driver emits the closing frames
	// and stops.
	Done bool
	// Stop means the driver must return without writing anything else (the
	// client went away, or the lane already wrote an error frame).
	Stop bool
	// Err is a non-empty message when the upstream stream failed after start;
	// the driver writes the lane's error frame and ends the stream.
	Err string
	// ErrBody is the raw upstream error payload for an HTTP 200 in-band error.
	ErrBody []byte
}

// streamClientDisconnected reports whether a stream read failure was caused by
// the downstream client going away, in which case the driver must stop without
// writing an error frame.
func streamClientDisconnected(resp *http.Response, readErr error) bool {
	if errors.Is(readErr, context.Canceled) {
		return true
	}
	if resp != nil && resp.Request != nil && resp.Request.Context().Err() != nil {
		return true
	}
	return false
}

// streamLane is the streaming half of a lane: post the stream body, read and
// relay one round, and emit the closing frames. The driver owns the rounds, the
// ACP interception, the failure accounting and the limits.
type streamLane interface {
	// StreamBody encodes the current view with stream=true.
	StreamBody(turn *preparedTurn) ([]byte, error)
	// Open posts the body and returns the SSE response.
	Open(r *http.Request, body []byte) (*http.Response, error)
	// Start writes the response headers and any opening frame, and returns the
	// flusher the lane wants the driver to pass back.
	Start(w http.ResponseWriter, r *http.Request) http.Flusher
	// Round reads one SSE round, relays its visible content and reports it.
	Round(w http.ResponseWriter, flusher http.Flusher, resp *http.Response, turn *preparedTurn, first bool) streamRound
	// Finish emits the closing frames of a normal end.
	Finish(w http.ResponseWriter, flusher http.Flusher, turn *preparedTurn)
	// FinishLimit emits the max-rounds fallback.
	FinishLimit(w http.ResponseWriter, flusher http.Flusher, turn *preparedTurn)
	// Fail emits an error frame and ends the stream.
	Fail(w http.ResponseWriter, flusher http.Flusher, message string)
}

// serveStreamLoop is the one streaming driver: guards, rounds, ACP
// interception, accounting and limits. A lane only posts the body, reads and
// relays one round and writes the closing frames.
func (s *Server) serveStreamLoop(w http.ResponseWriter, r *http.Request, lane laneWire, stream streamLane, turn *preparedTurn) {
	var (
		started bool
		err     error
	)
	flusher, _ := w.(http.Flusher)
	failedRounds := 0
	overflowAttempts := 0
	for round := 1; ; round++ {
		body, buildErr := stream.StreamBody(turn)
		failedBodyLen := 0
		if buildErr != nil {
			if errors.Is(buildErr, protocol.ErrOutboundTooLarge) {
				failedBodyLen = pipelineMaxOutboundBytes + 1
			} else {
				s.logf("[server] build streaming outbound body: %v", buildErr)
				if started {
					stream.Fail(w, flusher, "failed to build outbound request")
				} else {
					writeError(w, http.StatusInternalServerError, "api_error", "failed to build outbound request")
				}
				return
			}
		} else {
			failedBodyLen = len(body)
		}
		if pipelineOutboundTooLarge(failedBodyLen) {
			if s.asyncEmergency {
				handled := s.startPipelineEmergency(r, turn, failedBodyLen, "outbound body limit")
				lane.Release(body)
				if started {
					stream.Fail(w, flusher, "beingCompressed: this conversation is being compressed; retry after 30 seconds")
				} else if handled {
					writeEmergencyResponse(w, http.StatusServiceUnavailable, emergencyBusyAfter, "being_compressed", "beingCompressed: this conversation is being compressed; retry after 30 seconds")
				} else {
					writeError(w, http.StatusRequestEntityTooLarge, "request_too_large", "outbound request exceeds 8 MiB and cannot be compressed")
				}
				return
			}
			if overflowAttempts >= overflowRetryLimit {
				lane.Release(body)
				if started {
					stream.Fail(w, flusher, "beingCompressed: this conversation is being compressed; retry after 30 seconds")
				} else {
					writeEmergencyResponse(w, http.StatusServiceUnavailable, emergencyBusyAfter, "being_compressed", "beingCompressed: this conversation is being compressed; retry after 30 seconds")
				}
				return
			}
			committed, foldErr := s.runSyncPipelineEmergency(r, turn, failedBodyLen)
			if foldErr != nil {
				s.logf("[overflow] compress failed: %v", foldErr)
			}
			lane.Release(body)
			if committed == 0 {
				if started {
					stream.Fail(w, flusher, "beingCompressed: this conversation is being compressed; retry after 30 seconds")
				} else {
					writeEmergencyResponse(w, http.StatusServiceUnavailable, emergencyBusyAfter, "being_compressed", "beingCompressed: this conversation is being compressed; retry after 30 seconds")
				}
				return
			}
			overflowAttempts++
			rendered, rerr := s.pipelineRender(turn)
			if rerr != nil {
				s.logf("[server] re-render after outbound-limit fold: %v", rerr)
				if started {
					stream.Fail(w, flusher, "the compression loop could not render the compressed request")
				} else {
					writeError(w, http.StatusInternalServerError, "api_error", "failed to re-render the request")
				}
				return
			}
			turn = rendered
			continue
		}
		resp, postErr := stream.Open(r, body)
		failedChars := len(body)
		lane.Release(body)
		if postErr != nil {
			s.logf("[server] streaming upstream request: %v", postErr)
			if started {
				stream.Fail(w, flusher, "upstream request failed")
			} else {
				s.writeUpstreamFailure(w, postErr)
			}
			return
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			errBody, _ := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			startedEmergency := s.maybeStartPipelineEmergency(r, turn, resp.StatusCode, errBody, failedChars)
			if started {
				stream.Fail(w, flusher, "upstream request failed")
				return
			} else if startedEmergency {
				writeEmergencyResponse(w, http.StatusServiceUnavailable, emergencyBusyAfter, "being_compressed", "beingCompressed: this conversation is being compressed; retry after 30 seconds")
				return
			}
			if !started && !s.asyncEmergency && resp.StatusCode != http.StatusTooManyRequests && isContextOverflow(resp.StatusCode, errBody) && overflowAttempts < overflowRetryLimit {
				committed, foldErr := s.runSyncPipelineEmergency(r, turn, failedChars)
				if foldErr != nil {
					s.logf("[overflow] compress failed: %v", foldErr)
				} else if committed > 0 {
					overflowAttempts++
					rendered, rerr := s.pipelineRender(turn)
					if rerr != nil {
						s.logf("[server] re-render after fold: %v", rerr)
						writeError(w, http.StatusInternalServerError, "api_error", "failed to re-render the request")
						return
					}
					turn = rendered
					continue
				}
			}
			lane.Relay(w, resp.StatusCode, resp.Header, errBody)
			return
		}
		if !started {
			flusher = stream.Start(w, r)
			started = true
		}
		rnd := stream.Round(w, flusher, resp, turn, round == 1)
		_ = resp.Body.Close()
		if rnd.Stop {
			return
		}
		if len(rnd.ErrBody) > 0 {
			if s.maybeStartPipelineEmergency(r, turn, http.StatusOK, rnd.ErrBody, failedChars) {
				stream.Fail(w, flusher, "beingCompressed: this conversation is being compressed; retry after 30 seconds")
				return
			}
			if !s.asyncEmergency && isContextOverflow(http.StatusOK, rnd.ErrBody) && overflowAttempts < overflowRetryLimit {
				committed, foldErr := s.runSyncPipelineEmergency(r, turn, failedChars)
				if foldErr != nil {
					s.logf("[overflow] compress failed: %v", foldErr)
				} else if committed > 0 {
					overflowAttempts++
					rendered, rerr := s.pipelineRender(turn)
					if rerr != nil {
						s.logf("[server] re-render after fold: %v", rerr)
						stream.Fail(w, flusher, "the compression loop could not render the compressed request")
						return
					}
					turn = rendered
					continue
				}
			}
			message := upstreamErrorMessage(rnd.ErrBody)
			if message == "" {
				message = rnd.Err
			}
			if message == "" {
				message = "upstream stream error"
			}
			s.logf("[server] streaming upstream error: %s", message)
			stream.Fail(w, flusher, message)
			return
		}
		if rnd.Err != "" {
			s.logf("[server] streaming upstream: %s", rnd.Err)
			stream.Fail(w, flusher, rnd.Err)
			return
		}
		acpOnly := len(rnd.Calls) > 0 && !rnd.ClientTool
		if !acpOnly {
			s.finishPipelineTurn(turn)
			stream.Finish(w, flusher, turn)
			return
		}
		if round >= s.maxRounds {
			s.finishPipelineTurn(turn)
			stream.FinishLimit(w, flusher, turn)
			return
		}
		if turn == nil || turn.Pipeline == nil {
			stream.Fail(w, flusher, "the compression loop could not rebuild the request")
			return
		}
		progress, _ := s.applyPipelineRound(turn, rnd.Calls)
		if !progress {
			failedRounds++
		} else {
			failedRounds = 0
		}
		if failedRounds >= acpFailureLimit {
			stream.Fail(w, flusher, acpGiveUpMessage)
			return
		}
		turn, err = lane.Render(turn)
		if err != nil {
			s.logf("[compression] render failed: %v", err)
			stream.Fail(w, flusher, "the compression loop could not render the compressed request")
			return
		}
	}
}
