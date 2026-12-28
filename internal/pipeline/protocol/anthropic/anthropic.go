// Package anthropic implements the Anthropic Messages pipeline lane: parsing
// the raw request body into hunits and rendering the outbound body while
// preserving every untouched top-level field.
package anthropic

import (
	"bytes"
	"errors"
	"fmt"
	"unicode/utf8"

	"billioncontext/internal/identity"
	"billioncontext/internal/jsonkit"
	"billioncontext/internal/pipeline"
	"billioncontext/internal/pipeline/protocol"
	"billioncontext/internal/pipeline/rawjson"
)

// Request is one parsed Anthropic Messages request body.
type Request struct {
	body                   []byte
	fields                 []rawjson.Field
	hunits                 []pipeline.Hunit
	tail                   []pipeline.CoreMessage
	systemParts            []pipeline.ContentPart
	systemRole             string
	originalSystem         []byte
	hasSystem              bool
	systemShape            anthSystemShape
	systemArrayInner       []byte
	systemArrayHasInterior bool
	toolsRaw               []byte
	toolsSet               bool
}

type anthSystemShape uint8

const (
	anthSystemAbsent anthSystemShape = iota
	anthSystemNull
	anthSystemString
	anthSystemObject
	anthSystemArray
	anthSystemOther
)

// SetTools replaces the outbound top-level tools array.
func (r *Request) SetTools(raw []byte) { r.toolsRaw = raw; r.toolsSet = true }

var _ protocol.Request = (*Request)(nil)

// Hunits returns the conversation units in request order.
func (r *Request) Hunits() []pipeline.Hunit { return r.hunits }

// Tail returns trailing reasoning that has no following unit.
func (r *Request) Tail() []pipeline.CoreMessage { return r.tail }

// SystemParts returns the parts hoisted out of the first system/developer
// message unit. The top-level system field is not a unit and is kept
// separately for rendering.
func (r *Request) SystemParts() []pipeline.ContentPart { return r.systemParts }

// SystemRole returns the role of the hoisted system unit, or "" when nothing
// was hoisted.
func (r *Request) SystemRole() string { return r.systemRole }

// Fields returns the parsed top-level request fields.
func (r *Request) Fields() []rawjson.Field { return r.fields }

// Parse scans the original body without copying content raw fragments. It runs
// the four per-lane parse stages: locate, hash, pair/merge, and build units.
func Parse(body []byte) (*Request, error) {
	fields, located, originalSystem, hasSystem, err := locateAnthropic(body)
	if err != nil {
		return nil, err
	}
	blocks, err := hashAnthropic(located)
	if err != nil {
		return nil, err
	}
	messages, err := assembleAnthropicMessages(blocks)
	if err != nil {
		return nil, err
	}
	units, tail, systemParts, systemRole := buildAnthropicUnits(messages)
	shape, arrayInner, arrayHasInterior := classifyAnthropicSystem(originalSystem, hasSystem)
	return &Request{
		body:                   body,
		fields:                 fields,
		hunits:                 units,
		tail:                   tail,
		systemParts:            systemParts,
		systemRole:             systemRole,
		originalSystem:         originalSystem,
		hasSystem:              hasSystem,
		systemShape:            shape,
		systemArrayInner:       arrayInner,
		systemArrayHasInterior: arrayHasInterior,
	}, nil
}

// classifyAnthropicSystem records the top-level system value shape at parse
// time so render never inspects raw bytes to choose a shell.
func classifyAnthropicSystem(raw []byte, has bool) (anthSystemShape, []byte, bool) {
	if !has {
		return anthSystemAbsent, nil, false
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return anthSystemOther, nil, false
	}
	switch trimmed[0] {
	case 'n':
		if bytes.Equal(trimmed, []byte("null")) {
			return anthSystemNull, nil, false
		}
		return anthSystemOther, nil, false
	case '"':
		return anthSystemString, nil, false
	case '{':
		return anthSystemObject, nil, false
	case '[':
		if trimmed[len(trimmed)-1] != ']' {
			return anthSystemOther, nil, false
		}
		inner := trimmed[1 : len(trimmed)-1]
		hasInterior := false
		for i := range inner {
			if !isJSONSpace(inner[i]) {
				hasInterior = true
				break
			}
		}
		return anthSystemArray, inner, hasInterior
	default:
		return anthSystemOther, nil, false
	}
}

func imageBlockHash(fields []rawjson.Field) ([32]byte, error) {
	sourceRaw, ok := lastField(fields, "source")
	if !ok {
		return [32]byte{}, errors.New("anthropic: image block missing source")
	}
	sourceFields, err := rawjson.ObjectFields(sourceRaw)
	if err != nil {
		return [32]byte{}, fmt.Errorf("anthropic: invalid image source: %w", err)
	}
	typeRaw, ok := lastField(sourceFields, "type")
	if !ok {
		return [32]byte{}, errors.New("anthropic: image source missing type")
	}
	sourceType, err := decodeStringToken(typeRaw)
	if err != nil {
		return [32]byte{}, fmt.Errorf("anthropic: invalid image source type: %w", err)
	}
	switch sourceType {
	case "base64":
		dataRaw, ok := lastField(sourceFields, "data")
		if !ok {
			return [32]byte{}, errors.New("anthropic: base64 image source missing data")
		}
		data, err := decodeStringToken(dataRaw)
		if err != nil {
			return [32]byte{}, fmt.Errorf("anthropic: invalid base64 image data: %w", err)
		}
		return identity.Base64ImageHash(data)
	case "url":
		urlRaw, ok := lastField(sourceFields, "url")
		if !ok {
			return [32]byte{}, errors.New("anthropic: url image source missing url")
		}
		urlStr, err := decodeStringToken(urlRaw)
		if err != nil {
			return [32]byte{}, fmt.Errorf("anthropic: invalid image url: %w", err)
		}
		return identity.ImageURLHash(urlStr)
	default:
		return [32]byte{}, fmt.Errorf("anthropic: unsupported image source type %q", sourceType)
	}
}

func blockType(fields []rawjson.Field) (string, error) {
	raw, ok := lastField(fields, "type")
	if !ok {
		return "", errors.New("anthropic: content block missing type")
	}
	typ, err := decodeStringToken(raw)
	if err != nil {
		return "", fmt.Errorf("anthropic: invalid content block type: %w", err)
	}
	return typ, nil
}

func lastField(fields []rawjson.Field, key string) ([]byte, bool) {
	var out []byte
	ok := false
	for i := range fields {
		if fields[i].Key == key {
			out = fields[i].ValueRaw
			ok = true
		}
	}
	return out, ok
}

func decodeStringToken(raw []byte) (string, error) {
	if trimmedFirst(raw) != '"' {
		return "", errors.New("expected JSON string")
	}
	return identity.DecodeStringToken(raw)
}

func trimmedFirst(b []byte) byte {
	for i := 0; i < len(b); i++ {
		switch b[i] {
		case ' ', '\t', '\n', '\r':
			continue
		}
		return b[i]
	}
	return 0
}

// MaxRenderBytes and ErrOutboundTooLarge are aliases of the shared protocol
// render limit so the server can recognize over-limit renders across lanes.
const MaxRenderBytes = protocol.MaxRenderBytes

var ErrOutboundTooLarge = protocol.ErrOutboundTooLarge

// renderWriter builds one outbound body with a hard size cap. Every append
// reserves space first, so the backing slice is bounded by MaxRenderBytes and a
// write that would cross the limit leaves err set instead of growing. After err
// is set all further writes are no-ops.
type renderWriter struct {
	buf   []byte
	limit int
	err   error
}

func newRenderWriter(capHint int) *renderWriter {
	if capHint <= 0 {
		capHint = 64
	}
	if capHint > MaxRenderBytes {
		capHint = MaxRenderBytes
	}
	return &renderWriter{buf: make([]byte, 0, capHint), limit: MaxRenderBytes}
}

func (w *renderWriter) reserve(n int) {
	if w.err != nil {
		return
	}
	if n < 0 || n > w.limit-len(w.buf) {
		w.err = ErrOutboundTooLarge
		return
	}
	need := len(w.buf) + n
	if need <= cap(w.buf) {
		return
	}
	newCap := cap(w.buf) * 2
	if newCap < need {
		newCap = need
	}
	if newCap < 64 {
		newCap = 64
	}
	if newCap > w.limit {
		newCap = w.limit
	}
	next := make([]byte, len(w.buf), newCap)
	copy(next, w.buf)
	w.buf = next
}

// raw appends one complete raw fragment verbatim. The fragment is never
// inspected, decoded, validated, or rewritten.
func (w *renderWriter) raw(p []byte) {
	if w.err != nil {
		return
	}
	w.reserve(len(p))
	if w.err != nil {
		return
	}
	w.buf = append(w.buf, p...)
}

// text appends literal bytes (JSON punctuation and synthetic protocol shells).
func (w *renderWriter) text(s string) {
	if w.err != nil {
		return
	}
	w.reserve(len(s))
	if w.err != nil {
		return
	}
	w.buf = append(w.buf, s...)
}

func (w *renderWriter) ch(c byte) {
	if w.err != nil {
		return
	}
	w.reserve(1)
	if w.err != nil {
		return
	}
	w.buf = append(w.buf, c)
}

// str appends a synthetic string as a complete JSON string token. Synthetic
// strings are protocol metadata (roles, tags, ids, system text), never raw
// fragments.
func (w *renderWriter) str(s string) {
	if w.err != nil {
		return
	}
	if !needsJSONEscape(s) {
		w.reserve(len(s) + 2)
		if w.err != nil {
			return
		}
		w.buf = append(w.buf, '"')
		w.buf = append(w.buf, s...)
		w.buf = append(w.buf, '"')
		return
	}
	remaining := w.limit - len(w.buf)
	// Worst case: every input byte becomes a 6-byte \u00XX escape, plus quotes.
	worst := 6*len(s) + 2
	if worst <= remaining && len(w.buf)+worst <= cap(w.buf) {
		w.buf = jsonkit.AppendString(w.buf, s)
		return
	}
	encoded := jsonkit.AppendString(nil, s)
	if len(encoded) > remaining {
		w.err = ErrOutboundTooLarge
		return
	}
	w.reserve(len(encoded))
	if w.err != nil {
		return
	}
	w.buf = append(w.buf, encoded...)
}

// needsJSONEscape reports whether jsonkit.AppendString would change any byte
// of s (quotes, backslash, C0 controls, or invalid UTF-8 folding).
func needsJSONEscape(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c == '"' || c == '\\' || c < 0x20 {
			return true
		}
	}
	return !utf8.ValidString(s)
}

// Render rebuilds the outbound body: all untouched top-level fields are kept
// verbatim, messages are replaced, and the system field receives the original
// top-level system plus nonempty systemText. The leading system message hoisted
// out of messages is rendered back inside the messages array.
//
// Raw fragments are opaque bytes: render only places them inside fixed
// protocol shells (prefix + raw + suffix). It never decodes, validates,
// parses, strips, or rewrites raw content. Tags and synthetic text become
// their own text blocks, never spliced into raw, and multiple raw parts are
// never combined into one fragment.
// The output buffer is preallocated up to MaxRenderBytes and rendering stops
// early with ErrOutboundTooLarge as soon as a write would cross that cap.
func (r *Request) Render(messages []protocol.RenderMessage, appendix []protocol.RenderMessage, systemText string) ([]byte, error) {
	out, err := r.render(messages, appendix, systemText)
	if err != nil {
		if errors.Is(err, ErrOutboundTooLarge) {
			return nil, ErrOutboundTooLarge
		}
		return nil, err
	}
	return out, nil
}

func (r *Request) render(messages []protocol.RenderMessage, appendix []protocol.RenderMessage, systemText string) ([]byte, error) {
	plan, err := planMessages(r, messages, appendix)
	if err != nil {
		return nil, err
	}
	return r.replaceBody(plan, systemText)
}

func (r *Request) replaceBody(plan *anthPlan, systemText string) ([]byte, error) {
	fields := r.fields
	capHint := len(r.body)
	if capHint > 0 {
		capHint += capHint/32 + 1024
	} else {
		capHint = 1024
	}
	w := newRenderWriter(capHint)
	w.ch('{')
	first := true
	writeKey := func(keyRaw []byte) {
		if !first {
			w.ch(',')
		}
		first = false
		w.raw(keyRaw)
		w.ch(':')
	}
	systemWritten := false
	messagesWritten := false
	lastTools := -1
	for i := range fields {
		if fields[i].Key == "tools" {
			lastTools = i
		}
	}
	toolsWritten := false
	for i, f := range fields {
		if w.err != nil {
			return nil, w.err
		}
		if r.toolsSet && f.Key == "tools" {
			if i != lastTools || toolsWritten {
				continue
			}
			writeKey(f.KeyRaw)
			w.raw(r.toolsRaw)
			toolsWritten = true
			continue
		}
		switch f.Key {
		case "messages":
			if !r.hasSystem && !systemWritten && r.systemNeedsWrite(systemText) {
				writeKey([]byte(`"system"`))
				if err := r.appendSystem(w, systemText); err != nil {
					return nil, err
				}
				systemWritten = true
			}
			writeKey(f.KeyRaw)
			appendDrafts(w, plan)
			messagesWritten = true
		case "system":
			writeKey(f.KeyRaw)
			if err := r.appendSystem(w, systemText); err != nil {
				if w.err != nil {
					return nil, w.err
				}
				return nil, err
			}
			systemWritten = true
		default:
			writeKey(f.KeyRaw)
			w.raw(f.ValueRaw)
		}
	}
	if !systemWritten && r.systemNeedsWrite(systemText) {
		writeKey([]byte(`"system"`))
		if err := r.appendSystem(w, systemText); err != nil {
			if w.err != nil {
				return nil, w.err
			}
			return nil, err
		}
	}
	if !messagesWritten {
		writeKey([]byte(`"messages"`))
		appendDrafts(w, plan)
	}
	if r.toolsSet && !toolsWritten {
		writeKey([]byte(`"tools"`))
		w.raw(r.toolsRaw)
	}
	w.ch('}')
	if w.err != nil {
		return nil, w.err
	}
	return w.buf, nil
}

func isJSONSpace(c byte) bool {
	return c == ' ' || c == '\t' || c == '\n' || c == '\r'
}

// systemNeedsWrite reports whether the outbound body carries a system field.
func (r *Request) systemNeedsWrite(systemText string) bool {
	return r.hasSystem || systemText != ""
}

// appendSystem writes the outbound system value. Synthetic systemText is
// emitted before the original top-level system. The leading system message
// hoisted out of messages is rendered inside messages instead and is never
// merged into this field. The top-level system raw is preserved verbatim when
// systemText is empty; raw shape decisions use the parse-recorded shape.
func (r *Request) appendSystem(w *renderWriter, systemText string) error {
	if systemText == "" {
		if r.hasSystem {
			w.raw(r.originalSystem)
		}
		return nil
	}
	origPresent := r.hasSystem && r.systemShape != anthSystemNull
	if origPresent && r.systemShape == anthSystemArray {
		return r.appendSystemArray(w, systemText)
	}
	w.ch('[')
	appendSyntheticTextBlock(w, systemText)
	if origPresent {
		switch r.systemShape {
		case anthSystemString:
			w.ch(',')
			w.text(`{"type":"text","text":`)
			w.raw(r.originalSystem)
			w.ch('}')
		case anthSystemObject:
			w.ch(',')
			w.raw(r.originalSystem)
		default:
			return errors.New("anthropic: invalid system field")
		}
	}
	w.ch(']')
	return nil
}

// appendSystemArray inserts synthetic systemText at the outer bracket boundary
// of the original system array. The original array interior is copied verbatim;
// its bracket spans were located at parse time.
func (r *Request) appendSystemArray(w *renderWriter, systemText string) error {
	if r.systemShape != anthSystemArray {
		return errors.New("anthropic: invalid system array")
	}
	w.ch('[')
	first := true
	separator := func() {
		if !first {
			w.ch(',')
		}
		first = false
	}
	if systemText != "" {
		separator()
		appendSyntheticTextBlock(w, systemText)
	}
	if r.systemArrayHasInterior {
		separator()
		w.raw(r.systemArrayInner)
	}
	w.ch(']')
	return nil
}

func appendSyntheticTextBlock(w *renderWriter, text string) {
	w.text(`{"type":"text","text":`)
	w.str(text)
	w.ch('}')
}

type anthOutKind uint8

const (
	anthOutObject anthOutKind = iota
	anthOutStringToken
	anthOutText
	anthOutSyntheticToolResult
)

type anthOutBlock struct {
	kind  anthOutKind
	raw   []byte
	text  string
	id    string
	texts []string
}

type anthOutMessage struct {
	role   string
	scalar []byte
	blocks []anthOutBlock
}

type anthPlan struct {
	messages       []anthOutMessage
	pendingResults []anthOutBlock
}

type anthItem struct {
	msg        protocol.RenderMessage
	reasonings []protocol.RenderMessage
}

type anthLastKind uint8

const (
	anthLastNone anthLastKind = iota
	anthLastAssistantMessage
	anthLastAssistantTool
	anthLastOther
)

func planMessages(r *Request, messages, appendix []protocol.RenderMessage) (*anthPlan, error) {
	plan := &anthPlan{}
	if r != nil && len(r.systemParts) > 0 {
		parts := make([]protocol.RenderPart, 0, len(r.systemParts))
		for i := range r.systemParts {
			part := r.systemParts[i]
			if len(part.Raw) == 0 {
				continue
			}
			parts = append(parts, protocol.RenderPart{Raw: part.Raw, Kind: part.Kind})
		}
		if len(parts) > 0 {
			role := r.systemRole
			if role == "" {
				role = "system"
			}
			out, err := buildAnthMessage(role, parts, "", nil)
			if err != nil {
				return nil, err
			}
			plan.messages = append(plan.messages, out)
		}
	}
	if err := plan.processList(messages); err != nil {
		return nil, err
	}
	if err := plan.processList(appendix); err != nil {
		return nil, err
	}
	return plan, nil
}

func (p *anthPlan) processList(msgs []protocol.RenderMessage) error {
	items, tail := splitAnthReasonings(msgs)
	last := anthLastNone
	for i := range items {
		var err error
		last, err = p.processItem(items[i], last)
		if err != nil {
			return err
		}
	}
	if err := p.flushResults(); err != nil {
		return err
	}
	for i := range tail {
		if err := p.renderStandaloneReasoning(tail[i]); err != nil {
			return err
		}
	}
	return nil
}

func splitAnthReasonings(msgs []protocol.RenderMessage) ([]anthItem, []protocol.RenderMessage) {
	var items []anthItem
	var pending []protocol.RenderMessage
	for i := range msgs {
		m := msgs[i]
		if m.Type == pipeline.MessageTypeReasoning {
			pending = append(pending, m)
			continue
		}
		items = append(items, anthItem{msg: m, reasonings: pending})
		pending = nil
	}
	return items, pending
}

func (p *anthPlan) flushResults() error {
	if len(p.pendingResults) == 0 {
		return nil
	}
	blocks := p.pendingResults
	p.pendingResults = nil
	p.messages = append(p.messages, anthOutMessage{role: "user", blocks: blocks})
	return nil
}

func (p *anthPlan) processItem(item anthItem, last anthLastKind) (anthLastKind, error) {
	if item.msg.Type == pipeline.MessageTypeToolCall {
		return p.processToolItem(item, last)
	}
	if err := p.flushResults(); err != nil {
		return last, err
	}
	role := item.msg.Role
	if role == "" {
		role = "user"
	}
	attach, standalone := splitAnthReasoningsForRole(item.reasonings, role)
	for i := range standalone {
		if err := p.renderStandaloneReasoning(standalone[i]); err != nil {
			return anthLastOther, err
		}
	}
	out, err := buildAnthMessage(role, item.msg.Parts, item.msg.Tag, attach)
	if err != nil {
		return anthLastOther, err
	}
	p.messages = append(p.messages, out)
	if role == "assistant" && item.msg.Type == pipeline.MessageTypeMessage {
		return anthLastAssistantMessage, nil
	}
	return anthLastOther, nil
}

func anthReasoningRole(m protocol.RenderMessage) string {
	if m.Role != "" {
		return m.Role
	}
	return "assistant"
}

func anthAttachableReasoning(m protocol.RenderMessage) bool {
	if m.Tag != "" || len(m.Parts) == 0 {
		return false
	}
	for i := range m.Parts {
		if len(m.Parts[i].Raw) == 0 || m.Parts[i].Kind != pipeline.ContentKindObject {
			return false
		}
	}
	return true
}

func splitAnthReasoningsForRole(reasonings []protocol.RenderMessage, targetRole string) ([]anthOutBlock, []protocol.RenderMessage) {
	var attach []anthOutBlock
	var standalone []protocol.RenderMessage
	for i := range reasonings {
		r := reasonings[i]
		if !anthAttachableReasoning(r) || anthReasoningRole(r) != targetRole {
			standalone = append(standalone, r)
			continue
		}
		for j := range r.Parts {
			attach = append(attach, anthOutBlock{kind: anthOutObject, raw: r.Parts[j].Raw})
		}
	}
	return attach, standalone
}

func (p *anthPlan) renderStandaloneReasoning(m protocol.RenderMessage) error {
	role := anthReasoningRole(m)
	blocks := make([]anthOutBlock, 0, len(m.Parts)+1)
	if m.Tag != "" {
		blocks = append(blocks, anthOutBlock{kind: anthOutText, text: m.Tag})
	}
	for i := range m.Parts {
		part := m.Parts[i]
		if len(part.Raw) > 0 {
			if part.Kind != pipeline.ContentKindObject {
				return fmt.Errorf("anthropic: reasoning raw must be an object, got kind %q", part.Kind)
			}
			blocks = append(blocks, anthOutBlock{kind: anthOutObject, raw: part.Raw})
			continue
		}
		blocks = append(blocks, anthOutBlock{kind: anthOutText, text: part.Text})
	}
	if len(blocks) == 0 {
		return nil
	}
	p.messages = append(p.messages, anthOutMessage{role: role, blocks: blocks})
	return nil
}

func buildAnthMessage(role string, parts []protocol.RenderPart, tag string, attach []anthOutBlock) (anthOutMessage, error) {
	if len(parts) == 1 && len(parts[0].Raw) > 0 && parts[0].Kind == pipeline.ContentKindString && tag == "" && len(attach) == 0 {
		return anthOutMessage{role: role, scalar: parts[0].Raw}, nil
	}
	blocks := make([]anthOutBlock, 0, len(attach)+len(parts)+1)
	blocks = append(blocks, attach...)
	if tag != "" {
		blocks = append(blocks, anthOutBlock{kind: anthOutText, text: tag})
	}
	for i := range parts {
		part := parts[i]
		if len(part.Raw) == 0 {
			blocks = append(blocks, anthOutBlock{kind: anthOutText, text: part.Text})
			continue
		}
		switch part.Kind {
		case pipeline.ContentKindString:
			blocks = append(blocks, anthOutBlock{kind: anthOutStringToken, raw: part.Raw})
		case pipeline.ContentKindObject:
			blocks = append(blocks, anthOutBlock{kind: anthOutObject, raw: part.Raw})
		default:
			return anthOutMessage{}, fmt.Errorf("anthropic: unsupported content kind %q", part.Kind)
		}
	}
	if len(blocks) == 0 {
		return anthOutMessage{role: role, scalar: []byte(`""`)}, nil
	}
	return anthOutMessage{role: role, blocks: blocks}, nil
}

func appendToolUseBlock(m anthOutMessage, raw []byte) anthOutMessage {
	if m.scalar != nil {
		m.blocks = append(m.blocks, anthOutBlock{kind: anthOutStringToken, raw: m.scalar})
		m.scalar = nil
	}
	m.blocks = append(m.blocks, anthOutBlock{kind: anthOutObject, raw: raw})
	return m
}

func (p *anthPlan) processToolItem(item anthItem, last anthLastKind) (anthLastKind, error) {
	msg := item.msg
	call := msg.ToolCall
	if call == nil || len(call.Raw) == 0 {
		return last, errors.New("anthropic: toolcall message missing tool_call")
	}
	if call.ID == "" {
		return last, errors.New("anthropic: tool_use metadata missing id")
	}
	if call.Kind != "" && call.Kind != "tool_use" {
		return last, fmt.Errorf("anthropic: unsupported tool_call kind %q", call.Kind)
	}
	attach, standalone := splitAnthReasoningsForRole(item.reasonings, "assistant")
	hasReasoning := len(item.reasonings) > 0
	canMerge := !hasReasoning && (last == anthLastAssistantMessage || last == anthLastAssistantTool) && len(p.messages) > 0
	if !canMerge {
		if err := p.flushResults(); err != nil {
			return last, err
		}
		for i := range standalone {
			if err := p.renderStandaloneReasoning(standalone[i]); err != nil {
				return last, err
			}
		}
		blocks := make([]anthOutBlock, 0, len(attach)+1)
		blocks = append(blocks, attach...)
		blocks = append(blocks, anthOutBlock{kind: anthOutObject, raw: call.Raw})
		p.messages = append(p.messages, anthOutMessage{role: "assistant", blocks: blocks})
	} else {
		p.messages[len(p.messages)-1] = appendToolUseBlock(p.messages[len(p.messages)-1], call.Raw)
	}
	if err := p.appendToolResults(msg); err != nil {
		return last, err
	}
	return anthLastAssistantTool, nil
}

func (p *anthPlan) appendToolResults(msg protocol.RenderMessage) error {
	call := msg.ToolCall
	if msg.Tag != "" {
		p.pendingResults = append(p.pendingResults, anthOutBlock{kind: anthOutText, text: msg.Tag})
	}
	emitted := false
	var texts []string
	flushTexts := func() {
		if len(texts) == 0 {
			return
		}
		p.pendingResults = append(p.pendingResults, anthOutBlock{
			kind:  anthOutSyntheticToolResult,
			id:    call.ID,
			texts: append([]string(nil), texts...),
		})
		texts = nil
		emitted = true
	}
	for i := range msg.Parts {
		part := msg.Parts[i]
		if len(part.Raw) > 0 {
			if part.Kind != pipeline.ContentKindObject {
				return fmt.Errorf("anthropic: tool result raw must be an object, got kind %q", part.Kind)
			}
			flushTexts()
			p.pendingResults = append(p.pendingResults, anthOutBlock{kind: anthOutObject, raw: part.Raw})
			emitted = true
			continue
		}
		texts = append(texts, part.Text)
	}
	flushTexts()
	if !emitted {
		p.pendingResults = append(p.pendingResults, anthOutBlock{kind: anthOutSyntheticToolResult, id: call.ID})
	}
	return nil
}

func appendDrafts(w *renderWriter, plan *anthPlan) {
	w.ch('[')
	for i := range plan.messages {
		if i > 0 {
			w.ch(',')
		}
		appendAnthMessage(w, plan.messages[i])
	}
	w.ch(']')
}

func appendAnthMessage(w *renderWriter, m anthOutMessage) {
	w.text(`{"role":`)
	w.str(m.role)
	w.text(`,"content":`)
	if m.scalar != nil {
		w.raw(m.scalar)
		w.ch('}')
		return
	}
	w.ch('[')
	for i := range m.blocks {
		if i > 0 {
			w.ch(',')
		}
		appendAnthOutBlock(w, m.blocks[i])
	}
	w.ch(']')
	w.ch('}')
}

func appendAnthOutBlock(w *renderWriter, b anthOutBlock) {
	switch b.kind {
	case anthOutObject:
		w.raw(b.raw)
	case anthOutStringToken:
		w.text(`{"type":"text","text":`)
		w.raw(b.raw)
		w.ch('}')
	case anthOutText:
		appendSyntheticTextBlock(w, b.text)
	case anthOutSyntheticToolResult:
		w.text(`{"type":"tool_result","tool_use_id":`)
		w.str(b.id)
		w.text(`,"content":`)
		if len(b.texts) == 0 {
			w.text(`""`)
		} else {
			w.ch('[')
			for i := range b.texts {
				if i > 0 {
					w.ch(',')
				}
				appendSyntheticTextBlock(w, b.texts[i])
			}
			w.ch(']')
		}
		w.ch('}')
	}
}
