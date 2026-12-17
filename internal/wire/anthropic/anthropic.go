// Package anthropic is the Go port of kernel/src/wire/anthropic.ts.
package anthropic

import (
	"billioncontext/internal/jsonkit"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"sort"
	"strings"

	"billioncontext/internal/core"
	"billioncontext/internal/wire"
)

const (
	CanonicalImageText            = "[image]"
	CanonicalRedactedThinkingText = "[redacted_thinking]"
)

// AnthropicTextBlock is a wire text block.
type AnthropicTextBlock struct {
	Type         string             `json:"type"`
	Text         string             `json:"text"`
	CacheControl jsonkit.RawMessage `json:"cache_control,omitempty"`
	// Prefix is rendered before Text inside the same JSON string. It is not a
	// wire field; the encoder escapes both runs without concatenating them.
	Prefix string `json:"-"`
}

// MarshalJSON folds Prefix into Text for callers that use encoding/json
// directly; the hot encoder keeps the runs separate.
func (b AnthropicTextBlock) MarshalJSON() ([]byte, error) {
	type alias AnthropicTextBlock
	if b.Prefix == "" {
		return jsonkit.Marshal(alias(b))
	}
	copy := b
	copy.Text = b.Prefix + b.Text
	copy.Prefix = ""
	return jsonkit.Marshal(alias(copy))
}

// AnthropicToolUse is a wire tool_use block.
type AnthropicToolUse struct {
	Type         string             `json:"type"`
	ID           string             `json:"id"`
	Name         string             `json:"name"`
	Input        jsonkit.RawMessage `json:"input"`
	CacheControl jsonkit.RawMessage `json:"cache_control,omitempty"`
}

// AnthropicToolResult is a wire tool_result block.
type AnthropicToolResult struct {
	Type         string             `json:"type"`
	ToolUseID    string             `json:"tool_use_id"`
	Content      AnthropicContent   `json:"content"`
	IsError      *bool              `json:"is_error,omitempty"`
	CacheControl jsonkit.RawMessage `json:"cache_control,omitempty"`
}

// AnthropicImage is a wire image block; Source stays opaque.
type AnthropicImage struct {
	Type   string             `json:"type"`
	Source jsonkit.RawMessage `json:"source"`
}

// AnthropicThinking is a wire thinking block.
type AnthropicThinking struct {
	Type      string `json:"type"`
	Thinking  string `json:"thinking"`
	Signature string `json:"signature,omitempty"`
}

// AnthropicRedactedThinking is a wire redacted_thinking block.
type AnthropicRedactedThinking struct {
	Type         string             `json:"type"`
	Data         string             `json:"data"`
	CacheControl jsonkit.RawMessage `json:"cache_control,omitempty"`
}

// AnthropicBlock is the wire block union; Raw keeps untouched bytes verbatim.
type AnthropicBlock struct {
	Type                  string
	TextBlock             *AnthropicTextBlock
	ToolUseBlock          *AnthropicToolUse
	ToolResultBlock       *AnthropicToolResult
	ImageBlock            *AnthropicImage
	ThinkingBlock         *AnthropicThinking
	RedactedThinkingBlock *AnthropicRedactedThinking
	Raw                   jsonkit.RawMessage
}

// MarshalJSON emits Raw when present, otherwise the decoded view.
func (b AnthropicBlock) MarshalJSON() ([]byte, error) {
	if len(b.Raw) > 0 {
		return b.Raw, nil
	}
	switch b.Type {
	case "text":
		if b.TextBlock != nil {
			return jsonkit.Marshal(b.TextBlock)
		}
	case "tool_use":
		if b.ToolUseBlock != nil {
			return jsonkit.Marshal(b.ToolUseBlock)
		}
	case "tool_result":
		if b.ToolResultBlock != nil {
			return jsonkit.Marshal(b.ToolResultBlock)
		}
	case "image":
		if b.ImageBlock != nil {
			return jsonkit.Marshal(b.ImageBlock)
		}
	case "thinking":
		if b.ThinkingBlock != nil {
			return jsonkit.Marshal(b.ThinkingBlock)
		}
	case "redacted_thinking":
		if b.RedactedThinkingBlock != nil {
			return jsonkit.Marshal(b.RedactedThinkingBlock)
		}
	}
	return jsonkit.Marshal(struct {
		Type string `json:"type"`
	}{b.Type})
}

// UnmarshalJSON keeps the raw bytes and decodes the known view.
func (b *AnthropicBlock) UnmarshalJSON(data []byte) error {
	doc, err := jsonkit.ParseBytes(data)
	if err != nil {
		return err
	}
	return b.UnmarshalJSONValue(data, doc, false)
}

// UnmarshalJSONValue decodes the block from the document that was already
// parsed for it, so the block bytes are never parsed a second time.
func (b *AnthropicBlock) UnmarshalJSONValue(src []byte, doc jsonkit.Value, alias bool) error {
	*b = AnthropicBlock{Raw: jsonkit.RawOf(src, doc, alias)}
	if doc.Kind == jsonkit.KindObject {
		for _, f := range doc.Object {
			if f.Key == "type" && f.Value.Kind == jsonkit.KindString {
				b.Type = f.Value.String
			}
		}
	} else if doc.Kind != jsonkit.KindNull {
		var head struct {
			Type jsonkit.RawMessage `json:"type"`
		}
		return jsonkit.BindValue(src, doc, &head, alias)
	}
	switch b.Type {
	case "text":
		b.TextBlock = new(AnthropicTextBlock)
		return jsonkit.BindValue(src, doc, b.TextBlock, alias)
	case "tool_use":
		b.ToolUseBlock = new(AnthropicToolUse)
		return jsonkit.BindValue(src, doc, b.ToolUseBlock, alias)
	case "tool_result":
		b.ToolResultBlock = new(AnthropicToolResult)
		return jsonkit.BindValue(src, doc, b.ToolResultBlock, alias)
	case "image":
		b.ImageBlock = new(AnthropicImage)
		return jsonkit.BindValue(src, doc, b.ImageBlock, alias)
	case "thinking":
		b.ThinkingBlock = new(AnthropicThinking)
		return jsonkit.BindValue(src, doc, b.ThinkingBlock, alias)
	case "redacted_thinking":
		b.RedactedThinkingBlock = new(AnthropicRedactedThinking)
		return jsonkit.BindValue(src, doc, b.RedactedThinkingBlock, alias)
	}
	return nil
}

// AnthropicContent is string-or-blocks wire content.
type AnthropicContent struct {
	Raw      jsonkit.RawMessage
	Text     string
	Blocks   []AnthropicBlock
	isString bool
	array    bool
}

// IsString reports whether the content is a bare string.
func (c AnthropicContent) IsString() bool { return c.isString }

// IsArray reports whether the content is a block array.
func (c AnthropicContent) IsArray() bool { return c.array }

// MarshalJSON emits raw bytes for parsed content, otherwise the view.
func (c AnthropicContent) MarshalJSON() ([]byte, error) {
	if len(c.Raw) > 0 {
		return c.Raw, nil
	}
	if c.isString {
		return jsonkit.Marshal(c.Text)
	}
	if c.Blocks == nil {
		return []byte("[]"), nil
	}
	return jsonkit.Marshal(c.Blocks)
}

// UnmarshalJSON decodes string-or-blocks and keeps raw bytes.
func (c *AnthropicContent) UnmarshalJSON(data []byte) error {
	doc, err := jsonkit.ParseBytes(data)
	if err != nil {
		return err
	}
	return c.UnmarshalJSONValue(data, doc, false)
}

// UnmarshalJSONValue decodes content from an already-parsed document.
func (c *AnthropicContent) UnmarshalJSONValue(src []byte, doc jsonkit.Value, alias bool) error {
	*c = AnthropicContent{Raw: jsonkit.RawOf(src, doc, alias)}
	switch doc.Kind {
	case jsonkit.KindString:
		c.isString = true
		c.Text = doc.String
		return nil
	case jsonkit.KindArray:
		blocks := make([]AnthropicBlock, len(doc.Array))
		for i := range doc.Array {
			if err := blocks[i].UnmarshalJSONValue(src, doc.Array[i], alias); err != nil {
				return err
			}
		}
		c.Blocks = blocks
		c.array = true
		return nil
	}
	var blocks []AnthropicBlock
	err := jsonkit.BindValue(src, doc, &blocks, alias)
	c.Blocks = blocks
	return err
}

func newStringContent(s string) AnthropicContent {
	return AnthropicContent{Text: s, isString: true}
}

func newBlocksContent(blocks []AnthropicBlock) AnthropicContent {
	return AnthropicContent{Blocks: blocks, array: true}
}

// AnthropicMessage is one user/assistant wire message.
type AnthropicMessage struct {
	Role    string           `json:"role"`
	Content AnthropicContent `json:"content"`
}

// AnthropicSystemMessage is one system wire message with passthrough extras.
type AnthropicSystemMessage struct {
	Role    string
	Content AnthropicContent
	Extra   map[string]jsonkit.RawMessage
	Raw     jsonkit.RawMessage
}

// MarshalJSON emits Raw when present, otherwise role/content plus extras.
func (m AnthropicSystemMessage) MarshalJSON() ([]byte, error) {
	if len(m.Raw) > 0 {
		return m.Raw, nil
	}
	return marshalWireObject(m.Role, m.Content, m.Extra)
}

// UnmarshalJSON decodes role/content and preserves extras plus raw bytes.
func (m *AnthropicSystemMessage) UnmarshalJSON(data []byte) error {
	doc, err := jsonkit.ParseBytes(data)
	if err != nil {
		return err
	}
	return m.UnmarshalJSONValue(data, doc, false)
}

// UnmarshalJSONValue decodes one message from an already-parsed document.
func (m *AnthropicSystemMessage) UnmarshalJSONValue(src []byte, doc jsonkit.Value, alias bool) error {
	var role string
	var content AnthropicContent
	var extra map[string]jsonkit.RawMessage
	var raw jsonkit.RawMessage
	if err := unmarshalWireObjectFrom(src, doc, alias, &role, &content, &extra, &raw); err != nil {
		return err
	}
	m.Role = role
	m.Content = content
	m.Extra = extra
	m.Raw = raw
	return nil
}

// AnthropicWireMessage is a union of message and system message.
type AnthropicWireMessage struct {
	Role    string
	Content AnthropicContent
	Extra   map[string]jsonkit.RawMessage
	Raw     jsonkit.RawMessage
}

// MarshalJSON emits Raw when present, otherwise role/content plus extras.
func (m AnthropicWireMessage) MarshalJSON() ([]byte, error) {
	if len(m.Raw) > 0 {
		return m.Raw, nil
	}
	return marshalWireObject(m.Role, m.Content, m.Extra)
}

// UnmarshalJSON decodes role/content and preserves extras plus raw bytes.
func (m *AnthropicWireMessage) UnmarshalJSON(data []byte) error {
	doc, err := jsonkit.ParseBytes(data)
	if err != nil {
		return err
	}
	return m.UnmarshalJSONValue(data, doc, false)
}

// UnmarshalJSONValue decodes one message from an already-parsed document.
func (m *AnthropicWireMessage) UnmarshalJSONValue(src []byte, doc jsonkit.Value, alias bool) error {
	var role string
	var content AnthropicContent
	var extra map[string]jsonkit.RawMessage
	var raw jsonkit.RawMessage
	if err := unmarshalWireObjectFrom(src, doc, alias, &role, &content, &extra, &raw); err != nil {
		return err
	}
	m.Role = role
	m.Content = content
	m.Extra = extra
	m.Raw = raw
	return nil
}

// AsSystem converts a wire message to the system shape.
func (m AnthropicWireMessage) AsSystem() AnthropicSystemMessage {
	return AnthropicSystemMessage{Role: m.Role, Content: m.Content, Extra: m.Extra, Raw: m.Raw}
}

// AsWire converts a system message to the wire shape.
func (m AnthropicSystemMessage) AsWire() AnthropicWireMessage {
	return AnthropicWireMessage{Role: m.Role, Content: m.Content, Extra: m.Extra, Raw: m.Raw}
}

func marshalWireObject(role string, content AnthropicContent, extra map[string]jsonkit.RawMessage) ([]byte, error) {
	b := jsonkit.NewBuilder()
	b.BeginObject()
	b.Key("role")
	b.String(role)
	b.Key("content")
	contentJSON, err := jsonkit.Marshal(content)
	if err != nil {
		return nil, err
	}
	b.Raw(contentJSON)
	keys := make([]string, 0, len(extra))
	for k := range extra {
		if k == "role" || k == "content" {
			continue
		}
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		b.Key(k)
		if len(extra[k]) == 0 {
			b.Null()
		} else {
			b.Raw(extra[k])
		}
	}
	b.EndObject()
	return b.Bytes(), nil
}

func unmarshalWireObjectFrom(src []byte, doc jsonkit.Value, alias bool, role *string, content *AnthropicContent, extra *map[string]jsonkit.RawMessage, raw *jsonkit.RawMessage) error {
	*raw = jsonkit.RawOf(src, doc, alias)
	if doc.Kind == jsonkit.KindNull {
		return nil
	}
	if doc.Kind != jsonkit.KindObject {
		var head struct {
			Role string `json:"role"`
		}
		return jsonkit.BindValue(src, doc, &head, alias)
	}
	var extras map[string]jsonkit.RawMessage
	for _, f := range doc.Object {
		switch f.Key {
		case "role":
			if f.Value.Kind == jsonkit.KindString {
				*role = f.Value.String
			} else if f.Value.Kind != jsonkit.KindNull {
				if err := jsonkit.BindValue(src, f.Value, role, alias); err != nil {
					return err
				}
			}
		case "content":
			if err := content.UnmarshalJSONValue(src, f.Value, alias); err != nil {
				return err
			}
		default:
			if extras == nil {
				extras = make(map[string]jsonkit.RawMessage)
			}
			extras[f.Key] = jsonkit.RawOf(src, f.Value, alias)
		}
	}
	*extra = extras
	return nil
}

// AnthropicRequestBody is the parsed upstream request body.
type AnthropicRequestBody struct {
	Model       string                        `json:"model,omitempty"`
	MaxTokens   *int                          `json:"max_tokens,omitempty"`
	System      jsonkit.RawMessage            `json:"system,omitempty"`
	Messages    []AnthropicWireMessage        `json:"messages"`
	Tools       []jsonkit.RawMessage          `json:"tools,omitempty"`
	Stream      *bool                         `json:"stream,omitempty"`
	Temperature *float64                      `json:"temperature,omitempty"`
	Extra       map[string]jsonkit.RawMessage `json:"-"`
}

// BiliMessage is a core message carrying the anthropic wire sidecars.
type BiliMessage = core.CoreMessage

// Flat is the conversion result: core messages plus per-message cache controls.
type Flat struct {
	Msgs          []BiliMessage
	CacheControls map[string]jsonkit.RawMessage
}

func newBiliMessage(role core.MessageRole, contentType core.MessageContentType, text string) BiliMessage {
	t := text
	return BiliMessage{Role: role, ContentType: contentType, Text: &t}
}

func newWireMessage(role string, blocks []AnthropicBlock) AnthropicWireMessage {
	return AnthropicWireMessage{Role: role, Content: newBlocksContent(blocks)}
}

// ExtractSystem flattens a body system field to text.
func ExtractSystem(body *AnthropicRequestBody) string {
	if body == nil {
		return ""
	}
	raw := bytes.TrimSpace(body.System)
	if len(raw) == 0 || string(raw) == "null" {
		return ""
	}
	if raw[0] == '"' {
		var s string
		if err := jsonkit.Unmarshal(raw, &s); err != nil {
			return ""
		}
		return s
	}
	var blocks []AnthropicTextBlock
	if err := jsonkit.Unmarshal(raw, &blocks); err != nil {
		return ""
	}
	parts := make([]string, 0, len(blocks))
	for _, b := range blocks {
		parts = append(parts, b.Text)
	}
	return strings.Join(parts, "\n\n")
}

// BuildSystem re-emits text in the caller's original system shape.
func BuildSystem(text string, original jsonkit.RawMessage) jsonkit.RawMessage {
	raw := bytes.TrimSpace(original)
	if len(raw) > 0 && raw[0] == '[' {
		var blocks []jsonkit.RawMessage
		if err := jsonkit.Unmarshal(raw, &blocks); err == nil && len(blocks) > 0 {
			var cc jsonkit.RawMessage
			for _, br := range blocks {
				var b struct {
					CacheControl jsonkit.RawMessage `json:"cache_control"`
				}
				if err := jsonkit.Unmarshal(br, &b); err != nil {
					continue
				}
				if isTruthyJSON(b.CacheControl) {
					cc = b.CacheControl
					break
				}
			}
			out := AnthropicTextBlock{Type: "text", Text: text}
			if len(cc) > 0 {
				out.CacheControl = cc
			}
			encoded, err := jsonkit.Marshal([]AnthropicTextBlock{out})
			if err == nil {
				return encoded
			}
		}
	}
	encoded, err := jsonkit.Marshal(text)
	if err != nil {
		return jsonkit.RawMessage("\"\"")
	}
	return encoded
}

// AnthropicToCore converts a request body into core messages.
func AnthropicToCore(body *AnthropicRequestBody) Flat {
	flat := Flat{CacheControls: map[string]jsonkit.RawMessage{}}
	if body == nil {
		return flat
	}
	clusters := &clusterCounter{counts: map[string]int{}}
	toolNames := map[string]string{}
	for wireIndex, m := range body.Messages {
		before := len(flat.Msgs)
		if m.Role == "system" {
			msg := systemMessageCore(m)
			wi := wireIndex
			msg.WireIndex = &wi
			if !anthropicSystemIsPlainText(m) {
				wire.AddMediaSeed(&msg, string(wireRaw(m)))
				wire.MarkMediaUnrecoverable(&msg)
			}
			msg.ID = clusters.next(wire.MessageIdentity(msg))
			flat.Msgs = append(flat.Msgs, msg)
			if mark := systemMessageMark(m); isTruthyJSON(mark) {
				flat.CacheControls[msg.ID] = mark
			}
			continue
		}
		blocks := m.Content.Blocks
		if m.Content.IsString() {
			blocks = []AnthropicBlock{{Type: "text", TextBlock: &AnthropicTextBlock{Type: "text", Text: m.Content.Text}}}
		}
		hasThinking := false
		for _, b := range blocks {
			if b.Type == "thinking" && b.ThinkingBlock != nil {
				hasThinking = true
				break
			}
		}
		for _, b := range blocks {
			switch b.Type {
			case "text":
				text := ""
				if b.TextBlock != nil {
					text = b.TextBlock.Text
				}
				msg := newBiliMessage(core.MessageRole(m.Role), core.ContentText, text)
				msg.RawUnchangedBlock = b.Raw
				msg.RawUnchangedText = msg.Text
				msg.ID = clusters.next(wire.MessageIdentity(msg))
				if b.TextBlock != nil && isTruthyJSON(b.TextBlock.CacheControl) {
					flat.CacheControls[msg.ID] = b.TextBlock.CacheControl
				}
				flat.Msgs = append(flat.Msgs, msg)
			case "tool_use":
				tu := b.ToolUseBlock
				if tu == nil {
					continue
				}
				args := safeStringify(tu.Input)
				msg := newBiliMessage(core.RoleAssistant, core.ContentToolCall, args)
				msg.CanonicalArgs = wire.CanonicalToolArgs(args)
				name := tu.Name
				id := tu.ID
				msg.ToolName = &name
				msg.ToolCallID = &id
				msg.ID = clusters.next(wire.MessageIdentity(msg))
				// Tool calls split from a thinking assistant message keep the
				// knowledge that the turn had thinking, so a tool unit that does
				// not own the thinking unit renders an empty thinking block.
				msg.ReasoningPresent = hasThinking
				toolNames[tu.ID] = tu.Name
				if isTruthyJSON(tu.CacheControl) {
					flat.CacheControls[msg.ID] = tu.CacheControl
				}
				flat.Msgs = append(flat.Msgs, msg)
			case "tool_result":
				tr := b.ToolResultBlock
				if tr == nil {
					continue
				}
				text := toolResultText(tr.Content)
				name, named := toolNames[tr.ToolUseID]
				msg := newBiliMessage(core.RoleTool, core.ContentToolResult, text)
				msg.ContentParts = anthropicToolResultParts(tr.Content)
				callID := tr.ToolUseID
				msg.ToolCallID = &callID
				if named {
					n := name
					msg.ToolName = &n
				}
				if tr.IsError != nil && *tr.IsError {
					msg.ToolIsError = true
				}
				if hasNonTextBlocks(tr.Content) {
					msg.RawAnthropicBlock = append(jsonkit.RawMessage(nil), b.Raw...)
					if contentHasImageBlocks(tr.Content) {
						msg.HasImage = true
					}
					noteAnthropicToolResultMedia(&msg, tr.Content)
				} else {
					msg.RawUnchangedBlock = b.Raw
					msg.RawUnchangedText = msg.Text
				}
				msg.ID = clusters.next(wire.MessageIdentity(msg))
				if isTruthyJSON(tr.CacheControl) {
					flat.CacheControls[msg.ID] = tr.CacheControl
				}
				flat.Msgs = append(flat.Msgs, msg)
			case "thinking":
				th := b.ThinkingBlock
				if th == nil {
					continue
				}
				msg := newBiliMessage(core.RoleAssistant, core.ContentReasoning, th.Thinking)
				msg.ID = clusters.next(wire.MessageIdentity(msg))
				if th.Signature != "" {
					msg.ThinkingSignature = th.Signature
				}
				flat.Msgs = append(flat.Msgs, msg)
			case "image":
				img := b.ImageBlock
				if img == nil {
					continue
				}
				source := imageSource(img.Source)
				mediaType, mediaData, hasMedia := imageMediaSidecar(source)
				msg := newBiliMessage(core.MessageRole(m.Role), core.ContentText, CanonicalImageText)
				msg.ImagePart = true
				msg.RawAnthropicBlock = append(jsonkit.RawMessage(nil), b.Raw...)
				wire.MarkMedia(&msg)
				noteAnthropicImageSource(&msg, source)
				if hasMedia {
					msg.ImageMediaType = mediaType
					msg.ImageBase64 = mediaData
				}
				msg.ID = clusters.next(wire.MessageIdentity(msg))
				flat.Msgs = append(flat.Msgs, msg)
			case "redacted_thinking":
				msg := newBiliMessage(core.RoleAssistant, core.ContentReasoning, CanonicalRedactedThinkingText)
				msg.RawAnthropicBlock = append(jsonkit.RawMessage(nil), b.Raw...)
				wire.AddMediaSeed(&msg, string(b.Raw))
				msg.ID = clusters.next(wire.MessageIdentity(msg))
				flat.Msgs = append(flat.Msgs, msg)
			default:
				label := "[unknown]"
				if b.Type != "" {
					label = "[" + b.Type + "]"
				}
				msg := newBiliMessage(core.MessageRole(m.Role), core.ContentText, label)
				msg.RawAnthropicBlock = append(jsonkit.RawMessage(nil), b.Raw...)
				wire.AddMediaSeed(&msg, string(b.Raw))
				wire.MarkMediaUnrecoverable(&msg)
				msg.ID = clusters.next(wire.MessageIdentity(msg))
				flat.Msgs = append(flat.Msgs, msg)
			}
		}
		wi := wireIndex
		for k := before; k < len(flat.Msgs); k++ {
			flat.Msgs[k].WireIndex = &wi
		}
	}
	return flat
}

// rawUsable reports whether the inbound block JSON still describes the
// message exactly: the kernel may rewrite Text while keeping the same ID, so
// the comparison is on the decoded text, not on the message identity.
func rawUsable(m BiliMessage) bool {
	return m.ACPPrefix == "" && len(m.RawUnchangedBlock) > 0 && m.RawUnchangedText != nil && *m.RawUnchangedText == m.TextBody()
}

// CoreToAnthropic rebuilds wire messages from core messages.
func CoreToAnthropic(messages []BiliMessage, cacheControls map[string]jsonkit.RawMessage) []AnthropicWireMessage {
	out := []AnthropicWireMessage{}
	var currentRole string
	var currentBlocks []AnthropicBlock
	current := false
	flush := func() {
		if current && len(currentBlocks) > 0 {
			out = append(out, newWireMessage(currentRole, currentBlocks))
		}
		current = false
		currentBlocks = nil
	}
	for _, m := range messages {
		if len(m.RawAnthropicMessage) > 0 {
			flush()
			out = append(out, rebuildSystemMessage(m, cacheControls[m.ID]))
			continue
		}
		if m.ID == core.ContextUsageMessageID {
			flush()
			out = append(out, newWireMessage("system", []AnthropicBlock{{Type: "text", TextBlock: &AnthropicTextBlock{Type: "text", Text: m.TextBody()}}}))
			continue
		}
		target := "user"
		if m.Role == core.RoleAssistant {
			target = "assistant"
		}
		if !current || currentRole != target {
			flush()
			current = true
			currentRole = target
		}
		if m.ACPPrefix != "" && m.ContentType != core.ContentText && m.ContentType != core.ContentToolResult {
			currentBlocks = append(currentBlocks, AnthropicBlock{Type: "text", TextBlock: &AnthropicTextBlock{
				Type:   "text",
				Prefix: m.ACPPrefix,
			}})
		}
		switch m.ContentType {
		case core.ContentText:
			if rawUsable(m) {
				currentBlocks = append(currentBlocks, blockFromRaw(m.RawUnchangedBlock))
			} else if len(m.RawAnthropicBlock) > 0 && (m.ACPPrefix == "" || m.ImagePart) {
				// An image block carries the pixels, so the ACP marker rides a
				// separate text block: folding the marker into the text would
				// replace the image with the literal "[image]" placeholder.
				if m.ACPPrefix != "" {
					currentBlocks = append(currentBlocks, AnthropicBlock{Type: "text", TextBlock: &AnthropicTextBlock{Type: "text", Prefix: m.ACPPrefix}})
				}
				currentBlocks = append(currentBlocks, blockFromRaw(m.RawAnthropicBlock))
			} else {
				currentBlocks = append(currentBlocks, AnthropicBlock{Type: "text", TextBlock: &AnthropicTextBlock{
					Type:         "text",
					Text:         m.BodyWithoutOwnTag(),
					Prefix:       m.ACPPrefix,
					CacheControl: cacheControlValue(cacheControls, m.ID),
				}})
			}
		case core.ContentToolCall:
			callID := "call_" + m.ID
			if m.ToolCallID != nil {
				callID = *m.ToolCallID
			}
			name := "unknown"
			if m.ToolName != nil {
				name = *m.ToolName
			}
			currentBlocks = append(currentBlocks, AnthropicBlock{Type: "tool_use", ToolUseBlock: &AnthropicToolUse{
				Type:         "tool_use",
				ID:           callID,
				Name:         name,
				Input:        safeParse(m.TextBody()),
				CacheControl: cacheControlValue(cacheControls, m.ID),
			}})
		case core.ContentToolResult:
			if rawUsable(m) {
				currentBlocks = append(currentBlocks, blockFromRaw(m.RawUnchangedBlock))
				continue
			}
			if len(m.RawAnthropicBlock) > 0 && (m.ACPPrefix == "" || m.ImagePart) {
				if m.ACPPrefix != "" {
					currentBlocks = append(currentBlocks, AnthropicBlock{Type: "text", TextBlock: &AnthropicTextBlock{Type: "text", Prefix: m.ACPPrefix}})
				}
				currentBlocks = append(currentBlocks, blockFromRaw(m.RawAnthropicBlock))
				continue
			}
			callID := ""
			if m.ToolCallID != nil {
				callID = *m.ToolCallID
			}
			tr := &AnthropicToolResult{
				Type:         "tool_result",
				ToolUseID:    callID,
				Content:      newStringContent(m.TaggedText()),
				CacheControl: cacheControlValue(cacheControls, m.ID),
			}
			if m.ToolIsError {
				isErr := true
				tr.IsError = &isErr
			}
			currentBlocks = append(currentBlocks, AnthropicBlock{Type: "tool_result", ToolResultBlock: tr})
		case core.ContentReasoning:
			if len(m.RawAnthropicBlock) > 0 {
				// redacted_thinking/encrypted thinking carries opaque bytes, so keep
				// the original block instead of rendering its marker as plain thinking.
				currentBlocks = append(currentBlocks, blockFromRaw(m.RawAnthropicBlock))
				break
			}
			thinkingBlock := AnthropicBlock{Type: "thinking", ThinkingBlock: &AnthropicThinking{
				Type:      "thinking",
				Thinking:  m.TextBody(),
				Signature: m.ThinkingSignature,
			}}
			if m.TextBody() == "" && m.ReasoningPresent {
				// An empty reasoning placeholder only supplies the missing thinking
				// block for a split tool unit. Do not stack it behind a real
				// thinking block already present in this assistant message.
				if hasThinkingBlock(currentBlocks) {
					break
				}
				currentBlocks = append([]AnthropicBlock{thinkingBlock}, currentBlocks...)
				break
			}
			currentBlocks = append(currentBlocks, thinkingBlock)
		}
	}
	flush()
	return healIllegalSystemPositions(out)
}

func hasThinkingBlock(blocks []AnthropicBlock) bool {
	for _, block := range blocks {
		if block.Type == "thinking" && block.ThinkingBlock != nil {
			return true
		}
	}
	return false
}

// InsertBeforeTrailingSystemRun inserts additions before the trailing system run.
func InsertBeforeTrailingSystemRun(messages []AnthropicWireMessage, additions []AnthropicWireMessage) []AnthropicWireMessage {
	if len(additions) == 0 {
		return messages
	}
	i := len(messages)
	for i > 0 && messages[i-1].Role == "system" {
		i--
	}
	out := make([]AnthropicWireMessage, 0, len(messages)+len(additions))
	out = append(out, messages[:i]...)
	out = append(out, additions...)
	out = append(out, messages[i:]...)
	return out
}

// HealAnthropicSystemPositions returns a copy with illegal system positions healed.
func HealAnthropicSystemPositions(messages []AnthropicWireMessage) []AnthropicWireMessage {
	out := append([]AnthropicWireMessage(nil), messages...)
	return healIllegalSystemPositions(out)
}

func systemMessageCore(m AnthropicWireMessage) BiliMessage {
	label := systemMessageText(m)
	msg := newBiliMessage(core.RoleSystem, core.ContentText, label)
	msg.RawAnthropicMessage = wireRaw(m)
	return msg
}

func systemMessageText(m AnthropicWireMessage) string {
	var text string
	if m.Content.IsString() {
		text = m.Content.Text
	} else {
		parts := make([]string, 0, len(m.Content.Blocks))
		for _, b := range m.Content.Blocks {
			if b.Type == "text" && b.TextBlock != nil {
				parts = append(parts, b.TextBlock.Text)
			} else {
				parts = append(parts, "["+b.Type+"]")
			}
		}
		text = strings.Join(parts, "\n")
	}
	if text == "" {
		return "[system]"
	}
	return text
}

func systemMessageMark(m AnthropicWireMessage) jsonkit.RawMessage {
	if !m.Content.IsArray() {
		return nil
	}
	var mark jsonkit.RawMessage
	for _, b := range m.Content.Blocks {
		cc := blockCacheControl(b)
		if isTruthyJSON(cc) {
			mark = cc
		}
	}
	return mark
}

func blockCacheControl(b AnthropicBlock) jsonkit.RawMessage {
	switch b.Type {
	case "text":
		if b.TextBlock != nil {
			return b.TextBlock.CacheControl
		}
	case "tool_use":
		if b.ToolUseBlock != nil {
			return b.ToolUseBlock.CacheControl
		}
	case "tool_result":
		if b.ToolResultBlock != nil {
			return b.ToolResultBlock.CacheControl
		}
	case "redacted_thinking":
		if b.RedactedThinkingBlock != nil {
			return b.RedactedThinkingBlock.CacheControl
		}
	}
	return nil
}

func rebuildSystemMessage(m BiliMessage, mark jsonkit.RawMessage) AnthropicWireMessage {
	raw := m.RawAnthropicMessage
	var parsed AnthropicWireMessage
	if err := jsonkit.Unmarshal(raw, &parsed); err != nil {
		parsed = AnthropicWireMessage{}
	}
	text := m.TaggedText()
	markPresent := isTruthyJSON(mark)
	if text != systemMessageText(parsed) && isPlainTextSystemMessage(raw) {
		block := AnthropicTextBlock{Type: "text", Text: text}
		if markPresent {
			block.CacheControl = mark
		}
		return newWireMessage("system", []AnthropicBlock{{Type: "text", TextBlock: &block}})
	}
	if !markPresent || isTruthyJSON(systemMessageMark(parsed)) || !parsed.Content.IsArray() {
		msg := parsed
		msg.Raw = append(jsonkit.RawMessage(nil), raw...)
		return msg
	}
	blocks := append([]AnthropicBlock(nil), parsed.Content.Blocks...)
	if len(blocks) == 0 {
		msg := parsed
		msg.Raw = append(jsonkit.RawMessage(nil), raw...)
		return msg
	}
	last := len(blocks) - 1
	nb := blocks[last]
	if merged := mergeCacheControl(nb.Raw, mark); len(merged) > 0 {
		nb = blockFromRaw(merged)
	} else {
		setBlockCacheControl(&nb, mark)
	}
	blocks[last] = nb
	out := parsed
	out.Raw = nil
	out.Content = newBlocksContent(blocks)
	return out
}

func mergeCacheControl(raw jsonkit.RawMessage, cc jsonkit.RawMessage) jsonkit.RawMessage {
	if len(raw) == 0 {
		return nil
	}
	var obj map[string]jsonkit.RawMessage
	if err := jsonkit.Unmarshal(raw, &obj); err != nil {
		return nil
	}
	obj["cache_control"] = cc
	out, err := jsonkit.MarshalNoEscapeHTML(obj)
	if err != nil {
		return nil
	}
	return out
}

func setBlockCacheControl(b *AnthropicBlock, cc jsonkit.RawMessage) {
	switch b.Type {
	case "text":
		if b.TextBlock != nil {
			b.TextBlock.CacheControl = cc
		}
	case "tool_use":
		if b.ToolUseBlock != nil {
			b.ToolUseBlock.CacheControl = cc
		}
	case "tool_result":
		if b.ToolResultBlock != nil {
			b.ToolResultBlock.CacheControl = cc
		}
	case "redacted_thinking":
		if b.RedactedThinkingBlock != nil {
			b.RedactedThinkingBlock.CacheControl = cc
		}
	}
}

func isPlainTextSystemMessage(raw jsonkit.RawMessage) bool {
	var obj map[string]jsonkit.RawMessage
	if err := jsonkit.Unmarshal(raw, &obj); err != nil || obj == nil {
		return false
	}
	if len(obj) != 2 {
		return false
	}
	contentRaw, ok := obj["content"]
	if !ok {
		return false
	}
	trimmed := bytes.TrimSpace(contentRaw)
	if len(trimmed) > 0 && trimmed[0] == '"' {
		return true
	}
	var blocks []map[string]jsonkit.RawMessage
	if err := jsonkit.Unmarshal(trimmed, &blocks); err != nil {
		return false
	}
	if len(blocks) == 0 {
		return false
	}
	for _, b := range blocks {
		if !rawIsString(b["type"], "text") {
			return false
		}
		for k := range b {
			if k != "type" && k != "text" && k != "cache_control" {
				return false
			}
		}
	}
	return true
}

func isDirectiveOnlySystem(m AnthropicWireMessage) bool {
	if m.Role != "system" || !m.Content.IsArray() || len(m.Content.Blocks) != 0 {
		return false
	}
	raw, ok := m.Extra["output_config"]
	if !ok {
		return false
	}
	return string(bytes.TrimSpace(raw)) != "null"
}

func legitimatesFollowSide(messages []AnthropicWireMessage, index int) bool {
	if index < 0 || index >= len(messages) {
		return true
	}
	m := messages[index]
	if m.Role == "user" {
		return true
	}
	if m.Role != "assistant" || !m.Content.IsArray() || len(m.Content.Blocks) == 0 {
		return false
	}
	last := m.Content.Blocks[len(m.Content.Blocks)-1]
	return strings.HasSuffix(last.Type, "tool_result")
}

func healIllegalSystemPositions(out []AnthropicWireMessage) []AnthropicWireMessage {
	prevNonSystem := -1
	for j := 0; j < len(out); j++ {
		e := out[j]
		if e.Role != "system" {
			prevNonSystem = j
			continue
		}
		if isDirectiveOnlySystem(e) {
			continue
		}
		k := j + 1
		for k < len(out) && out[k].Role == "system" {
			k++
		}
		badPrecede := k < len(out) && out[k].Role != "assistant"
		badFollow := !legitimatesFollowSide(out, prevNonSystem)
		if !badPrecede && !badFollow {
			continue
		}
		if !e.Content.IsArray() {
			if !e.Content.IsString() {
				continue
			}
			if e.Content.Text == "" {
				out = append(out[:j], out[j+1:]...)
				j--
				continue
			}
			out[j] = AnthropicWireMessage{Role: "user", Content: e.Content}
			prevNonSystem = j
			continue
		}
		kept := make([]AnthropicBlock, 0, len(e.Content.Blocks))
		for _, b := range e.Content.Blocks {
			if b.Type == "tool_addition" || b.Type == "tool_removal" {
				continue
			}
			kept = append(kept, b)
		}
		if len(kept) == 0 {
			out = append(out[:j], out[j+1:]...)
			j--
			continue
		}
		out[j] = AnthropicWireMessage{Role: "user", Content: newBlocksContent(kept)}
		prevNonSystem = j
	}
	return out
}

func blockFromRaw(raw jsonkit.RawMessage) AnthropicBlock {
	var b AnthropicBlock
	if err := jsonkit.Unmarshal(raw, &b); err != nil {
		b = AnthropicBlock{Raw: append(jsonkit.RawMessage(nil), raw...)}
	}
	if len(b.Raw) == 0 {
		b.Raw = append(jsonkit.RawMessage(nil), raw...)
	}
	return b
}

func rawWireMessage(raw jsonkit.RawMessage, parsed AnthropicWireMessage) AnthropicWireMessage {
	msg := parsed
	msg.Raw = append(jsonkit.RawMessage(nil), raw...)
	return msg
}

func wireRaw(m AnthropicWireMessage) jsonkit.RawMessage {
	if len(m.Raw) > 0 {
		return append(jsonkit.RawMessage(nil), m.Raw...)
	}
	encoded, err := jsonkit.Marshal(m)
	if err != nil {
		return jsonkit.RawMessage("{}")
	}
	return encoded
}

func toolResultText(c AnthropicContent) string {
	if c.IsString() {
		return c.Text
	}
	parts := make([]string, 0, len(c.Blocks))
	for _, b := range c.Blocks {
		if b.Type == "text" && b.TextBlock != nil {
			parts = append(parts, b.TextBlock.Text)
		} else {
			parts = append(parts, "")
		}
	}
	return strings.Join(parts, "\n")
}

// anthropicToolResultParts keeps the nested tool_result content as the same
// ordered text/image segment model used for user content. Unknown block types
// return nil so the legacy flattened/raw handling remains the fallback.
func anthropicToolResultParts(c AnthropicContent) []core.ContentPart {
	if c.IsString() || len(c.Blocks) == 0 {
		return nil
	}
	parts := make([]core.ContentPart, 0, len(c.Blocks))
	for _, block := range c.Blocks {
		switch block.Type {
		case "text":
			if block.TextBlock == nil {
				return nil
			}
			if block.TextBlock.Text != "" {
				parts = append(parts, wire.TextContentPart(block.TextBlock.Text))
			}
		case "image":
			if block.ImageBlock == nil {
				return nil
			}
			source := imageSource(block.ImageBlock.Source)
			if mediaType, data, ok := imageMediaSidecar(source); ok {
				parts = append(parts, wire.ImageContentPartFromBase64(data, mediaType))
				continue
			}
			if source.kind == "url" && source.hasURL && source.url != "" {
				parts = append(parts, wire.ImageContentPartFromSeed(source.url, source.mediaType))
				continue
			}
			return nil
		default:
			return nil
		}
	}
	if len(parts) == 0 {
		return nil
	}
	return parts
}

func contentHasImageBlocks(c AnthropicContent) bool {
	for _, b := range c.Blocks {
		if b.Type == "image" {
			return true
		}
	}
	return false
}

func hasNonTextBlocks(c AnthropicContent) bool {
	if c.IsString() {
		return false
	}
	for _, b := range c.Blocks {
		if b.Type != "text" {
			return true
		}
	}
	return false
}

type imageSourceFields struct {
	kind         string
	data         string
	hasData      bool
	url          string
	hasURL       bool
	mediaType    string
	hasMediaType bool
}

func imageSource(raw jsonkit.RawMessage) imageSourceFields {
	var fields imageSourceFields
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return fields
	}
	var obj map[string]jsonkit.RawMessage
	if err := jsonkit.Unmarshal(trimmed, &obj); err != nil {
		return fields
	}
	fields.kind, _ = rawStringField(obj, "type")
	fields.data, fields.hasData = rawStringField(obj, "data")
	fields.url, fields.hasURL = rawStringField(obj, "url")
	fields.mediaType, fields.hasMediaType = rawStringField(obj, "media_type")
	return fields
}

func imageMediaSidecar(source imageSourceFields) (string, string, bool) {
	if source.kind == "base64" && source.hasMediaType && source.hasData {
		return source.mediaType, source.data, true
	}
	return "", "", false
}

func anthropicSystemIsPlainText(m AnthropicWireMessage) bool {
	if m.Content.IsString() {
		return true
	}
	if len(m.Content.Blocks) == 0 {
		return false
	}
	for _, block := range m.Content.Blocks {
		if block.Type != "text" {
			return false
		}
	}
	return true
}

func noteAnthropicToolResultMedia(msg *BiliMessage, content AnthropicContent) {
	for _, block := range content.Blocks {
		switch block.Type {
		case "text":
			continue
		case "image":
			wire.MarkMedia(msg)
			if block.ImageBlock == nil {
				wire.MarkMediaUnrecoverable(msg)
				continue
			}
			noteAnthropicImageSource(msg, imageSource(block.ImageBlock.Source))
		default:
			wire.AddMediaSeed(msg, string(block.Raw))
			wire.MarkMediaUnrecoverable(msg)
		}
	}
}

func noteAnthropicImageSource(msg *BiliMessage, source imageSourceFields) {
	wire.MarkMedia(msg)
	switch source.kind {
	case "base64":
		if source.hasData {
			facts := wire.ImageFactsOfBase64(source.data)
			if facts.Seed != "" {
				wire.AddMediaSeed(msg, facts.Seed)
			}
			msg.ImageWidth = facts.Width
			msg.ImageHeight = facts.Height
			return
		}
		wire.MarkMediaUnrecoverable(msg)
	case "url":
		if !source.hasURL {
			wire.MarkMediaUnrecoverable(msg)
			return
		}
		if wire.IsInlineDataURL(source.url) {
			wire.AddMediaSeed(msg, source.url)
			return
		}
		if wire.LooksEphemeralSignedURL(source.url) {
			wire.MarkMediaUnrecoverable(msg)
			return
		}
		wire.AddMediaRef(msg, source.url)
	default:
		wire.MarkMediaUnrecoverable(msg)
	}
}

func rawStringField(obj map[string]jsonkit.RawMessage, key string) (string, bool) {
	raw, ok := obj[key]
	if !ok {
		return "", false
	}
	var s string
	if err := jsonkit.Unmarshal(raw, &s); err != nil {
		return "", false
	}
	return s, true
}

func rawIsString(raw jsonkit.RawMessage, want string) bool {
	var s string
	if err := jsonkit.Unmarshal(raw, &s); err != nil {
		return false
	}
	return s == want
}

func cacheControlValue(cacheControls map[string]jsonkit.RawMessage, id string) jsonkit.RawMessage {
	if cacheControls == nil {
		return nil
	}
	raw := cacheControls[id]
	if !isTruthyJSON(raw) {
		return nil
	}
	return raw
}

func isTruthyJSON(raw jsonkit.RawMessage) bool {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return false
	}
	var v interface{}
	if err := jsonkit.Unmarshal(trimmed, &v); err != nil {
		return false
	}
	switch x := v.(type) {
	case nil:
		return false
	case bool:
		return x
	case float64:
		return x != 0
	case string:
		return x != ""
	default:
		return true
	}
}

func safeStringify(raw jsonkit.RawMessage) string {
	if len(raw) == 0 {
		return "{}"
	}
	var v interface{}
	if err := jsonkit.Unmarshal(raw, &v); err != nil {
		return "{}"
	}
	if v == nil {
		return "{}"
	}
	var buf bytes.Buffer
	if err := jsonkit.Compact(&buf, raw); err != nil {
		return "{}"
	}
	return buf.String()
}

func safeParse(s string) jsonkit.RawMessage {
	if s == "" {
		return jsonkit.RawMessage("{}")
	}
	var buf bytes.Buffer
	if err := jsonkit.Compact(&buf, []byte(s)); err != nil {
		return jsonkit.RawMessage("{}")
	}
	return jsonkit.RawMessage(buf.Bytes())
}

func stringifyContent(c AnthropicContent) string {
	if len(c.Raw) > 0 {
		var buf bytes.Buffer
		if err := jsonkit.Compact(&buf, c.Raw); err == nil {
			return buf.String()
		}
		return string(c.Raw)
	}
	encoded, err := jsonkit.Marshal(c)
	if err != nil {
		return "null"
	}
	return string(encoded)
}

func imageMediaFingerprint(base64OrURL string) string {
	return hashID(base64OrURL)
}

type clusterCounter struct {
	counts map[string]int
}

func (c *clusterCounter) next(baseID string) string {
	n := c.counts[baseID]
	c.counts[baseID] = n + 1
	if n == 0 {
		return baseID
	}
	return baseID + "_" + itoa(n)
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	digits := make([]byte, 0, 8)
	for n > 0 {
		digits = append(digits, byte('0'+n%10))
		n /= 10
	}
	for i, j := 0, len(digits)-1; i < j; i, j = i+1, j-1 {
		digits[i], digits[j] = digits[j], digits[i]
	}
	return string(digits)
}

func hashID(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])[:16]
}
