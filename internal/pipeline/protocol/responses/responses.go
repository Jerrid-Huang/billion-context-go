// Package responses implements the pipeline protocol lane for OpenAI Responses
// requests (/v1/responses). ContentParts alias the original request body bytes;
// hashes are computed transiently while parsing and are not stored on the
// pipeline model.
package responses

import (
	"bytes"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"

	"billioncontext/internal/identity"
	"billioncontext/internal/pipeline"
	"billioncontext/internal/pipeline/protocol"
	"billioncontext/internal/pipeline/rawjson"
)

var _ protocol.Request = (*Request)(nil)

// Request is one parsed OpenAI Responses request plus everything needed to
// render a new outbound body.
type Request struct {
	body           []byte
	fields         []rawjson.Field
	hunits         []pipeline.Hunit
	tail           []pipeline.CoreMessage
	systemParts    []pipeline.ContentPart
	systemRole     string
	inputWasString bool
	toolsRaw       []byte
	toolsSet       bool
}

// SetTools replaces the outbound top-level tools array.
func (r *Request) SetTools(raw []byte) { r.toolsRaw = raw; r.toolsSet = true }

// Hunits returns the parsed conversation units.
func (r *Request) Hunits() []pipeline.Hunit { return r.hunits }

// Tail returns trailing reasoning that has no following body unit.
func (r *Request) Tail() []pipeline.CoreMessage { return r.tail }

// SystemParts returns the hoisted first system/developer message parts.
func (r *Request) SystemParts() []pipeline.ContentPart { return r.systemParts }

// SystemRole returns the original role of the hoisted system/developer message.
func (r *Request) SystemRole() string { return r.systemRole }

// Fields returns the parsed top-level request fields.
func (r *Request) Fields() []rawjson.Field { return r.fields }

func fieldOf(fields []rawjson.Field, key string) ([]byte, bool) {
	var out []byte
	found := false
	for i := range fields {
		if fields[i].Key == key {
			out = fields[i].ValueRaw
			found = true
		}
	}
	return out, found
}

func isJSONNull(raw []byte) bool {
	return bytes.Equal(bytes.TrimSpace(raw), []byte("null"))
}

func firstByte(raw []byte) byte {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return 0
	}
	return trimmed[0]
}

// Parse parses a /v1/responses request body. All ContentPart.Raw and
// ToolCall.Raw values are subslices of body and are never copied.
func Parse(body []byte) (*Request, error) {
	fields, located, inputWasString, err := locateResponses(body)
	if err != nil {
		return nil, err
	}
	req := &Request{body: body, fields: fields, inputWasString: inputWasString}
	blocks, err := hashResponses(located)
	if err != nil {
		return nil, err
	}
	messages, err := assembleResponsesMessages(blocks)
	if err != nil {
		return nil, err
	}
	units, tail, systemParts, systemRole := buildResponsesUnits(messages)
	req.hunits = units
	req.tail = tail
	req.systemParts = systemParts
	req.systemRole = systemRole
	return req, nil
}

// canHoistSystemUnit reports whether the leading unit is a plain
// system/developer message eligible for hoisting. Non-message unit types
// (toolcall, unplanned protocol items, ...) are never hoisted, even if their
// role is system or developer.
func canHoistSystemUnit(u pipeline.Hunit) bool {
	if u.Unit == nil || u.Unit.Body == nil || len(u.Unit.Reasonings) != 0 {
		return false
	}
	if u.Unit.Body.Type != pipeline.MessageTypeMessage {
		return false
	}
	role := u.Unit.Body.Role
	return role == "system" || role == "developer"
}

func itemTypeString(fields []rawjson.Field) (string, error) {
	v, ok := fieldOf(fields, "type")
	if !ok {
		return "", nil
	}
	if firstByte(v) != '"' {
		return "", errors.New("responses: item type must be a string")
	}
	s, err := identity.DecodeStringToken(v)
	if err != nil {
		return "", fmt.Errorf("responses: invalid item type: %w", err)
	}
	return s, nil
}

func parseImageObjectPart(fields []rawjson.Field) ([32]byte, error) {
	if _, ok := fieldOf(fields, "data"); ok {
		return [32]byte{}, errors.New("responses: input_image data field is not supported by protocol")
	}
	if v, ok := fieldOf(fields, "image_url"); ok {
		if firstByte(v) != '"' {
			return [32]byte{}, errors.New("responses: image_url must be a string")
		}
		token, err := imageURLToken(v)
		if err != nil {
			return [32]byte{}, err
		}
		h, err := hashImageURLToken(token)
		if err != nil {
			return [32]byte{}, err
		}
		if _, alsoFile := fieldOf(fields, "file_id"); alsoFile {
			return [32]byte{}, errors.New("responses: input_image must not set both image_url and file_id")
		}
		return h, nil
	}
	if v, ok := fieldOf(fields, "file_id"); ok {
		if firstByte(v) != '"' {
			return [32]byte{}, errors.New("responses: image file_id must be a string")
		}
		decoded, err := identity.DecodeStringToken(bytes.TrimSpace(v))
		if err != nil {
			return [32]byte{}, fmt.Errorf("responses: invalid image file_id: %w", err)
		}
		return identity.HashFileReference(decoded, "", false), nil
	}
	return [32]byte{}, errors.New("responses: image content part missing image source")
}

func parseFileObjectPart(fields []rawjson.Field) ([32]byte, error) {
	filename := ""
	hasFilename := false
	if v, ok := fieldOf(fields, "filename"); ok {
		if firstByte(v) != '"' {
			return [32]byte{}, errors.New("responses: input_file filename must be a string")
		}
		decoded, err := identity.DecodeStringToken(bytes.TrimSpace(v))
		if err != nil {
			return [32]byte{}, fmt.Errorf("responses: invalid input_file filename: %w", err)
		}
		filename, hasFilename = decoded, true
	}
	decodeSource := func(key string) (string, bool, error) {
		v, ok := fieldOf(fields, key)
		if !ok {
			return "", false, nil
		}
		if firstByte(v) != '"' {
			return "", true, fmt.Errorf("responses: input_file %s must be a string", key)
		}
		decoded, err := identity.DecodeStringToken(bytes.TrimSpace(v))
		if err != nil {
			return "", true, fmt.Errorf("responses: invalid input_file %s: %w", key, err)
		}
		return decoded, true, nil
	}
	fileData, hasFileData, err := decodeSource("file_data")
	if err != nil {
		return [32]byte{}, err
	}
	fileID, hasFileID, err := decodeSource("file_id")
	if err != nil {
		return [32]byte{}, err
	}
	fileURL, hasFileURL, err := decodeSource("file_url")
	if err != nil {
		return [32]byte{}, err
	}
	sources := 0
	if hasFileData {
		sources++
	}
	if hasFileID {
		sources++
	}
	if hasFileURL {
		sources++
	}
	if sources == 0 {
		return [32]byte{}, errors.New("responses: file content part missing file source")
	}
	if sources > 1 {
		return [32]byte{}, errors.New("responses: file content part has multiple sources")
	}
	switch {
	case hasFileData:
		h, err := identity.HashFileData(fileData, filename, hasFilename)
		if err != nil {
			return [32]byte{}, fmt.Errorf("responses: invalid file_data: %w", err)
		}
		return h, nil
	case hasFileID:
		return identity.HashFileReference(fileID, filename, hasFilename), nil
	default:
		if isDataURLString(fileURL) {
			h, err := identity.HashFileData(fileURL, filename, hasFilename)
			if err != nil {
				return [32]byte{}, fmt.Errorf("responses: invalid file_url: %w", err)
			}
			return h, nil
		}
		return identity.HashFileReference(fileURL, filename, hasFilename), nil
	}
}

func isDataURLString(s string) bool {
	return len(s) >= 5 && strings.EqualFold(s[:5], "data:")
}

func imageURLToken(value []byte) ([]byte, error) {
	switch firstByte(value) {
	case '"':
		return bytes.TrimSpace(value), nil
	case '{':
		fields, err := rawjson.ObjectFields(value)
		if err != nil {
			return nil, fmt.Errorf("responses: invalid image_url object: %w", err)
		}
		if urlToken, ok := fieldOf(fields, "url"); ok && firstByte(urlToken) == '"' {
			return bytes.TrimSpace(urlToken), nil
		}
		return nil, errors.New("responses: image_url object missing string url")
	default:
		return nil, errors.New("responses: image_url must be a string or an object")
	}
}

func hashImageURLToken(token []byte) ([32]byte, error) {
	decoded, err := identity.DecodeStringToken(token)
	if err != nil {
		return [32]byte{}, fmt.Errorf("responses: invalid image URL: %w", err)
	}
	h, err := identity.ImageURLHash(decoded)
	if err != nil {
		return [32]byte{}, err
	}
	return h, nil
}

func requiredStringField(fields []rawjson.Field, key string) (string, error) {
	v, ok := fieldOf(fields, key)
	if !ok {
		return "", fmt.Errorf("missing %s", key)
	}
	if firstByte(v) != '"' {
		return "", fmt.Errorf("%s must be a string", key)
	}
	s, err := identity.DecodeStringToken(bytes.TrimSpace(v))
	if err != nil {
		return "", fmt.Errorf("invalid %s: %w", key, err)
	}
	return s, nil
}

/* ----------------------------- Rendering ----------------------------- */

// renderWriter builds one outbound body with a hard size cap. Every write
// reserves space first, so the backing slice never grows past
// protocol.MaxRenderBytes and a write that would cross the limit leaves err
// set instead of allocating. After err is set all further writes are no-ops.
type renderWriter struct {
	buf   []byte
	limit int
	err   error
}

func newRenderWriter(capHint int) *renderWriter {
	if capHint <= 0 {
		capHint = 1024
	}
	if capHint > protocol.MaxRenderBytes {
		capHint = protocol.MaxRenderBytes
	}
	return &renderWriter{buf: make([]byte, 0, capHint), limit: protocol.MaxRenderBytes}
}

func (w *renderWriter) reserve(n int) {
	if w.err != nil {
		return
	}
	if n < 0 || n > w.limit-len(w.buf) {
		w.err = protocol.ErrOutboundTooLarge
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
	if newCap < 1024 {
		newCap = 1024
	}
	if newCap > w.limit {
		newCap = w.limit
	}
	next := make([]byte, len(w.buf), newCap)
	copy(next, w.buf)
	w.buf = next
}

// raw appends one complete raw fragment verbatim. The fragment is never
// inspected, trimmed, decoded, validated, or rewritten.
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

// text appends literal bytes (JSON punctuation and fixed synthetic shells).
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

const hexDigits = "0123456789abcdef"

// str appends a synthetic string as one complete JSON string token. Synthetic
// strings are protocol metadata (roles, tags, ids, summary text), never raw
// fragments. Escaping matches jsonkit.AppendString without allocating an
// intermediate encoded copy that could exceed the render cap.
func (w *renderWriter) str(s string) {
	if w.err != nil {
		return
	}
	if !utf8.ValidString(s) {
		s = sanitizeUTF8String(s)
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
	w.ch('"')
	if w.err != nil {
		return
	}
	start := 0
	for i := 0; i < len(s); i++ {
		c := s[i]
		var esc string
		switch c {
		case '"':
			esc = `\"`
		case '\\':
			esc = `\\`
		case '\n':
			esc = `\n`
		case '\r':
			esc = `\r`
		case '\t':
			esc = `\t`
		case '\b':
			esc = `\b`
		case '\f':
			esc = `\f`
		default:
			if c >= 0x20 {
				continue
			}
			if i > start {
				w.text(s[start:i])
				if w.err != nil {
					return
				}
			}
			w.text(`\u00`)
			w.ch(hexDigits[c>>4])
			w.ch(hexDigits[c&0x0f])
			if w.err != nil {
				return
			}
			start = i + 1
			continue
		}
		if i > start {
			w.text(s[start:i])
			if w.err != nil {
				return
			}
		}
		w.text(esc)
		if w.err != nil {
			return
		}
		start = i + 1
	}
	if start < len(s) {
		w.text(s[start:])
	}
	w.ch('"')
}

func needsJSONEscape(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c == '"' || c == '\\' || c < 0x20 {
			return true
		}
	}
	return false
}

// sanitizeUTF8String mirrors jsonkit's invalid-UTF-8 folding: every invalid
// byte becomes U+FFFD.
func sanitizeUTF8String(s string) string {
	out := make([]byte, 0, len(s)+8)
	for i := 0; i < len(s); {
		r, size := utf8.DecodeRuneInString(s[i:])
		if r == utf8.RuneError && size == 1 {
			out = append(out, "\uFFFD"...)
			i++
			continue
		}
		out = append(out, s[i:i+size]...)
		i += size
	}
	return string(out)
}

// responsesItems emits comma-separated items into an input array.
type responsesItems struct {
	w     *renderWriter
	first bool
}

func (it *responsesItems) sep() {
	if it.w.err != nil {
		return
	}
	if !it.first {
		it.w.ch(',')
	}
	it.first = false
}

// Render rebuilds the outbound request body, preserving every original
// top-level field except input, which is replaced by the rendered messages,
// appendix, and leading system message.
//
// Responses raw fragments are complete protocol items (or the whole string
// input value when the client sent a string). Render treats them as opaque
// bytes: it only places each raw fragment inside a fixed protocol shell
// (prefix + raw + suffix) or emits it verbatim. It never decodes, validates,
// filters, trims, or rewrites raw bytes. Tags are emitted as independent
// synthetic message items (or independent synthetic text blocks when the
// message has no raw fragment) and are never spliced into raw.
//
// The output buffer is preallocated up to protocol.MaxRenderBytes and stops
// early with protocol.ErrOutboundTooLarge as soon as a write would cross the
// cap; raw rendering returns a nil body on that error.
func (r *Request) Render(messages []protocol.RenderMessage, appendix []protocol.RenderMessage, systemText string) ([]byte, error) {
	out, err := r.render(messages, appendix, systemText)
	if err != nil {
		if errors.Is(err, protocol.ErrOutboundTooLarge) {
			return nil, protocol.ErrOutboundTooLarge
		}
		return nil, err
	}
	return out, nil
}

func (r *Request) render(messages []protocol.RenderMessage, appendix []protocol.RenderMessage, systemText string) ([]byte, error) {
	lastInput := -1
	lastTools := -1
	for i := range r.fields {
		if r.fields[i].Key == "input" {
			lastInput = i
		}
		if r.fields[i].Key == "tools" {
			lastTools = i
		}
	}
	capHint := len(r.body) + len(r.body)/32 + 4096
	if capHint < 1024 {
		capHint = 1024
	}
	if capHint > protocol.MaxRenderBytes {
		capHint = protocol.MaxRenderBytes
	}
	w := newRenderWriter(capHint)
	w.ch('{')
	firstField := true
	writeKey := func(key []byte) {
		if !firstField {
			w.ch(',')
		}
		firstField = false
		w.raw(key)
		w.ch(':')
	}
	wroteInput := false
	wroteTools := false
	for i := range r.fields {
		if w.err != nil {
			return nil, w.err
		}
		f := &r.fields[i]
		if r.toolsSet && f.Key == "tools" {
			if i != lastTools || wroteTools {
				continue
			}
			writeKey(f.KeyRaw)
			w.raw(r.toolsRaw)
			wroteTools = true
			continue
		}
		if f.Key == "input" {
			if i == lastInput {
				writeKey(f.KeyRaw)
				if err := r.appendInputValue(w, messages, appendix, systemText); err != nil {
					return nil, err
				}
				wroteInput = true
			}
			continue
		}
		writeKey(f.KeyRaw)
		w.raw(f.ValueRaw)
	}
	if !wroteInput {
		if w.err != nil {
			return nil, w.err
		}
		writeKey([]byte(`"input"`))
		if err := r.appendInputValue(w, messages, appendix, systemText); err != nil {
			return nil, err
		}
	}
	if r.toolsSet && !wroteTools {
		if w.err != nil {
			return nil, w.err
		}
		writeKey([]byte(`"tools"`))
		w.raw(r.toolsRaw)
	}
	w.ch('}')
	if w.err != nil {
		return nil, w.err
	}
	return w.buf, nil
}

func (r *Request) appendInputValue(w *renderWriter, messages []protocol.RenderMessage, appendix []protocol.RenderMessage, systemText string) error {
	if r.inputWasString && systemText == "" && len(r.systemParts) == 0 && len(appendix) == 0 && len(messages) == 1 {
		if appendStringInput(w, messages[0]) {
			return w.err
		}
	}
	w.ch('[')
	it := &responsesItems{w: w, first: true}
	if err := r.appendSystemItems(it, systemText); err != nil {
		return err
	}
	if err := appendResponsesList(it, messages); err != nil {
		return err
	}
	if err := appendResponsesList(it, appendix); err != nil {
		return err
	}
	w.ch(']')
	return w.err
}

// appendStringInput keeps a string input as a JSON string value when it is the
// sole message and has no tag. A tagged or otherwise rewritten message falls
// back to the array form so the tag can be emitted separately and the raw
// string token is never modified.
func appendStringInput(w *renderWriter, msg protocol.RenderMessage) bool {
	if msg.Type != pipeline.MessageTypeMessage || msg.Role != "user" || len(msg.Parts) != 1 {
		return false
	}
	part := msg.Parts[0]
	if len(part.Raw) > 0 {
		if msg.Tag == "" && part.Kind == pipeline.ContentKindString {
			w.raw(part.Raw)
			return true
		}
		return false
	}
	if part.Text != "" && msg.Tag == "" {
		w.str(part.Text)
		return true
	}
	return false
}

func nativeTextKind(role string) string {
	if role == "assistant" {
		return "output_text"
	}
	return "input_text"
}

func writeTextBlock(w *renderWriter, kind, text string) {
	w.text(`{"type":`)
	w.str(kind)
	w.text(`,"text":`)
	w.str(text)
	w.ch('}')
}

func writeSyntheticMessage(w *renderWriter, role string, texts []string) {
	w.text(`{"type":"message","role":`)
	w.str(role)
	w.text(`,"content":`)
	if len(texts) == 0 {
		w.text(`""`)
	} else {
		kind := nativeTextKind(role)
		w.ch('[')
		for i := range texts {
			if i > 0 {
				w.ch(',')
			}
			writeTextBlock(w, kind, texts[i])
		}
		w.ch(']')
	}
	w.ch('}')
}

func writeSyntheticReasoningText(w *renderWriter, text string) {
	w.text(`{"type":"reasoning","summary":[{"type":"summary_text","text":`)
	w.str(text)
	w.text(`}]}`)
}

func writeSyntheticToolResult(w *renderWriter, resultType, callID string, texts []string) {
	w.text(`{"type":`)
	w.str(resultType)
	w.text(`,"call_id":`)
	w.str(callID)
	w.text(`,"output":[`)
	for i := range texts {
		if i > 0 {
			w.ch(',')
		}
		writeTextBlock(w, "input_text", texts[i])
	}
	w.text(`]}`)
}

// writeRawMessageItem emits one raw content-field fragment wrapped in the
// fixed Responses message shell. Kind selects the shell; Raw is never
// inspected or rewritten.
func writeRawMessageItem(w *renderWriter, role string, part protocol.RenderPart) error {
	if len(part.Raw) == 0 {
		return errors.New("responses: empty raw render part")
	}
	switch part.Kind {
	case pipeline.ContentKindField:
		w.text(`{"type":"message","role":`)
		w.str(role)
		w.ch(',')
		w.raw(part.Raw)
	case pipeline.ContentKindString:
		w.text(`{"type":"message","role":`)
		w.str(role)
		w.text(`,"content":`)
		w.raw(part.Raw)
	default:
		return fmt.Errorf("responses: unsupported message part kind %q", part.Kind)
	}
	w.ch('}')
	return w.err
}

func (r *Request) appendSystemItems(it *responsesItems, systemText string) error {
	if len(r.systemParts) == 0 && systemText == "" {
		return nil
	}
	role := r.systemRole
	if role == "" {
		role = "system"
	}
	if systemText != "" {
		it.sep()
		writeSyntheticMessage(it.w, role, []string{systemText})
		if it.w.err != nil {
			return it.w.err
		}
	}
	for i := range r.systemParts {
		part := r.systemParts[i]
		if len(part.Raw) == 0 {
			continue
		}
		it.sep()
		if err := writeRawMessageItem(it.w, role, protocol.RenderPart{Raw: part.Raw, Kind: part.Kind}); err != nil {
			return err
		}
		if it.w.err != nil {
			return it.w.err
		}
	}
	return it.w.err
}

func responsesSyntheticRole(role string) string {
	if role == "" {
		return "assistant"
	}
	return role
}

func responsesNormalizedRole(msg protocol.RenderMessage) string {
	role := msg.Role
	if role == "" && (msg.Type == pipeline.MessageTypeToolCall || msg.Type == pipeline.MessageTypeReasoning) {
		return "assistant"
	}
	return role
}

type responsesItem struct {
	msg       protocol.RenderMessage
	reasoning []protocol.RenderMessage
}

func collectResponsesItems(list []protocol.RenderMessage) ([]responsesItem, []protocol.RenderMessage) {
	var items []responsesItem
	var pending []protocol.RenderMessage
	for i := range list {
		if list[i].Type == pipeline.MessageTypeReasoning {
			pending = append(pending, list[i])
			continue
		}
		items = append(items, responsesItem{msg: list[i], reasoning: pending})
		pending = nil
	}
	return items, pending
}

func appendResponsesList(it *responsesItems, list []protocol.RenderMessage) error {
	items, trailing := collectResponsesItems(list)
	for i := 0; i < len(items); {
		if it.w.err != nil {
			return it.w.err
		}
		item := items[i]
		msg := item.msg
		if msg.Type == pipeline.MessageTypeToolCall {
			role := responsesNormalizedRole(msg)
			j := i + 1
			for j < len(items) && items[j].msg.Type == pipeline.MessageTypeToolCall &&
				len(items[j].reasoning) == 0 && responsesNormalizedRole(items[j].msg) == role {
				j++
			}
			if err := renderResponsesToolGroup(it, nil, items[i:j]); err != nil {
				return err
			}
			i = j
			continue
		}
		headRole := responsesNormalizedRole(msg)
		if msg.Type == pipeline.MessageTypeMessage && headRole == "assistant" &&
			i+1 < len(items) && items[i+1].msg.Type == pipeline.MessageTypeToolCall &&
			len(items[i+1].reasoning) == 0 && responsesNormalizedRole(items[i+1].msg) == headRole {
			j := i + 1
			for j < len(items) && items[j].msg.Type == pipeline.MessageTypeToolCall &&
				len(items[j].reasoning) == 0 && responsesNormalizedRole(items[j].msg) == headRole {
				j++
			}
			if err := renderResponsesToolGroup(it, &item, items[i+1:j]); err != nil {
				return err
			}
			i = j
			continue
		}
		for k := range item.reasoning {
			if err := appendReasoningItems(it, item.reasoning[k]); err != nil {
				return err
			}
		}
		if err := appendMessageBody(it, msg); err != nil {
			return err
		}
		i++
	}
	for i := range trailing {
		if err := appendReasoningItems(it, trailing[i]); err != nil {
			return err
		}
	}
	return it.w.err
}

func renderResponsesToolGroup(it *responsesItems, head *responsesItem, tools []responsesItem) error {
	if head != nil {
		for i := range head.reasoning {
			if err := appendReasoningItems(it, head.reasoning[i]); err != nil {
				return err
			}
		}
		if err := appendMessageBody(it, head.msg); err != nil {
			return err
		}
	}
	for i := range tools {
		tool := tools[i]
		for j := range tool.reasoning {
			if err := appendReasoningItems(it, tool.reasoning[j]); err != nil {
				return err
			}
		}
		if tool.msg.Tag != "" {
			it.sep()
			writeSyntheticMessage(it.w, responsesSyntheticRole(tool.msg.Role), []string{tool.msg.Tag})
			if it.w.err != nil {
				return it.w.err
			}
		}
		call := tool.msg.ToolCall
		if call == nil || len(call.Raw) == 0 {
			return errors.New("responses: toolcall message missing tool_call raw")
		}
		it.sep()
		it.w.raw(call.Raw)
		if it.w.err != nil {
			return it.w.err
		}
	}
	for i := range tools {
		if err := appendToolOutputs(it, tools[i].msg); err != nil {
			return err
		}
	}
	return it.w.err
}

func appendToolOutputs(it *responsesItems, msg protocol.RenderMessage) error {
	call := msg.ToolCall
	resultType := "function_call_output"
	if call != nil && call.Kind == "custom_tool_call" {
		resultType = "custom_tool_call_output"
	}
	var pendingTexts []string
	flushTexts := func() error {
		if len(pendingTexts) == 0 {
			return nil
		}
		if call == nil || call.ID == "" {
			return errors.New("responses: tool_call metadata missing call_id")
		}
		it.sep()
		writeSyntheticToolResult(it.w, resultType, call.ID, pendingTexts)
		pendingTexts = pendingTexts[:0]
		if it.w.err != nil {
			return it.w.err
		}
		return nil
	}
	for i := range msg.Parts {
		if it.w.err != nil {
			return it.w.err
		}
		part := msg.Parts[i]
		if len(part.Raw) > 0 {
			if err := flushTexts(); err != nil {
				return err
			}
			if part.Kind != pipeline.ContentKindObject {
				return fmt.Errorf("responses: tool output raw must be an object, got kind %q", part.Kind)
			}
			it.sep()
			it.w.raw(part.Raw)
			if it.w.err != nil {
				return it.w.err
			}
			continue
		}
		if part.Text != "" {
			pendingTexts = append(pendingTexts, part.Text)
		}
	}
	if err := flushTexts(); err != nil {
		return err
	}
	return nil
}

func appendMessage(it *responsesItems, msg protocol.RenderMessage) error {
	switch msg.Type {
	case pipeline.MessageTypeMessage:
		return appendMessageItems(it, msg)
	case pipeline.MessageTypeReasoning:
		return appendReasoningItems(it, msg)
	case pipeline.MessageTypeToolCall:
		return renderResponsesToolGroup(it, nil, []responsesItem{{msg: msg}})
	default:
		return appendUnplannedItems(it, msg)
	}
}

func appendMessageBody(it *responsesItems, msg protocol.RenderMessage) error {
	switch msg.Type {
	case pipeline.MessageTypeMessage:
		return appendMessageItems(it, msg)
	case pipeline.MessageTypeReasoning:
		return appendReasoningItems(it, msg)
	case pipeline.MessageTypeToolCall:
		return renderResponsesToolGroup(it, nil, []responsesItem{{msg: msg}})
	default:
		return appendUnplannedItems(it, msg)
	}
}

// appendMessageItems emits each raw content-field fragment as an independent
// message item and wraps only synthetic Text parts. Raw parts are never
// parsed, filtered, or deduplicated.
func appendMessageItems(it *responsesItems, msg protocol.RenderMessage) error {
	role := msg.Role
	hasRaw := false
	for i := range msg.Parts {
		if len(msg.Parts[i].Raw) > 0 {
			hasRaw = true
			break
		}
	}
	tagPending := msg.Tag != ""
	if tagPending && hasRaw {
		it.sep()
		writeSyntheticMessage(it.w, responsesSyntheticRole(role), []string{msg.Tag})
		if it.w.err != nil {
			return it.w.err
		}
		tagPending = false
	}
	emitted := false
	for i := 0; i < len(msg.Parts); {
		if it.w.err != nil {
			return it.w.err
		}
		part := &msg.Parts[i]
		if len(part.Raw) > 0 {
			it.sep()
			if err := writeRawMessageItem(it.w, role, *part); err != nil {
				return err
			}
			if it.w.err != nil {
				return it.w.err
			}
			emitted = true
			i++
			continue
		}
		var texts []string
		for i < len(msg.Parts) && len(msg.Parts[i].Raw) == 0 {
			if msg.Parts[i].Text != "" {
				texts = append(texts, msg.Parts[i].Text)
			}
			i++
		}
		if len(texts) == 0 {
			continue
		}
		if tagPending {
			texts = append([]string{msg.Tag}, texts...)
			tagPending = false
		}
		it.sep()
		writeSyntheticMessage(it.w, role, texts)
		if it.w.err != nil {
			return it.w.err
		}
		emitted = true
	}
	if !emitted {
		var texts []string
		if tagPending {
			texts = []string{msg.Tag}
			tagPending = false
		}
		it.sep()
		writeSyntheticMessage(it.w, role, texts)
		if it.w.err != nil {
			return it.w.err
		}
	}
	return nil
}

func appendReasoningItems(it *responsesItems, msg protocol.RenderMessage) error {
	role := responsesSyntheticRole(msg.Role)
	hasRaw := false
	for i := range msg.Parts {
		if len(msg.Parts[i].Raw) > 0 {
			hasRaw = true
			break
		}
	}
	if msg.Tag != "" {
		it.sep()
		if hasRaw {
			writeSyntheticMessage(it.w, role, []string{msg.Tag})
		} else {
			writeSyntheticReasoningText(it.w, msg.Tag)
		}
		if it.w.err != nil {
			return it.w.err
		}
	}
	for i := range msg.Parts {
		if it.w.err != nil {
			return it.w.err
		}
		part := &msg.Parts[i]
		if len(part.Raw) > 0 {
			if part.Kind != pipeline.ContentKindObject {
				return fmt.Errorf("responses: reasoning raw must be an object, got kind %q", part.Kind)
			}
			it.sep()
			it.w.raw(part.Raw)
			if it.w.err != nil {
				return it.w.err
			}
			continue
		}
		if part.Text != "" {
			it.sep()
			writeSyntheticReasoningText(it.w, part.Text)
			if it.w.err != nil {
				return it.w.err
			}
		}
	}
	return nil
}

func appendUnplannedItems(it *responsesItems, msg protocol.RenderMessage) error {
	hasRaw := false
	for i := range msg.Parts {
		if len(msg.Parts[i].Raw) > 0 {
			hasRaw = true
			break
		}
	}
	if hasRaw && msg.Tag != "" {
		it.sep()
		writeSyntheticMessage(it.w, responsesSyntheticRole(msg.Role), []string{msg.Tag})
		if it.w.err != nil {
			return it.w.err
		}
	}
	count := 0
	for i := range msg.Parts {
		if it.w.err != nil {
			return it.w.err
		}
		part := msg.Parts[i]
		if len(part.Raw) == 0 {
			continue
		}
		if part.Kind != pipeline.ContentKindObject {
			return fmt.Errorf("responses: unplanned raw must be an object, got kind %q", part.Kind)
		}
		it.sep()
		it.w.raw(part.Raw)
		count++
		if it.w.err != nil {
			return it.w.err
		}
	}
	if count == 0 {
		return fmt.Errorf("responses: unsupported message type %q", msg.Type)
	}
	return nil
}
