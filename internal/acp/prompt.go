package acp

import "strings"

// The two ACP TAGS sentences the kernel swaps for hosts that enable message
// timestamps (kernel/src/compress-tools.ts FUNCTION_ACP_TAGS_DEFAULT vs
// FUNCTION_ACP_TAGS_TIMESTAMPED). The timestamped variant documents the time
// attribute and its ordering rule; the rest of the prompt is shared verbatim,
// so one string replacement reproduces the kernel byte-for-byte.
const (
	acpTagsSentenceDefault     = "Addressable user and tool-result messages in the conversation are annotated with a <acp tokens=\"2.1K\" type=\"tool:bash\">m00175</acp> tag showing its reference ID, approximate token size, and content type. Refs number compression units from m00000 in input order; a tool call and the result that answers it are one unit and share one ref, so a range naming that ref folds both; assistant messages keep their ordinal but are untagged for PTC compatibility, and bNN numbers the compressed summaries visible in this request, in order, and is recomputed for every request too. Refs are computed for every request and are not stored: the ledger keeps content hashes. Do not use mNNNNN to refer to a message inside a summary - the numbering is recomputed on every request and will not name the same message later; describe the message instead. Quoting a ref as part of quoted prose is fine, and the proxy neither adds nor strips these numbers. These tags are system metadata injected by the proxy. NEVER echo, repeat, or reference these XML tags in your responses - the tags must not appear in your output. Use only the ref ID (e.g. m00005) inside compress calls and bN inside decompress/delete calls, never the XML wrapper. The token size is approximate - treat it as a relative guide, not an exact count."
	acpTagsSentenceTimestamped = "Addressable user and tool-result messages in the conversation are annotated with a <acp tokens=\"2.1K\" type=\"tool:bash\" time=\"2026-10-30 09:02:11\">m00175</acp> tag showing its reference ID, approximate token size, content type, and local time of occurrence (yyyy-mm-dd hh:mm:ss). Ordering: smaller ref number = earlier message; smaller time = earlier message. Refs number compression units from m00000 in input order; a tool call and the result that answers it are one unit and share one ref, so a range naming that ref folds both; assistant messages keep their ordinal but are untagged for PTC compatibility, and bNN numbers the compressed summaries visible in this request, in order, and is recomputed for every request too. Refs are computed for every request and are not stored: the ledger keeps content hashes. Do not use mNNNNN to refer to a message inside a summary - the numbering is recomputed on every request and will not name the same message later; describe the message instead. Quoting a ref as part of quoted prose is fine, and the proxy neither adds nor strips these numbers. These tags are system metadata injected by the proxy. NEVER echo, repeat, or reference these XML tags in your responses - the tags must not appear in your output. Use only the ref ID (e.g. m00005) inside compress calls and bN inside decompress/delete calls, never the XML wrapper. The token size is approximate - treat it as a relative guide, not an exact count."
)

// promptBody is the embedded prompt without the file's trailing newline: the
// kernel's own prompt constant ends at the last sentence, and every appended
// note starts with its own blank line, so a kept newline would add one.
var promptBody = strings.TrimSuffix(SystemPrompt, "\n")

// timestampedPrompt is built once at package init. A missing literal panics:
// shipping a variant that silently lost the ordering rule would poison every
// summary the model writes, exactly like the kernel's module-init throw.
var timestampedPrompt = buildTimestampedPrompt()

// PromptFor returns the prompt for a host with message timestamps enabled
// (compress.messageTimestamps / BILI_MESSAGE_TIMESTAMPS, on by default).
func PromptFor(timestamps bool) string {
	if timestamps {
		return timestampedPrompt
	}
	return promptBody
}

func buildTimestampedPrompt() string {
	out := strings.ReplaceAll(promptBody, acpTagsSentenceDefault, acpTagsSentenceTimestamped)
	if out == promptBody {
		panic("acp: default ACP TAGS sentence missing from the embedded prompt")
	}
	return out
}
