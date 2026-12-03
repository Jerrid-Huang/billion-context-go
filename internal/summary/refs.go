package summary

import (
	"regexp"
	"strconv"
	"strings"

	"billioncontext/internal/core"
	"billioncontext/internal/marker/inbound"
)

// SummaryHeader is the first line of every rendered summary.
const SummaryHeader = "[Compressed conversation section]"

// cleanMessages normalizes the request view: the rendered tag is cleared and
// the message's own stale tag is stripped, then the inbound raw stage runs
// (src/marker/engine.ts::stripRawStage). The ref ledger derives its numbering
// from this cleaned view, so the strip lives here and not at one call site.
func cleanMessages(source []core.CoreMessage) []core.CoreMessage {
	out, _ := cleanMessagesCounted(source)
	return out
}

func cleanMessagesCounted(source []core.CoreMessage) ([]core.CoreMessage, inbound.Stripped) {
	out := make([]core.CoreMessage, len(source))
	for i := range source {
		out[i] = source[i]
		out[i].ACPPrefix = ""
		body := stripAnyTag(source[i].TextBody())
		out[i].Text = &body
	}
	return inbound.StripInbound(out)
}

func stripAnyTag(text string) string {
	const open = "<acp "
	if !strings.HasPrefix(text, open) {
		return text
	}
	gt := strings.IndexByte(text[len(open):], '>')
	if gt < 0 {
		return text
	}
	start := len(open) + gt + 1
	if start >= len(text) || text[start] != 'm' {
		return text
	}
	close := strings.Index(text[start:], "</acp>")
	if close < 0 {
		return text
	}
	end := start + close + len("</acp>")
	if strings.HasPrefix(text[end:], "\n") {
		end++
	}
	return text[end:]
}

// refLabel renders a ref slot for model-facing text; a pinned message has no
// ref and is reported the way the kernel names it.
func refLabel(ref string) string {
	if ref == "" {
		return "BLOCKED"
	}
	return ref
}

var refPattern = regexp.MustCompile(`(?i)^m0*([0-9]{1,7})$`)

func parseRef(ref string) (int, bool) {
	m := refPattern.FindStringSubmatch(strings.TrimSpace(ref))
	if m == nil {
		return 0, false
	}
	n, err := strconv.Atoi(m[1])
	if err != nil || n < 0 || n > 9_999_999 {
		return 0, false
	}
	return n, true
}
