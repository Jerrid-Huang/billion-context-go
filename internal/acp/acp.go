// Package acp defines the compression tool surface injected into every wire.
package acp

import _ "embed"

// Names lists every locally executed tool in declaration order. Proxy mode
// keeps the surface to the four tools the loop actually applies; status/cache
// reporting stays on HTTP endpoints, where it belongs to the operator rather
// than to the model's context.
var Names = []string{"compress", "decompress", "delete", "search_context"}

// IsTool reports whether name is executed by the proxy.
func IsTool(name string) bool {
	for _, candidate := range Names {
		if candidate == name {
			return true
		}
	}
	return false
}

var compressSchema = map[string]any{
	"type": "object",
	"properties": map[string]any{
		"content": map[string]any{
			"type":        "string",
			"description": "ONE plain string holding ALL ranges to compress \u2014 each block starts with its 'm00150\u2013m00220 optional topic' header line followed by that block's summary markdown (a valid JSON string: internal quotes \\\" and newlines \\n; a JSON-encoded array as that string is also accepted). Both endpoints are visible refs: mNNNNN for a unit, bN for a summary block. Batch multiple ranges into ONE call \u2014 do not split into one call per range.",
		},
	},
}

var decompressSchema = map[string]any{
	"type": "object",
	"properties": map[string]any{
		"blockId": map[string]any{
			"type":        "string",
			"description": "Block ID to decompress (e.g. b5)",
		},
		"toFile": map[string]any{
			"type":        "string",
			"description": "Optional: write content to file instead of context",
		},
		"full": map[string]any{
			"type":        "boolean",
			"description": "Restore all the way to original messages",
		},
		"imageRef": map[string]any{
			"type":        "string",
			"description": "Optional mNNNNN message ref whose IMAGE payload you want restored (an image that was stripped or folded away). Pass \"list\" to enumerate every image currently restorable. Restored images are written to host-readable files and their paths returned \u2014 open them with the read tool. Independent of blockId/range and of CCR.",
		},
	},
	"required": []any{"blockId"},
}

var deleteSchema = map[string]any{
	"type": "object",
	"properties": map[string]any{
		"blockId": map[string]any{
			"type":        "string",
			"description": "Block ID to delete permanently (e.g. b3, as shown in this request)",
		},
	},
	"required": []any{"blockId"},
}

var searchSchema = map[string]any{
	"type": "object",
	"properties": map[string]any{
		"query": map[string]any{"type": "string", "description": "Search query"},
		"limit": map[string]any{"type": "number", "description": "Max results (default 5)"},
	},
	"required": []any{"query"},
}

var cacheSchema = map[string]any{
	"type": "object",
	"properties": map[string]any{
		"detail": map[string]any{
			"type":        "string",
			"enum":        []any{"summary", "full"},
			"description": "\"summary\" (default): totals, verdicts, notable folds, anomalous requests only. \"full\": every retained fold and its line-item breakdown (most-recent window \u2014 the output states the cap).",
		},
	},
}

var statusSchema = map[string]any{
	"type": "object",
	"properties": map[string]any{
		"scope": map[string]any{
			"type":        "string",
			"description": `"uncompressed": history outside active blocks; "compressed": block ledger; omit = default overview`,
		},
		"view": map[string]any{
			"type":        "string",
			"description": `"messages" for a per-message listing; "ranges" is the default`,
		},
		"tool": map[string]any{
			"type":        "string",
			"description": `With view:"messages": only list results of this tool name`,
		},
		"sort": map[string]any{
			"type":        "string",
			"description": `With view:"messages": order by "size", "time", "tool", or "age"`,
		},
		"limit": map[string]any{
			"type":        "number",
			"description": "Max entries to list",
		},
		"archiveDetail": map[string]any{
			"type":        "boolean",
			"description": "List pre-compaction archived blocks per-id instead of grouped by reason",
		},
	},
}

// PTCBindingNote tells a code-mode host's model both calling conventions: from
// inside run_code via the generated SDK bindings, or directly on native hosts
// (kernel note verbatim; served by the plugin manifest).
const PTCBindingNote = " Calling convention: if this environment only allows `run_code` to be called directly (code-mode/PTC harness), call this tool from inside a run_code program via the harness's generated SDK; otherwise call it directly as a tool."

// PTCExemptNote tells a code-mode host's model that the ACP tools have no
// run_code SDK binding, so they must be called directly (kernel note verbatim).
const PTCExemptNote = " If a harness rule says only `run_code` may be called directly, this tool is the exception: it has no run_code SDK binding, so call it DIRECTLY as a normal tool call \u2014 the proxy executes it server-side."

// PTCProxyNote is the manifest-side convention for proxy mode: the host
// registers the schemas so the model's table has them, but only a direct call
// can be intercepted; a run_code SDK call reaches the host, whose forwarder
// (/__bili/plugin/tool) no longer exists in proxy mode.
const PTCProxyNote = " Calling convention: call this tool directly as a normal tool call \u2014 the proxy intercepts and executes it server-side before the host sees it. Do not call it from inside run_code: the host has no executor for it in proxy mode."

// ProjectURLNote names the project so problems land in its issue tracker.
const ProjectURLNote = " Context management is provided by billion-context \u2014 report billion-context problems at github.com/ranxianglei/billion-context/issues."

// NoteMode resolves the calling-convention note for one request: a client tool
// table carrying a code-mode omnibus tool (run_code / code_run) is
// code-mode-shaped, and its ACP entries need the exempt note.
func NoteMode(names []string) string {
	for _, name := range names {
		if name == "run_code" || name == "code_run" {
			return "exempt"
		}
	}
	return ""
}

// DescriptionFor is Description with the calling-convention notes appended for
// one request mode.
func DescriptionFor(name, mode string) string {
	text := Description(name)
	switch mode {
	case "binding":
		text += PTCBindingNote
	case "exempt":
		text += PTCExemptNote
	case "proxy":
		text += PTCProxyNote
	}
	if name == "compress" {
		text += ProjectURLNote
	}
	return text
}

// Description returns the model-facing description for a tool.
func Description(name string) string {
	switch name {
	case "compress":
		return "Replace consumed conversation ranges with self-contained summaries you write, identified by their refs. content = ONE plain string holding ALL ranges \u2014 each block starts with its 'm00150\u2013m00220 optional topic' header line followed by that block's summary (a valid JSON string \u2014 internal quotes \\\", newlines \\n; a JSON-encoded array as that string is also accepted for gateways that stringify arrays). Batch multiple ranges into ONE call \u2014 do not split into one call per range. A range starts and ends on visible refs: mNNNNN for a unit, bN for a summary block. A summary inside, or bounding, the range becomes a nested element of the new block. The newest visible element may never be folded. Use when content is genuinely consumed."
	case "decompress":
		return "Temporarily expands one block for the next upstream round only: its original messages are appended at the end of this request and the ledger is unchanged, so the block keeps folding in later requests. blockId is the bN shown in this request. Pass imageRef (an mNNNNN ref) to restore a stripped/folded image's original pixels to a file you open with the read tool; imageRef:\"list\" shows what is restorable."
	case "delete":
		return "Permanently removes one block from the ledger. Use only when its summary is wrong or useless: its units become inline again and that range never folds again. blockId is the bN shown in this request."
	case "search_context":
		return "Search the current round units (mNNNNN) and the compressed block summaries (bN) by keyword. Use BEFORE decompressing to find the right block."
	case "acp_status":
		return "Show context usage and compressible ranges. No args = overview; pass scope/view/tool/sort/limit/archiveDetail for targeted listings."
	case "acp_cache":
		return `Prompt-cache reconciliation: grand ledger (total input/cached/output, overall hit rate) with every request's miss split into new content / compression re-pay / upstream-ttl-or-client-rewrite (unattributed stable-prefix misses), plus per-fold economics (breakeven turns vs measured cadence). Defaults to a compact summary (totals + verdicts + anomalies only); pass detail="full" for every fold and its line-item breakdown. Read-only. Call when asked about cache hits, cache invalidation, or what compression costs.`
	}
	return ""
}

func schemaFor(name string) map[string]any {
	switch name {
	case "compress":
		return compressSchema
	case "decompress":
		return decompressSchema
	case "delete":
		return deleteSchema
	case "search_context":
		return searchSchema
	case "acp_status":
		return statusSchema
	case "acp_cache":
		return cacheSchema
	}
	return map[string]any{"type": "object"}
}

// Anthropic returns the Anthropic tool declarations.
func Anthropic() []any { return AnthropicFor("") }

// AnthropicFor returns the Anthropic declarations for one request mode.
func AnthropicFor(mode string) []any {
	out := make([]any, 0, len(Names))
	for _, name := range Names {
		out = append(out, map[string]any{"name": name, "description": DescriptionFor(name, mode), "input_schema": schemaFor(name)})
	}
	return out
}

// OpenAI returns the OpenAI Chat Completions tool declarations.
func OpenAI() []any { return OpenAIFor("") }

// OpenAIFor returns the OpenAI declarations for one request mode.
func OpenAIFor(mode string) []any {
	out := make([]any, 0, len(Names))
	for _, name := range Names {
		out = append(out, map[string]any{"type": "function", "function": map[string]any{"name": name, "description": DescriptionFor(name, mode), "parameters": schemaFor(name)}})
	}
	return out
}

// Responses returns the OpenAI Responses tool declarations.
func Responses() []any { return ResponsesFor("") }

// ResponsesFor returns the Responses declarations for one request mode.
func ResponsesFor(mode string) []any {
	out := make([]any, 0, len(Names))
	for _, name := range Names {
		out = append(out, map[string]any{"type": "function", "name": name, "description": DescriptionFor(name, mode), "parameters": schemaFor(name)})
	}
	return out
}

// Google returns the Gemini function declarations.
func Google() []any { return GoogleFor("") }

// GoogleFor returns the Gemini declarations for one request mode.
func GoogleFor(mode string) []any {
	out := make([]any, 0, len(Names))
	for _, name := range Names {
		out = append(out, map[string]any{"name": name, "description": DescriptionFor(name, mode), "parameters": schemaFor(name)})
	}
	return out
}

//go:embed system_prompt.txt
var SystemPrompt string

// Prompt returns the standing system section.
