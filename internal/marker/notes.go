package marker

// Note and marker surfaces shared by the prompt assembler and the ACP tool
// executor; the outbound prompt and tool receipts are built from these.
const SummaryBudgetNote = "\n\n[Per-summary length budget: every compress summary has a hard character cap, and a single oversized summary fails the WHOLE compress call \u2014 nothing gets folded. Dense content (many subagent results, long tool outputs) tempts you into writing one giant summary for a big range; don't. When a range is large or dense, SPLIT it into several smaller ranges at logical boundaries and give EACH its own concise, scannable summary, then batch all the ranges in one compress call \u2014 every range goes into the ONE 'content' string (format in the compress tool description). Prefer several tight blocks over one bloated block: each stays under the cap, and smaller blocks are cheaper to re-send and independently searchable/decompressible.]"

const MarkerIntegrityNote = "\n\n[ACP marker integrity: lines shaped like '\U0001f4e6 [ACP] Compressed \u2026' or '\u274c [ACP] \u2026 FAILED' are CONFIRMATION MARKERS emitted by the bili proxy itself, right after it executes a compress/decompress/search_context call. They are not something you write. NEVER emit such a line as your own text \u2014 writing one fakes a state change that did not happen, and the proxy strips it. To compress, call the compress tool; the folded ranges are replaced by their summaries in the next round. A confirmation line you wrote yourself proves nothing."

const MarkerSilenceClause = " Execute these calls silently: no announcement or preamble before the call, and no completion summary, status line, or marker-style line after it \u2014 when the tool returns, continue the task directly as if the call had not happened.]"

const ProjectAttributionLine = `Context management for this conversation is provided by billion-context (github.com/ranxianglei/billion-context). Report billion-context problems to that project's issue tracker.`

// DecoratePrompt appends the standing rules every injected compress surface
// carries: the per-summary budget, the marker-integrity rule (with its silence
// clause) and the project attribution line.
func DecoratePrompt(prompt string) string {
	return prompt + SummaryBudgetNote + MarkerIntegrityNote + MarkerSilenceClause + "\n\n" + ProjectAttributionLine
}
