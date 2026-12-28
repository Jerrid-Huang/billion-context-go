package openai

import (
	"errors"
	"fmt"
	"unicode/utf8"

	"billioncontext/internal/jsonkit"
	"billioncontext/internal/pipeline"
	"billioncontext/internal/pipeline/protocol"
)

// MaxRenderBytes and ErrOutboundTooLarge are aliases of the shared protocol
// render limit so the server can recognize over-limit renders across lanes.
const MaxRenderBytes = protocol.MaxRenderBytes

var ErrOutboundTooLarge = protocol.ErrOutboundTooLarge

// renderWriter builds one outbound body with a hard size cap. Every append
// reserves space first, so the backing slice is bounded by MaxRenderBytes and
// a write that would cross the limit leaves err set instead of growing. After
// err is set all further writes are no-ops.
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

func isAssistantRole(role string) bool {
	return role == "" || role == "assistant"
}

func isLegacyToolCall(call *pipeline.ToolCall) bool {
	return call != nil && call.Kind == "function_call"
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
// inspected, decoded, or rewritten.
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
// strings are protocol metadata (roles, tags, ids, summary text), never raw
// fragments.
func (w *renderWriter) str(s string) {
	if w.err != nil {
		return
	}
	if !needsJSONEscape(s) {
		// Common case (roles, ids, plain synthetic text): no escapes and valid
		// UTF-8, so jsonkit.AppendString would emit the string verbatim between
		// quotes. Appending it directly avoids the encoder's temporary copy.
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

// Render rebuilds the outbound Chat Completions body from the client's
// top-level fields, replacing only messages. The leading hoisted system parts
// and systemText become the first system/developer message; messages are then
// emitted in order and appendix messages are appended after them.
//
// Raw fragments are opaque bytes: render only places them inside fixed
// protocol shells (prefix + raw + suffix). It never decodes, validates,
// parses, strips, or rewrites raw escapes or structure. Tags are emitted as
// separate synthetic text pieces before raw parts, never spliced into raw.
// The buffer is preallocated up to MaxRenderBytes and rendering stops early
// with ErrOutboundTooLarge as soon as a write would cross that cap.
func (r Request) Render(messages []protocol.RenderMessage, appendix []protocol.RenderMessage, systemText string) ([]byte, error) {
	out, err := r.render(messages, appendix, systemText)
	if err != nil {
		if errors.Is(err, ErrOutboundTooLarge) {
			return nil, ErrOutboundTooLarge
		}
		return nil, err
	}
	return out, nil
}

func (r Request) render(messages []protocol.RenderMessage, appendix []protocol.RenderMessage, systemText string) ([]byte, error) {
	lastMessages := -1
	lastTools := -1
	for i := range r.fields {
		if r.fields[i].Key == "messages" {
			lastMessages = i
		}
		if r.fields[i].Key == "tools" {
			lastTools = i
		}
	}
	capHint := r.bodyLen
	if capHint <= 0 {
		capHint = 1024
	} else {
		capHint += capHint/32 + 1024
	}
	if capHint > MaxRenderBytes {
		capHint = MaxRenderBytes
	}
	w := newRenderWriter(capHint)
	w.ch('{')
	firstField := true
	wroteMessages := false
	wroteTools := false
	writeMessagesField := func() error {
		if !firstField {
			w.ch(',')
		}
		firstField = false
		w.text(`"messages":`)
		return r.appendMessagesArray(w, messages, appendix, systemText)
	}
	for i := range r.fields {
		if w.err != nil {
			return nil, w.err
		}
		field := r.fields[i]
		if r.toolsSet && field.Key == "tools" {
			if i != lastTools || wroteTools {
				continue
			}
			if !firstField {
				w.ch(',')
			}
			firstField = false
			w.raw(field.KeyRaw)
			w.ch(':')
			w.raw(r.toolsRaw)
			wroteTools = true
			continue
		}
		if field.Key == "messages" {
			if i != lastMessages {
				continue
			}
			if err := writeMessagesField(); err != nil {
				return nil, err
			}
			wroteMessages = true
			continue
		}
		if !firstField {
			w.ch(',')
		}
		firstField = false
		w.raw(field.KeyRaw)
		w.ch(':')
		w.raw(field.ValueRaw)
	}
	if !wroteMessages {
		if err := writeMessagesField(); err != nil {
			return nil, err
		}
	}
	if w.err != nil {
		return nil, w.err
	}
	if r.toolsSet && !wroteTools {
		if !firstField {
			w.ch(',')
		}
		w.text(`"tools":`)
		w.raw(r.toolsRaw)
	}
	w.ch('}')
	if w.err != nil {
		return nil, w.err
	}
	return w.buf, nil
}

func (r Request) appendMessagesArray(w *renderWriter, messages []protocol.RenderMessage, appendix []protocol.RenderMessage, systemText string) error {
	if w.err != nil {
		return w.err
	}
	w.ch('[')
	first := true
	sep := func() {
		if !first {
			w.ch(',')
		}
		first = false
	}
	// Static ACP system text is synthetic and becomes its own system message.
	if systemText != "" {
		sep()
		role := r.systemRole
		if role == "" {
			role = "system"
		}
		writeOpenAISynthMessage(w, role, []string{systemText})
	}
	// The hoisted leading system/developer unit stays in messages. Each raw
	// content-field fragment is emitted as its own message unchanged.
	if len(r.systemParts) > 0 {
		role := r.systemRole
		if role == "" {
			role = "system"
		}
		for i := range r.systemParts {
			part := r.systemParts[i]
			if len(part.Raw) == 0 {
				continue
			}
			sep()
			if err := writeOpenAIRawMessage(w, role, protocol.RenderPart{Raw: part.Raw, Kind: part.Kind}, nil); err != nil {
				return err
			}
		}
	}
	var err error
	first, err = appendOpenAIList(w, messages, first)
	if err != nil {
		return err
	}
	if w.err != nil {
		return w.err
	}
	first, err = appendOpenAIList(w, appendix, first)
	if err != nil {
		return err
	}
	if w.err != nil {
		return w.err
	}
	w.ch(']')
	return nil
}

func writeOpenAISynthMessage(w *renderWriter, role string, texts []string) {
	w.text(`{"role":`)
	w.str(role)
	w.text(`,"content":`)
	if len(texts) == 0 {
		w.str("")
		w.ch('}')
		return
	}
	w.ch('[')
	for i := range texts {
		if i > 0 {
			w.ch(',')
		}
		writeOpenAITextBlock(w, texts[i])
	}
	w.ch(']')
	w.ch('}')
}

func writeOpenAITextBlock(w *renderWriter, text string) {
	w.text(`{"type":"text","text":`)
	w.str(text)
	w.ch('}')
}

func writeOpenAIReasoningFields(w *renderWriter, parts []protocol.RenderPart) {
	for i := range parts {
		w.ch(',')
		w.raw(parts[i].Raw)
	}
}

// writeOpenAIRawMessage writes one message whose content is a raw fragment.
// Kind selects the fixed shell; raw bytes are never inspected.
func writeOpenAIRawMessage(w *renderWriter, role string, part protocol.RenderPart, reasoning []protocol.RenderPart) error {
	if len(part.Raw) == 0 {
		return errors.New("openai: empty raw render part")
	}
	w.text(`{"role":`)
	w.str(role)
	switch part.Kind {
	case pipeline.ContentKindField:
		w.ch(',')
		w.raw(part.Raw)
	case pipeline.ContentKindString:
		w.text(`,"content":`)
		w.raw(part.Raw)
	case pipeline.ContentKindObject:
		w.text(`,"content":[`)
		w.raw(part.Raw)
		w.ch(']')
	default:
		return fmt.Errorf("openai: unsupported content kind %q", part.Kind)
	}
	writeOpenAIReasoningFields(w, reasoning)
	w.ch('}')
	return w.err
}

type openAIOut struct {
	role     string
	kind     pipeline.ContentKind
	raw      []byte
	texts    []string
	hasTexts bool
	// hasContent is true when a content field must be emitted. It is false for
	// an assistant message that only carries tool calls.
	hasContent bool
	reasoning  []protocol.RenderPart
}

func writeOpenAIOut(w *renderWriter, out openAIOut, tools *openAIToolFields) error {
	w.text(`{"role":`)
	w.str(out.role)
	if out.kind != "" {
		switch out.kind {
		case pipeline.ContentKindField:
			w.ch(',')
			w.raw(out.raw)
		case pipeline.ContentKindString:
			w.text(`,"content":`)
			w.raw(out.raw)
		case pipeline.ContentKindObject:
			w.text(`,"content":[`)
			w.raw(out.raw)
			w.ch(']')
		default:
			return fmt.Errorf("openai: unsupported content kind %q", out.kind)
		}
	} else if out.hasContent {
		w.text(`,"content":`)
		if out.hasTexts && len(out.texts) > 0 {
			w.ch('[')
			for i := range out.texts {
				if i > 0 {
					w.ch(',')
				}
				writeOpenAITextBlock(w, out.texts[i])
			}
			w.ch(']')
		} else {
			w.str("")
		}
	} else if tools != nil {
		w.text(`,"content":null`)
	}
	writeOpenAIReasoningFields(w, out.reasoning)
	if tools != nil {
		if err := writeOpenAIToolFields(w, tools); err != nil {
			return err
		}
	}
	w.ch('}')
	return w.err
}

type openAIToolFields struct {
	modern []*pipeline.ToolCall
	legacy *pipeline.ToolCall
}

func writeOpenAIToolFields(w *renderWriter, tools *openAIToolFields) error {
	if tools == nil {
		return nil
	}
	if tools.legacy != nil {
		if len(tools.modern) > 0 {
			return errors.New("openai: mixed legacy and modern tool calls")
		}
		if tools.legacy == nil {
			return nil
		}
		if tools.legacy.Name == "" {
			return errors.New("function_call metadata missing name")
		}
		if len(tools.legacy.Raw) == 0 {
			return errors.New("missing function_call raw fragment")
		}
		w.ch(',')
		w.raw(tools.legacy.Raw)
		return w.err
	}
	if len(tools.modern) == 0 {
		return nil
	}
	w.text(`,"tool_calls":[`)
	for i := range tools.modern {
		call := tools.modern[i]
		if call == nil || len(call.Raw) == 0 {
			return errors.New("missing tool call raw fragment")
		}
		if call.Kind != "" && call.Kind != "tool_calls" {
			return fmt.Errorf("openai: unsupported tool call kind %q", call.Kind)
		}
		if call.ID == "" {
			return errors.New("tool call metadata missing id")
		}
		if i > 0 {
			w.ch(',')
		}
		w.raw(call.Raw)
	}
	w.ch(']')
	return w.err
}

type openAIListWriter struct {
	w     *renderWriter
	first bool
}

func (l *openAIListWriter) sep() {
	if l.w.err != nil {
		return
	}
	if !l.first {
		l.w.ch(',')
	}
	l.first = false
}

func openAIRoleFor(role string, typ pipeline.MessageType) string {
	if role != "" {
		return role
	}
	if typ == pipeline.MessageTypeToolCall {
		return "assistant"
	}
	return role
}

func openAIMessageRole(m protocol.RenderMessage) string {
	return openAIRoleFor(m.Role, m.Type)
}

type openAIItem struct {
	msg       protocol.RenderMessage
	reasoning []protocol.RenderMessage
}

func openAIReasoningRole(m protocol.RenderMessage) string {
	if m.Role != "" {
		return m.Role
	}
	return "assistant"
}

func openAIReasoningPartValid(p protocol.RenderPart) bool {
	return len(p.Raw) > 0 && p.Kind == pipeline.ContentKindField
}

// splitReasonings separates raw reasoning field fragments that can be attached
// to the following message from reasoning that must be emitted as its own
// message (role mismatch, synthetic text, or tag).
func splitReasonings(reasonings []protocol.RenderMessage, targetRole string) (attach []protocol.RenderPart, standalone []protocol.RenderMessage) {
	for i := range reasonings {
		r := reasonings[i]
		if r.Tag != "" || len(r.Parts) == 0 || openAIReasoningRole(r) != targetRole {
			standalone = append(standalone, r)
			continue
		}
		ok := true
		for j := range r.Parts {
			if !openAIReasoningPartValid(r.Parts[j]) {
				ok = false
				break
			}
		}
		if !ok {
			standalone = append(standalone, r)
			continue
		}
		for j := range r.Parts {
			attach = append(attach, r.Parts[j])
		}
	}
	return attach, standalone
}

func appendOpenAIList(w *renderWriter, list []protocol.RenderMessage, first bool) (bool, error) {
	lw := &openAIListWriter{w: w, first: first}
	var items []openAIItem
	var pending []protocol.RenderMessage
	for i := range list {
		if list[i].Type == pipeline.MessageTypeReasoning {
			pending = append(pending, list[i])
			continue
		}
		items = append(items, openAIItem{msg: list[i], reasoning: pending})
		pending = nil
	}
	for i := 0; i < len(items); {
		if w.err != nil {
			return lw.first, w.err
		}
		it := items[i]
		if it.msg.Type == pipeline.MessageTypeToolCall {
			j := i + 1
			for j < len(items) && items[j].msg.Type == pipeline.MessageTypeToolCall &&
				len(items[j].reasoning) == 0 && openAIMessageRole(items[j].msg) == openAIMessageRole(it.msg) {
				j++
			}
			tools := append([]openAIItem(nil), items[i:j]...)
			if err := renderOpenAIToolGroup(lw, nil, tools); err != nil {
				return lw.first, err
			}
			i = j
			continue
		}
		if it.msg.Type == pipeline.MessageTypeMessage && isAssistantRole(openAIMessageRole(it.msg)) &&
			i+1 < len(items) && items[i+1].msg.Type == pipeline.MessageTypeToolCall &&
			len(items[i+1].reasoning) == 0 {
			j := i + 1
			for j < len(items) && items[j].msg.Type == pipeline.MessageTypeToolCall &&
				len(items[j].reasoning) == 0 &&
				openAIMessageRole(items[j].msg) == openAIMessageRole(it.msg) {
				j++
			}
			tools := append([]openAIItem(nil), items[i+1:j]...)
			if err := renderOpenAIToolGroup(lw, &it, tools); err != nil {
				return lw.first, err
			}
			i = j
			continue
		}
		if err := renderOpenAIMessageItem(lw, it.msg, it.reasoning); err != nil {
			return lw.first, err
		}
		i++
	}
	for i := range pending {
		if err := renderOpenAIStandaloneReasoning(lw, pending[i]); err != nil {
			return lw.first, err
		}
	}
	return lw.first, w.err
}

func openAIMessageHasRaw(m protocol.RenderMessage) bool {
	for i := range m.Parts {
		if len(m.Parts[i].Raw) > 0 {
			return true
		}
	}
	return false
}

func buildOpenAIOutputs(role string, parts []protocol.RenderPart) ([]openAIOut, error) {
	var outs []openAIOut
	var texts []string
	hasTexts := false
	flushTexts := func() {
		if !hasTexts {
			return
		}
		outs = append(outs, openAIOut{role: role, texts: texts, hasTexts: true, hasContent: true})
		texts = nil
		hasTexts = false
	}
	for i := range parts {
		part := parts[i]
		if len(part.Raw) > 0 {
			flushTexts()
			switch part.Kind {
			case pipeline.ContentKindField, pipeline.ContentKindString, pipeline.ContentKindObject:
				outs = append(outs, openAIOut{role: role, kind: part.Kind, raw: part.Raw, hasContent: true})
			default:
				return nil, fmt.Errorf("openai: unsupported content kind %q", part.Kind)
			}
			continue
		}
		hasTexts = true
		texts = append(texts, part.Text)
	}
	flushTexts()
	return outs, nil
}

func attachOpenAIReasoning(outs []openAIOut, attach []protocol.RenderPart) {
	if len(attach) == 0 || len(outs) == 0 {
		return
	}
	outs[0].reasoning = append(outs[0].reasoning, attach...)
}

func renderOpenAIStandaloneReasoning(lw *openAIListWriter, m protocol.RenderMessage) error {
	role := openAIReasoningRole(m)
	if m.Tag != "" {
		lw.sep()
		writeOpenAISynthMessage(lw.w, role, []string{m.Tag})
	}
	var rawFields []protocol.RenderPart
	var texts []string
	for i := range m.Parts {
		part := m.Parts[i]
		if len(part.Raw) > 0 && part.Kind == pipeline.ContentKindField {
			rawFields = append(rawFields, part)
			continue
		}
		if len(part.Raw) > 0 {
			return fmt.Errorf("openai: unsupported reasoning content kind %q", part.Kind)
		}
		texts = append(texts, part.Text)
	}
	if len(rawFields) > 0 {
		lw.sep()
		lw.w.text(`{"role":`)
		lw.w.str(role)
		lw.w.text(`,"content":null`)
		writeOpenAIReasoningFields(lw.w, rawFields)
		lw.w.ch('}')
	}
	for _, text := range texts {
		lw.sep()
		lw.w.text(`{"role":`)
		lw.w.str(role)
		lw.w.text(`,"content":"","reasoning_content":`)
		lw.w.str(text)
		lw.w.ch('}')
	}
	if len(rawFields) == 0 && len(texts) == 0 && m.Tag == "" {
		lw.sep()
		lw.w.text(`{"role":`)
		lw.w.str(role)
		lw.w.text(`,"content":""`)
		lw.w.ch('}')
	}
	return lw.w.err
}

func renderOpenAIMessageItem(lw *openAIListWriter, msg protocol.RenderMessage, reasonings []protocol.RenderMessage) error {
	role := msg.Role
	targetRole := role
	if targetRole == "" && len(reasonings) > 0 {
		targetRole = "assistant"
		role = "assistant"
	}
	attach, standalone := splitReasonings(reasonings, targetRole)
	for i := range standalone {
		if err := renderOpenAIStandaloneReasoning(lw, standalone[i]); err != nil {
			return err
		}
	}
	outs, err := buildOpenAIOutputs(role, msg.Parts)
	if err != nil {
		return err
	}
	if len(outs) == 0 {
		outs = append(outs, openAIOut{role: role, hasContent: true})
	}
	tagHandled := false
	if msg.Tag != "" {
		if openAIMessageHasRaw(msg) {
			lw.sep()
			writeOpenAISynthMessage(lw.w, role, []string{msg.Tag})
			tagHandled = true
		} else {
			outs[0].texts = append([]string{msg.Tag}, outs[0].texts...)
			outs[0].hasTexts = true
			outs[0].hasContent = true
			outs[0].kind = ""
			outs[0].raw = nil
			tagHandled = true
		}
	}
	if len(attach) > 0 {
		if len(outs) == 0 {
			outs = append(outs, openAIOut{role: role, hasContent: true})
		}
		outs[0].reasoning = append(outs[0].reasoning, attach...)
	}
	for i := range outs {
		lw.sep()
		if err := writeOpenAIOut(lw.w, outs[i], nil); err != nil {
			return err
		}
	}
	_ = tagHandled
	return lw.w.err
}

func renderOpenAIToolGroup(lw *openAIListWriter, head *openAIItem, tools []openAIItem) error {
	role := "assistant"
	var toolFields openAIToolFields
	if head != nil {
		role = openAIMessageRole(head.msg)
	}
	for i := range tools {
		call := tools[i].msg.ToolCall
		if call == nil || len(call.Raw) == 0 {
			return errors.New("openai: toolcall message missing tool_call")
		}
		if call.Kind == "function_call" {
			if toolFields.legacy != nil {
				return errors.New("openai: multiple function_call entries in one message")
			}
			toolFields.legacy = call
			continue
		}
		toolFields.modern = append(toolFields.modern, call)
	}
	var outs []openAIOut
	var attach []protocol.RenderPart
	var standalone []protocol.RenderMessage
	if head != nil && head.msg.Type != pipeline.MessageTypeToolCall {
		target := openAIMessageRole(head.msg)
		attach, standalone = splitReasonings(head.reasoning, target)
		for i := range standalone {
			if err := renderOpenAIStandaloneReasoning(lw, standalone[i]); err != nil {
				return err
			}
		}
		if head.msg.Tag != "" {
			lw.sep()
			writeOpenAISynthMessage(lw.w, target, []string{head.msg.Tag})
		}
		var err error
		outs, err = buildOpenAIOutputs(target, head.msg.Parts)
		if err != nil {
			return err
		}
		if len(outs) == 0 {
			outs = append(outs, openAIOut{role: target, reasoning: attach})
		} else {
			attachOpenAIReasoning(outs, attach)
		}
	} else {
		if len(tools) > 0 {
			first := tools[0]
			role = openAIMessageRole(first.msg)
			attach, standalone = splitReasonings(first.reasoning, role)
			for i := range standalone {
				if err := renderOpenAIStandaloneReasoning(lw, standalone[i]); err != nil {
					return err
				}
			}
		}
		outs = append(outs, openAIOut{role: role, reasoning: attach})
	}
	for i := 0; i < len(outs)-1; i++ {
		lw.sep()
		if err := writeOpenAIOut(lw.w, outs[i], nil); err != nil {
			return err
		}
	}
	last := outs[len(outs)-1]
	lw.sep()
	if err := writeOpenAIOut(lw.w, last, &toolFields); err != nil {
		return err
	}
	// Tool results are complete raw messages and follow all calls in the group.
	for i := range tools {
		toolMsg := tools[i].msg
		if toolMsg.Tag != "" {
			lw.sep()
			writeOpenAISynthMessage(lw.w, openAIMessageRole(toolMsg), []string{toolMsg.Tag})
		}
		for j := range toolMsg.Parts {
			part := toolMsg.Parts[j]
			if len(part.Raw) > 0 {
				if part.Kind != pipeline.ContentKindObject {
					return fmt.Errorf("openai: tool result raw must be an object, got kind %q", part.Kind)
				}
				lw.sep()
				lw.w.raw(part.Raw)
				if lw.w.err != nil {
					return lw.w.err
				}
				continue
			}
			lw.sep()
			writeOpenAISynthToolResult(lw.w, toolMsg, part.Text)
			if lw.w.err != nil {
				return lw.w.err
			}
		}
	}
	return lw.w.err
}

func writeOpenAISynthToolResult(w *renderWriter, msg protocol.RenderMessage, text string) {
	call := msg.ToolCall
	if call != nil && call.Kind == "function_call" {
		w.text(`{"role":"function","name":`)
		w.str(call.Name)
	} else {
		id := ""
		if call != nil {
			id = call.ID
		}
		w.text(`{"role":"tool","tool_call_id":`)
		w.str(id)
	}
	w.text(`,"content":[`)
	writeOpenAITextBlock(w, text)
	w.ch(']')
	w.ch('}')
}
