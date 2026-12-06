package server

import (
	"billioncontext/internal/jsonkit"
	"context"
	"io"
	"net/http"
	"time"
	"unicode/utf8"

	"billioncontext/internal/wire/anthropic"
)

// acpFailureLimit is how many consecutive rounds may ask only for ACP work and
// apply none of it before the turn is failed. Three gives the model room to
// correct a bad range once or twice instead of spinning forever.
const acpFailureLimit = 3

// serveTurn runs the Anthropic lane. The compression plan is already applied to
// turn.Messages; this function renders it, forwards the request, and executes
// any ACP tool calls locally until the upstream stops asking for them.
//
// An intercepted call never becomes a tool_use/tool_result pair in the upstream
// conversation: the round is dropped, the ledger is mutated, and the next
// request is a fresh render of the same conversation. Only failures and read
// results the model must see ride the tail note.
func (s *Server) serveTurn(w http.ResponseWriter, r *http.Request, req *anthropic.AnthropicRequestBody, rawBody map[string]jsonkit.RawMessage, system string, cacheControls map[string]jsonkit.RawMessage, turn *preparedTurn) {
	if s.asyncEmergency && s.emergencyBusy(w, turn) {
		return
	}
	if s.beingCompressed(w, turn) {
		return
	}
	if s.asyncEmergency && (turn.overContext() || turn.overDirectEmergency()) {
		s.triggerAnthropicEmergency(w, r, turn, rawBody, req.System, cacheControls, emergencyFailedChars(turn), http.StatusRequestEntityTooLarge)
		return
	}
	match := s.acpMatcher(turn)
	messages := s.renderAnthropicMessages(turn, cacheControls)

	tools := req.Tools
	systemOut, err := prependSystemText(turn.System+SystemBoundaryNote, req.System)
	if err != nil {
		s.logf("[server] append system prompt: %v", err)
		writeError(w, http.StatusInternalServerError, "api_error", "failed to build outbound system prompt")
		return
	}
	if !turn.PluginMode {
		merged, err := s.outboundTools(req.Tools)
		if err != nil {
			s.logf("[server] build outbound tools: %v", err)
			writeError(w, http.StatusInternalServerError, "api_error", "failed to build outbound tools")
			return
		}
		tools = merged
	}
	// Injection is unconditional: the ACP surface rides the wire even when the
	// host registered nothing, so a model can always choose these tools.
	s.logf("[tools] scope=%s client=%d outbound=%d", turn.Scope, len(req.Tools), len(tools))

	if req.Stream != nil && *req.Stream {
		s.serveAnthropicStream(w, r, rawBody, systemOut, tools, messages, cacheControls, turn)
		return
	}

	var (
		finalBody   []byte
		finalStatus int
		finalHeader http.Header
	)
	var notes []string
	overflowAttempts := 0
	failedRounds := 0

	for round := 1; ; round++ {
		roundBody, err := buildOutboundBody(rawBody, systemOut, tools, messages)
		if err != nil {
			s.logf("[server] build outbound body: %v", err)
			writeError(w, http.StatusInternalServerError, "api_error", "failed to build outbound request")
			return
		}
		resp, err := s.postUpstream(r, roundBody)
		if err != nil {
			anthropic.ReleaseRequestBody(roundBody)
			s.logf("[server] upstream request: %v", err)
			s.writeUpstreamFailure(w, err)
			return
		}
		respBody, readErr := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		anthropic.ReleaseRequestBody(roundBody)
		if readErr != nil {
			s.logf("[server] read upstream response: %v", readErr)
			writeError(w, http.StatusBadGateway, "api_error", "failed to read upstream response")
			return
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			if s.asyncEmergency && emergencyStatus(resp.StatusCode, respBody) {
				s.triggerAnthropicEmergency(w, r, turn, rawBody, systemOut, cacheControls, utf8.RuneCount(roundBody), resp.StatusCode)
				return
			}
			if isContextOverflow(resp.StatusCode, respBody) && overflowAttempts < overflowRetryLimit {
				applied, oerr := s.anthropicFold(r, turn, rawBody, systemOut, cacheControls, utf8.RuneCount(roundBody))
				if oerr != nil {
					s.logf("[overflow] compress failed: %v", oerr)
				} else if applied > 0 {
					overflowAttempts++
					messages = s.renderAnthropicMessages(turn, cacheControls)
					notes = notes[:0]
					s.logf("[overflow] retry scope=%s round=%d attempts=%d body_chars=%d", turn.Scope, round, overflowAttempts, utf8.RuneCount(roundBody))
					continue
				}
			}
			relayBytes(w, resp.StatusCode, resp.Header, respBody)
			return
		}

		var message upstreamMessage
		if err := jsonkit.Unmarshal(respBody, &message); err != nil {
			s.logf("[server] decode upstream response: %v", err)
			writeError(w, http.StatusBadGateway, "api_error", "invalid upstream response")
			return
		}
		s.recordUsage("anthropic", message.Usage)
		calls := findACPCalls(message.Content, match)
		clientTool := hasNonACPToolUse(message.Content, match)
		// A round ends the turn when it carries a client-owned tool call or no
		// tool call at all. ACP calls may share that round: apply them before
		// the response is handed back, then strip them, because the host has no
		// executor for a call the proxy already ran.
		if clientTool && len(calls) > 0 {
			_, _ = s.applyFlatRound(turn, calls)
		}
		if clientTool || len(calls) == 0 {
			finalBody, finalStatus, finalHeader = respBody, resp.StatusCode, resp.Header
			if stripped, ok := stripProxyToolUse(message, match); ok {
				finalBody = stripped
			}
			break
		}
		if round >= s.maxRounds {
			message = limitResponse(message, s.maxRounds)
			encoded, err := jsonkit.Marshal(message)
			if err != nil {
				writeError(w, http.StatusInternalServerError, "api_error", "failed to encode loop-limit response")
				return
			}
			finalBody, finalStatus, finalHeader = encoded, http.StatusOK, resp.Header
			break
		}

		progress, roundNotes := s.applyFlatRound(turn, calls)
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
		turn = s.refreshPreparedTurn(turn)
		messages = s.renderAnthropicMessages(turn, cacheControls)
	}

	relayBytes(w, finalStatus, finalHeader, finalBody)
}

// applyFlatRound resolves one ACP round against the turn's session and returns
// how many calls applied plus the notes the next request must carry. It never
// writes a tool result: the mutation is visible in the re-rendered view.
func (s *Server) applyFlatRound(turn *preparedTurn, calls []acpCall) (bool, []string) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	outcomes := s.applyFlatCalls(ctx, turn.Flat, turn.Lane, calls)
	applied := 0
	progress := false
	notes := make([]string, 0, len(outcomes))
	for i, outcome := range outcomes {
		if outcome.Applied {
			applied++
		}
		if outcome.Progress {
			progress = true
		}
		if outcome.Failure != "" {
			notes = append(notes, "[ACP "+callName(calls, i)+" rejected: "+outcome.Failure+"]")
		} else if outcome.Note != "" {
			notes = append(notes, outcome.Note)
		}
		s.logf("[loop] scope=%s tool=%s applied=%v failure=%q", turn.Scope, callName(calls, i), outcome.Applied, outcome.Failure)
	}
	return progress, notes
}

// acpGiveUpMessage is the failure a turn reports after acpFailureLimit rounds
// that applied no ACP call.
const acpGiveUpMessage = "the compression loop could not apply any tool call in three consecutive rounds; retry the request"

// callName returns the tool name of the i-th call, for logs and notes.
func callName(calls []acpCall, i int) string {
	if i < 0 || i >= len(calls) {
		return "tool"
	}
	return calls[i].Name
}

// stripProxyToolUse removes proxy-named tool_use blocks from a final assistant
// message so a host never sees a call it cannot execute. It reports whether
// anything was removed.
func stripProxyToolUse(message upstreamMessage, isACP func(string) bool) ([]byte, bool) {
	kept := make([]jsonkit.RawMessage, 0, len(message.Content))
	removed := false
	for _, raw := range message.Content {
		var block contentBlock
		if err := jsonkit.Unmarshal(raw, &block); err == nil && block.Type == "tool_use" && isACP(block.Name) {
			removed = true
			continue
		}
		kept = append(kept, raw)
	}
	if !removed {
		return nil, false
	}
	message.Content = kept
	encoded, err := jsonkit.Marshal(message)
	if err != nil {
		return nil, false
	}
	return encoded, true
}
