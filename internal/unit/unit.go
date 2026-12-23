package unit

// Unit is the compression identity boundary: one ordinary message, or one
// tool call paired with its result.
import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"regexp"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"billioncontext/internal/core"
	"billioncontext/internal/wire"

	"golang.org/x/text/unicode/norm"
)

// Kind is the unit kind.
type Kind uint8

const (
	KindMessage Kind = iota
	KindTool
)

// Unit is one compression unit. KindMessage uses Message; KindTool uses Call
// and Result (Result may be nil until the receipt arrives).
type Unit struct {
	Kind    Kind
	Message core.CoreMessage
	Call    core.CoreMessage
	Result  *core.CoreMessage
}

// Messages returns the wire messages this unit renders to.
func (u Unit) Messages() []core.CoreMessage {
	switch u.Kind {
	case KindTool:
		msgs := []core.CoreMessage{u.Call}
		if u.Result != nil {
			msgs = append(msgs, *u.Result)
		}
		return msgs
	default:
		return []core.CoreMessage{u.Message}
	}
}

// Build groups a decoded message stream into units. Tool calls and their
// results are paired by ToolCallID; an orphan result or a duplicated result
// is a request error.
func Build(messages []core.CoreMessage) ([]Unit, error) {
	units, _, err := buildUnits(messages)
	return units, err
}

type transparentSource struct {
	at        int
	reasoning bool
}

func isTransparent(m core.CoreMessage) bool {
	return m.ContentType == core.ContentReasoning || m.Role == core.RoleSystem || m.OriginalRole == "developer" || isBlankAssistantText(m) || isSystemReminderMessage(m)
}

// isSystemReminderMessage recognizes a mid-history system message that the
// pi-ai OpenAI-completions path rewrote into a role:user <system-reminder>
// wrapper. The DeepSeek Messages path keeps the same update as role:system,
// which is already transparent; treating the wrapper as transparent too keeps
// the unit sequence stable across the protocol switch. The whole message must
// be one or more reminder blocks, so ordinary user prose mentioning the tag is
// not affected.
func isSystemReminderMessage(m core.CoreMessage) bool {
	if m.Role != core.RoleUser || m.ContentType != core.ContentText {
		return false
	}
	if m.ImagePart || m.HasImage || m.ImageBase64 != "" || len(m.MediaSeeds) > 0 || len(m.MediaRefs) > 0 {
		return false
	}
	if len(m.ContentParts) == 0 {
		return isSystemReminderText(m.TextBody())
	}
	var b strings.Builder
	for _, part := range m.ContentParts {
		if part.Kind == core.ContentPartImage {
			return false
		}
		if part.Kind == core.ContentPartText {
			b.WriteString(part.Text)
		}
	}
	return isSystemReminderText(b.String())
}

func isSystemReminderText(text string) bool {
	trimmed := strings.TrimSpace(text)
	if trimmed == "" {
		return false
	}
	for {
		if !strings.HasPrefix(trimmed, "<system-reminder>") {
			return false
		}
		rest := trimmed[len("<system-reminder>"):]
		end := strings.Index(rest, "</system-reminder>")
		if end < 0 {
			return false
		}
		trimmed = strings.TrimSpace(rest[end+len("</system-reminder>"):])
		if trimmed == "" {
			return true
		}
	}
}

// isBlankAssistantText recognizes a whitespace-only assistant text message.
// Some wire adapters emit a "\n\n" text part around a thinking/tool turn while
// others omit it. It carries no identity, so treating it as transparent keeps
// the unit sequence stable across protocol switches; the original source stays
// attached to its neighbouring unit for rendering.
func isBlankAssistantText(m core.CoreMessage) bool {
	if m.Role != core.RoleAssistant || m.ContentType != core.ContentText {
		return false
	}
	if m.ImagePart || m.HasImage || m.ImageBase64 != "" || len(m.MediaSeeds) > 0 || len(m.MediaRefs) > 0 {
		return false
	}
	for _, part := range m.ContentParts {
		if part.Kind == core.ContentPartImage {
			return false
		}
		if part.Kind == core.ContentPartText && canonicalText(part.Text) != "" {
			return false
		}
	}
	return canonicalText(m.TextBody()) == ""
}

func attachmentIsReasoning(m core.CoreMessage) bool {
	return m.ContentType == core.ContentReasoning || isBlankAssistantText(m)
}

func splitTransparent(pending []transparentSource) (reasoning, system []int) {
	for _, source := range pending {
		if source.reasoning {
			reasoning = append(reasoning, source.at)
		} else {
			system = append(system, source.at)
		}
	}
	return reasoning, system
}

func placeholderUnit() Unit {
	empty := ""
	return Unit{Kind: KindMessage, Message: core.CoreMessage{
		ID:          "unit_placeholder",
		Role:        core.RoleAssistant,
		ContentType: core.ContentText,
		Text:        &empty,
	}}
}

// buildUnits is Build plus the source message indexes of every unit. The
// indexes are kept next to the unit because a tool unit's halves need not be
// adjacent and transparent sources (reasoning/thinking and system/developer
// messages) ride with the neighbouring identity unit without affecting it.
func buildUnits(messages []core.CoreMessage) ([]Unit, [][]int, error) {
	callAt := make(map[string]int)
	callResult := make(map[string]int)
	resultAt := make(map[int]string)
	for at, m := range messages {
		id := deref(m.ToolCallID)
		if id == "" {
			continue
		}
		switch m.ContentType {
		case core.ContentToolCall:
			if _, dup := callAt[id]; dup {
				return nil, nil, fmt.Errorf("duplicate tool call id %q", id)
			}
			callAt[id] = at
		case core.ContentToolResult:
			if _, dup := callResult[id]; dup {
				return nil, nil, fmt.Errorf("duplicate tool result %q", id)
			}
			callResult[id] = at
			resultAt[at] = id
		}
	}
	units := make([]Unit, 0, len(messages))
	sources := make([][]int, 0, len(messages))
	var pending []transparentSource
	lastAssistantSide := -1
	lastAssistantText := -1
	segmentStarted := false
	segmentHadSystem := false
	segmentHadNonSystem := false
	addPlaceholder := func(reasoning []int) {
		units = append(units, placeholderUnit())
		sources = append(sources, append([]int(nil), reasoning...))
	}
	appendToUnit := func(unit int, indexes ...int) {
		sources[unit] = append(sources[unit], indexes...)
	}
	flushBoundary := func() []int {
		reasoning, system := splitTransparent(pending)
		pending = nil
		if len(reasoning) > 0 && lastAssistantSide >= 0 {
			appendToUnit(lastAssistantSide, reasoning...)
		} else if len(reasoning) > 0 {
			addPlaceholder(reasoning)
		} else if lastAssistantSide < 0 && segmentStarted && !segmentHadSystem && !segmentHadNonSystem {
			addPlaceholder(nil)
		}
		return system
	}
	for at, m := range messages {
		if _, paired := resultAt[at]; paired {
			continue
		}
		if isTransparent(m) {
			reasoningLike := attachmentIsReasoning(m)
			pending = append(pending, transparentSource{at: at, reasoning: reasoningLike})
			if reasoningLike {
				segmentHadNonSystem = true
			} else {
				segmentHadSystem = true
			}
			continue
		}
		switch m.ContentType {
		case core.ContentToolCall:
			id := deref(m.ToolCallID)
			src := make([]int, 0, len(pending)+2)
			for _, source := range pending {
				src = append(src, source.at)
			}
			pending = nil
			src = append(src, at)
			var result *core.CoreMessage
			if id != "" {
				if resultIndex, ok := callResult[id]; ok {
					src = append(src, resultIndex)
					copy := messages[resultIndex]
					result = &copy
				}
			}
			units = append(units, Unit{Kind: KindTool, Call: m, Result: result})
			sources = append(sources, src)
			lastAssistantSide = len(units) - 1
			lastAssistantText = -1
			segmentHadNonSystem = true
		case core.ContentToolResult:
			system := flushBoundary()
			src := append(system, at)
			units = append(units, Unit{Kind: KindMessage, Message: m})
			sources = append(sources, src)
			lastAssistantSide = -1
			lastAssistantText = -1
			segmentStarted = true
			segmentHadSystem = false
			segmentHadNonSystem = false
		default:
			if m.Role == core.RoleUser {
				// Consecutive user messages are one canonical unit even when a
				// protocol split them across wire messages. WireIndex describes
				// transport grouping only: the Messages serializer joins adjacent
				// same-role messages into one wire message while OpenAI-compatible
				// lanes keep them separate. Merging by role keeps both unit
				// sequences identical.
				if m.ContentType == core.ContentText && lastAssistantSide < 0 && len(units) > 0 {
					prev := len(units) - 1
					pm := units[prev].Message
					if units[prev].Kind == KindMessage && pm.Role == core.RoleUser && pm.ContentType == core.ContentText {
						for _, source := range pending {
							appendToUnit(prev, source.at)
						}
						pending = nil
						appendToUnit(prev, at)
						merged := pm.TextBody() + m.TextBody()
						units[prev].Message.Text = &merged
						lastAssistantText = -1
						continue
					}
				}
				system := flushBoundary()
				units = append(units, Unit{Kind: KindMessage, Message: m})
				sources = append(sources, append(system, at))
				lastAssistantSide = -1
				lastAssistantText = -1
				segmentStarted = true
				segmentHadSystem = false
				segmentHadNonSystem = false
				continue
			}
			if m.Role == core.RoleAssistant && m.ContentType == core.ContentText && lastAssistantText >= 0 {
				for _, source := range pending {
					appendToUnit(lastAssistantText, source.at)
				}
				pending = nil
				appendToUnit(lastAssistantText, at)
				merged := units[lastAssistantText].Message.TextBody() + m.TextBody()
				units[lastAssistantText].Message.Text = &merged
				lastAssistantSide = lastAssistantText
				segmentHadNonSystem = true
				continue
			}
			src := make([]int, 0, len(pending)+1)
			for _, source := range pending {
				src = append(src, source.at)
			}
			pending = nil
			src = append(src, at)
			units = append(units, Unit{Kind: KindMessage, Message: m})
			sources = append(sources, src)
			lastAssistantSide = len(units) - 1
			if m.Role == core.RoleAssistant && m.ContentType == core.ContentText {
				lastAssistantText = lastAssistantSide
			} else {
				lastAssistantText = -1
			}
			segmentHadNonSystem = true
		}
	}
	if len(pending) > 0 {
		reasoning, system := splitTransparent(pending)
		if len(reasoning) > 0 {
			if lastAssistantSide >= 0 {
				appendToUnit(lastAssistantSide, reasoning...)
			} else {
				addPlaceholder(reasoning)
			}
		}
		if len(system) > 0 {
			if lastAssistantSide >= 0 {
				appendToUnit(lastAssistantSide, system...)
			} else if len(units) > 0 {
				appendToUnit(len(units)-1, system...)
			} else {
				units = append(units, placeholderUnit())
				sources = append(sources, append([]int(nil), system...))
			}
		}
	}
	return units, sources, nil
}

// hashContentType folds the content types that differ only by transport: a
// reasoning message and a text message with the same body must hash alike, or a
// lane that carries reasoning would break every block a lane that drops it built.
func hashContentType(ct core.MessageContentType) core.MessageContentType {
	if ct == core.ContentReasoning {
		return core.ContentText
	}
	return ct
}

// Table is the request described in unit space: one identity per unit, the
// unit every source message belongs to, and the source indexes each unit
// renders to. The indexes are in source order but need not be contiguous:
// parallel tool calls are separate units, so a unit's call and result can be
// separated by another unit's messages. Rendering emits one unit at a time and
// keeps its indexes together, so a visible call is never split from its result.
type Table struct {
	// IDs is one unit.Hash per unit, in source order of the unit heads.
	IDs []string
	// LegacyIDs holds the pre-content-part identity of each unit. It is only
	// used to keep already-persisted ledger rows matchable after the hash
	// format change; new rows always use IDs.
	LegacyIDs []string
	// DroppedLegacyIDs are identities that old persisted block sequences may
	// contain for messages that are transparent in the current canonical form
	// (for example a pi-ai <system-reminder> user wrapper). The server removes
	// those hashes when translating legacy blocks.
	DroppedLegacyIDs []string
	// UnitOf is parallel to the source messages: the unit each one belongs to.
	UnitOf []int
	// sources is parallel to IDs: the source message indexes, in order.
	sources [][]int
}

// Len returns the number of units.
func (t Table) Len() int { return len(t.IDs) }

// Messages returns the source message indexes of one unit, in occurrence
// order. The caller must not modify the returned slice.
func (t Table) Messages(unit int) []int { return t.sources[unit] }

// BuildTable groups a request into units and hashes each one. Every identity,
// coverage and fold decision in the flat engine uses this table, so the unit is
// the smallest addressable thing everywhere.
func BuildTable(messages []core.CoreMessage) (Table, error) {
	table, _, err := BuildTableTimed(messages)
	return table, err
}

// BuildTiming reports the two phases BuildTable spends on unit grouping and
// identity hashing. Callers that profile the prepare path can consume it
// without changing the ordinary BuildTable API.
type BuildTiming struct {
	Split        time.Duration
	Hash         time.Duration
	Canonicalize time.Duration
	SegmentHash  time.Duration
	OuterHash    time.Duration
	LegacyHash   time.Duration
}

// BuildTableTimed is BuildTable with per-phase durations attached.
func BuildTableTimed(messages []core.CoreMessage) (Table, BuildTiming, error) {
	splitStart := time.Now()
	units, sources, err := buildUnits(messages)
	if err != nil {
		return Table{}, BuildTiming{}, err
	}
	split := time.Since(splitStart)
	hashStart := time.Now()
	timing := BuildTiming{Split: split}
	table := Table{
		IDs:       make([]string, len(units)),
		LegacyIDs: make([]string, len(units)),
		UnitOf:    make([]int, len(messages)),
		sources:   sources,
	}
	for i := range table.UnitOf {
		table.UnitOf[i] = -1
	}
	for _, message := range messages {
		if !isSystemReminderMessage(message) {
			continue
		}
		legacyStart := time.Now()
		old := legacyHashUnit(Unit{Kind: KindMessage, Message: message})
		timing.LegacyHash += time.Since(legacyStart)
		if old != "" {
			table.DroppedLegacyIDs = append(table.DroppedLegacyIDs, old)
		}
	}
	for unit := range units {
		msgs := make([]core.CoreMessage, 0, len(sources[unit]))
		for _, at := range sources[unit] {
			msgs = append(msgs, messages[at])
		}
		table.IDs[unit] = hashUnitProfiled(units[unit], msgs, &timing)
		legacyStart := time.Now()
		table.LegacyIDs[unit] = legacyHashUnit(units[unit])
		timing.LegacyHash += time.Since(legacyStart)
		for _, at := range sources[unit] {
			table.UnitOf[at] = unit
		}
	}
	timing.Hash = time.Since(hashStart)
	return table, timing, nil
}

// Hash is the protocol-neutral unit identity for callers that have only the
// Unit itself. BuildTable uses hashUnit with the complete source message list
// so merged user/tool segments stay in source order.
func (u Unit) Hash() string { return hashUnit(u, u.Messages()) }

type contentSegment struct {
	image bool
	text  string
	seed  string
}

func messageContentSegments(m core.CoreMessage) []contentSegment {
	if len(m.ContentParts) > 0 {
		if m.ContentType == core.ContentToolResult && isPlaceholderToolResult(m) {
			return nil
		}
		// ContentParts with image segments preserve the explicit text/image
		// order. A text-only ContentParts list must canonicalize exactly like
		// the same tool result arriving as a plain string: one concatenated text
		// segment, with the same handle/media fallbacks. Otherwise the
		// Messages tool_result content array and OpenAI's string content hash
		// differently while carrying identical bytes.
		hasImage := false
		for _, part := range m.ContentParts {
			if part.Kind == core.ContentPartImage {
				hasImage = true
				break
			}
		}
		if hasImage {
			out := make([]contentSegment, 0, len(m.ContentParts))
			for _, part := range m.ContentParts {
				switch part.Kind {
				case core.ContentPartText:
					if part.Text != "" {
						out = append(out, contentSegment{text: part.Text})
					}
				case core.ContentPartImage:
					if part.ImageSeed != "" {
						out = append(out, contentSegment{image: true, seed: part.ImageSeed})
					}
				}
			}
			return out
		}
	}
	text := unitText(m)
	if m.ContentType == core.ContentToolResult {
		text = canonicalToolResultText(m)
	}
	out := make([]contentSegment, 0, 1)
	if text != "" {
		out = append(out, contentSegment{text: text})
	}
	for _, seed := range mediaSeeds(m) {
		if seed != "" {
			out = append(out, contentSegment{image: true, seed: seed})
		}
	}
	return out
}

func hashContentSegments(messages []core.CoreMessage) []string {
	return hashContentSegmentsTimed(messages, nil)
}

func hashContentSegmentsTimed(messages []core.CoreMessage, timing *BuildTiming) []string {
	parts := make([]string, 0, len(messages))
	for i := range messages {
		if isTransparent(messages[i]) {
			continue
		}
		segStart := time.Now()
		segments := messageContentSegments(messages[i])
		if timing != nil {
			timing.Canonicalize += time.Since(segStart)
		}
		for _, segment := range segments {
			if segment.image {
				parts = append(parts, "i:"+segment.seed)
				continue
			}
			canonStart := time.Now()
			text := canonicalText(segment.text)
			if timing != nil {
				timing.Canonicalize += time.Since(canonStart)
			}
			sumStart := time.Now()
			sum := sha256.Sum256([]byte(text))
			part := "t:" + hex.EncodeToString(sum[:])
			if timing != nil {
				timing.SegmentHash += time.Since(sumStart)
			}
			parts = append(parts, part)
		}
	}
	return parts
}

func writeContentSegments(h io.Writer, messages []core.CoreMessage) {
	for _, part := range hashContentSegments(messages) {
		io.WriteString(h, part)
	}
}

func hashUnit(u Unit, source []core.CoreMessage) string {
	return hashUnitProfiled(u, source, nil)
}

func hashUnitProfiled(u Unit, source []core.CoreMessage, timing *BuildTiming) string {
	h := sha256.New()
	switch u.Kind {
	case KindTool:
		argStart := time.Now()
		args := canonicalArgsOf(u.Call)
		if timing != nil {
			timing.Canonicalize += time.Since(argStart)
		}
		var resultParts []string
		if u.Result != nil {
			resultParts = hashContentSegmentsTimed([]core.CoreMessage{*u.Result}, timing)
		}
		callStart := time.Now()
		callSegments := messageContentSegments(u.Call)
		if timing != nil {
			timing.Canonicalize += time.Since(callStart)
		}
		outerStart := time.Now()
		io.WriteString(h, deref(u.Call.ToolName))
		io.WriteString(h, args)
		// The error flags are protocol metadata, not content.
		if u.Result != nil {
			h.Write([]byte{1})
			for _, part := range resultParts {
				io.WriteString(h, part)
			}
		} else {
			// A missing result and a synthetic empty result are the same
			// identity; pi-ai inserts "No result provided" for orphan calls.
			h.Write([]byte{1})
		}
		for _, segment := range callSegments {
			if segment.image {
				io.WriteString(h, "i:"+segment.seed)
			}
		}
		out := "u_" + hex.EncodeToString(h.Sum(nil))
		if timing != nil {
			timing.OuterHash += time.Since(outerStart)
		}
		return out
	default:
		src := source
		if len(src) == 0 {
			src = u.Messages()
		}
		parts := hashContentSegmentsTimed(src, timing)
		outerStart := time.Now()
		io.WriteString(h, string(hashContentType(u.Message.ContentType)))
		for _, part := range parts {
			io.WriteString(h, part)
		}
		out := "u_" + hex.EncodeToString(h.Sum(nil))
		if timing != nil {
			timing.OuterHash += time.Since(outerStart)
		}
		return out
	}
}

// legacyHashUnit reproduces the identity hash used before content-part
// hashing. Persisted ledger rows still store these hashes, so the server uses
// this map to translate them to the current identity namespace at render time.
func legacyHashUnit(u Unit) string {
	h := sha256.New()
	switch u.Kind {
	case KindTool:
		io.WriteString(h, deref(u.Call.ToolName))
		io.WriteString(h, canonicalArgsOf(u.Call))
		if u.Result != nil {
			h.Write([]byte{1})
			io.WriteString(h, canonicalToolResultText(*u.Result))
			for _, seed := range mediaSeeds(*u.Result) {
				io.WriteString(h, seed)
			}
		} else {
			h.Write([]byte{0})
		}
		for _, seed := range mediaSeeds(u.Call) {
			io.WriteString(h, seed)
		}
	default:
		io.WriteString(h, string(hashContentType(u.Message.ContentType)))
		if u.Message.ContentType == core.ContentToolResult {
			io.WriteString(h, canonicalToolResultText(u.Message))
		} else {
			io.WriteString(h, unitText(u.Message))
		}
		for _, seed := range mediaSeeds(u.Message) {
			io.WriteString(h, seed)
		}
	}
	return "u_" + hex.EncodeToString(h.Sum(nil))
}

func canonicalArgsOf(m core.CoreMessage) string {
	if m.CanonicalArgs != "" {
		return m.CanonicalArgs
	}
	return wire.CanonicalToolArgs(m.TextBody())
}

func unitText(m core.CoreMessage) string {
	text := m.TextBody()
	if m.ImagePart && len(mediaSeeds(m)) > 0 {
		return ""
	}
	if len(mediaSeeds(m)) > 0 && len(imageHandleRE.FindAllStringSubmatch(text, -1)) > 0 {
		return ""
	}
	return canonicalText(text)
}

func mediaSeeds(m core.CoreMessage) []string {
	if len(m.MediaSeeds) > 0 {
		return m.MediaSeeds
	}
	seeds := make([]string, 0, 2)
	if m.ImageBase64 != "" {
		if seed := wire.MediaSeedOfBase64(m.ImageBase64); seed != "" {
			seeds = append(seeds, seed)
		}
	} else {
		seeds = append(seeds, m.MediaRefs...)
	}
	if len(seeds) == 0 && strings.Contains(m.TextBody(), "sha256:") {
		for _, handle := range imageHandleRE.FindAllStringSubmatch(m.TextBody(), -1) {
			seeds = append(seeds, handle[2])
		}
	}
	return seeds
}

var imageDigestRE = regexp.MustCompile(`sha256:[0-9a-f]{8,}`)

func canonicalToolResultText(m core.CoreMessage) string {
	if isPlaceholderToolResult(m) {
		return ""
	}
	text := m.TextBody()
	trimmed := strings.TrimSpace(text)
	if len(trimmed) > 0 && (trimmed[0] == '{' || trimmed[0] == '[') {
		var value any
		decoder := json.NewDecoder(strings.NewReader(trimmed))
		decoder.UseNumber()
		if err := decoder.Decode(&value); err == nil {
			if flattened, ok := flattenResultValue(value); ok {
				return canonicalText(flattened)
			}
			return canonicalText(wire.CanonicalToolArgs(trimmed))
		}
	}
	return unitText(m)
}

// isPlaceholderToolResult recognizes the synthetic empty-result strings some
// wire adapters insert, so an empty tool result hashes the same regardless of
// which protocol rendered it. Real content and media are never collapsed.
func isPlaceholderToolResult(m core.CoreMessage) bool {
	if m.ImagePart || m.HasImage || m.ImageBase64 != "" || len(m.MediaSeeds) > 0 || len(m.MediaRefs) > 0 {
		return false
	}
	if len(m.ContentParts) == 0 {
		return isPlaceholderToolResultText(m.TextBody())
	}
	var b strings.Builder
	for _, part := range m.ContentParts {
		if part.Kind == core.ContentPartImage {
			return false
		}
		if part.Kind == core.ContentPartText {
			b.WriteString(part.Text)
		}
	}
	return isPlaceholderToolResultText(b.String())
}

func isPlaceholderToolResultText(text string) bool {
	switch strings.TrimSpace(text) {
	case "(no tool output)", "(no output)", "(no tool result)", "No result provided", "(see attached image)":
		return true
	default:
		return false
	}
}

func flattenResultValue(value any) (string, bool) {
	switch typed := value.(type) {
	case string:
		return typed, true
	case []any:
		parts := make([]string, 0, len(typed))
		for _, item := range typed {
			part, ok := flattenResultValue(item)
			if !ok {
				return "", false
			}
			parts = append(parts, part)
		}
		return strings.Join(parts, ""), true
	case map[string]any:
		if len(typed) == 1 {
			for _, key := range []string{"output", "result", "content", "text"} {
				if inner, ok := typed[key]; ok {
					if flattened, ok := flattenResultValue(inner); ok {
						return flattened, true
					}
				}
			}
		}
		if kind, ok := typed["type"].(string); ok && (kind == "text" || kind == "input_text" || kind == "output_text") {
			if text, ok := typed["text"].(string); ok {
				return text, true
			}
		}
	}
	return "", false
}

func normalizeText(text string) string {
	if strings.IndexByte(text, '\r') >= 0 {
		text = strings.ReplaceAll(text, "\r\n", "\n")
	}
	if isASCII(text) {
		return text
	}
	return norm.NFC.String(text)
}

// canonicalText drops what a wire protocol may add to the same turn without
// changing it: tool-call markup a lane left in the text, and every whitespace
// rune. Markup goes first because an unterminated marker runs to the end of its
// line, which only newline removal would hide.
func canonicalText(text string) string {
	text = normalizeText(text)
	text = stripToolMarkup(text)
	text = canonicalImageText(text)
	return stripWhitespace(text)
}

// imageHandleRE matches the durable part of a model-facing image handle:
// "name" (sha256:...). The client renders the same attachment either as an
// Image line or, when a request exceeds its image budget, as the
// [image omitted to fit request image limits; ...] wrapper, and it rewrites
// one into the other between requests. The handle is identity, not content, so
// the unit identity keeps only the name and digest and drops the framing.
var imageHandleRE = regexp.MustCompile(`"([^"\n]{1,200})" \((sha256:[0-9a-f]{8,})\)`)

// canonicalImageText collapses the two renderings of an image handle to one
// stable form. The handle may sit anywhere in the text: a tool result that
// echoed an image description carries it mid-text, and the client rewrites it
// there too. A text without a handle is returned as is.
func canonicalImageText(text string) string {
	if !strings.Contains(text, "sha256:") {
		return text
	}
	refs := imageHandleRE.FindAllStringSubmatch(text, -1)
	if len(refs) == 0 {
		return text
	}
	parts := make([]string, 0, len(refs))
	for _, ref := range refs {
		parts = append(parts, ref[1]+"@"+ref[2])
	}
	return "[image] " + strings.Join(parts, " ")
}

// asciiSpace is the ASCII half of the whitespace table, so the common case never
// decodes a rune.
var asciiSpace = func() [256]bool {
	var table [256]bool
	for r := rune(0); r < 128; r++ {
		table[r] = unicode.IsSpace(r)
	}
	return table
}()

// stripWhitespace removes every whitespace rune, ASCII and Unicode alike. The
// text is decoded as UTF-8 rather than scanned per byte so the multi-byte
// spaces (U+00A0, U+3000, U+2028, ...) that different encoders emit for the same
// layout all hash alike; zero-width formatting characters that render as
// nothing are dropped with them. A byte that is not valid UTF-8 is kept as it
// is, so a non-UTF-8 payload still hashes deterministically.
func stripWhitespace(text string) string {
	if text == "" {
		return text
	}
	clean := true
	for i := 0; i < len(text); i++ {
		if text[i] >= utf8.RuneSelf || asciiSpace[text[i]] {
			clean = false
			break
		}
	}
	if clean {
		return text
	}
	var b strings.Builder
	b.Grow(len(text))
	for i := 0; i < len(text); {
		r, size := utf8.DecodeRuneInString(text[i:])
		if r == utf8.RuneError && size == 1 {
			b.WriteByte(text[i])
			i++
			continue
		}
		if !isSpaceRune(r) {
			b.WriteString(text[i : i+size])
		}
		i += size
	}
	return b.String()
}

// isSpaceRune reports whether a rune is layout, not content.
func isSpaceRune(r rune) bool {
	switch r {
	case '\uFEFF', '\u200B':
		// Zero-width no-break space and zero-width space: invisible, emitted
		// by some encoders, never content.
		return true
	}
	return unicode.IsSpace(r)
}

// markupFences open a tool-call marker: the protocol name between two bars,
// ASCII or full width, in the DSML framing some models emit as plain text.
var markupFences = []string{"|DSML|", "\uff5cDSML\uff5c"}

// stripToolMarkup removes the tool-call markers a lane leaves in the text when
// it cannot parse them into a tool call. A marker opens with '<' and ends at the
// first '>' on the same line; a marker that never closes is dropped to the end
// of its line, which is exactly what a truncated stream leaves behind.
func stripToolMarkup(text string) string {
	if !strings.Contains(text, "DSML") {
		return text
	}
	var b strings.Builder
	b.Grow(len(text))
	last := 0
	for i := 0; i < len(text); i++ {
		if text[i] != '<' {
			continue
		}
		end := markupEnd(text, i)
		if end <= i {
			continue
		}
		b.WriteString(text[last:i])
		last = end
		i = end - 1
	}
	if last == 0 {
		return text
	}
	b.WriteString(text[last:])
	return b.String()
}

// markupEnd reports the byte after the marker that starts at i, or 0 when the
// text there is not one.
func markupEnd(text string, i int) int {
	rest := text[i:]
	found := false
	for _, fence := range markupFences {
		if strings.HasPrefix(rest, "<"+fence) {
			found = true
			break
		}
	}
	if !found {
		return 0
	}
	if end := strings.IndexByte(rest, '>'); end >= 0 {
		return i + end + 1
	}
	if end := strings.IndexByte(rest, '\n'); end >= 0 {
		return i + end
	}
	return len(text)
}

func isASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= utf8.RuneSelf {
			return false
		}
	}
	return true
}

func writeFlag(h io.Writer, v bool) {
	if v {
		h.Write([]byte{1})
		return
	}
	h.Write([]byte{0})
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}
