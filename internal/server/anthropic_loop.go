package server

import (
	"billioncontext/internal/jsonkit"
	"context"
	"net/http"
	"time"

	"billioncontext/internal/wire/anthropic"
)

// acpFailureLimit is how many consecutive rounds may ask only for ACP work and
// apply none of it before the turn is failed. Three gives the model room to
// correct a bad range once or twice instead of spinning forever.
const acpFailureLimit = 3

// serveTurn runs the Anthropic lane. The compression plan is already committed to
// turn.Messages; this function renders it, forwards the request, and executes
// any ACP tool calls locally until the upstream stops asking for them.
//
// An intercepted call never becomes a tool_use/tool_result pair in the upstream
// conversation: the round is dropped, the ledger is mutated, and the next
// request is a fresh render of the same conversation. Only failures and read
// results the model must see ride the tail note.
func (s *Server) serveTurn(w http.ResponseWriter, r *http.Request, req *anthropic.AnthropicRequestBody, rawBody map[string]jsonkit.RawMessage, system string, cacheControls map[string]jsonkit.RawMessage, turn *preparedTurn) {
	systemOut, err := prependSystemText(turn.System+SystemBoundaryNote, req.System)
	if err != nil {
		s.logf("[server] append system prompt: %v", err)
		writeError(w, http.StatusInternalServerError, "api_error", "failed to build outbound system prompt")
		return
	}
	tools := req.Tools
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
	lane := &anthropicLane{s: s, req: req, rawBody: rawBody, systemOut: systemOut, cacheControls: cacheControls, tools: tools}
	rendered, rerr := lane.Render(turn)
	if rerr != nil {
		writeError(w, http.StatusInternalServerError, "api_error", "failed to render the request")
		return
	}
	turn = rendered
	s.serveTurnLoop(w, r, lane, turn)
}

// applyFlatRound resolves one ACP round against the turn's session and returns
// how many calls committed plus the notes the next request must carry. It never
// writes a tool result: the mutation is visible in the re-rendered view.
func (s *Server) applyFlatRound(turn *preparedTurn, calls []acpCall) (bool, []string) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	outcomes := s.applyFlatCalls(ctx, turn.Flat, turn.Lane, calls)
	committed := 0
	progress := false
	notes := make([]string, 0, len(outcomes))
	for i, outcome := range outcomes {
		if outcome.Committed {
			committed++
		}
		if outcome.Progress {
			progress = true
		}
		if outcome.Failure != "" {
			notes = append(notes, "[ACP "+callName(calls, i)+" rejected: "+outcome.Failure+"]")
		} else if outcome.Note != "" {
			notes = append(notes, outcome.Note)
		}
		s.logf("[loop] scope=%s tool=%s committed=%v failure=%q", turn.Scope, callName(calls, i), outcome.Committed, outcome.Failure)
	}
	return progress, notes
}

// acpGiveUpMessage is the failure a turn reports after acpFailureLimit rounds
// that committed no ACP call.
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
