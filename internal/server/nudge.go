package server

import (
	"fmt"
	"strings"
)

// The nudge restores the reference proxy's compression prompt: a short
// efficiency note, the philosophy and the foldability rule, all riding a
// trailing system message. It never lists suggested ranges: every interval before the newest
// visible unit is legal, so the model picks what the task no longer needs.
const compressionPhilosophy = "Compression Philosophy:\n- All compression serves the primary task, but be frugal.\n- Context capacity is precious. Save context by compressing consumed outputs, not by avoiding tools.\n- Compress by need, not by percentage.\n- Work from summaries, not raw tool outputs. All listed ranges (user prompts, tool outputs, code, logs, exploration, intermediate steps) should be compressed to summary format \u2014 the ONLY exceptions are protected content, content the current step is actively using, or critical content you cannot reconstruct."

const nudgeOneCallHint = "\U0001f4a1 If you compress, fold the ranges you keep in ONE call \u2014 ONE plain string holding every range, each block starting with its 'mNNNNN\u2013mNNNNN topic' header line (a valid JSON string: \\\" and \\n). Ranges the task still needs can wait \u2014 they reappear in later nudges."

// nudgeText renders the tail nudge for this turn, or "" when the view is under
// the target or has nothing foldable.
func (s *Server) nudgeText(turn *preparedTurn) string {
	if turn == nil || turn.Flat == nil || turn.TokenCount < contextUsageTargetTokens {
		return ""
	}
	view := turn.Flat.View()
	if len(view.RefAt) < 2 || len(view.Elements) < 2 {
		return ""
	}
	newest := fmt.Sprintf("m%05d", len(view.RefAt)-1)
	var b strings.Builder
	usage := ""
	if turn.ContextLimit > 0 {
		usage = fmt.Sprintf(" / %s tokens (%d%%)", formatTokenCount(turn.ContextLimit), turn.TokenCount*100/turn.ContextLimit)
	}
	fmt.Fprintf(&b, "[Context usage: ~%s%s. Target: keep the input under ~%s tokens.]\n\n",
		formatTokenCount(turn.TokenCount), usage, formatTokenCount(contextUsageTargetTokens))
	b.WriteString("This is an efficiency nudge to compress early and keep context lean \u2014 not an overflow warning. A separate, stronger alert will appear if the context is actually full.\n\n")
	b.WriteString(compressionPhilosophy)
	b.WriteString("\n\nFoldable: any interval of the visible conversation is foldable \u2014 from any mNNNNN unit to any later mNNNNN unit, and a bNN summary may be an endpoint too. The newest visible unit (")
	b.WriteString(newest)
	b.WriteString(") is the current turn and cannot be folded. Fold one interval or several in the same call, whatever the task no longer needs.\n\n")
	b.WriteString(nudgeOneCallHint)
	return b.String()
}
