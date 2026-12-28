// Package google parses and renders Gemini generateContent requests for the
// new pipeline. Raw content parts and tool-call fragments are always direct
// subslices of the original request body.
package google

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

var _ protocol.Request = (*Request)(nil)

// Request is one parsed Gemini request. Its body slices keep the original
// request bytes alive; all content raw fields alias that body.
type Request struct {
	body        []byte
	fields      []rawjson.Field
	hunits      []pipeline.Hunit
	tail        []pipeline.CoreMessage
	systemParts []pipeline.ContentPart
	systemRole  string
	systemMeta  googleSystemMeta
	systemKey   string
	toolsRaw    []byte
	toolsSet    bool
}

// googleSystemMeta holds the parse-time plan for the top-level
// systemInstruction field. Render only consumes these opaque raw fragments
// and never parses or trims systemInstruction raw bytes again.
type googleSystemMeta struct {
	raw       []byte
	present   bool
	isObject  bool
	fields    []rawjson.Field
	parts     [][]byte
	lastParts int
}

func parseGoogleSystemMeta(raw []byte) googleSystemMeta {
	meta := googleSystemMeta{lastParts: -1}
	if len(bytes.TrimSpace(raw)) == 0 {
		return meta
	}
	meta.present = true
	meta.raw = raw
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return meta
	}
	fields, err := rawjson.ObjectFields(trimmed)
	if err != nil {
		return meta
	}
	meta.isObject = true
	meta.fields = fields
	for i := range fields {
		if fields[i].Key != "parts" {
			continue
		}
		meta.lastParts = i
		items, err := rawjson.ArrayItems(fields[i].ValueRaw)
		if err != nil {
			meta.parts = nil
			continue
		}
		parts := make([][]byte, 0, len(items))
		for _, item := range items {
			if len(bytes.TrimSpace(item)) == 0 {
				continue
			}
			parts = append(parts, item)
		}
		meta.parts = parts
	}
	return meta
}

// SetTools replaces the outbound top-level tools array.
func (r *Request) SetTools(raw []byte) { r.toolsRaw = raw; r.toolsSet = true }

// Hunits returns the parsed units.
func (r *Request) Hunits() []pipeline.Hunit { return r.hunits }

// Tail returns trailing reasoning with no following body unit.
func (r *Request) Tail() []pipeline.CoreMessage { return r.tail }

// SystemParts returns parts hoisted from the first system/developer unit.
func (r *Request) SystemParts() []pipeline.ContentPart { return r.systemParts }

// SystemRole returns the role of the hoisted system unit, or empty when none.
func (r *Request) SystemRole() string { return r.systemRole }

// Fields returns the parsed top-level request fields.
func (r *Request) Fields() []rawjson.Field { return r.fields }

// Parse scans body raw JSON without copying any content raw fragment. It runs
// the four per-lane parse stages: locate, hash, pair/merge, and build units.
func Parse(body []byte) (*Request, error) {
	req := &Request{body: body}
	fields, located, systemRaw, systemKey, err := locateGoogle(body)
	if err != nil {
		return nil, err
	}
	req.fields = fields
	req.systemMeta = parseGoogleSystemMeta(systemRaw)
	req.systemKey = systemKey
	blocks, err := hashGoogle(located)
	if err != nil {
		return nil, err
	}
	messages, err := assembleGoogleMessages(blocks)
	if err != nil {
		return nil, err
	}
	units, tail, systemParts, systemRole := buildGoogleUnits(messages)
	req.hunits = units
	req.tail = tail
	req.systemParts = systemParts
	req.systemRole = systemRole
	return req, nil
}

func aliasValue(raw []byte, keys ...string) ([]byte, bool) {
	for _, key := range keys {
		if value, ok := rawjson.FieldValue(raw, key); ok {
			return value, true
		}
	}
	return nil, false
}

func decodeBoolToken(raw []byte) (bool, bool) {
	switch string(bytes.TrimSpace(raw)) {
	case "true":
		return true, true
	case "false":
		return false, true
	}
	return false, false
}

func decodeOptionalString(raw []byte) (string, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '"' {
		return "", errors.New("expected a JSON string")
	}
	return identity.DecodeStringToken(trimmed)
}

func parseFunctionCall(raw []byte) (string, string, [32]byte, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return "", "", [32]byte{}, errors.New("google: functionCall must be an object")
	}
	nameRaw, ok := rawjson.FieldValue(trimmed, "name")
	if !ok {
		return "", "", [32]byte{}, errors.New("google: functionCall missing name")
	}
	name, err := decodeOptionalString(nameRaw)
	if err != nil {
		return "", "", [32]byte{}, fmt.Errorf("google: invalid functionCall name: %w", err)
	}
	if name == "" {
		return "", "", [32]byte{}, errors.New("google: invalid functionCall name: empty")
	}
	id := ""
	if idRaw, ok := rawjson.FieldValue(trimmed, "id"); ok {
		id, err = decodeOptionalString(idRaw)
		if err != nil {
			return "", "", [32]byte{}, fmt.Errorf("google: invalid functionCall id: %w", err)
		}
	}
	argsRaw, ok := rawjson.FieldValue(trimmed, "args")
	if !ok {
		return "", "", [32]byte{}, errors.New("google: functionCall missing args")
	}
	argsToken := bytes.TrimSpace(argsRaw)
	if len(argsToken) == 0 || argsToken[0] != '{' {
		return "", "", [32]byte{}, errors.New("google: functionCall args must be an object")
	}
	argsHash, err := identity.ToolArgsHash(argsToken)
	if err != nil {
		return "", "", [32]byte{}, fmt.Errorf("google: invalid functionCall args: %w", err)
	}
	return name, id, identity.ToolCallHash(name, argsHash), nil
}

func parseFunctionResponseHeader(raw []byte) (string, string, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return "", "", errors.New("google: functionResponse must be an object")
	}
	nameRaw, ok := rawjson.FieldValue(trimmed, "name")
	if !ok {
		return "", "", errors.New("google: functionResponse missing name")
	}
	name, err := decodeOptionalString(nameRaw)
	if err != nil {
		return "", "", fmt.Errorf("google: invalid functionResponse name: %w", err)
	}
	if name == "" {
		return "", "", errors.New("google: invalid functionResponse name: empty")
	}
	id := ""
	if idRaw, ok := rawjson.FieldValue(trimmed, "id"); ok {
		id, err = decodeOptionalString(idRaw)
		if err != nil {
			return "", "", fmt.Errorf("google: invalid functionResponse id: %w", err)
		}
	}
	return name, id, nil
}

func hasDirectImageKey(objectRaw []byte) bool {
	if len(objectRaw) == 0 || objectRaw[0] != '{' {
		return false
	}
	for _, key := range []string{"inlineData", "inline_data", "fileData", "file_data"} {
		if _, ok := rawjson.FieldValue(objectRaw, key); ok {
			return true
		}
	}
	return false
}

func hashImageObject(objectRaw []byte) ([32]byte, error) {
	if inlineRaw, ok := aliasValue(objectRaw, "inlineData", "inline_data"); ok {
		return hashInlineDataValue(inlineRaw)
	}
	if fileRaw, ok := aliasValue(objectRaw, "fileData", "file_data"); ok {
		return hashFileDataValue(fileRaw)
	}
	return [32]byte{}, errors.New("google: image part lacks inlineData/fileData")
}

func hashInlineDataValue(raw []byte) ([32]byte, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return [32]byte{}, errors.New("google: inlineData must be an object")
	}
	dataRaw, ok := rawjson.FieldValue(trimmed, "data")
	if !ok {
		return [32]byte{}, errors.New("google: inlineData missing data")
	}
	data, err := decodeOptionalString(dataRaw)
	if err != nil {
		return [32]byte{}, fmt.Errorf("google: invalid inlineData data: %w", err)
	}
	hash, err := identity.Base64ImageHash(data)
	if err != nil {
		return [32]byte{}, err
	}
	return hash, nil
}

func hashFileDataValue(raw []byte) ([32]byte, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return [32]byte{}, errors.New("google: fileData must be an object")
	}
	uriRaw, ok := aliasValue(trimmed, "fileUri", "file_uri")
	if !ok {
		return [32]byte{}, errors.New("google: fileData missing fileUri")
	}
	uri, err := decodeOptionalString(uriRaw)
	if err != nil {
		return [32]byte{}, fmt.Errorf("google: invalid fileData fileUri: %w", err)
	}
	hash, err := identity.ImageURLHash(uri)
	if err != nil {
		return [32]byte{}, err
	}
	return hash, nil
}

// ----- rendering -----

// MaxRenderBytes and ErrOutboundTooLarge alias the shared protocol render
// limit so every lane reports the same cap through Request.Render.
const MaxRenderBytes = protocol.MaxRenderBytes

var ErrOutboundTooLarge = protocol.ErrOutboundTooLarge

// renderWriter builds one outbound body with a hard size cap. Every append
// reserves space first, so the backing slice never grows past MaxRenderBytes;
// after the first over-limit write it records ErrOutboundTooLarge and all
// further writes are no-ops.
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

// text appends literal bytes: JSON punctuation and fixed protocol shells.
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

// str appends one complete JSON string token for synthetic protocol metadata
// (roles, tags, names, ids, summary text), never a raw fragment.
func (w *renderWriter) str(s string) {
	if w.err != nil {
		return
	}
	remaining := w.limit - len(w.buf)
	if len(s)+2 > remaining {
		w.err = ErrOutboundTooLarge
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
	// When the worst-case escaped form fits in already reserved capacity,
	// encode directly into the output buffer; otherwise encode a bounded
	// temporary and check it before appending.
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

type gPartKind uint8

const (
	renderRawKind gPartKind = iota
	renderTextKind
)

// gPart is one outbound Gemini part before it is written. A raw part keeps the
// original fragment plus its ContentKind shell selector; a synthetic text part
// is a string the lane wraps in a native text-part shell. extra holds field
// fragments (such as thoughtSignature) appended inside the part's JSON object.
type gPart struct {
	kind        gPartKind
	contentKind pipeline.ContentKind
	raw         []byte
	text        string
	thought     bool
	extra       [][]byte
}

type contentEntry struct {
	role  string
	parts []gPart
}

type contentsBuilder struct {
	entries           []contentEntry
	current           int
	hasCurrent        bool
	pendingResults    []gPart
	pendingSignatures [][]byte
	lastKind          string
	lastRole          string
}

func (b *contentsBuilder) startContent(role string) {
	b.entries = append(b.entries, contentEntry{role: role})
	b.current = len(b.entries) - 1
	b.hasCurrent = true
}

func (b *contentsBuilder) appendPart(part gPart) {
	if !b.hasCurrent {
		b.startContent("")
	}
	b.entries[b.current].parts = append(b.entries[b.current].parts, part)
}

func (b *contentsBuilder) appendParts(parts []gPart) {
	for _, part := range parts {
		b.appendPart(part)
	}
}

func (b *contentsBuilder) flushToolResults() {
	if len(b.pendingResults) == 0 {
		return
	}
	b.startContent("user")
	b.appendParts(b.pendingResults)
	b.pendingResults = nil
	b.lastKind = "result"
	b.lastRole = "user"
}

func (b *contentsBuilder) breakMerge() {
	b.lastKind = "other"
	b.lastRole = ""
}

func (b *contentsBuilder) writeTo(w *renderWriter) {
	w.ch('[')
	first := true
	for i := range b.entries {
		if w.err != nil {
			return
		}
		entry := &b.entries[i]
		if len(entry.parts) == 0 {
			continue
		}
		if !first {
			w.ch(',')
		}
		first = false
		w.text(`{"role":`)
		w.str(entry.role)
		w.text(`,"parts":[`)
		writePartList(w, entry.parts)
		w.text(`]}`)
	}
	w.ch(']')
}

func googleContentRole(role string) string {
	if role == "model" || role == "assistant" {
		return "model"
	}
	return "user"
}

func textPart(text string, thought bool) gPart {
	return gPart{kind: renderTextKind, text: text, thought: thought}
}

func (b *contentsBuilder) adoptSignatures(part *gPart) {
	if len(b.pendingSignatures) == 0 {
		return
	}
	part.extra = append(part.extra, b.pendingSignatures...)
	b.pendingSignatures = nil
}

// renderPart converts one render input part without decoding, validating, or
// rewriting any raw bytes. The part's ContentKind decides its shell:
// ContentKindString is a bare JSON string token wrapped as {"text":<raw>},
// ContentKindField is a field fragment wrapped as {<raw>}, and
// ContentKindObject is a complete JSON object emitted verbatim. Synthetic text
// becomes a native text part. ContentKindThoughtSignature is held until the
// next body part (or tool call) adopts it.
func renderPart(b *contentsBuilder, part protocol.RenderPart, thought, attachSignature bool) (gPart, bool, error) {
	if len(part.Raw) > 0 {
		switch part.Kind {
		case pipeline.ContentKindField, pipeline.ContentKindString:
			p := gPart{kind: renderRawKind, contentKind: part.Kind, raw: part.Raw, thought: thought}
			if attachSignature {
				b.adoptSignatures(&p)
			}
			return p, true, nil
		case pipeline.ContentKindObject:
			return gPart{kind: renderRawKind, contentKind: part.Kind, raw: part.Raw}, true, nil
		case pipeline.ContentKindThoughtSignature:
			b.pendingSignatures = append(b.pendingSignatures, part.Raw)
			return gPart{}, false, nil
		default:
			return gPart{}, false, fmt.Errorf("google: unsupported content kind %q", part.Kind)
		}
	}
	if part.Text == "" {
		return gPart{}, false, nil
	}
	p := textPart(part.Text, thought)
	if attachSignature {
		b.adoptSignatures(&p)
	}
	return p, true, nil
}

// renderRoleMessage emits tag as a separate synthetic text part ahead of the
// message's raw parts. The tag is never spliced into a raw fragment.
func renderRoleMessage(b *contentsBuilder, msg protocol.RenderMessage) ([]gPart, error) {
	thought := msg.Type == pipeline.MessageTypeReasoning
	attachSignature := msg.Type != pipeline.MessageTypeReasoning
	parts := make([]gPart, 0, len(msg.Parts)+1)
	if msg.Tag != "" {
		parts = append(parts, textPart(msg.Tag, thought))
	}
	for _, part := range msg.Parts {
		gp, ok, err := renderPart(b, part, thought, attachSignature)
		if err != nil {
			return nil, err
		}
		if ok {
			parts = append(parts, gp)
		}
	}
	return parts, nil
}

func writePartList(w *renderWriter, parts []gPart) {
	for i := range parts {
		if w.err != nil {
			return
		}
		if i > 0 {
			w.ch(',')
		}
		writePart(w, parts[i])
	}
}

func writePart(w *renderWriter, part gPart) {
	if w.err != nil {
		return
	}
	switch part.kind {
	case renderRawKind:
		switch part.contentKind {
		case pipeline.ContentKindField:
			w.ch('{')
			w.raw(part.raw)
			writePartTail(w, part)
			w.ch('}')
		case pipeline.ContentKindString:
			w.text(`{"text":`)
			w.raw(part.raw)
			writePartTail(w, part)
			w.ch('}')
		case pipeline.ContentKindObject:
			w.raw(part.raw)
		}
	case renderTextKind:
		w.text(`{"text":`)
		w.str(part.text)
		writePartTail(w, part)
		w.ch('}')
	}
}

func writePartTail(w *renderWriter, part gPart) {
	if part.thought {
		w.text(`,"thought":true`)
	}
	for _, field := range part.extra {
		w.ch(',')
		w.raw(field)
	}
}

func (r *Request) renderList(contents *contentsBuilder, list []protocol.RenderMessage) error {
	var pending []protocol.RenderMessage
	for i := range list {
		msg := list[i]
		if msg.Type == pipeline.MessageTypeReasoning {
			pending = append(pending, msg)
			continue
		}
		var err error
		if msg.Type == pipeline.MessageTypeToolCall {
			err = r.renderToolItem(contents, msg, pending)
		} else {
			err = r.renderMessageItem(contents, msg, pending)
		}
		if err != nil {
			return err
		}
		pending = nil
	}
	contents.flushToolResults()
	for _, msg := range pending {
		if err := r.renderStandaloneReasoning(contents, msg); err != nil {
			return err
		}
	}
	return nil
}

func (r *Request) renderStandaloneReasoning(contents *contentsBuilder, msg protocol.RenderMessage) error {
	parts, err := renderRoleMessage(contents, msg)
	if err != nil {
		return err
	}
	if len(parts) == 0 {
		return nil
	}
	role := googleContentRole(msg.Role)
	contents.startContent(role)
	contents.appendParts(parts)
	contents.lastKind = "reasoning"
	contents.lastRole = role
	return nil
}

func (r *Request) renderMessageItem(contents *contentsBuilder, msg protocol.RenderMessage, pending []protocol.RenderMessage) error {
	contents.flushToolResults()
	role := googleContentRole(msg.Role)
	var parts []gPart
	for _, reasoning := range pending {
		if googleContentRole(reasoning.Role) != role {
			if err := r.renderStandaloneReasoning(contents, reasoning); err != nil {
				return err
			}
			continue
		}
		rp, err := renderRoleMessage(contents, reasoning)
		if err != nil {
			return err
		}
		parts = append(parts, rp...)
	}
	bp, err := renderRoleMessage(contents, msg)
	if err != nil {
		return err
	}
	parts = append(parts, bp...)
	if len(parts) == 0 {
		contents.breakMerge()
		return nil
	}
	contents.startContent(role)
	contents.appendParts(parts)
	contents.lastKind = "message"
	contents.lastRole = role
	return nil
}

func (r *Request) renderToolItem(contents *contentsBuilder, msg protocol.RenderMessage, pending []protocol.RenderMessage) error {
	if msg.ToolCall == nil || len(msg.ToolCall.Raw) == 0 {
		return errors.New("google: toolcall message missing tool_call")
	}
	const modelRole = "model"
	hasReasoning := len(pending) > 0
	canMerge := !hasReasoning && contents.hasCurrent && contents.lastRole == modelRole &&
		(contents.lastKind == "message" || contents.lastKind == "tool")
	call := gPart{kind: renderRawKind, contentKind: pipeline.ContentKindField, raw: msg.ToolCall.Raw}
	if canMerge {
		contents.adoptSignatures(&call)
		contents.appendPart(call)
		contents.lastKind = "tool"
		contents.lastRole = modelRole
	} else {
		contents.flushToolResults()
		var parts []gPart
		for _, reasoning := range pending {
			if googleContentRole(reasoning.Role) != modelRole {
				if err := r.renderStandaloneReasoning(contents, reasoning); err != nil {
					return err
				}
				continue
			}
			rp, err := renderRoleMessage(contents, reasoning)
			if err != nil {
				return err
			}
			parts = append(parts, rp...)
		}
		contents.adoptSignatures(&call)
		parts = append(parts, call)
		contents.startContent(modelRole)
		contents.appendParts(parts)
		contents.lastKind = "tool"
		contents.lastRole = modelRole
	}
	var resultParts []gPart
	if msg.Tag != "" {
		resultParts = append(resultParts, textPart(msg.Tag, false))
	}
	for _, part := range msg.Parts {
		gp, ok, err := renderPart(contents, part, false, false)
		if err != nil {
			return err
		}
		if ok {
			resultParts = append(resultParts, gp)
		}
	}
	contents.pendingResults = append(contents.pendingResults, resultParts...)
	return nil
}

// systemPlan is the renderer's plan for the systemInstruction field. A
// passthrough plan keeps the original raw value verbatim. A rebuild plan
// reuses the parse-time fields and parts raw items as opaque fragments, only
// inserting synthetic parts.
type systemPlan struct {
	emit      bool
	raw       []byte
	rebuild   bool
	fields    []rawjson.Field
	lastParts int
	parts     []gPart
}

func planSystemInstruction(meta googleSystemMeta, systemText string) systemPlan {
	if meta.present && systemText == "" {
		return systemPlan{emit: true, raw: meta.raw}
	}
	parts := make([]gPart, 0, 1+len(meta.parts))
	if systemText != "" {
		parts = append(parts, textPart(systemText, false))
	}
	if meta.isObject {
		for _, item := range meta.parts {
			parts = append(parts, gPart{kind: renderRawKind, contentKind: pipeline.ContentKindObject, raw: item})
		}
	}
	if !meta.isObject {
		if len(parts) == 0 {
			return systemPlan{}
		}
		return systemPlan{emit: true, rebuild: true, lastParts: -1, parts: parts}
	}
	return systemPlan{
		emit:      true,
		rebuild:   true,
		fields:    meta.fields,
		lastParts: meta.lastParts,
		parts:     parts,
	}
}

func writeSystemPlan(w *renderWriter, plan systemPlan) {
	if !plan.emit {
		return
	}
	if !plan.rebuild {
		w.raw(plan.raw)
		return
	}
	if len(plan.fields) == 0 && plan.lastParts < 0 {
		w.text(`{"parts":[`)
		writePartList(w, plan.parts)
		w.text(`]}`)
		return
	}
	w.ch('{')
	first := true
	for i := range plan.fields {
		if w.err != nil {
			return
		}
		field := &plan.fields[i]
		if field.Key == "parts" && i != plan.lastParts {
			continue
		}
		if !first {
			w.ch(',')
		}
		first = false
		if field.Key == "parts" {
			w.raw(field.KeyRaw)
			w.ch(':')
			w.ch('[')
			writePartList(w, plan.parts)
			w.ch(']')
			continue
		}
		w.raw(field.KeyRaw)
		w.ch(':')
		w.raw(field.ValueRaw)
	}
	if plan.lastParts < 0 {
		if !first {
			w.ch(',')
		}
		w.text(`"parts":[`)
		writePartList(w, plan.parts)
		w.ch(']')
	}
	w.ch('}')
}

// Render replaces contents and (when needed) systemInstruction while
// preserving every other top-level field byte-for-byte.
//
// Raw content fragments are opaque complete byte slices: render only places
// them inside fixed protocol shells (prefix + raw + suffix). It never decodes,
// validates, strips, parses, concatenates, or rewrites them. Tags are emitted
// as independent synthetic text parts. The output buffer is preallocated up to
// MaxRenderBytes and rendering stops early with ErrOutboundTooLarge (nil body)
// as soon as a write would cross that limit.
func (r *Request) Render(messages []protocol.RenderMessage, appendix []protocol.RenderMessage, systemText string) ([]byte, error) {
	contents := contentsBuilder{current: -1}
	if len(r.systemParts) > 0 {
		role := r.systemRole
		if role == "" {
			role = "system"
		}
		var hoisted []gPart
		for _, part := range r.systemParts {
			gp, ok, err := renderPart(&contents, protocol.RenderPart{Raw: part.Raw, Kind: part.Kind}, false, false)
			if err != nil {
				return nil, err
			}
			if ok {
				hoisted = append(hoisted, gp)
			}
		}
		if len(hoisted) > 0 {
			contents.startContent(role)
			contents.appendParts(hoisted)
			contents.lastKind = "other"
			contents.lastRole = role
		}
	}
	if err := r.renderList(&contents, messages); err != nil {
		return nil, err
	}
	contents.breakMerge()
	if err := r.renderList(&contents, appendix); err != nil {
		return nil, err
	}

	system := planSystemInstruction(r.systemMeta, systemText)

	lastContents := -1
	lastSystem := -1
	lastTools := -1
	for i := range r.fields {
		switch r.fields[i].Key {
		case "contents":
			lastContents = i
		case "systemInstruction", "system_instruction":
			lastSystem = i
		case "tools":
			lastTools = i
		}
	}

	capHint := len(r.body)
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
	writeKey := func(keyRaw []byte) {
		if !firstField {
			w.ch(',')
		}
		firstField = false
		w.raw(keyRaw)
		w.ch(':')
	}
	wroteContents := false
	wroteSystem := false
	wroteTools := false
	for i := range r.fields {
		if w.err != nil {
			return nil, w.err
		}
		field := &r.fields[i]
		if r.toolsSet && field.Key == "tools" {
			if i != lastTools || wroteTools {
				continue
			}
			writeKey(field.KeyRaw)
			w.raw(r.toolsRaw)
			wroteTools = true
			continue
		}
		switch field.Key {
		case "contents":
			if i != lastContents || wroteContents {
				continue
			}
			wroteContents = true
			writeKey(field.KeyRaw)
			contents.writeTo(w)
		case "systemInstruction", "system_instruction":
			if i != lastSystem || !system.emit || wroteSystem {
				continue
			}
			wroteSystem = true
			writeKey(field.KeyRaw)
			writeSystemPlan(w, system)
		default:
			writeKey(field.KeyRaw)
			w.raw(field.ValueRaw)
		}
	}
	if !wroteContents {
		writeKey([]byte(`"contents"`))
		contents.writeTo(w)
	}
	if system.emit && !wroteSystem {
		systemKey := r.systemKey
		if systemKey == "" {
			systemKey = "systemInstruction"
		}
		writeKey([]byte(`"` + systemKey + `"`))
		writeSystemPlan(w, system)
	}
	if r.toolsSet && !wroteTools {
		writeKey([]byte(`"tools"`))
		w.raw(r.toolsRaw)
	}
	w.ch('}')
	if w.err != nil {
		if errors.Is(w.err, ErrOutboundTooLarge) {
			return nil, ErrOutboundTooLarge
		}
		return nil, w.err
	}
	return w.buf, nil
}
