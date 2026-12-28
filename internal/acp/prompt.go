package acp

import "strings"

// The two ACP TAGS sentences for hosts with and without message timestamps.
// The timestamped variant documents the time attribute and its ordering rule;
// the rest of the prompt is shared verbatim, so one string replacement swaps
// the sentence in the embedded system prompt.
const (
	acpTagsSentenceDefault     = "Addressable user and tool-result messages in the conversation are annotated with a <acp type=\"tool:bash\">m175</acp> tag showing its reference ID and content type. mN is the original source unit index (not compactly renumbered; holes are allowed after folding), and a tool call and the result that answers it are one unit and share one ref, so a range naming that ref folds both; assistant messages keep their ordinal but are untagged for PTC compatibility. bN numbers the compressed summaries visible in this request in match order (all matches, including nested blocks); both mN and bN are recomputed for every request. mN and bN belong only to the current view and are always unstable: never rely on a ref or block number across turns or requests. Refs are computed for every request and are not stored: the ledger keeps content hashes. Do not use mN to refer to a message inside a summary - the numbering is recomputed on every request and will not name the same message later; describe the message instead. Quoting a ref as part of quoted prose is fine, and the proxy neither adds nor strips these numbers. These tags are system metadata injected by the proxy. NEVER echo, repeat, or reference these XML tags in your responses - the tags must not appear in your output. Use only the ref ID (e.g. m5) inside compress calls and bN inside decompress/delete calls, never the XML wrapper."
	acpTagsSentenceTimestamped = "Addressable user and tool-result messages in the conversation are annotated with a <acp type=\"tool:bash\" time=\"2026-10-30 09:02:11\">m175</acp> tag showing its reference ID, content type, and local time of occurrence (yyyy-mm-dd hh:mm:ss). Ordering: smaller ref number = earlier message; smaller time = earlier message. mN is the original source unit index (not compactly renumbered; holes are allowed after folding), and a tool call and the result that answers it are one unit and share one ref, so a range naming that ref folds both; assistant messages keep their ordinal but are untagged for PTC compatibility. bN numbers the compressed summaries visible in this request in match order (all matches, including nested blocks); both mN and bN are recomputed for every request. mN and bN belong only to the current view and are always unstable: never rely on a ref or block number across turns or requests. Refs are computed for every request and are not stored: the ledger keeps content hashes. Do not use mN to refer to a message inside a summary - the numbering is recomputed on every request and will not name the same message later; describe the message instead. Quoting a ref as part of quoted prose is fine, and the proxy neither adds nor strips these numbers. These tags are system metadata injected by the proxy. NEVER echo, repeat, or reference these XML tags in your responses - the tags must not appear in your output. Use only the ref ID (e.g. m5) inside compress calls and bN inside decompress/delete calls, never the XML wrapper."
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
