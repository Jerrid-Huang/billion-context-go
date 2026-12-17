package responses

import (
	"billioncontext/internal/jsonkit"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"billioncontext/internal/core"
	"billioncontext/internal/wire"
)

type BiliMessage = core.CoreMessage

type ResponseContentPart struct {
	Type     string
	Text     string
	ImageURL string
	Extra    map[string]jsonkit.RawMessage

	obj        *rawObject
	scalar     jsonkit.RawMessage
	textString bool
}

type ResponseInputMessage struct {
	Type    string             `json:"type"`
	Role    string             `json:"role"`
	Content jsonkit.RawMessage `json:"content"`
}

type ResponseFunctionCall struct {
	Type      string             `json:"type"`
	ID        string             `json:"id,omitempty"`
	CallID    string             `json:"call_id"`
	Name      string             `json:"name"`
	Arguments jsonkit.RawMessage `json:"arguments"`
}

type ResponseFunctionCallOutput struct {
	Type   string             `json:"type"`
	CallID string             `json:"call_id"`
	Output jsonkit.RawMessage `json:"output"`
}

type ResponseInputItem struct {
	Type      string
	Role      string
	Content   jsonkit.RawMessage
	ID        string
	CallID    string
	Name      string
	Arguments jsonkit.RawMessage
	Output    jsonkit.RawMessage
	Input     jsonkit.RawMessage
	Status    string
	Extra     map[string]jsonkit.RawMessage

	obj    *rawObject
	scalar jsonkit.RawMessage

	typeSet        bool
	typeKeyPresent bool
}

type ResponsesRequestBody struct {
	Model              string
	Input              jsonkit.RawMessage
	Instructions       *string
	Tools              []jsonkit.RawMessage
	Stream             *bool
	SessionID          *string
	PreviousResponseID *string
	PromptCacheKey     *string
	Metadata           map[string]jsonkit.RawMessage
	Extra              map[string]jsonkit.RawMessage

	modelPresent              bool
	inputPresent              bool
	toolsPresent              bool
	streamPresent             bool
	sessionIDPresent          bool
	previousResponseIDPresent bool
	promptCacheKeyPresent     bool
	metadataPresent           bool

	// Decoded input projection: inputDecoded mirrors inputPresent, inputString
	// is set for a string input, and inputItems holds every array element the
	// item decoder accepts. Both decoding paths fill them from the parsed tree.
	inputDecoded bool
	inputItems   []ResponseInputItem
	inputString  *string

	rawObj *rawObject
}

type StringInput struct {
	Original string
	CoreID   string
}

type ResponseLayoutSlot struct {
	Original ResponseInputItem
	CoreID   *string
	CoreIDs  []string
}

type ResponsesProjection struct {
	Msgs              []BiliMessage
	SystemParts       []string
	Preamble          []ResponseInputItem
	CustomToolCallIDs map[string]bool
	Layout            []ResponseLayoutSlot
	StringInput       *StringInput
	HeadRole          string
	DroppedReasoning  int
}

func newProjection() ResponsesProjection {
	return ResponsesProjection{
		Msgs:              make([]BiliMessage, 0),
		SystemParts:       make([]string, 0),
		Preamble:          make([]ResponseInputItem, 0),
		CustomToolCallIDs: make(map[string]bool),
		Layout:            make([]ResponseLayoutSlot, 0),
	}
}

type rawObject struct {
	keys   []string
	fields map[string]jsonkit.RawMessage
	orig   jsonkit.RawMessage
	dirty  bool
}

func parseRawObject(data []byte) (*rawObject, error) {
	// Keys and values alias data; the caller keeps the request body alive.
	doc, err := jsonkit.ParseBytes(data)
	if err != nil {
		return nil, err
	}
	if doc.Kind != jsonkit.KindObject {
		return nil, errNotObject
	}
	return rawObjectFromDoc(data, doc, true), nil
}

// rawObjectFromDoc builds the byte-verbatim view of an object document that
// was already parsed for it. Keys keep their first appearance and a duplicated
// key keeps its last value, like encoding/json; with alias the values slice src
// instead of copying it.
func rawObjectFromDoc(src []byte, doc jsonkit.Value, alias bool) *rawObject {
	object := &rawObject{
		fields: make(map[string]jsonkit.RawMessage, len(doc.Object)),
		orig:   jsonkit.RawOf(src, doc, alias),
	}
	for _, field := range doc.Object {
		if _, exists := object.fields[field.Key]; !exists {
			object.keys = append(object.keys, field.Key)
		}
		object.fields[field.Key] = jsonkit.RawOf(src, field.Value, alias)
	}
	return object
}

type jsonShapeError string

func (e jsonShapeError) Error() string { return string(e) }

const errNotObject = jsonShapeError("expected JSON object")

func newRawObject() *rawObject {
	return &rawObject{fields: make(map[string]jsonkit.RawMessage), dirty: true}
}

func (o *rawObject) clone() *rawObject {
	if o == nil {
		return newRawObject()
	}
	next := &rawObject{
		keys:   append([]string(nil), o.keys...),
		fields: make(map[string]jsonkit.RawMessage, len(o.fields)),
		orig:   append(jsonkit.RawMessage(nil), o.orig...),
		dirty:  o.dirty,
	}
	for key, value := range o.fields {
		next.fields[key] = append(jsonkit.RawMessage(nil), value...)
	}
	return next
}

func (o *rawObject) set(key string, value jsonkit.RawMessage) {
	if o.fields == nil {
		o.fields = make(map[string]jsonkit.RawMessage)
	}
	if _, exists := o.fields[key]; !exists {
		o.keys = append(o.keys, key)
	}
	o.fields[key] = append(jsonkit.RawMessage(nil), value...)
	o.dirty = true
}

// setOwned stores value without copying; the caller must not mutate it afterwards.
func (o *rawObject) setOwned(key string, value jsonkit.RawMessage) {
	if o.fields == nil {
		o.fields = make(map[string]jsonkit.RawMessage)
	}
	if _, exists := o.fields[key]; !exists {
		o.keys = append(o.keys, key)
	}
	o.fields[key] = value
	o.dirty = true
}

func (o *rawObject) setString(key, value string) {
	raw, err := jsonkit.MarshalNoEscapeHTML(value)
	if err != nil {
		return
	}
	o.set(key, raw)
}

func (o *rawObject) get(key string) (jsonkit.RawMessage, bool) {
	if o == nil || o.fields == nil {
		return nil, false
	}
	value, ok := o.fields[key]
	return value, ok
}

func (o *rawObject) Marshal() ([]byte, error) {
	if o == nil {
		return []byte("null"), nil
	}
	if !o.dirty && len(o.orig) > 0 {
		return append([]byte(nil), o.orig...), nil
	}
	if o.fields == nil {
		return []byte("{}"), nil
	}
	b := jsonkit.NewBuilder()
	b.BeginObject()
	for _, key := range o.keys {
		b.Key(key)
		value, exists := o.fields[key]
		if !exists || len(value) == 0 {
			b.Null()
			continue
		}
		b.Raw(value)
	}
	b.EndObject()
	return b.Bytes(), nil
}

func hashID(value string) string {
	sum := sha256.Sum256([]byte(value))
	return hex.EncodeToString(sum[:])[:16]
}

func imageMediaFingerprint(value string) string {
	return hashID(value)
}

type clusterCounter struct {
	counts map[string]int
}

func newClusterCounter() *clusterCounter {
	return &clusterCounter{counts: make(map[string]int)}
}

func (c *clusterCounter) next(base string) string {
	count := c.counts[base]
	c.counts[base] = count + 1
	if count == 0 {
		return base
	}
	return base + "_" + strconv.Itoa(count)
}

func textPtr(value string) *string {
	return &value
}

func intPtr(value int) *int {
	return &value
}

func cloneRaw(raw jsonkit.RawMessage) jsonkit.RawMessage {
	if raw == nil {
		return nil
	}
	return append(jsonkit.RawMessage(nil), raw...)
}

func marshalStringRaw(value string) jsonkit.RawMessage {
	out, err := jsonkit.MarshalNoEscapeHTML(value)
	if err != nil {
		return jsonkit.RawMessage("\"\"")
	}
	return out
}

func compactJSON(raw jsonkit.RawMessage) []byte {
	if raw == nil {
		return nil
	}
	var buf bytes.Buffer
	if err := jsonkit.Compact(&buf, raw); err != nil {
		return append([]byte(nil), raw...)
	}
	return buf.Bytes()
}

func responsesSystemIsPlainText(item ResponseInputItem, content contentInfo) bool {
	if len(item.Extra) > 0 {
		return false
	}
	if content.isString {
		return true
	}
	if !content.isArray {
		return false
	}
	for _, part := range content.parts {
		if !part.object || (part.kind != "input_text" && part.kind != "output_text") {
			return false
		}
	}
	return true
}

func noteResponsesImageURL(msg *BiliMessage, url string) {
	wire.MarkMedia(msg)
	if url == "" {
		wire.MarkMediaUnrecoverable(msg)
		return
	}
	if _, base64, ok := parseDataURL(url); ok {
		facts := wire.ImageFactsOfBase64(base64)
		if facts.Seed != "" {
			wire.AddMediaSeed(msg, facts.Seed)
		}
		msg.ImageWidth = facts.Width
		msg.ImageHeight = facts.Height
		return
	}
	if wire.IsInlineDataURL(url) {
		wire.AddMediaSeed(msg, url)
		return
	}
	if wire.LooksEphemeralSignedURL(url) {
		wire.MarkMediaUnrecoverable(msg)
		return
	}
	wire.AddMediaRef(msg, url)
}

func noteResponsesContentMedia(msg *BiliMessage, content contentInfo) {
	for _, part := range content.parts {
		if part.object && part.kind == "input_image" && part.hasImageURL {
			noteResponsesImageURL(msg, part.imageURL)
		}
	}
}

func noteResponsesOutputMedia(msg *BiliMessage, raw jsonkit.RawMessage) {
	if len(raw) == 0 {
		return
	}
	var parts []jsonkit.RawMessage
	if jsonkit.Unmarshal(raw, &parts) == nil {
		for _, part := range parts {
			noteResponsesOutputPart(msg, part)
		}
		return
	}
	noteResponsesOutputPart(msg, raw)
}

func responsesOutputContentParts(raw jsonkit.RawMessage) []core.ContentPart {
	if len(raw) == 0 {
		return nil
	}
	var raws []jsonkit.RawMessage
	if jsonkit.Unmarshal(raw, &raws) != nil {
		raws = []jsonkit.RawMessage{raw}
	}
	parts := make([]core.ContentPart, 0, len(raws))
	for _, item := range raws {
		var object map[string]jsonkit.RawMessage
		if jsonkit.Unmarshal(item, &object) != nil {
			return nil
		}
		kind, _ := decodeJSONString(object["type"])
		switch kind {
		case "input_text", "output_text", "text":
			text, ok := decodeJSONString(object["text"])
			if !ok {
				return nil
			}
			if text != "" {
				parts = append(parts, wire.TextContentPart(text))
			}
		case "input_image":
			url, _ := decodeJSONString(object["image_url"])
			if url == "" {
				return nil
			}
			if mediaType, base64Data, ok := decodeDataURL(url); ok {
				parts = append(parts, wire.ImageContentPartFromBase64(base64Data, mediaType))
			} else {
				parts = append(parts, wire.ImageContentPartFromSeed(url, ""))
			}
		default:
			return nil
		}
	}
	if len(parts) == 0 {
		return nil
	}
	return parts
}

func noteResponsesOutputPart(msg *BiliMessage, raw jsonkit.RawMessage) {
	var object map[string]jsonkit.RawMessage
	if jsonkit.Unmarshal(raw, &object) != nil {
		return
	}
	kind, _ := decodeJSONString(object["type"])
	if kind != "input_image" {
		return
	}
	wire.MarkMedia(msg)
	url, _ := decodeJSONString(object["image_url"])
	noteResponsesImageURL(msg, url)
}

func decodeJSONString(raw jsonkit.RawMessage) (string, bool) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '"' {
		return "", false
	}
	var value string
	if err := jsonkit.Unmarshal(trimmed, &value); err != nil {
		return "", false
	}
	return value, true
}

// fieldString decodes a string document value with decodeJSONString's
// semantics: the result is a copy, a value that is not a JSON string reports
// false, and invalid UTF-8 becomes U+FFFD exactly as encoding/json writes it.
func fieldString(src []byte, value jsonkit.Value) (string, bool) {
	text, ok := docString(src, value)
	if !ok {
		return "", false
	}
	return strings.Clone(text), true
}

func isJSONNull(raw jsonkit.RawMessage) bool {
	return bytes.Equal(bytes.TrimSpace(raw), []byte("null"))
}

func isJSONArray(raw jsonkit.RawMessage) bool {
	trimmed := bytes.TrimSpace(raw)
	return len(trimmed) > 0 && trimmed[0] == '['
}

func isJSONObject(raw jsonkit.RawMessage) bool {
	trimmed := bytes.TrimSpace(raw)
	return len(trimmed) > 0 && trimmed[0] == '{'
}

func marshalRawArray(parts []jsonkit.RawMessage) jsonkit.RawMessage {
	w := jsonkit.NewBuilder()
	w.BeginArray()
	for _, part := range parts {
		if len(part) == 0 {
			w.Null()
			continue
		}
		w.Raw(part)
	}
	w.EndArray()
	return w.Bytes()
}

// appendUserRunContent serializes the merged user message parts in one pass.
func appendUserRunContent(dst []byte, run []BiliMessage, imageParts []jsonkit.RawMessage) []byte {
	w := jsonkit.NewBuilder()
	w.BeginArray()
	wrote := false
	imageIndex := 0
	appendText := func(text string) {
		w.BeginObject()
		w.Key("type")
		w.String("input_text")
		w.Key("text")
		w.String(text)
		w.EndObject()
		wrote = true
	}
	for _, message := range run {
		if message.ACPPrefix != "" && (message.ImagePart || message.TextBody() == "") {
			appendText(message.ACPPrefix)
		}
		if message.ImagePart && len(message.RawResponsesItem) > 0 {
			if imageIndex < len(imageParts) {
				w.Raw(imageParts[imageIndex])
				wrote = true
			}
			imageIndex++
			continue
		}
		text := message.TextOrEmpty()
		if text == "" {
			continue
		}
		appendText(text)
	}
	if !wrote {
		return dst[:0]
	}
	w.EndArray()
	return append(dst, w.Bytes()...)
}

func newTextPart(text string) *rawObject {
	part := newRawObject()
	part.setString("type", "input_text")
	part.setString("text", text)
	return part
}

func (p *ResponseContentPart) UnmarshalJSON(data []byte) error {
	*p = ResponseContentPart{}
	doc, err := jsonkit.ParseBytes(data)
	if err != nil {
		return err
	}
	return p.UnmarshalJSONValue(data, doc, false)
}

// UnmarshalJSONValue builds the part from its already-parsed document: an
// object becomes the byte-verbatim rawObject view, and every other value,
// including null and plain scalars, is kept as a scalar exactly as it arrived.
func (p *ResponseContentPart) UnmarshalJSONValue(src []byte, doc jsonkit.Value, alias bool) error {
	*p = ResponseContentPart{}
	if doc.Kind != jsonkit.KindObject {
		p.scalar = jsonkit.RawOf(src, doc, alias)
		return nil
	}
	p.obj = rawObjectFromDoc(src, doc, alias)
	var typeValue, textValue, imageValue jsonkit.Value
	var hasType, hasText, hasImage bool
	for _, field := range doc.Object {
		switch field.Key {
		case "type":
			typeValue, hasType = field.Value, true
		case "text":
			textValue, hasText = field.Value, true
		case "image_url":
			imageValue, hasImage = field.Value, true
		}
	}
	if hasType {
		p.Type, _ = fieldString(src, typeValue)
	}
	if hasText {
		if text, ok := fieldString(src, textValue); ok {
			p.Text = text
			p.textString = true
		}
	}
	if hasImage {
		if url, ok := fieldString(src, imageValue); ok {
			p.ImageURL = url
		}
	}
	p.Extra = make(map[string]jsonkit.RawMessage)
	for _, key := range p.obj.keys {
		switch key {
		case "type", "text", "image_url":
			continue
		}
		p.Extra[key] = p.obj.fields[key]
	}
	return nil
}

func (p ResponseContentPart) MarshalJSON() ([]byte, error) {
	if p.obj != nil {
		return p.obj.Marshal()
	}
	if len(p.scalar) > 0 {
		return append([]byte(nil), p.scalar...), nil
	}
	return []byte("null"), nil
}

func (p ResponseContentPart) bytes() jsonkit.RawMessage {
	out, err := p.MarshalJSON()
	if err != nil {
		return nil
	}
	return out
}

func isKnownInputItemKey(key string) bool {
	switch key {
	case "type", "role", "content", "id", "call_id", "name", "arguments", "output", "input", "status":
		return true
	}
	return false
}

// refresh rebuilds the typed view from the raw object, the way the item is
// read when it arrives in a body.
func (it *ResponseInputItem) refresh() {
	object := it.obj
	scalar := it.scalar
	*it = ResponseInputItem{obj: object, scalar: scalar}
	if it.obj == nil {
		return
	}
	if value, exists := it.obj.get("type"); exists {
		it.typeKeyPresent = true
		if text, ok := decodeJSONString(value); ok {
			it.Type = text
			it.typeSet = true
		}
	}
	if value, exists := it.obj.get("role"); exists {
		it.Role, _ = decodeJSONString(value)
	}
	if value, exists := it.obj.get("content"); exists {
		it.Content = value
	}
	if value, exists := it.obj.get("id"); exists {
		it.ID, _ = decodeJSONString(value)
	}
	if value, exists := it.obj.get("call_id"); exists {
		it.CallID, _ = decodeJSONString(value)
	}
	if value, exists := it.obj.get("name"); exists {
		it.Name, _ = decodeJSONString(value)
	}
	if value, exists := it.obj.get("arguments"); exists {
		it.Arguments = value
	}
	if value, exists := it.obj.get("output"); exists {
		it.Output = value
	}
	if value, exists := it.obj.get("input"); exists {
		it.Input = value
	}
	if value, exists := it.obj.get("status"); exists {
		it.Status, _ = decodeJSONString(value)
	}
	it.Extra = make(map[string]jsonkit.RawMessage)
	for _, key := range it.obj.keys {
		if isKnownInputItemKey(key) {
			continue
		}
		it.Extra[key] = it.obj.fields[key]
	}
}

func (it *ResponseInputItem) UnmarshalJSON(data []byte) error {
	*it = ResponseInputItem{}
	doc, err := jsonkit.ParseBytes(data)
	if err != nil {
		return err
	}
	return it.UnmarshalJSONValue(data, doc, false)
}

// UnmarshalJSONValue builds the item from its already-parsed document: known
// fields come from the tree with encoding/json's duplicate-key last-wins rule,
// everything unknown lands in Extra, and a non-object item stays a scalar.
func (it *ResponseInputItem) UnmarshalJSONValue(src []byte, doc jsonkit.Value, alias bool) error {
	*it = ResponseInputItem{}
	if doc.Kind != jsonkit.KindObject {
		it.scalar = jsonkit.RawOf(src, doc, alias)
		return nil
	}
	it.obj = rawObjectFromDoc(src, doc, alias)
	it.Extra = make(map[string]jsonkit.RawMessage)
	var typeValue, roleValue, idValue, callIDValue, nameValue, statusValue jsonkit.Value
	var hasType, hasRole, hasID, hasCallID, hasName, hasStatus bool
	for _, field := range doc.Object {
		switch field.Key {
		case "type":
			typeValue, hasType = field.Value, true
		case "role":
			roleValue, hasRole = field.Value, true
		case "content":
			it.Content = jsonkit.RawOf(src, field.Value, alias)
		case "id":
			idValue, hasID = field.Value, true
		case "call_id":
			callIDValue, hasCallID = field.Value, true
		case "name":
			nameValue, hasName = field.Value, true
		case "arguments":
			it.Arguments = jsonkit.RawOf(src, field.Value, alias)
		case "output":
			it.Output = jsonkit.RawOf(src, field.Value, alias)
		case "input":
			it.Input = jsonkit.RawOf(src, field.Value, alias)
		case "status":
			statusValue, hasStatus = field.Value, true
		default:
			it.Extra[field.Key] = jsonkit.RawOf(src, field.Value, alias)
		}
	}
	if hasType {
		it.typeKeyPresent = true
		if text, ok := fieldString(src, typeValue); ok {
			it.Type = text
			it.typeSet = true
		}
	}
	if hasRole {
		it.Role, _ = fieldString(src, roleValue)
	}
	if hasID {
		it.ID, _ = fieldString(src, idValue)
	}
	if hasCallID {
		it.CallID, _ = fieldString(src, callIDValue)
	}
	if hasName {
		it.Name, _ = fieldString(src, nameValue)
	}
	if hasStatus {
		it.Status, _ = fieldString(src, statusValue)
	}
	return nil
}

func (it ResponseInputItem) MarshalJSON() ([]byte, error) {
	if it.obj != nil {
		return it.obj.Marshal()
	}
	if len(it.scalar) > 0 {
		return append([]byte(nil), it.scalar...), nil
	}
	return []byte("null"), nil
}

func (it ResponseInputItem) bytes() jsonkit.RawMessage {
	out, err := it.MarshalJSON()
	if err != nil {
		return nil
	}
	return out
}

func (it ResponseInputItem) rawField(key string) (jsonkit.RawMessage, bool) {
	return it.obj.get(key)
}

func (it ResponseInputItem) stringField(key string) (string, bool) {
	value, exists := it.rawField(key)
	if !exists {
		return "", false
	}
	return decodeJSONString(value)
}

func (it ResponseInputItem) isOpaque() bool {
	return it.Type == "additional_tools" || it.Type == "mcp_list_tools"
}

func (it ResponseInputItem) typeIsUndefined() bool {
	return !it.typeKeyPresent
}

func (b *ResponsesRequestBody) UnmarshalJSON(data []byte) error {
	*b = ResponsesRequestBody{}
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return errNotObject
	}
	doc, err := jsonkit.ParseBytes(data)
	if err != nil {
		return err
	}
	return b.UnmarshalJSONValue(data, doc, false)
}

// UnmarshalJSONValue decodes the request from the document that was already
// parsed for it, so the body is parsed exactly once: one walk over the members
// reads every known field, everything else becomes Extra, and a duplicated key
// keeps its last value. The decoded input projection is filled here as well,
// so ResponsesToCore never decodes the body again.
func (b *ResponsesRequestBody) UnmarshalJSONValue(src []byte, doc jsonkit.Value, alias bool) error {
	*b = ResponsesRequestBody{}
	if doc.Kind != jsonkit.KindObject {
		return errNotObject
	}
	b.rawObj = rawObjectFromDoc(src, doc, alias)
	var modelValue, inputValue, instructionsValue, toolsValue jsonkit.Value
	var streamValue, sessionIDValue, previousIDValue, cacheKeyValue, metadataValue jsonkit.Value
	var hasModel, hasInput, hasInstructions, hasTools, hasStream bool
	var hasSessionID, hasPreviousID, hasCacheKey, hasMetadata bool
	for _, field := range doc.Object {
		switch field.Key {
		case "model":
			modelValue, hasModel = field.Value, true
		case "input":
			inputValue, hasInput = field.Value, true
		case "instructions":
			instructionsValue, hasInstructions = field.Value, true
		case "tools":
			toolsValue, hasTools = field.Value, true
		case "stream":
			streamValue, hasStream = field.Value, true
		case "session_id":
			sessionIDValue, hasSessionID = field.Value, true
		case "previous_response_id":
			previousIDValue, hasPreviousID = field.Value, true
		case "prompt_cache_key":
			cacheKeyValue, hasCacheKey = field.Value, true
		case "metadata":
			metadataValue, hasMetadata = field.Value, true
		default:
			b.addExtra(field.Key, jsonkit.RawOf(src, field.Value, alias))
		}
	}
	if hasModel {
		if text, ok := fieldString(src, modelValue); ok {
			b.Model = text
			b.modelPresent = true
		} else {
			b.addExtra("model", jsonkit.RawOf(src, modelValue, alias))
		}
	}
	if hasInput {
		b.Input = jsonkit.RawOf(src, inputValue, alias)
		b.inputPresent = true
		b.decodeInput(src, inputValue, alias)
	}
	if hasInstructions {
		if text, ok := fieldString(src, instructionsValue); ok {
			b.Instructions = textPtr(text)
		} else {
			b.addExtra("instructions", jsonkit.RawOf(src, instructionsValue, alias))
		}
	}
	if hasTools {
		if toolsValue.Kind == jsonkit.KindArray {
			var tools []jsonkit.RawMessage
			if err := jsonkit.BindValue(src, toolsValue, &tools, alias); err == nil {
				b.Tools = tools
				b.toolsPresent = true
			} else {
				b.addExtra("tools", jsonkit.RawOf(src, toolsValue, alias))
			}
		} else {
			b.addExtra("tools", jsonkit.RawOf(src, toolsValue, alias))
		}
	}
	if hasStream {
		switch streamValue.Kind {
		case jsonkit.KindBool, jsonkit.KindNull:
			stream := streamValue.Kind == jsonkit.KindBool && streamValue.Bool
			b.Stream = &stream
			b.streamPresent = true
		default:
			b.addExtra("stream", jsonkit.RawOf(src, streamValue, alias))
		}
	}
	if hasSessionID {
		if text, ok := fieldString(src, sessionIDValue); ok {
			b.SessionID = textPtr(text)
			b.sessionIDPresent = true
		} else {
			b.addExtra("session_id", jsonkit.RawOf(src, sessionIDValue, alias))
		}
	}
	if hasPreviousID {
		if text, ok := fieldString(src, previousIDValue); ok {
			b.PreviousResponseID = textPtr(text)
			b.previousResponseIDPresent = true
		} else {
			b.addExtra("previous_response_id", jsonkit.RawOf(src, previousIDValue, alias))
		}
	}
	if hasCacheKey {
		if text, ok := fieldString(src, cacheKeyValue); ok {
			b.PromptCacheKey = textPtr(text)
			b.promptCacheKeyPresent = true
		} else {
			b.addExtra("prompt_cache_key", jsonkit.RawOf(src, cacheKeyValue, alias))
		}
	}
	if hasMetadata {
		if metadataValue.Kind == jsonkit.KindObject {
			metadata := make(map[string]jsonkit.RawMessage, len(metadataValue.Object))
			if err := jsonkit.BindValue(src, metadataValue, &metadata, alias); err == nil {
				b.Metadata = metadata
				b.metadataPresent = true
			} else {
				b.addExtra("metadata", jsonkit.RawOf(src, metadataValue, alias))
			}
		} else {
			b.addExtra("metadata", jsonkit.RawOf(src, metadataValue, alias))
		}
	}
	return nil
}

// decodeInput fills the projections ResponsesToCore reads: inputString for a
// string input and inputItems for every array element the item decoder accepts.
// It binds the already-parsed value, so the input bytes are never parsed again.
func (b *ResponsesRequestBody) decodeInput(src []byte, doc jsonkit.Value, alias bool) {
	b.inputDecoded = true
	if doc.Kind == jsonkit.KindString {
		if text, ok := fieldString(src, doc); ok {
			b.inputString = &text
		}
		return
	}
	if doc.Kind != jsonkit.KindArray {
		return
	}
	items := make([]ResponseInputItem, 0, len(doc.Array))
	for i := range doc.Array {
		var item ResponseInputItem
		if err := jsonkit.BindValue(src, doc.Array[i], &item, alias); err != nil {
			continue
		}
		items = append(items, item)
	}
	b.inputItems = items
}

func (b *ResponsesRequestBody) addExtra(key string, value jsonkit.RawMessage) {
	if b.Extra == nil {
		b.Extra = make(map[string]jsonkit.RawMessage)
	}
	b.Extra[key] = value
}

func (b ResponsesRequestBody) MarshalJSON() ([]byte, error) {
	if b.rawObj != nil {
		if b.Input != nil {
			current, exists := b.rawObj.get("input")
			if !exists || !bytes.Equal(compactJSON(current), compactJSON(b.Input)) {
				b.rawObj.set("input", b.Input)
			}
		}
		return b.rawObj.Marshal()
	}
	object := newRawObject()
	if b.modelPresent || b.Model != "" {
		object.setString("model", b.Model)
	}
	if b.inputPresent || b.Input != nil {
		input := b.Input
		if input == nil {
			input = jsonkit.RawMessage("null")
		}
		object.set("input", input)
	}
	if b.Instructions != nil {
		object.setString("instructions", *b.Instructions)
	}
	if b.toolsPresent || b.Tools != nil {
		object.set("tools", marshalRawArray(b.Tools))
	}
	if b.Stream != nil {
		raw, err := jsonkit.MarshalNoEscapeHTML(*b.Stream)
		if err != nil {
			return nil, err
		}
		object.set("stream", raw)
	}
	if b.SessionID != nil {
		object.setString("session_id", *b.SessionID)
	}
	if b.PreviousResponseID != nil {
		object.setString("previous_response_id", *b.PreviousResponseID)
	}
	if b.PromptCacheKey != nil {
		object.setString("prompt_cache_key", *b.PromptCacheKey)
	}
	if b.metadataPresent || b.Metadata != nil {
		raw, err := jsonkit.MarshalNoEscapeHTML(b.Metadata)
		if err != nil {
			return nil, err
		}
		object.set("metadata", raw)
	}
	extraKeys := make([]string, 0, len(b.Extra))
	for key := range b.Extra {
		extraKeys = append(extraKeys, key)
	}
	sort.Strings(extraKeys)
	for _, key := range extraKeys {
		object.set(key, b.Extra[key])
	}
	return object.Marshal()
}

func inputItemRaws(raw jsonkit.RawMessage) []jsonkit.RawMessage {
	if !isJSONArray(raw) {
		return nil
	}
	var items []jsonkit.RawMessage
	if err := jsonkit.UnmarshalAlias(raw, &items); err != nil {
		return nil
	}
	return items
}

func partText(part jsonkit.RawMessage) string {
	if !isJSONObject(part) {
		return ""
	}
	object, err := parseRawObject(part)
	if err != nil {
		return ""
	}
	typeValue, _ := object.get("type")
	kind, _ := decodeJSONString(typeValue)
	if kind != "input_text" && kind != "output_text" {
		return ""
	}
	textValue, exists := object.get("text")
	if !exists {
		return ""
	}
	text, ok := decodeJSONString(textValue)
	if !ok {
		return ""
	}
	return text
}

func responsesTextOf(content jsonkit.RawMessage) string {
	if text, ok := decodeJSONString(content); ok {
		return text
	}
	if !isJSONArray(content) {
		return ""
	}
	var parts []jsonkit.RawMessage
	if err := jsonkit.Unmarshal(content, &parts); err != nil {
		return ""
	}
	texts := make([]string, 0, len(parts))
	for _, part := range parts {
		if !isJSONObject(part) {
			texts = append(texts, "")
			continue
		}
		object, err := parseRawObject(part)
		if err != nil {
			texts = append(texts, "")
			continue
		}
		textValue, exists := object.get("text")
		if !exists {
			texts = append(texts, "")
			continue
		}
		text, ok := decodeJSONString(textValue)
		if !ok {
			texts = append(texts, "")
			continue
		}
		texts = append(texts, text)
	}
	return strings.Join(texts, "\n")
}

func isPlainResponsesContent(content jsonkit.RawMessage) bool {
	if content == nil || isJSONNull(content) {
		return true
	}
	if _, ok := decodeJSONString(content); ok {
		return true
	}
	if !isJSONArray(content) {
		return false
	}
	var parts []jsonkit.RawMessage
	if err := jsonkit.Unmarshal(content, &parts); err != nil {
		return false
	}
	if len(parts) == 0 {
		return false
	}
	for _, part := range parts {
		if !isJSONObject(part) {
			return false
		}
		object, err := parseRawObject(part)
		if err != nil {
			return false
		}
		typeValue, exists := object.get("type")
		if !exists {
			return false
		}
		kind, ok := decodeJSONString(typeValue)
		if !ok || (kind != "input_text" && kind != "output_text") {
			return false
		}
		textValue, exists := object.get("text")
		if !exists {
			return false
		}
		if _, ok := decodeJSONString(textValue); !ok {
			return false
		}
	}
	return true
}

func messageContent(content jsonkit.RawMessage) string {
	if text, ok := decodeJSONString(content); ok {
		return text
	}
	if !isJSONArray(content) {
		return ""
	}
	var parts []jsonkit.RawMessage
	if err := jsonkit.Unmarshal(content, &parts); err != nil {
		return ""
	}
	texts := make([]string, 0, len(parts))
	for _, part := range parts {
		texts = append(texts, partText(part))
	}
	return strings.Join(texts, "\n")
}

func userDisplayText(content jsonkit.RawMessage, text string) string {
	if _, ok := decodeJSONString(content); ok {
		return text
	}
	hasImage := false
	hasTextPart := false
	if isJSONArray(content) {
		var parts []jsonkit.RawMessage
		if err := jsonkit.Unmarshal(content, &parts); err == nil {
			for _, part := range parts {
				kind := contentPartType(part)
				if kind == "input_image" {
					hasImage = true
				}
				if kind == "input_text" || kind == "output_text" {
					hasTextPart = true
				}
			}
		}
	}
	if text == "" || (hasImage && !hasTextPart) {
		return "[image]"
	}
	return text
}

func contentPartType(part jsonkit.RawMessage) string {
	if !isJSONObject(part) {
		return ""
	}
	object, err := parseRawObject(part)
	if err != nil {
		return ""
	}
	value, exists := object.get("type")
	if !exists {
		return ""
	}
	kind, _ := decodeJSONString(value)
	return kind
}

func reasoningTextOf(item ResponseInputItem) string {
	fromParts := func(content jsonkit.RawMessage, want string) string {
		if !isJSONArray(content) {
			return ""
		}
		var parts []jsonkit.RawMessage
		if err := jsonkit.Unmarshal(content, &parts); err != nil {
			return ""
		}
		texts := make([]string, 0, len(parts))
		for _, part := range parts {
			if !isJSONObject(part) {
				continue
			}
			object, err := parseRawObject(part)
			if err != nil {
				continue
			}
			typeValue, hasType := object.get("type")
			textValue, hasText := object.get("text")
			if !hasType || !hasText {
				continue
			}
			kind, ok := decodeJSONString(typeValue)
			if !ok || kind != want {
				continue
			}
			text, ok := decodeJSONString(textValue)
			if !ok {
				continue
			}
			texts = append(texts, text)
		}
		return strings.Join(texts, "\n")
	}
	if text := fromParts(item.Content, "reasoning_text"); text != "" {
		return text
	}
	summary, _ := item.rawField("summary")
	return fromParts(summary, "summary_text")
}

func normalizeEasyInputItem(item ResponseInputItem) ResponseInputItem {
	if item.typeSet {
		return item
	}
	switch item.Role {
	case "user", "assistant", "system", "developer":
		object := item.obj.clone()
		object.setString("type", "message")
		item.obj = object
		item.refresh()
		return item
	}
	return item
}

func shouldDropAllReasoning() bool {
	return strings.ToLower(strings.TrimSpace(os.Getenv("ACP_REASONING_KEEP"))) == "none"
}

var dataURLPattern = regexp.MustCompile("(?i)^data:([^;,]+)(?:;base64)?,(.+)$")

func parseDataURL(url string) (mediaType, base64Data string, ok bool) {
	match := dataURLPattern.FindStringSubmatch(url)
	if match == nil {
		return "", "", false
	}
	return match[1], match[2], true
}

type demotedThinkingForm struct {
	open  string
	close string
}

var demotedThinkingForms = []demotedThinkingForm{
	{open: "<think>\n", close: "\n</think>"},
	{open: "<thinking>\n", close: "\n</thinking>"},
	{open: "```thinking\n", close: "\n```"},
}

func splitDemotedThinking(content string) (reasoning, text string, ok bool) {
	rest := content
	parts := make([]string, 0)
	for {
		matched := false
		for _, form := range demotedThinkingForms {
			if !strings.HasPrefix(rest, form.open) {
				continue
			}
			end := strings.Index(rest[len(form.open):], form.close)
			if end < 0 {
				continue
			}
			end += len(form.open)
			inner := rest[len(form.open):end]
			if inner == "" {
				continue
			}
			parts = append(parts, inner)
			rest = rest[end+len(form.close):]
			if strings.HasPrefix(rest, "\n") {
				rest = rest[1:]
			}
			matched = true
			break
		}
		if !matched {
			break
		}
	}
	if len(parts) == 0 {
		return "", "", false
	}
	return strings.Join(parts, "\n"), rest, true
}

func newBiliMessage(role core.MessageRole, contentType core.MessageContentType, text string) BiliMessage {
	return BiliMessage{ID: "", Role: role, ContentType: contentType, Text: textPtr(text)}
}

func outputTextOf(raw jsonkit.RawMessage) string {
	if text, ok := decodeJSONString(raw); ok {
		return text
	}
	if raw == nil {
		return ""
	}
	return string(compactJSON(raw))
}

func customOutputTextOf(raw jsonkit.RawMessage) string {
	if raw == nil || isJSONNull(raw) {
		return "\"\""
	}
	if text, ok := decodeJSONString(raw); ok {
		return text
	}
	return string(compactJSON(raw))
}

func customToolArgText(item ResponseInputItem) string {
	for _, key := range []string{"input", "arguments"} {
		if text, ok := item.stringField(key); ok {
			return text
		}
	}
	return ""
}

func contentParts(content jsonkit.RawMessage) ([]jsonkit.RawMessage, bool) {
	if !isJSONArray(content) {
		return nil, false
	}
	var parts []jsonkit.RawMessage
	if err := jsonkit.Unmarshal(content, &parts); err != nil {
		return nil, false
	}
	return parts, true
}

func splittableContent(content jsonkit.RawMessage) bool {
	parts, ok := contentParts(content)
	if !ok || len(parts) <= 1 {
		return false
	}
	for _, part := range parts {
		if !isJSONObject(part) {
			return false
		}
		kind := contentPartType(part)
		if kind != "input_text" && kind != "output_text" && kind != "input_image" {
			return false
		}
	}
	return true
}

func contentHasImage(content jsonkit.RawMessage) bool {
	parts, ok := contentParts(content)
	if !ok {
		return false
	}
	for _, part := range parts {
		if contentPartType(part) == "input_image" {
			return true
		}
	}
	return false
}

func contentMediaFingerprint(content jsonkit.RawMessage) *string {
	parts, ok := contentParts(content)
	if !ok {
		return nil
	}
	fingerprints := make([]string, 0)
	for _, part := range parts {
		if contentPartType(part) != "input_image" {
			continue
		}
		object, err := parseRawObject(part)
		if err != nil {
			continue
		}
		value, exists := object.get("image_url")
		if !exists {
			continue
		}
		url, ok := decodeJSONString(value)
		if !ok {
			continue
		}
		if _, base64, ok := decodeDataURL(url); ok {
			fingerprints = append(fingerprints, imageMediaFingerprint(base64))
		} else {
			fingerprints = append(fingerprints, imageMediaFingerprint(url))
		}
	}
	if len(fingerprints) == 0 {
		return nil
	}
	joined := strings.Join(fingerprints, ",")
	return &joined
}

func firstImageURL(content jsonkit.RawMessage) (string, bool) {
	parts, ok := contentParts(content)
	if !ok {
		return "", false
	}
	for _, part := range parts {
		if contentPartType(part) != "input_image" {
			continue
		}
		object, err := parseRawObject(part)
		if err != nil {
			continue
		}
		value, exists := object.get("image_url")
		if !exists {
			continue
		}
		url, ok := decodeJSONString(value)
		if !ok {
			continue
		}
		return url, true
	}
	return "", false
}

func decodeDataURL(url string) (string, string, bool) {
	mediaType, base64Data, ok := parseDataURL(url)
	if !ok {
		return "", "", false
	}
	return mediaType, base64Data, true
}

// decodedInputString returns the string form of input. DecodeRequest stores it
// while scanning; bodies built by jsonkit.Unmarshal fall back to a decode of the
// raw input field.
func decodedInputString(body *ResponsesRequestBody) (string, bool) {
	if body.inputString != nil {
		return *body.inputString, true
	}
	return decodeJSONString(body.Input)
}

func ResponsesToCore(body *ResponsesRequestBody) ResponsesProjection {
	projection := newProjection()
	clusters := newClusterCounter()
	toolNames := make(map[string]string)
	if body == nil {
		body = &ResponsesRequestBody{}
	}
	if body.Instructions != nil && strings.TrimSpace(*body.Instructions) != "" {
		projection.SystemParts = append(projection.SystemParts, *body.Instructions)
	}
	if text, ok := decodedInputString(body); ok {
		message := newBiliMessage(core.RoleUser, core.ContentText, text)
		coreID := clusters.next(wire.MessageIdentity(message))
		message.ID = coreID
		projection.Msgs = append(projection.Msgs, message)
		projection.StringInput = &StringInput{Original: text, CoreID: coreID}
		return projection
	}
	items := body.inputItems
	var skipped []bool
	if !body.inputDecoded {
		rawItems := inputItemRaws(body.Input)
		items = make([]ResponseInputItem, len(rawItems))
		skipped = make([]bool, len(rawItems))
		for i, rawItem := range rawItems {
			if err := jsonkit.Unmarshal(rawItem, &items[i]); err != nil {
				skipped[i] = true
			}
		}
	}
	sysDevHead := true
	headRole := ""
	idx := 0
	reasoningPending := false
	for wireIndex := range items {
		if skipped != nil && skipped[wireIndex] {
			continue
		}
		item := items[wireIndex]
		item = normalizeEasyInputItem(item)
		before := len(projection.Msgs)
		if item.isOpaque() {
			projection.Preamble = append(projection.Preamble, item)
		}
		switch item.Type {
		case "reasoning":
			if shouldDropAllReasoning() {
				projection.DroppedReasoning++
				continue
			}
			reasoningID := reasoningTextOf(item)
			if reasoningID == "" {
				reasoningID = wire.CanonicalOpaqueSeed(item.bytes())
			}
			message := newBiliMessage(core.RoleAssistant, core.ContentReasoning, reasoningID)
			message.ID = clusters.next(wire.MessageIdentity(message))
			message.RawResponsesItem = item.bytes()
			projection.Msgs = append(projection.Msgs, message)
			reasoningPending = true
		case "message":
			content := analyzeContent(item.Content)
			text := content.messageText()
			role := item.Role
			if role == "system" || role == "developer" {
				reasoningPending = false
				if sysDevHead {
					if headRole == "" {
						headRole = role
					}
					projection.SystemParts = append(projection.SystemParts, text)
					idx++
					continue
				}
				message := newBiliMessage(core.RoleSystem, core.ContentText, text)
				message.OriginalRole = role
				message.RawResponsesItem = item.bytes()
				if !responsesSystemIsPlainText(item, content) {
					wire.AddMediaSeed(&message, string(item.bytes()))
					wire.MarkMediaUnrecoverable(&message)
				}
				message.ID = clusters.next(wire.MessageIdentity(message))
				projection.Msgs = append(projection.Msgs, message)
			} else if role == "user" || (role == "assistant" && text != "") {
				if role != "assistant" {
					reasoningPending = false
				}
				if role == "user" && content.splittable() {
					for _, part := range content.parts {
						switch part.kind {
						case "input_text", "output_text":
							if !part.hasText || part.text == "" {
								continue
							}
							message := newBiliMessage(core.RoleUser, core.ContentText, part.text)
							message.ID = clusters.next(wire.MessageIdentity(message))
							message.RawResponsesItem = item.bytes()
							projection.Msgs = append(projection.Msgs, message)
							continue
						case "input_image":
						default:
							continue
						}
						if !part.hasImageURL {
							continue
						}
						imageURL := part.imageURL
						imageMediaType, imageBase64, parsed := decodeDataURL(imageURL)
						message := newBiliMessage(core.RoleUser, core.ContentText, wire.CanonicalImageText)
						message.ImagePart = true
						message.RawResponsesItem = item.bytes()
						wire.MarkMedia(&message)
						noteResponsesImageURL(&message, imageURL)
						if parsed {
							message.ImageMediaType = imageMediaType
							message.ImageBase64 = imageBase64
						}
						message.ID = clusters.next(wire.MessageIdentity(message))
						projection.Msgs = append(projection.Msgs, message)
					}
				} else {
					effectiveText := text
					if role == "assistant" {
						if reasoning, rest, ok := splitDemotedThinking(text); ok {
							message := newBiliMessage(core.RoleAssistant, core.ContentReasoning, reasoning)
							message.ID = clusters.next(wire.MessageIdentity(message))
							message.RawResponsesItem = item.bytes()
							projection.Msgs = append(projection.Msgs, message)
							effectiveText = rest
							reasoningPending = true
						}
					}
					hasImage := content.hasImage()
					if effectiveText != "" || (role == "user" && hasImage) {
						displayText := effectiveText
						if role == "user" {
							displayText = content.displayText(effectiveText)
						}
						message := newBiliMessage(core.MessageRole(role), core.ContentText, displayText)
						message.RawResponsesItem = item.bytes()
						if hasImage {
							message.HasImage = true
							wire.MarkMedia(&message)
							noteResponsesContentMedia(&message, content)
						}
						if imageURL, ok := content.firstImageURL(); ok {
							if mediaType, base64Data, ok := parseDataURL(imageURL); ok {
								message.ImageMediaType = mediaType
								message.ImageBase64 = base64Data
							}
						}
						message.ID = clusters.next(wire.MessageIdentity(message))
						projection.Msgs = append(projection.Msgs, message)
					}
				}
			}
		case "function_call":
			arguments, _ := decodeJSONString(item.Arguments)
			message := newBiliMessage(core.RoleAssistant, core.ContentToolCall, arguments)
			message.CanonicalArgs = wire.CanonicalToolArgs(arguments)
			message.ToolName = textPtr(item.Name)
			message.ToolCallID = textPtr(item.CallID)
			message.ReasoningPresent = reasoningPending
			message.ID = clusters.next(wire.MessageIdentity(message))
			message.RawResponsesItem = item.bytes()
			projection.Msgs = append(projection.Msgs, message)
			toolNames[item.CallID] = item.Name
		case "function_call_output":
			outputText := outputTextOf(item.Output)
			name, hasName := toolNames[item.CallID]
			message := newBiliMessage(core.RoleTool, core.ContentToolResult, outputText)
			message.ToolCallID = textPtr(item.CallID)
			if hasName {
				message.ToolName = textPtr(name)
			}
			message.RawResponsesItem = item.bytes()
			noteResponsesOutputMedia(&message, item.Output)
			message.ContentParts = responsesOutputContentParts(item.Output)
			message.ID = clusters.next(wire.MessageIdentity(message))
			projection.Msgs = append(projection.Msgs, message)
			reasoningPending = false
		case "computer_call", "computer_call_output", "file_search_call", "web_search_call", "image_generation_call", "code_interpreter_call", "mcp_call":
			reasoningID := wire.CanonicalOpaqueSeed(item.bytes())
			message := newBiliMessage(core.RoleAssistant, core.ContentReasoning, reasoningID)
			message.ID = clusters.next(wire.MessageIdentity(message))
			message.RawResponsesItem = item.bytes()
			projection.Msgs = append(projection.Msgs, message)
		case "custom_tool_call":
			callID, ok := item.stringField("call_id")
			if !ok {
				callID = "call_" + strconv.Itoa(idx)
			}
			projection.CustomToolCallIDs[callID] = true
			name, hasName := item.stringField("name")
			if !hasName {
				name = "custom"
			}
			arguments := customToolArgText(item)
			message := newBiliMessage(core.RoleAssistant, core.ContentToolCall, arguments)
			message.CanonicalArgs = wire.CanonicalToolArgs(arguments)
			message.ToolName = textPtr(name)
			message.ToolCallID = textPtr(callID)
			message.ReasoningPresent = reasoningPending
			message.ID = clusters.next(wire.MessageIdentity(message))
			message.RawResponsesItem = item.bytes()
			projection.Msgs = append(projection.Msgs, message)
			toolNames[callID] = name
		case "custom_tool_call_output":
			callID, ok := item.stringField("call_id")
			if !ok {
				callID = "call_" + strconv.Itoa(idx)
			}
			projection.CustomToolCallIDs[callID] = true
			outputText := customOutputTextOf(item.Output)
			name, hasName := toolNames[callID]
			message := newBiliMessage(core.RoleTool, core.ContentToolResult, outputText)
			message.ToolCallID = textPtr(callID)
			if hasName {
				message.ToolName = textPtr(name)
			}
			message.RawResponsesItem = item.bytes()
			noteResponsesOutputMedia(&message, item.Output)
			message.ContentParts = responsesOutputContentParts(item.Output)
			message.ID = clusters.next(wire.MessageIdentity(message))
			projection.Msgs = append(projection.Msgs, message)
			reasoningPending = false
		default:
			reasoningPending = false
			if !item.isOpaque() {
				projection.Preamble = append(projection.Preamble, item)
			}
		}
		for index := before; index < len(projection.Msgs); index++ {
			projection.Msgs[index].WireIndex = intPtr(wireIndex)
		}
		itemRole := item.Role
		isSysDevMsgItem := (item.typeIsUndefined() || item.Type == "message") && (itemRole == "system" || itemRole == "developer")
		if !isSysDevMsgItem && item.Type != "additional_tools" && item.Type != "mcp_list_tools" {
			sysDevHead = false
		}
		ids := make([]string, 0, len(projection.Msgs)-before)
		for index := before; index < len(projection.Msgs); index++ {
			ids = append(ids, projection.Msgs[index].ID)
		}
		slot := ResponseLayoutSlot{Original: item}
		if len(ids) > 0 {
			slot.CoreID = textPtr(ids[0])
		}
		if len(ids) > 1 {
			slot.CoreIDs = ids
		}
		projection.Layout = append(projection.Layout, slot)
		idx++
	}
	projection.HeadRole = headRole
	return projection
}

func optionalStringEqual(left, right *string) bool {
	if left == nil || right == nil {
		return left == nil && right == nil
	}
	return *left == *right
}

func marshalItems(items []ResponseInputItem) jsonkit.RawMessage {
	w := jsonkit.NewBuilder()
	w.BeginArray()
	for _, item := range items {
		encoded, err := item.MarshalJSON()
		if err != nil || len(encoded) == 0 {
			w.Null()
			continue
		}
		w.Raw(encoded)
	}
	w.EndArray()
	return w.Bytes()
}

func patchTextParts(parts []jsonkit.RawMessage, text string) []jsonkit.RawMessage {
	textIndexes := make([]int, 0)
	for index, part := range parts {
		kind := contentPartType(part)
		if kind == "input_text" || kind == "output_text" {
			textIndexes = append(textIndexes, index)
		}
	}
	if len(textIndexes) == 0 {
		out := make([]jsonkit.RawMessage, 0, len(parts)+1)
		out = append(out, newTextPart(text).MarshalRaw())
		out = append(out, parts...)
		return out
	}
	first := textIndexes[0]
	drop := make(map[int]bool, len(textIndexes)-1)
	for _, index := range textIndexes[1:] {
		drop[index] = true
	}
	out := make([]jsonkit.RawMessage, 0, len(parts))
	for index, part := range parts {
		if len(part) == 0 || isJSONNull(part) {
			continue
		}
		if drop[index] {
			continue
		}
		if index == first {
			object, err := parseRawObject(part)
			if err != nil {
				out = append(out, part)
				continue
			}
			object = object.clone()
			object.setString("text", text)
			encoded, err := object.Marshal()
			if err != nil {
				out = append(out, part)
				continue
			}
			out = append(out, encoded)
			continue
		}
		out = append(out, part)
	}
	return out
}

func (o *rawObject) MarshalRaw() jsonkit.RawMessage {
	encoded, err := o.Marshal()
	if err != nil {
		return nil
	}
	return encoded
}

func itemFromObject(object *rawObject) ResponseInputItem {
	item := ResponseInputItem{obj: object}
	item.refresh()
	return item
}

func patchOriginalItem(original ResponseInputItem, source, next BiliMessage) ResponseInputItem {
	if optionalStringEqual(source.Text, next.Text) &&
		optionalStringEqual(source.ToolName, next.ToolName) &&
		optionalStringEqual(source.ToolCallID, next.ToolCallID) &&
		source.Role == next.Role &&
		source.ContentType == next.ContentType {
		return original
	}
	switch original.Type {
	case "message":
		object := original.obj.clone()
		if _, ok := decodeJSONString(original.Content); ok {
			object.setString("content", next.TextOrEmpty())
		} else {
			parts, _ := contentParts(original.Content)
			object.set("content", marshalRawArray(patchTextParts(parts, next.TextOrEmpty())))
		}
		return itemFromObject(object)
	case "function_call":
		object := original.obj.clone()
		name := original.Name
		if next.ToolName != nil {
			name = *next.ToolName
		} else if name == "" {
			name = "unknown"
		}
		object.setString("name", name)
		callID := original.CallID
		if next.ToolCallID != nil {
			callID = *next.ToolCallID
		}
		object.setString("call_id", callID)
		object.setString("arguments", next.TextOrEmpty())
		return itemFromObject(object)
	case "function_call_output":
		object := original.obj.clone()
		callID := original.CallID
		if next.ToolCallID != nil {
			callID = *next.ToolCallID
		}
		object.setString("call_id", callID)
		object.setString("output", next.TextOrEmpty())
		return itemFromObject(object)
	}
	return original
}

func PatchResponsesInput(projection ResponsesProjection, messages []BiliMessage) jsonkit.RawMessage {
	if projection.StringInput != nil {
		var original, next *BiliMessage
		for index := range projection.Msgs {
			if projection.Msgs[index].ID == projection.StringInput.CoreID {
				original = &projection.Msgs[index]
				break
			}
		}
		for index := range messages {
			if messages[index].ID == projection.StringInput.CoreID {
				next = &messages[index]
				break
			}
		}
		if original != nil && next != nil && len(messages) == 1 && next.Role == core.RoleUser && next.ContentType == core.ContentText {
			if optionalStringEqual(next.Text, original.Text) {
				return marshalStringRaw(projection.StringInput.Original)
			}
			return marshalStringRaw(next.TextOrEmpty())
		}
		return marshalItems(CoreToResponses(messages, projection.CustomToolCallIDs))
	}
	sourceByID := make(map[string]BiliMessage, len(projection.Msgs))
	for _, message := range projection.Msgs {
		sourceByID[message.ID] = message
	}
	nextByID := make(map[string]BiliMessage, len(messages))
	for _, message := range messages {
		nextByID[message.ID] = message
	}
	slotByID := make(map[string]int, len(projection.Layout))
	for index, slot := range projection.Layout {
		if slot.CoreID != nil && *slot.CoreID != "" {
			slotByID[*slot.CoreID] = index
		}
	}
	insertions := make(map[int][]ResponseInputItem)
	for index, message := range messages {
		if _, exists := sourceByID[message.ID]; exists {
			continue
		}
		target := len(projection.Layout)
		for nextIndex := index + 1; nextIndex < len(messages); nextIndex++ {
			if slotIndex, ok := slotByID[messages[nextIndex].ID]; ok {
				target = slotIndex
				break
			}
		}
		generated := CoreToResponses([]BiliMessage{message}, projection.CustomToolCallIDs)
		if len(generated) > 0 {
			insertions[target] = append(insertions[target], generated...)
		}
	}
	out := make([]ResponseInputItem, 0, len(projection.Layout))
	for index, slot := range projection.Layout {
		out = append(out, insertions[index]...)
		if len(slot.CoreIDs) > 1 {
			type slotEntry struct {
				core *BiliMessage
				next *BiliMessage
			}
			entries := make([]slotEntry, 0, len(slot.CoreIDs))
			anyNext := false
			allNext := true
			changed := false
			for _, coreID := range slot.CoreIDs {
				coreMessage, hasCore := sourceByID[coreID]
				nextMessage, hasNext := nextByID[coreID]
				entry := slotEntry{}
				if hasCore {
					entry.core = &coreMessage
				}
				if hasNext {
					entry.next = &nextMessage
					anyNext = true
				} else {
					allNext = false
				}
				if hasCore && hasNext {
					if coreMessage.TextOrEmpty() != nextMessage.TextOrEmpty() {
						changed = true
					}
				}
				entries = append(entries, entry)
			}
			if !anyNext {
				continue
			}
			if allNext && !changed {
				out = append(out, slot.Original)
				continue
			}
			imageParts := make([]jsonkit.RawMessage, 0)
			if parts, ok := contentParts(slot.Original.Content); ok {
				for _, part := range parts {
					if contentPartType(part) == "input_image" {
						imageParts = append(imageParts, part)
					}
				}
			}
			imageIndex := 0
			parts := make([]jsonkit.RawMessage, 0)
			for _, entry := range entries {
				if entry.next == nil {
					continue
				}
				nextMessage := entry.next
				if (entry.core != nil && entry.core.ImagePart) || nextMessage.TextOrEmpty() == wire.CanonicalImageText {
					if imageIndex < len(imageParts) {
						parts = append(parts, imageParts[imageIndex])
					}
					imageIndex++
					continue
				}
				if nextMessage.TextOrEmpty() != "" {
					parts = append(parts, newTextPart(nextMessage.TextOrEmpty()).MarshalRaw())
				}
			}
			if len(parts) > 0 {
				object := slot.Original.obj.clone()
				object.set("content", marshalRawArray(parts))
				out = append(out, itemFromObject(object))
			}
			continue
		}
		if slot.CoreID == nil {
			out = append(out, slot.Original)
			continue
		}
		source, hasSource := sourceByID[*slot.CoreID]
		nextMessage, hasNext := nextByID[*slot.CoreID]
		if hasSource && hasNext {
			out = append(out, patchOriginalItem(slot.Original, source, nextMessage))
		}
	}
	return marshalItems(out)
}

func itemTextPartJSON(text string) jsonkit.RawMessage {
	return newTextPart(text).MarshalRaw()
}

func itemMessage(role string, content jsonkit.RawMessage) ResponseInputItem {
	object := newRawObject()
	object.setString("type", "message")
	object.setString("role", role)
	object.set("content", content)
	return itemFromObject(object)
}

func itemFunctionCallItem(callID, name, arguments string) ResponseInputItem {
	object := newRawObject()
	object.setString("type", "function_call")
	object.setString("call_id", callID)
	object.setString("name", name)
	object.setString("arguments", arguments)
	return itemFromObject(object)
}

func itemCustomToolCallItem(callID, name, input string) ResponseInputItem {
	object := newRawObject()
	object.setString("type", "custom_tool_call")
	object.setString("call_id", callID)
	object.setString("name", name)
	object.setString("input", input)
	object.setString("status", "completed")
	return itemFromObject(object)
}

func itemFunctionCallOutputItem(callID, output string) ResponseInputItem {
	object := newRawObject()
	object.setString("type", "function_call_output")
	object.setString("call_id", callID)
	object.setString("output", output)
	return itemFromObject(object)
}

func itemCustomToolCallOutputItem(callID, output string) ResponseInputItem {
	object := newRawObject()
	object.setString("type", "custom_tool_call_output")
	object.setString("call_id", callID)
	object.setString("output", output)
	return itemFromObject(object)
}

func itemReasoningItem() ResponseInputItem {
	object := newRawObject()
	object.setString("type", "reasoning")
	object.set("summary", marshalRawArray(nil))
	return itemFromObject(object)
}

func rawItemOf(message BiliMessage) *ResponseInputItem {
	if len(message.RawResponsesItem) == 0 {
		return nil
	}
	item := ResponseInputItem{}
	if err := jsonkit.Unmarshal(message.RawResponsesItem, &item); err != nil {
		return nil
	}
	return &item
}

func imagePartsOf(content jsonkit.RawMessage) []jsonkit.RawMessage {
	parts, ok := contentParts(content)
	if !ok {
		return nil
	}
	out := make([]jsonkit.RawMessage, 0)
	for _, part := range parts {
		if contentPartType(part) == "input_image" {
			out = append(out, part)
		}
	}
	return out
}

func runHasPrefix(run []BiliMessage) bool {
	for _, message := range run {
		if message.ACPPrefix != "" {
			return true
		}
	}
	return false
}

func flushUserRun(out *[]ResponseInputItem, run []BiliMessage) {
	if len(run) == 0 {
		return
	}
	if len(run) == 1 {
		message := run[0]
		raw := rawItemOf(message)
		var rawMessage *ResponseInputItem
		if raw != nil && raw.Type == "message" {
			rawMessage = raw
		}
		if rawMessage != nil && userDisplayText(rawMessage.Content, messageContent(rawMessage.Content)) == message.TextOrEmpty() {
			*out = append(*out, *rawMessage)
			return
		}
		if (message.ImagePart || message.TextOrEmpty() == wire.CanonicalImageText) && rawMessage != nil && isJSONArray(rawMessage.Content) {
			parts := imagePartsOf(rawMessage.Content)
			if message.ACPPrefix != "" {
				parts = append([]jsonkit.RawMessage{itemTextPartJSON(message.ACPPrefix)}, parts...)
			}
			*out = append(*out, itemMessage("user", marshalRawArray(parts)))
			return
		}
		*out = append(*out, itemMessage("user", marshalStringRaw(message.TextOrEmpty())))
		return
	}
	var rawItem *ResponseInputItem
	for _, message := range run {
		if len(message.RawResponsesItem) > 0 {
			rawItem = rawItemOf(message)
			break
		}
	}
	var rawMessage *ResponseInputItem
	if rawItem != nil && rawItem.Type == "message" {
		rawMessage = rawItem
	}
	var rawParts []jsonkit.RawMessage
	if rawMessage != nil {
		rawParts, _ = contentParts(rawMessage.Content)
	}
	if rawMessage != nil && rawParts != nil && len(rawParts) == len(run) && !runHasPrefix(run) {
		*out = append(*out, *rawMessage)
		return
	}
	imageParts := imagePartsOf(nil)
	if rawMessage != nil {
		imageParts = imagePartsOf(rawMessage.Content)
	}
	estimate := 2
	for _, message := range run {
		estimate += len(message.TextOrEmpty()) + 64
	}
	content := appendUserRunContent(make([]byte, 0, estimate), run, imageParts)
	if len(content) == 0 {
		content = marshalStringRaw("")
	}
	object := newRawObject()
	object.setString("type", "message")
	object.setString("role", "user")
	object.setOwned("content", content)
	*out = append(*out, itemFromObject(object))
}

func CoreToResponses(messages []BiliMessage, customToolCallIDs map[string]bool) []ResponseInputItem {
	out := make([]ResponseInputItem, 0)
	userRun := make([]BiliMessage, 0)
	hasReasoning := false
	for _, message := range messages {
		if message.Role == core.RoleUser {
			hasReasoning = false
			userRun = append(userRun, message)
			continue
		}
		flushUserRun(&out, userRun)
		userRun = nil
		raw := rawItemOf(message)
		switch message.Role {
		case core.RoleSystem:
			hasReasoning = false
			isSysDevRaw := raw != nil && (raw.typeIsUndefined() || raw.Type == "message") && (raw.Role == "system" || raw.Role == "developer")
			if isSysDevRaw {
				text := message.TaggedText()
				if text != responsesTextOf(raw.Content) && isPlainResponsesContent(raw.Content) {
					content := marshalStringRaw(text)
					if _, isString := decodeJSONString(raw.Content); !isString {
						content = marshalRawArray([]jsonkit.RawMessage{itemTextPartJSON(text)})
					}
					out = append(out, itemMessage(raw.Role, content))
				} else {
					out = append(out, *raw)
				}
			} else {
				out = append(out, itemMessage("developer", marshalStringRaw(message.TaggedText())))
			}
		case core.RoleAssistant:
			switch message.ContentType {
			case core.ContentText:
				out = append(out, itemMessage("assistant", marshalStringRaw(message.TextOrEmpty())))
			case core.ContentToolCall:
				callID := "call_" + message.ID
				if message.ToolCallID != nil {
					callID = *message.ToolCallID
				}
				name := "unknown"
				if message.ToolName != nil {
					name = *message.ToolName
				}
				if message.ACPPrefix != "" {
					out = append(out, itemMessage("assistant", marshalStringRaw(message.ACPPrefix)))
				}
				if customToolCallIDs[callID] {
					out = append(out, itemCustomToolCallItem(callID, name, message.TextBody()))
				} else {
					out = append(out, itemFunctionCallItem(callID, name, message.TextBody()))
				}
			case core.ContentReasoning:
				if raw != nil {
					out = append(out, *raw)
					hasReasoning = true
				} else if message.ReasoningPresent && !hasReasoning {
					out = append(out, itemReasoningItem())
					hasReasoning = true
				}
			}
		case core.RoleTool:
			hasReasoning = false
			callID := ""
			if message.ToolCallID != nil {
				callID = *message.ToolCallID
			}
			if customToolCallIDs[callID] {
				out = append(out, itemCustomToolCallOutputItem(callID, message.TaggedText()))
			} else {
				out = append(out, itemFunctionCallOutputItem(callID, message.TaggedText()))
			}
		}
	}
	flushUserRun(&out, userRun)
	return out
}

func InjectResponsesDeveloperMessage(input jsonkit.RawMessage, content, role string) []ResponseInputItem {
	if role == "" {
		role = "developer"
	}
	items := make([]ResponseInputItem, 0)
	if text, ok := decodeJSONString(input); ok {
		items = append(items, itemMessage("user", marshalStringRaw(text)))
	} else if raws := inputItemRaws(input); raws != nil {
		for _, raw := range raws {
			item := ResponseInputItem{}
			if err := jsonkit.Unmarshal(raw, &item); err != nil {
				continue
			}
			items = append(items, item)
		}
	}
	index := 0
	for index < len(items) && items[index].Type == "additional_tools" {
		index++
	}
	developer := itemMessage(role, marshalStringRaw(content))
	items = append(items, ResponseInputItem{})
	copy(items[index+1:], items[index:])
	items[index] = developer
	return items
}
