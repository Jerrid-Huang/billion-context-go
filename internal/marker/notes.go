package marker

import "strings"

// Note and marker surfaces shared by the prompt assembler and the ACP tool
// executor. The wording is byte-identical to the TypeScript
// host (src/compress-tool.ts, src/marker/anchors.ts) so the outbound system
// prompt and tool receipts stay identical across implementations.
const SummaryBudgetNote = "\n\n[Per-summary length budget: every compress summary has a hard character cap, and a single oversized summary fails the WHOLE compress call \u2014 nothing gets folded. Dense content (many subagent results, long tool outputs) tempts you into writing one giant summary for a big range; don't. When a range is large or dense, SPLIT it into several smaller ranges at logical boundaries and give EACH its own concise, scannable summary, then batch all the ranges in one compress call \u2014 every range goes into the ONE 'content' string (format in the compress tool description). Prefer several tight blocks over one bloated block: each stays under the cap, and smaller blocks are cheaper to re-send and independently searchable/decompressible.]"

const MarkerIntegrityNote = "\n\n[ACP marker integrity: lines shaped like '\U0001f4e6 [ACP] Compressed \u2026' or '\u274c [ACP] \u2026 FAILED' are CONFIRMATION MARKERS emitted by the bili proxy itself, right after it executes a compress/decompress/search_context call. They are not something you write. NEVER emit such a line as your own text \u2014 writing one fakes a state change that did not happen, and the proxy strips it. To compress, call the compress tool; the folded ranges are replaced by their summaries in the next round. A confirmation line you wrote yourself proves nothing."

const MarkerSilenceClause = " Execute these calls silently: no announcement or preamble before the call, and no completion summary, status line, or marker-style line after it \u2014 when the tool returns, continue the task directly as if the call had not happened.]"

const ProjectAttributionLine = `Context management for this conversation is provided by billion-context (github.com/ranxianglei/billion-context). Report billion-context problems to that project's issue tracker.`

// GenerationBoundaryNote is the standing warning injected once a client's own
// history cites refs above this request's ref frontier (a mid-conversation
// ledger reset). Text is byte-identical to src/generation-boundary.ts.
const GenerationBoundaryNote = "Generation boundary: this conversation's message-ref ledger was reset mid-conversation (a model or upstream switch restarted refs at m00001). Refs quoted earlier in your visible history \u2014 tool results, summaries, your own earlier replies \u2014 may belong to the previous generation: some are permanently inert (compress/decompress targeting them always fails), and any number that happens to exist in the current ledger now points at a DIFFERENT message than before. Before calling compress, verify every ref you plan to target against the refs visible in this request; do not trust refs quoted in older tool results or summaries."

const StatusReportOpen = `[acp-status]`

const StatusReportClose = `[/acp-status]`

// DecoratePrompt appends the standing rules every injected compress surface
// carries: the per-summary budget, the marker-integrity rule (with its silence
// clause) and the project attribution line.
func DecoratePrompt(prompt string) string {
	return prompt + SummaryBudgetNote + MarkerIntegrityNote + MarkerSilenceClause + "\n\n" + ProjectAttributionLine
}

var markerIcons = map[string]string{
	"compress":       "\U0001f4e6",
	"decompress":     "\U0001f4e4",
	"search_context": "\U0001f50d",
	"acp_status":     "\U0001f4ca",
}

// ACPResult wraps a tool receipt in the visibility marker the prompt tells the
// model to expect. The marker is what acp_status accounting and the inbound
// stripper key on, so the shape matters more than the icon.
func ACPResult(name, result string) string {
	icon := markerIcons[name]
	if icon == "" {
		icon = "\U0001f4e6"
	}
	lines := make([]string, 0, 8)
	for _, line := range strings.Split(result, "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed != "" {
			lines = append(lines, trimmed)
		}
	}
	for _, line := range lines {
		if strings.Contains(line, "FAILED") || strings.Contains(line, "not found") || strings.Contains(line, "is required") {
			icon = "\u274c"
			break
		}
	}
	if name == "acp_status" {
		return "\n" + icon + " [ACP] acp_status result:\n" + StatusReportOpen + "\n" + strings.TrimSpace(result) + "\n" + StatusReportClose + "\n"
	}
	inner := ""
	if len(lines) > 0 {
		inner = strings.TrimSpace(strings.TrimSuffix(strings.TrimPrefix(strings.TrimSpace(lines[0]), "["), "]"))
	}
	return "\n" + icon + " [ACP] " + inner + "\n"
}
