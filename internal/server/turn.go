package server

import (
	"billioncontext/internal/jsonkit"
	"bytes"
	"math"
	"net/http"
	"regexp"
	"strconv"
	"strings"

	"billioncontext/internal/config"
	"billioncontext/internal/core"
	"billioncontext/internal/tokenize"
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
	// Overhead is the part of TokenCount that is not source messages (system
	// prompt, tool declarations). A refresh keeps it constant while the view
	// shrinks, instead of re-deriving it from an already-rendered count.
	Overhead int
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

// overContext reports that the rendered prompt already exceeds the model
// window. Posting it would only produce a truncated stream (or an upstream
// 400), so the lanes start asynchronous compression before sending.
func (t *preparedTurn) overContext() bool {
	return t != nil && t.ContextLimit > 0 && t.TokenCount > t.ContextLimit
}

// overDirectEmergency is the stronger threshold: a prompt estimated above one
// million tokens, or with more than 8 MiB of outbound text, goes straight to
// asynchronous compression even if the announced context window is larger
// than the estimate. Images and other binary media are not counted.
const maxOutboundTextBytes = 8 << 20

func (t *preparedTurn) overDirectEmergency() bool {
	if t == nil {
		return false
	}
	if t.TokenCount > emergencyDirectTokenLimit {
		return true
	}
	total := len(t.System)
	for i := range t.Messages {
		total += len(t.Messages[i].TextBody())
		if total > maxOutboundTextBytes {
			return true
		}
	}
	return false
}

// prepareTurn builds the wire view from the unit-hash ledger.
func (s *Server) prepareTurn(scope, lane string, contextLimit int, messages []core.CoreMessage, tokenCount int) *preparedTurn {
	return s.prepareFlatTurn(scope, lane, contextLimit, messages, tokenCount)
}

// countLaneTokens estimates prompt tokens for a non-Anthropic lane.
func countLaneTokens(messages []core.CoreMessage, system string, tools any) int {
	total := tokenize.CachedCountTokens(system)
	for _, message := range messages {
		total += countMessageTokens(message)
	}
	if tools != nil {
		if encoded, err := jsonkit.Marshal(tools); err == nil {
			total += tokenize.CachedCountTokens(string(encoded))
		}
	}
	return total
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

// pluginReportedModel returns the model the host plugin configured. It is
// honored only from a request that also announces itself as a plugin, the same
// gate the window header uses.
func pluginReportedModel(r *http.Request) string {
	if r == nil || strings.TrimSpace(r.Header.Get("x-bili-plugin")) == "" {
		return ""
	}
	return strings.TrimSpace(r.Header.Get("x-bili-plugin-model"))
}

// pluginHeadersMatchModel reports whether the plugin-scoped headers may size
// this request. A body carrying a different model (mid-switch race, or a
// "provider/model" composite) must not inherit the plugin's window; a missing
// reported model keeps the window-only trust.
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

// contextLimitFromRequest reads the provider window the host plugin stamps on
// every request. The header is protocol-internal: honoring it from a plain
// client (or for a different model) would let anyone rewrite the context
// denominator. A missing or implausible value falls back to configured limit.
func contextLimitFromRequest(r *http.Request, bodyModel string) int {
	if r == nil {
		return 0
	}
	if strings.TrimSpace(r.Header.Get("x-bili-plugin")) == "" {
		return 0
	}
	if !pluginHeadersMatchModel(r, bodyModel) {
		return 0
	}
	value := strings.TrimSpace(r.Header.Get("x-bili-plugin-context-window"))
	if value == "" {
		return 0
	}
	n, err := strconv.Atoi(value)
	if err != nil || n < 2048 || n > 10000000 {
		return 0
	}
	return n
}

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

// maxOutputHeader reports the plugin's configured output budget (same gate as
// the window header: plugin marker present AND the reported model matches).
const maxOutputHeader = "x-bili-plugin-max-output"

// judgeContextLimit reserves the turn's output budget out of the context window
// before preflight judge input (#896): reserved = min(maxOutput,
// cap x window), the same arithmetic the reference proxy logs as
// "[headroom] effective window 1000000 -> 750000".
// resolvedContextLimit picks this turn's denominator: the plugin-reported
// window first (authoritative, header trust already gated), then an explicit
// operator window, then the built-in per-model table. The boolean reports a
// low-confidence fallback, whose effective window is floored (#852/#282).
func (s *Server) resolvedContextLimit(r *http.Request, bodyModel string) (int, bool) {
	if window := contextLimitFromRequest(r, bodyModel); window > 0 {
		return window, false
	}
	if s.modelContextLimitConfigured {
		return s.modelContextLimit, false
	}
	if window := config.LookupContextLimit(bodyModel); window > 0 {
		return window, true
	}
	return s.modelContextLimit, true
}

func (s *Server) judgeContextLimitFor(r *http.Request, bodyModel string, rawBody map[string]jsonkit.RawMessage) int {
	window, fallback := s.resolvedContextLimit(r, bodyModel)
	judged := s.judgeContextLimit(window, maxOutputFromRequest(r, bodyModel, rawBody))
	if fallback && judged > 0 && judged < config.FallbackEffectiveWindowFloor {
		if s.logf != nil {
			s.logf("[window] fallback context window floored: %d -> %d (model=%q not authoritatively identified; self-heal corrects it if the real window is smaller)",
				judged, config.FallbackEffectiveWindowFloor, bodyModel)
		}
		judged = config.FallbackEffectiveWindowFloor
	}
	return judged
}

func (s *Server) judgeContextLimit(window, maxOutput int) int {
	if window <= 0 || maxOutput <= 0 || maxOutput >= window {
		return window
	}
	capPct := s.headroomCap
	if capPct <= 0 || capPct > 1 {
		capPct = defaultOutputHeadroomMaxPct
	}
	reserve := int(math.Floor(float64(window) * capPct))
	if maxOutput < reserve {
		reserve = maxOutput
	}
	judged := window - reserve
	if judged <= 0 {
		return window
	}
	return judged
}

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

func maxOutputFromRequest(r *http.Request, bodyModel string, rawBody map[string]jsonkit.RawMessage) int {
	field, value, hasBudget := declaredOutputBudget(rawBody)
	ceiling := 0
	if r != nil && strings.TrimSpace(r.Header.Get("x-bili-plugin")) != "" && pluginHeadersMatchModel(r, bodyModel) {
		if parsed, err := strconv.Atoi(strings.TrimSpace(r.Header.Get(maxOutputHeader))); err == nil && parsed > 0 {
			ceiling = parsed
		}
	}
	if !hasBudget {
		return ceiling
	}
	collapsed := laneFromRequest(r) == "dsh" && ceiling > sideRequestMaxTokens && value < ceiling
	if value > sideRequestMaxTokens && !collapsed {
		return value
	}
	if !bodyHasTools(rawBody) {
		return value
	}
	target := outputRestoreAbsoluteFloor
	if ceiling > sideRequestMaxTokens {
		target = ceiling
	}
	writeOutputBudget(rawBody, field, target)
	return target
}
