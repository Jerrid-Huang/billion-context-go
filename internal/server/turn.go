package server

import (
	"bytes"
	"net/http"
	"regexp"
	"strconv"
	"strings"

	"billioncontext/internal/core"
	"billioncontext/internal/jsonkit"
)

var refCitation = regexp.MustCompile(`\bm([0-9]{4,})\b`)

// minDistinctStaleRefs is the evidence bar for a generation boundary: one stray
// m-shaped token in prose is not evidence, two distinct above-frontier citations
// are (src/generation-boundary.ts MIN_DISTINCT_STALE_REFS).
const minDistinctStaleRefs = 2

// generationBoundary reports whether this request's history cites refs above the
// ref frontier the request itself allocated. Such citations can only come from an
// earlier ref generation, so the standing note has to ride the prompt.
func generationBoundary(messages []core.CoreMessage, frontier int) bool {
	// A byte scan instead of refCitation.FindAllStringSubmatch: the regexp cost
	// grows with every non-system byte of the history, which dominated large
	// requests. The scan below is the exact m([0-9]{4,}) predicate.
	first := -1
	distinct := 0
	for _, message := range messages {
		if message.Role == core.RoleSystem {
			continue
		}
		text := message.TextOrEmpty()
		for i := 0; i < len(text); i++ {
			if text[i] != 'm' {
				continue
			}
			if i > 0 && isRefWordByte(text[i-1]) {
				continue
			}
			j := i + 1
			for j < len(text) && text[j] >= '0' && text[j] <= '9' {
				j++
			}
			if j-(i+1) < 4 || (j < len(text) && isRefWordByte(text[j])) {
				i = j - 1
				continue
			}
			number, err := strconv.Atoi(text[i+1 : j])
			i = j - 1
			if err != nil || number <= frontier {
				continue
			}
			if distinct == 0 {
				first = number
				distinct = 1
				continue
			}
			if number != first {
				return true
			}
		}
	}
	return false
}

// isRefWordByte reports whether b is a regexp w byte, which is what bounds a
// ref citation in m([0-9]{4,}).
func isRefWordByte(b byte) bool {
	return b >= '0' && b <= '9' || b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z' || b == '_'
}

// preparedTurn is one compressed, wire-independent turn.
type preparedTurn struct {
	Scope        string
	Lane         string
	Source       []core.CoreMessage
	Messages     []core.CoreMessage
	Compressible []bool
	SourceTokens int
	TokenCount   int
	ContextLimit int
	// BiliFixedTokens is the cached token count of the proxy's own standing
	// system prompt and appended tool declarations for this protocol/mode.
	BiliFixedTokens int
	// KeepFrom is the first source index of the soft-protected recent zone;
	// ProtectedAt is the first rendered message at or after it. The overflow
	// probe uses ProtectedAt as the exclusive end of the compressible prefix.
	KeepFrom        int
	ProtectedAt     int
	MatchedBlocks   int
	UnmatchedBlocks int
	CoveredMessages int
	// System is the outbound ACP standing block: the static prompt plus, when
	// this request's history cites a previous ref generation, the standing
	// generation-boundary note.
	System string
	// Flat is this request's unit-hash ledger session. It is nil only for a
	// degraded turn; otherwise compress/decompress/delete run against this
	// session and its per-request bNN numbering.
	Flat *flatSession
	// PluginMode marks a request from a host that registered the ACP tools
	// natively: the standing prompt still rides the wire, but the proxy does
	// not inject tool declarations and does not intercept proxy-named calls.
	// The host executes them through POST /__bili/plugin/tool
	// (src/server/handle.ts pluginMode).
	PluginMode bool
	// Notes are one-round messages appended to the tail of the rendered view:
	// rejected ACP calls and read results (search hits) that the model must see
	// even though intercepted calls produce no tool_result. They are rebuilt
	// every round and never stored.
	Notes []string
}

// maxRequestBytes is the HTTP-level request length guard. It is deliberately
// not a model window and never stops emergency compression.
const maxRequestBytes = 8 << 20

// maxRequestImages is the upstream provider's per-request image-item cap.
// Magpie rejects a request above 10 images before the model sees it.
const maxRequestImages = 10

// overContext reports that the rendered outbound text already exceeds the
// request-length guard.
func (t *preparedTurn) overContext() bool {
	return t != nil && t.ContextLimit > 0 && t.outboundTextBytes() > t.ContextLimit
}

func (t *preparedTurn) overDirectEmergency() bool {
	return t.overContext()
}

// messageImageCount reports how many image items one rendered core message
// carries. ContentParts is the ordered text/image shape used by tool results;
// the other decoders render one image message per image.
func messageImageCount(message core.CoreMessage) int {
	if len(message.ContentParts) > 0 {
		count := 0
		for _, part := range message.ContentParts {
			if part.Kind == core.ContentPartImage {
				count++
			}
		}
		return count
	}
	if message.ImagePart || message.ImageBase64 != "" {
		return 1
	}
	if message.HasImage {
		if count := len(message.MediaSeeds); count > 0 {
			return count
		}
		return 1
	}
	return 0
}

// countImages reports the image items carried by a rendered message slice.
func countImages(messages []core.CoreMessage) int {
	total := 0
	for _, message := range messages {
		total += messageImageCount(message)
	}
	return total
}

func (t *preparedTurn) imageCount() int {
	if t == nil {
		return 0
	}
	return countImages(t.Messages)
}

// overImageLimit reports that the rendered view carries more image items than
// the upstream provider accepts in one request.
func (t *preparedTurn) overImageLimit() bool {
	return t != nil && t.imageCount() > maxRequestImages
}

func (t *preparedTurn) outboundTextBytes() int {
	if t == nil {
		return 0
	}
	total := len(t.System)
	for i := range t.Messages {
		total += len(t.Messages[i].TextBody())
	}
	return total
}

// prepareTurn builds the wire view from the unit-hash ledger.
func (s *Server) prepareTurn(scope, lane string, messages []core.CoreMessage) *preparedTurn {
	return s.prepareFlatTurn(scope, lane, messages)
}

func (s *Server) prepareTurnTimed(timing *requestTiming, scope, lane string, messages []core.CoreMessage) *preparedTurn {
	return s.prepareFlatTurnTimed(timing, scope, lane, messages)
}

// firstCoreUserText returns the first non-empty user message text.
func firstCoreUserText(messages []core.CoreMessage) string {
	for _, message := range messages {
		if message.Role != core.RoleUser {
			continue
		}
		text := message.TextOrEmpty()
		if text != "" {
			return text
		}
	}
	return ""
}

// scopeFromRequest names the compression scope. The host plugin sends the
// conversation id on every request; direct proxy users share "default".

// laneFromRequest names the plugin lane that owns compression for this
// request. Only a lane with traffic evidence of a durable carrier shape gets
// its carriers pinned, so an unknown or missing header disables the classifier.
// pluginModeFromRequest reports whether this request belongs to the host's ACP
// tool loop. Only agent mode hands the loop over; a plugin header is still
// required, and an explicit compression:"proxy" override keeps wire injection
// (a host that registered the tools but cannot execute them). Proxy mode
// answers false for every request: there the proxy always owns the loop.
func (s *Server) pluginModeFromRequest(r *http.Request) bool {
	if s == nil || !s.agentEnabled() || r == nil {
		return false
	}
	if strings.TrimSpace(r.Header.Get("x-bili-plugin")) == "" {
		return false
	}
	if strings.EqualFold(strings.TrimSpace(r.Header.Get("x-bili-plugin-compression")), "proxy") {
		return false
	}
	return true
}

// acpMatcher returns the per-turn proxy-tool classifier. Plugin-mode requests
// never intercept proxy-named calls: the host owns the tool loop and forwards
// them to /__bili/plugin/tool.
func (s *Server) acpMatcher(turn *preparedTurn) func(string) bool {
	if turn != nil && turn.PluginMode {
		return func(string) bool { return false }
	}
	return s.isAcpCall
}

func laneFromRequest(r *http.Request) string {
	if r == nil {
		return ""
	}
	return strings.TrimSpace(r.Header.Get("x-bili-plugin"))
}

func scopeFromRequest(r *http.Request) string {
	if r == nil {
		return "default"
	}
	for _, header := range []string{"x-bili-plugin-conversation", "x-bili-session", "x-bili-conversation"} {
		if value := strings.TrimSpace(r.Header.Get(header)); value != "" {
			return value
		}
	}
	return "default"
}

// pluginReportedModel returns the model the host plugin configured. It is
// honored only from a request that also announces itself as a plugin, the same
// gate the output-budget header uses.
func pluginReportedModel(r *http.Request) string {
	if r == nil || strings.TrimSpace(r.Header.Get("x-bili-plugin")) == "" {
		return ""
	}
	return strings.TrimSpace(r.Header.Get("x-bili-plugin-model"))
}

// pluginHeadersMatchModel reports whether the plugin-scoped headers may size
// this request. A body carrying a different model (mid-switch race, or a
// "provider/model" composite) must not inherit the plugin's output budget; a
// missing reported model keeps the header-only trust.
func pluginHeadersMatchModel(r *http.Request, bodyModel string) bool {
	reported := pluginReportedModel(r)
	if reported == "" || bodyModel == "" {
		return true
	}
	if reported == bodyModel {
		return true
	}
	if index := strings.LastIndex(bodyModel, "/"); index >= 0 {
		return bodyModel[index+1:] == reported
	}
	return false
}

// maxOutputHeader carries the plugin's configured output budget.
const maxOutputHeader = "x-bili-plugin-max-output"

const (
	sideRequestMaxTokens       = 200
	outputRestoreAbsoluteFloor = 32768
)

// declaredOutputBudget reads the first positive output-budget field in the raw
// request, mirroring outputBudgetField: flat OpenAI/Anthropic fields first,
// then Google's nested generationConfig.maxOutputTokens.
func declaredOutputBudget(rawBody map[string]jsonkit.RawMessage) (string, int, bool) {
	if rawBody == nil {
		return "", 0, false
	}
	for _, key := range []string{"max_tokens", "max_completion_tokens", "max_output_tokens"} {
		raw, ok := rawBody[key]
		if !ok {
			continue
		}
		value, err := strconv.ParseFloat(strings.TrimSpace(string(raw)), 64)
		if err != nil || value <= 0 {
			continue
		}
		return key, int(value), true
	}
	raw, ok := rawBody["generationConfig"]
	if !ok {
		return "", 0, false
	}
	var generation map[string]jsonkit.RawMessage
	if err := jsonkit.Unmarshal(raw, &generation); err != nil {
		return "", 0, false
	}
	valueRaw, ok := generation["maxOutputTokens"]
	if !ok {
		return "", 0, false
	}
	value, err := strconv.ParseFloat(strings.TrimSpace(string(valueRaw)), 64)
	if err != nil || value <= 0 {
		return "", 0, false
	}
	return "generationConfig.maxOutputTokens", int(value), true
}

// writeOutputBudget rewrites the declared field in place so the restored budget
// reaches the upstream exactly as the reference proxy's writeOutputBudget does.
func writeOutputBudget(rawBody map[string]jsonkit.RawMessage, field string, value int) {
	if rawBody == nil || field == "" {
		return
	}
	if field != "generationConfig.maxOutputTokens" {
		rawBody[field] = jsonkit.RawMessage(strconv.Itoa(value))
		return
	}
	var generation map[string]jsonkit.RawMessage
	if raw, ok := rawBody["generationConfig"]; ok {
		_ = jsonkit.Unmarshal(raw, &generation)
	}
	if generation == nil {
		generation = make(map[string]jsonkit.RawMessage, 2)
	}
	generation["maxOutputTokens"] = jsonkit.RawMessage(strconv.Itoa(value))
	if encoded, err := jsonkit.Marshal(generation); err == nil {
		rawBody["generationConfig"] = encoded
	}
}

func bodyHasTools(rawBody map[string]jsonkit.RawMessage) bool {
	raw, ok := rawBody["tools"]
	if !ok {
		return false
	}
	trimmed := bytes.TrimSpace(raw)
	return len(trimmed) > 2 && trimmed[0] == '['
}

// restoreOutputBudget restores an intentionally collapsed output budget before
// the request is rendered. This is independent of any model context window; it
// only reacts to the plugin-reported output ceiling and the declared budget.
func restoreOutputBudget(r *http.Request, bodyModel string, rawBody map[string]jsonkit.RawMessage) {
	field, value, hasBudget := declaredOutputBudget(rawBody)
	ceil := 0
	if r != nil && strings.TrimSpace(r.Header.Get("x-bili-plugin")) != "" && pluginHeadersMatchModel(r, bodyModel) {
		if parsed, err := strconv.Atoi(strings.TrimSpace(r.Header.Get(maxOutputHeader))); err == nil && parsed > 0 {
			ceil = parsed
		}
	}
	if !hasBudget {
		return
	}
	collapsed := laneFromRequest(r) == "dsh" && ceil > sideRequestMaxTokens && value < ceil
	if value > sideRequestMaxTokens && !collapsed {
		return
	}
	if !bodyHasTools(rawBody) {
		return
	}
	target := outputRestoreAbsoluteFloor
	if ceil > sideRequestMaxTokens {
		target = ceil
	}
	writeOutputBudget(rawBody, field, target)
}
