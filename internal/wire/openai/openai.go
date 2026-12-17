// Package openai is the Go port of kernel/src/wire/openai.ts.
package openai

import (
	"billioncontext/internal/jsonkit"
	"bytes"
	"sort"
	"strings"
	"unicode/utf8"

	"billioncontext/internal/core"
	"billioncontext/internal/wire"
)

const (
	summaryIDPrefix      = "acp_summary_"
	blankLine            = "\n\n"
	systemMergeSeparator = "\n\n---\n\n"
)

// Flat is the conversion result: core messages plus the hoisted leading system text.
type Flat struct {
	Msgs       []BiliMessage
	SystemText string
}

// BiliMessage is a core message carrying the OpenAI wire sidecars.
type BiliMessage = core.CoreMessage

// OpenAIImageURL is the image_url object of an image content part.
type OpenAIImageURL struct {
	URL string
}

// OpenAIContentPart is one entry of an array-shaped content field.
type OpenAIContentPart struct {
	Type        string
	Text        *string
	ImageURL    *OpenAIImageURL
	StringValue *string
	Raw         jsonkit.RawMessage
}

func (p OpenAIContentPart) MarshalJSON() ([]byte, error) {
	if len(p.Raw) > 0 {
		return p.Raw, nil
	}
	if p.StringValue != nil {
		return jsonkit.MarshalNoEscapeHTML(*p.StringValue)
	}
	w := jsonkit.NewBuilder()
	w.BeginObject()
	switch {
	case p.Type == "image_url":
		w.Key("type")
		w.String("image_url")
		w.Key("image_url")
		inner := jsonkit.NewBuilder()
		inner.BeginObject()
		inner.Key("url")
		url := ""
		if p.ImageURL != nil {
			url = p.ImageURL.URL
		}
		inner.String(url)
		inner.EndObject()
		w.Raw(inner.Bytes())
	default:
		w.Key("type")
		w.String(p.Type)
		if p.Text != nil {
			w.Key("text")
			w.String(*p.Text)
		}
	}
	w.EndObject()
	return w.Bytes(), nil
}

func (p *OpenAIContentPart) UnmarshalJSON(data []byte) error {
	doc, err := jsonkit.ParseBytes(data)
	if err != nil {
		return err
	}
	return p.UnmarshalJSONValue(data, doc, false)
}

// UnmarshalJSONValue decodes one content part from the document that was
// already parsed for it, so the part bytes are never parsed a second time.
func (p *OpenAIContentPart) UnmarshalJSONValue(src []byte, doc jsonkit.Value, alias bool) error {
	*p = OpenAIContentPart{Raw: jsonkit.RawOf(src, doc, alias)}
	switch doc.Kind {
	case jsonkit.KindString:
		if value, ok := jsonStringValue(doc); ok {
			p.StringValue = &value
		}
		return nil
	case jsonkit.KindObject:
	default:
		return nil
	}
	for _, field := range doc.Object {
		switch field.Key {
		case "type":
			p.Type = ""
			if value, ok := jsonStringValue(field.Value); ok {
				p.Type = value
			}
		case "text":
			p.Text = nil
			if value, ok := jsonStringValue(field.Value); ok {
				p.Text = &value
			}
		case "image_url":
			p.ImageURL = nil
			switch field.Value.Kind {
			case jsonkit.KindObject:
				url := ""
				for _, inner := range field.Value.Object {
					if inner.Key != "url" {
						continue
					}
					url = ""
					if value, ok := jsonStringValue(inner.Value); ok {
						url = value
					}
				}
				p.ImageURL = &OpenAIImageURL{URL: url}
			case jsonkit.KindNull:
				p.ImageURL = &OpenAIImageURL{URL: ""}
			}
		}
	}
	return nil
}

// OpenAIContent is the string | null | parts union of a message content field.
type OpenAIContent struct {
	IsString bool
	Str      string
	IsArray  bool
	Parts    []OpenAIContentPart
	IsNull   bool
}

func (c OpenAIContent) MarshalJSON() ([]byte, error) {
	if c.IsString {
		return jsonkit.MarshalNoEscapeHTML(c.Str)
	}
	if c.IsArray {
		parts := c.Parts
		if parts == nil {
			parts = []OpenAIContentPart{}
		}
		return jsonkit.MarshalNoEscapeHTML(parts)
	}
	return []byte("null"), nil
}

func (c *OpenAIContent) UnmarshalJSON(data []byte) error {
	doc, err := jsonkit.ParseBytes(data)
	if err != nil {
		return err
	}
	return c.UnmarshalJSONValue(data, doc, false)
}

// UnmarshalJSONValue decodes the string | null | parts union from the document
// that was already parsed for it.
func (c *OpenAIContent) UnmarshalJSONValue(src []byte, doc jsonkit.Value, alias bool) error {
	*c = OpenAIContent{}
	switch doc.Kind {
	case jsonkit.KindString:
		if value, ok := jsonStringValue(doc); ok {
			c.IsString = true
			c.Str = value
		}
	case jsonkit.KindArray:
		parts := make([]OpenAIContentPart, len(doc.Array))
		for index := range doc.Array {
			if err := parts[index].UnmarshalJSONValue(src, doc.Array[index], alias); err != nil {
				return err
			}
		}
		c.IsArray = true
		c.Parts = parts
	case jsonkit.KindNull:
		c.IsNull = true
	}
	return nil
}

// OpenAIToolCallFunction is the function payload of a tool call.
type OpenAIToolCallFunction struct {
	Name      string
	Arguments string
}

// OpenAIToolCall is one assistant tool call; arguments stay verbatim.
type OpenAIToolCall struct {
	ID       string
	Type     string
	Function OpenAIToolCallFunction
}

func (t OpenAIToolCall) MarshalJSON() ([]byte, error) {
	w := jsonkit.NewBuilder()
	w.BeginObject()
	w.Key("id")
	w.String(t.ID)
	w.Key("type")
	kind := t.Type
	if kind == "" {
		kind = "function"
	}
	w.String(kind)
	w.Key("function")
	fn := jsonkit.NewBuilder()
	fn.BeginObject()
	fn.Key("name")
	fn.String(t.Function.Name)
	fn.Key("arguments")
	fn.String(t.Function.Arguments)
	fn.EndObject()
	w.Raw(fn.Bytes())
	w.EndObject()
	return w.Bytes(), nil
}

func (t *OpenAIToolCall) UnmarshalJSON(data []byte) error {
	doc, err := jsonkit.ParseBytes(data)
	if err != nil {
		return err
	}
	return t.UnmarshalJSONValue(data, doc, false)
}

// UnmarshalJSONValue decodes one tool call from the document that was already
// parsed for it.
func (t *OpenAIToolCall) UnmarshalJSONValue(src []byte, doc jsonkit.Value, alias bool) error {
	*t = OpenAIToolCall{}
	if doc.Kind != jsonkit.KindObject {
		return nil
	}
	for _, field := range doc.Object {
		switch field.Key {
		case "id":
			t.ID = ""
			if value, ok := jsonStringValue(field.Value); ok {
				t.ID = value
			}
		case "type":
			t.Type = ""
			if value, ok := jsonStringValue(field.Value); ok {
				t.Type = value
			}
		case "function":
			t.Function = OpenAIToolCallFunction{}
			if field.Value.Kind == jsonkit.KindObject {
				for _, inner := range field.Value.Object {
					switch inner.Key {
					case "name":
						t.Function.Name = ""
						if value, ok := jsonStringValue(inner.Value); ok {
							t.Function.Name = value
						}
					case "arguments":
						t.Function.Arguments = ""
						if value, ok := jsonStringValue(inner.Value); ok {
							t.Function.Arguments = value
						}
					}
				}
			}
		}
	}
	return nil
}

// OpenAIToolFunction is the function definition of a tool.
type OpenAIToolFunction struct {
	Name        string
	Description string
	Parameters  jsonkit.RawMessage
	Extra       map[string]jsonkit.RawMessage
	Raw         jsonkit.RawMessage
}

func (f OpenAIToolFunction) MarshalJSON() ([]byte, error) {
	if len(f.Raw) > 0 {
		return f.Raw, nil
	}
	w := jsonkit.NewBuilder()
	w.BeginObject()
	w.Key("name")
	w.String(f.Name)
	if f.Description != "" {
		w.Key("description")
		w.String(f.Description)
	}
	if len(f.Parameters) > 0 {
		w.Key("parameters")
		w.Raw(f.Parameters)
	}
	appendExtraFields(w, f.Extra, toolFunctionKnownKeys)
	w.EndObject()
	return w.Bytes(), nil
}

func (f *OpenAIToolFunction) UnmarshalJSON(data []byte) error {
	doc, err := jsonkit.ParseBytes(data)
	if err != nil {
		return err
	}
	return f.UnmarshalJSONValue(data, doc, false)
}

// UnmarshalJSONValue decodes a tool function definition from the document that
// was already parsed for it. parameters is always copied so it can outlive the
// request body.
func (f *OpenAIToolFunction) UnmarshalJSONValue(src []byte, doc jsonkit.Value, alias bool) error {
	*f = OpenAIToolFunction{Raw: jsonkit.RawOf(src, doc, alias)}
	if doc.Kind != jsonkit.KindObject {
		return nil
	}
	var extra map[string]jsonkit.RawMessage
	for _, field := range doc.Object {
		switch field.Key {
		case "name":
			f.Name = ""
			if value, ok := jsonStringValue(field.Value); ok {
				f.Name = value
			}
		case "description":
			f.Description = ""
			if value, ok := jsonStringValue(field.Value); ok {
				f.Description = value
			}
		case "parameters":
			f.Parameters = jsonkit.RawOf(src, field.Value, false)
		default:
			if extra == nil {
				extra = make(map[string]jsonkit.RawMessage)
			}
			extra[rawKey(field.Key)] = jsonkit.RawOf(src, field.Value, alias)
		}
	}
	f.Extra = extra
	return nil
}

// OpenAITool is one entry of the request tools array.
type OpenAITool struct {
	Type     string
	Function OpenAIToolFunction
	Extra    map[string]jsonkit.RawMessage
	Raw      jsonkit.RawMessage
}

func (t OpenAITool) MarshalJSON() ([]byte, error) {
	if len(t.Raw) > 0 {
		return t.Raw, nil
	}
	w := jsonkit.NewBuilder()
	w.BeginObject()
	w.Key("type")
	kind := t.Type
	if kind == "" {
		kind = "function"
	}
	w.String(kind)
	w.Key("function")
	fn, err := t.Function.MarshalJSON()
	if err != nil {
		return nil, err
	}
	w.Raw(fn)
	appendExtraFields(w, t.Extra, toolKnownKeys)
	w.EndObject()
	return w.Bytes(), nil
}

func (t *OpenAITool) UnmarshalJSON(data []byte) error {
	doc, err := jsonkit.ParseBytes(data)
	if err != nil {
		return err
	}
	return t.UnmarshalJSONValue(data, doc, false)
}

// UnmarshalJSONValue decodes one tool entry from the document that was already
// parsed for it.
func (t *OpenAITool) UnmarshalJSONValue(src []byte, doc jsonkit.Value, alias bool) error {
	*t = OpenAITool{Raw: jsonkit.RawOf(src, doc, alias)}
	if doc.Kind != jsonkit.KindObject {
		return nil
	}
	var extra map[string]jsonkit.RawMessage
	for _, field := range doc.Object {
		switch field.Key {
		case "type":
			t.Type = ""
			if value, ok := jsonStringValue(field.Value); ok {
				t.Type = value
			}
		case "function":
			if err := t.Function.UnmarshalJSONValue(src, field.Value, alias); err != nil {
				t.Function = OpenAIToolFunction{}
			}
		default:
			if extra == nil {
				extra = make(map[string]jsonkit.RawMessage)
			}
			extra[rawKey(field.Key)] = jsonkit.RawOf(src, field.Value, alias)
		}
	}
	t.Extra = extra
	return nil
}

// OpenAIMessage is one chat message; Raw keeps the wire bytes for passthrough.
type OpenAIMessage struct {
	Role             string
	Content          OpenAIContent
	ReasoningContent *string
	ToolCalls        []OpenAIToolCall
	ToolCallID       string
	Name             string
	Extra            map[string]jsonkit.RawMessage
	Raw              jsonkit.RawMessage
}

func (m OpenAIMessage) MarshalJSON() ([]byte, error) {
	if len(m.Raw) > 0 {
		return m.Raw, nil
	}
	w := jsonkit.NewBuilder()
	w.BeginObject()
	w.Key("role")
	w.String(m.Role)
	switch m.Role {
	case "tool":
		w.Key("tool_call_id")
		w.String(m.ToolCallID)
		w.Key("content")
		content, err := m.Content.MarshalJSON()
		if err != nil {
			return nil, err
		}
		w.Raw(content)
	case "assistant":
		w.Key("content")
		content, err := m.Content.MarshalJSON()
		if err != nil {
			return nil, err
		}
		w.Raw(content)
		if len(m.ToolCalls) > 0 {
			calls, err := jsonkit.MarshalNoEscapeHTML(m.ToolCalls)
			if err != nil {
				return nil, err
			}
			w.Key("tool_calls")
			w.Raw(calls)
		}
		if m.ReasoningContent != nil {
			w.Key("reasoning_content")
			w.String(*m.ReasoningContent)
		}
	default:
		w.Key("content")
		content, err := m.Content.MarshalJSON()
		if err != nil {
			return nil, err
		}
		w.Raw(content)
		if m.Name != "" {
			w.Key("name")
			w.String(m.Name)
		}
	}
	appendExtraFields(w, m.Extra, messageKnownKeys)
	w.EndObject()
	return w.Bytes(), nil
}

func (m *OpenAIMessage) UnmarshalJSON(data []byte) error {
	doc, err := jsonkit.ParseBytes(data)
	if err != nil {
		return err
	}
	return m.UnmarshalJSONValue(data, doc, false)
}

// UnmarshalJSONValue decodes one chat message from the document that was
// already parsed for it.
func (m *OpenAIMessage) UnmarshalJSONValue(src []byte, doc jsonkit.Value, alias bool) error {
	*m = OpenAIMessage{Raw: jsonkit.RawOf(src, doc, alias)}
	if doc.Kind != jsonkit.KindObject {
		return nil
	}
	var extra map[string]jsonkit.RawMessage
	for _, field := range doc.Object {
		switch field.Key {
		case "role":
			m.Role = ""
			if value, ok := jsonStringValue(field.Value); ok {
				m.Role = value
			}
		case "content":
			if err := m.Content.UnmarshalJSONValue(src, field.Value, alias); err != nil {
				m.Content = OpenAIContent{}
			}
		case "reasoning_content":
			m.ReasoningContent = nil
			if value, ok := jsonStringValue(field.Value); ok {
				m.ReasoningContent = &value
			}
		case "tool_calls":
			var calls []OpenAIToolCall
			if err := jsonkit.BindValue(src, field.Value, &calls, alias); err == nil {
				m.ToolCalls = calls
			} else {
				m.ToolCalls = nil
			}
		case "tool_call_id":
			m.ToolCallID = ""
			if value, ok := jsonStringValue(field.Value); ok {
				m.ToolCallID = value
			}
		case "name":
			m.Name = ""
			if value, ok := jsonStringValue(field.Value); ok {
				m.Name = value
			}
		default:
			if extra == nil {
				extra = make(map[string]jsonkit.RawMessage)
			}
			extra[rawKey(field.Key)] = jsonkit.RawOf(src, field.Value, alias)
		}
	}
	m.Extra = extra
	return nil
}

// OpenAIRequestBody is the parsed chat completions request body.
type OpenAIRequestBody struct {
	Model    string
	Messages []OpenAIMessage
	Tools    []OpenAITool
	Stream   *bool
	Extra    map[string]jsonkit.RawMessage
}

func (b OpenAIRequestBody) MarshalJSON() ([]byte, error) {
	w := jsonkit.NewBuilder()
	w.BeginObject()
	if b.Model != "" {
		w.Key("model")
		w.String(b.Model)
	}
	messages := b.Messages
	if messages == nil {
		messages = []OpenAIMessage{}
	}
	encodedMessages, err := jsonkit.MarshalNoEscapeHTML(messages)
	if err != nil {
		return nil, err
	}
	w.Key("messages")
	w.Raw(encodedMessages)
	if len(b.Tools) > 0 {
		encodedTools, err := jsonkit.MarshalNoEscapeHTML(b.Tools)
		if err != nil {
			return nil, err
		}
		w.Key("tools")
		w.Raw(encodedTools)
	}
	if b.Stream != nil {
		w.Key("stream")
		w.Bool(*b.Stream)
	}
	appendExtraFields(w, b.Extra, bodyKnownKeys)
	w.EndObject()
	return w.Bytes(), nil
}

func (b *OpenAIRequestBody) UnmarshalJSON(data []byte) error {
	doc, err := jsonkit.ParseBytes(data)
	if err != nil {
		return err
	}
	return b.UnmarshalJSONValue(data, doc, false)
}

// UnmarshalJSONValue decodes the request body from the document that was
// already parsed for it. DecodeRequest reaches this method through jsonkit's
// ValueUnmarshaler, so a request body is parsed exactly once and every nested
// message, part, tool and tool call binds from the same tree.
func (b *OpenAIRequestBody) UnmarshalJSONValue(src []byte, doc jsonkit.Value, alias bool) error {
	*b = OpenAIRequestBody{}
	switch doc.Kind {
	case jsonkit.KindNull:
		return nil
	case jsonkit.KindObject:
	default:
		var fields map[string]jsonkit.RawMessage
		return jsonkit.BindValue(src, doc, &fields, alias)
	}
	var extra map[string]jsonkit.RawMessage
	var messagesErr error
	for _, field := range doc.Object {
		switch field.Key {
		case "model":
			b.Model = ""
			if value, ok := jsonStringValue(field.Value); ok {
				b.Model = value
			}
		case "messages":
			var messages []OpenAIMessage
			if err := jsonkit.BindValue(src, field.Value, &messages, alias); err != nil {
				b.Messages = nil
				messagesErr = err
			} else {
				b.Messages = messages
				messagesErr = nil
			}
		case "tools":
			var tools []OpenAITool
			if err := jsonkit.BindValue(src, field.Value, &tools, alias); err == nil {
				b.Tools = tools
			} else {
				b.Tools = nil
			}
		case "stream":
			b.Stream = nil
			if field.Value.Kind == jsonkit.KindBool {
				stream := field.Value.Bool
				b.Stream = &stream
			}
		default:
			if extra == nil {
				extra = make(map[string]jsonkit.RawMessage)
			}
			extra[rawKey(field.Key)] = jsonkit.RawOf(src, field.Value, alias)
		}
	}
	if messagesErr != nil {
		return messagesErr
	}
	b.Extra = extra
	return nil
}

var (
	messageKnownKeys = map[string]struct{}{
		"role": {}, "content": {}, "reasoning_content": {}, "tool_calls": {}, "tool_call_id": {}, "name": {},
	}
	toolKnownKeys = map[string]struct{}{
		"type": {}, "function": {},
	}
	toolFunctionKnownKeys = map[string]struct{}{
		"name": {}, "description": {}, "parameters": {},
	}
	bodyKnownKeys = map[string]struct{}{
		"model": {}, "messages": {}, "tools": {}, "stream": {},
	}
	demotedThinkingForms = [][2]string{
		{"<think>\n", "\n</think>"},
		{"<thinking>\n", "\n</thinking>"},
		{"```thinking\n", "\n```"},
	}
)

// OpenAIToCore converts a chat completions body into core messages.
func OpenAIToCore(body *OpenAIRequestBody) Flat {
	msgs := []BiliMessage{}
	systemParts := []string{}
	clusters := &clusterCounter{counts: map[string]int{}}
	toolNames := map[string]string{}
	if body == nil {
		return Flat{Msgs: msgs, SystemText: ""}
	}
	for wireIndex, message := range body.Messages {
		before := len(msgs)
		switch message.Role {
		case "system", "developer":
			text := stringContent(message.Content)
			if len(msgs) == 0 {
				systemParts = append(systemParts, text)
				break
			}
			msg := newBiliMessage(core.RoleSystem, core.ContentText, text)
			msg.OriginalRole = message.Role
			noteOpenAIContentMedia(&msg, message.Content)
			msg.ID = clusters.next(wire.MessageIdentity(msg))
			msgs = append(msgs, msg)
		case "user":
			if !message.Content.IsArray {
				text := ""
				if message.Content.IsString {
					text = message.Content.Str
				}
				msg := newBiliMessage(core.RoleUser, core.ContentText, text)
				msg.ID = clusters.next(wire.MessageIdentity(msg))
				msgs = append(msgs, msg)
				break
			}
			lastTextIndex := -1
			leadingOpaque := []OpenAIContentPart{}
			sawText := false
			for _, part := range message.Content.Parts {
				if part.StringValue != nil {
					text := *part.StringValue
					msg := newBiliMessage(core.RoleUser, core.ContentText, text)
					msg.ID = clusters.next(wire.MessageIdentity(msg))
					msgs = append(msgs, msg)
					lastTextIndex = len(msgs) - 1
					sawText = true
					continue
				}
				if part.Type == "text" && part.Text != nil {
					text := *part.Text
					msg := newBiliMessage(core.RoleUser, core.ContentText, text)
					msg.ID = clusters.next(wire.MessageIdentity(msg))
					msgs = append(msgs, msg)
					lastTextIndex = len(msgs) - 1
					sawText = true
					continue
				}
				if part.Type == "image_url" {
					url := ""
					if part.ImageURL != nil {
						url = part.ImageURL.URL
					}
					mediaType, base64, parsed := parseDataURL(url)
					msg := newBiliMessage(core.RoleUser, core.ContentText, wire.CanonicalImageText)
					msg.ImagePart = true
					msg.RawOpenaiContent = partRaw(part)
					wire.MarkMedia(&msg)
					noteOpenAIImageURL(&msg, url)
					if parsed {
						msg.ImageMediaType = mediaType
						msg.ImageBase64 = base64
					}
					msg.ID = clusters.next(wire.MessageIdentity(msg))
					msgs = append(msgs, msg)
					continue
				}
				if lastTextIndex >= 0 {
					msgs[lastTextIndex].RawOpenaiContentParts = append(msgs[lastTextIndex].RawOpenaiContentParts, partRaw(part))
				} else {
					leadingOpaque = append(leadingOpaque, part)
				}
			}
			if len(leadingOpaque) > 0 {
				hasOpaqueImages := partsHaveImages(leadingOpaque)
				hostIndex := -1
				if sawText && len(msgs) > 0 {
					for i := before; i < len(msgs); i++ {
						candidate := &msgs[i]
						if candidate.Role == core.RoleUser && candidate.ContentType == core.ContentText && len(candidate.RawOpenaiContent) == 0 {
							hostIndex = i
							break
						}
					}
					if hostIndex < 0 {
						hostIndex = len(msgs) - 1
					}
				}
				if hostIndex >= 0 {
					if hasOpaqueImages {
						msgs[hostIndex].HasImage = true
					}
					noteOpenAIOpaqueParts(&msgs[hostIndex], leadingOpaque)
					msgs[hostIndex].ID = clusters.next(wire.MessageIdentity(msgs[hostIndex]))
					existing := msgs[hostIndex].RawOpenaiContentParts
					combined := make([]jsonkit.RawMessage, 0, len(leadingOpaque)+len(existing))
					for _, part := range leadingOpaque {
						combined = append(combined, partRaw(part))
					}
					combined = append(combined, existing...)
					msgs[hostIndex].RawOpenaiContentParts = combined
				} else {
					msg := newBiliMessage(core.RoleUser, core.ContentText, "")
					msg.HasImage = hasOpaqueImages
					msg.RawOpenaiContentParts = rawParts(leadingOpaque)
					noteOpenAIOpaqueParts(&msg, leadingOpaque)
					msg.ID = clusters.next(wire.MessageIdentity(msg))
					msgs = append(msgs, msg)
				}
			}
		case "assistant":
			fieldPresent := message.ReasoningContent != nil
			reasoning := ""
			if fieldPresent {
				reasoning = *message.ReasoningContent
			}
			text := stringContent(message.Content)
			if reasoning == "" {
				if split, ok := splitDemotedThinking(text); ok {
					reasoning = split.Reasoning
					text = split.Text
				}
			}
			blankEcho := fieldPresent && reasoning == ""
			if reasoning != "" {
				msg := newBiliMessage(core.RoleAssistant, core.ContentReasoning, reasoning)
				msg.ID = clusters.next(wire.MessageIdentity(msg))
				msg.ReasoningContent = reasoning
				msgs = append(msgs, msg)
			}
			if text != "" {
				msg := newBiliMessage(core.RoleAssistant, core.ContentText, text)
				msg.ID = clusters.next(wire.MessageIdentity(msg))
				msg.ReasoningPresent = blankEcho
				msgs = append(msgs, msg)
			}
			for _, call := range message.ToolCalls {
				toolName := call.Function.Name
				args := call.Function.Arguments
				msg := newBiliMessage(core.RoleAssistant, core.ContentToolCall, args)
				msg.CanonicalArgs = wire.CanonicalToolArgs(args)
				msg.ToolName = &toolName
				if call.ID != "" {
					id := call.ID
					msg.ToolCallID = &id
					toolNames[id] = toolName
				}
				msg.ID = clusters.next(wire.MessageIdentity(msg))
				// Every split tool-call message remembers that its original
				// assistant turn carried reasoning. A tool unit that lost the
				// reasoning unit (or was split from it) renders an empty
				// reasoning_content instead of dropping the field.
				msg.ReasoningPresent = fieldPresent || reasoning != ""
				msgs = append(msgs, msg)
			}
		case "tool":
			text := stringContent(message.Content)
			name := message.Name
			if name == "" {
				name = toolNames[message.ToolCallID]
			}
			msg := newBiliMessage(core.RoleTool, core.ContentToolResult, text)
			msg.ContentParts = openAIContentParts(message.Content)
			callID := message.ToolCallID
			msg.ToolCallID = &callID
			if name != "" {
				msg.ToolName = &name
			}
			noteOpenAIContentMedia(&msg, message.Content)
			msg.ID = clusters.next(wire.MessageIdentity(msg))
			msgs = append(msgs, msg)
		}
		for k := before; k < len(msgs); k++ {
			index := wireIndex
			msgs[k].WireIndex = &index
		}
	}
	return Flat{Msgs: msgs, SystemText: strings.Join(systemParts, blankLine)}
}

type pendingAssistant struct {
	text             *string
	tag              string
	toolCalls        []OpenAIToolCall
	reasoning        *string
	reasoningPresent bool
}

// HardenAssistantContent replaces a null assistant content with an empty string.
// DeepSeek rejects {"content": null} on an assistant turn ("Invalid assistant
// message: content or tool_calls must be set"), and the rebuild produces null
// whenever the turn carried only tool calls or only reasoning (#719).
func HardenAssistantContent(messages []OpenAIMessage) []OpenAIMessage {
	for i := range messages {
		if messages[i].Role != "assistant" || len(messages[i].Raw) > 0 {
			continue
		}
		if messages[i].Content.IsNull {
			messages[i].Content = stringContentValue("")
		}
	}
	return messages
}

// CoreToOpenAI rebuilds chat messages from core messages; sidecars win over synthesized content.
func CoreToOpenAI(messages []BiliMessage) []OpenAIMessage {
	out := []OpenAIMessage{}
	userRun := []BiliMessage{}
	var pending *pendingAssistant
	flushUserRun := func() {
		if len(userRun) == 0 {
			return
		}
		parts := []OpenAIContentPart{}
		plain := true
		for _, message := range userRun {
			switch {
			case len(message.RawOpenaiContentParts) > 0:
				if text := message.TaggedText(); text != "" {
					parts = append(parts, textContentPart(text))
				} else if message.ACPPrefix != "" {
					parts = append(parts, textContentPart(message.ACPPrefix))
				}
				for _, raw := range message.RawOpenaiContentParts {
					parts = append(parts, OpenAIContentPart{Raw: raw})
				}
				plain = false
			case len(message.RawOpenaiContent) > 0:
				if text := message.TaggedText(); text != "" && !message.ImagePart {
					parts = append(parts, textContentPart(text))
				} else if message.ACPPrefix != "" {
					parts = append(parts, textContentPart(message.ACPPrefix))
				}
				parts = append(parts, OpenAIContentPart{Raw: message.RawOpenaiContent})
				plain = false
			case message.ImageBase64 != "" && message.ImageMediaType != "":
				if message.ACPPrefix != "" {
					parts = append(parts, textContentPart(message.ACPPrefix))
				}
				parts = append(parts, imageContentPart("data:"+message.ImageMediaType+";base64,"+message.ImageBase64))
				plain = false
			default:
				parts = append(parts, textContentPart(message.TaggedText()))
			}
		}
		if plain && len(userRun) == 1 {
			out = append(out, OpenAIMessage{Role: "user", Content: stringContentValue(userRun[0].TaggedText())})
		} else {
			out = append(out, OpenAIMessage{Role: "user", Content: partsContentValue(parts)})
		}
		userRun = nil
	}
	flush := func() {
		if pending == nil {
			return
		}
		var reasoning *string
		if pending.reasoning != nil && len(*pending.reasoning) > 0 {
			reasoning = pending.reasoning
		}
		var reasoningField *string
		if reasoning != nil {
			reasoningField = reasoning
		} else if pending.reasoningPresent {
			empty := ""
			reasoningField = &empty
		}
		text := pending.text
		tagged := pending.tag
		if text != nil && strings.HasPrefix(*text, tagged) {
			tagged = ""
		}
		switch {
		case len(pending.toolCalls) > 0:
			content := nullContent()
			if text != nil {
				content = stringContentValue(*text)
			} else if tagged != "" {
				content = stringContentValue(tagged)
			}
			out = append(out, OpenAIMessage{Role: "assistant", Content: content, ToolCalls: pending.toolCalls, ReasoningContent: reasoningField})
		case text != nil:
			content := *text
			if tagged != "" {
				content = tagged + content
			}
			out = append(out, OpenAIMessage{Role: "assistant", Content: stringContentValue(content), ReasoningContent: reasoningField})
		case reasoning != nil:
			content := nullContent()
			if tagged != "" {
				content = stringContentValue(tagged)
			}
			out = append(out, OpenAIMessage{Role: "assistant", Content: content, ReasoningContent: reasoning})
		}
		pending = nil
	}
	for _, message := range messages {
		if message.Role == core.RoleAssistant {
			flushUserRun()
			if pending == nil {
				pending = &pendingAssistant{}
			}
			if message.ReasoningPresent {
				pending.reasoningPresent = true
			}
			if message.ACPPrefix != "" {
				pending.tag = message.ACPPrefix
			}
			switch message.ContentType {
			case core.ContentReasoning:
				value := message.ReasoningContent
				if value == "" && message.Text != nil {
					value = *message.Text
				}
				merged := value
				if pending.reasoning != nil {
					merged = *pending.reasoning + value
				}
				pending.reasoning = &merged
			case core.ContentText:
				value := message.TaggedText()
				if message.ACPPrefix != "" {
					pending.tag = ""
				}
				merged := value
				if pending.text != nil {
					merged = *pending.text + value
				}
				pending.text = &merged
			case core.ContentToolCall:
				call := OpenAIToolCall{Type: "function"}
				if message.ToolCallID != nil {
					call.ID = *message.ToolCallID
				} else {
					call.ID = "call_" + message.ID
				}
				if message.ToolName != nil {
					call.Function.Name = *message.ToolName
				} else {
					call.Function.Name = "unknown"
				}
				if message.Text != nil {
					call.Function.Arguments = *message.Text
				}
				pending.toolCalls = append(pending.toolCalls, call)
			}
			continue
		}
		if message.Role != core.RoleUser {
			flush()
			flushUserRun()
		}
		switch message.Role {
		case core.RoleSystem:
			if isSummaryMessageID(message.ID) && message.ContentType == core.ContentText {
				out = append(out, OpenAIMessage{Role: "user", Content: stringContentValue(message.TaggedText())})
				continue
			}
			role := "system"
			if message.OriginalRole == "developer" {
				role = "developer"
			}
			out = append(out, OpenAIMessage{Role: role, Content: stringContentValue(message.TaggedText())})
		case core.RoleUser:
			if isSummaryMessageID(message.ID) && message.ContentType == core.ContentText {
				flush()
				flushUserRun()
				out = append(out, OpenAIMessage{Role: "user", Content: stringContentValue(message.TaggedText())})
				continue
			}
			flush()
			if len(userRun) > 0 {
				previous := &userRun[len(userRun)-1]
				if previous.WireIndex != nil && message.WireIndex != nil && *previous.WireIndex != *message.WireIndex {
					flushUserRun()
				}
			}
			userRun = append(userRun, message)
		case core.RoleTool:
			text := message.TaggedText()
			callID := ""
			if message.ToolCallID != nil {
				callID = *message.ToolCallID
			}
			out = append(out, OpenAIMessage{Role: "tool", ToolCallID: callID, Content: stringContentValue(text)})
		}
	}
	flush()
	flushUserRun()
	return out
}

// InjectOpenAISystem merges system parts into the head system/developer message.
func InjectOpenAISystem(messages []OpenAIMessage, parts []string) []OpenAIMessage {
	if len(parts) == 0 {
		return messages
	}
	extra := strings.Join(parts, blankLine)
	if len(messages) > 0 && (messages[0].Role == "system" || messages[0].Role == "developer") {
		head := messages[0]
		base := stringContent(head.Content)
		merged := extra
		if base != "" {
			merged = extra + systemMergeSeparator + base
		}
		head.Raw = nil
		head.Content = stringContentValue(merged)
		out := make([]OpenAIMessage, 0, len(messages))
		out = append(out, head)
		out = append(out, messages[1:]...)
		return out
	}
	out := make([]OpenAIMessage, 0, len(messages)+1)
	out = append(out, OpenAIMessage{Role: "system", Content: stringContentValue(extra)})
	out = append(out, messages...)
	return out
}

func appendExtraFields(w *jsonkit.Builder, extra map[string]jsonkit.RawMessage, known map[string]struct{}) {
	if len(extra) == 0 {
		return
	}
	keys := make([]string, 0, len(extra))
	for key := range extra {
		if _, ok := known[key]; ok {
			continue
		}
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		w.Key(key)
		w.Raw(extra[key])
	}
}

// rawKey returns an object key the way jsonkit's map binding stores it: invalid
// UTF-8 bytes become U+FFFD and the result is copied.
func rawKey(key string) string {
	return strings.Clone(sanitizeUTF8(key))
}

// jsonStringValue decodes a JSON string value from an already-parsed document.
// It mirrors jsonkit's string binding: invalid UTF-8 bytes become U+FFFD and the
// result is copied so typed fields never alias the request body.
func jsonStringValue(doc jsonkit.Value) (string, bool) {
	if doc.Kind != jsonkit.KindString {
		return "", false
	}
	return strings.Clone(sanitizeUTF8(doc.String)), true
}

// sanitizeUTF8 replaces every invalid UTF-8 byte with U+FFFD, the way
// encoding/json decodes string values and object keys.
func sanitizeUTF8(s string) string {
	if utf8.ValidString(s) {
		return s
	}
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

func jsonString(raw jsonkit.RawMessage) (string, bool) {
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

func cloneRaw(raw []byte) jsonkit.RawMessage {
	if len(raw) == 0 {
		return nil
	}
	return append(jsonkit.RawMessage(nil), raw...)
}

func partRaw(part OpenAIContentPart) jsonkit.RawMessage {
	if len(part.Raw) > 0 {
		return cloneRaw(part.Raw)
	}
	encoded, err := jsonkit.MarshalNoEscapeHTML(part)
	if err != nil {
		return nil
	}
	return encoded
}

func rawParts(parts []OpenAIContentPart) []jsonkit.RawMessage {
	out := make([]jsonkit.RawMessage, 0, len(parts))
	for _, part := range parts {
		out = append(out, partRaw(part))
	}
	return out
}

func partsHaveImages(parts []OpenAIContentPart) bool {
	for _, part := range parts {
		if part.Type == "image_url" && part.ImageURL != nil && part.ImageURL.URL != "" {
			return true
		}
	}
	return false
}

func imageFingerprintsOfParts(parts []OpenAIContentPart) []string {
	fingerprints := []string{}
	for _, part := range parts {
		if part.Type != "image_url" || part.ImageURL == nil || part.ImageURL.URL == "" {
			continue
		}
		fingerprint := part.ImageURL.URL
		if _, base64, ok := parseDataURL(fingerprint); ok {
			fingerprint = base64
		}
		fingerprints = append(fingerprints, wire.ImageMediaFingerprint(fingerprint))
	}
	return fingerprints
}

// parseDataURL splits a data URL without a regular expression. It accepts the
// same shapes as the old pattern (?i)^data:([^;,]+)(;base64)?,(.+)$.
func parseDataURL(url string) (string, string, bool) {
	if len(url) < 7 || !strings.EqualFold(url[:5], "data:") {
		return "", "", false
	}
	rest := url[5:]
	end := strings.IndexAny(rest, ";,")
	if end <= 0 {
		return "", "", false
	}
	mediaType := rest[:end]
	rest = rest[end:]
	if strings.HasPrefix(rest, ";") {
		if len(rest) < 8 || !strings.EqualFold(rest[1:7], "base64") {
			return "", "", false
		}
		rest = rest[7:]
	}
	if rest == "" || rest[0] != ',' || len(rest) == 1 {
		return "", "", false
	}
	return mediaType, rest[1:], true
}

func noteOpenAIContentMedia(msg *BiliMessage, content OpenAIContent) {
	if !content.IsArray {
		return
	}
	for _, part := range content.Parts {
		if part.StringValue != nil || (part.Type == "text" && part.Text != nil) {
			continue
		}
		if part.Type == "image_url" {
			url := ""
			if part.ImageURL != nil {
				url = part.ImageURL.URL
			}
			noteOpenAIImageURL(msg, url)
			continue
		}
		wire.AddMediaSeed(msg, string(partRaw(part)))
		wire.MarkMediaUnrecoverable(msg)
	}
}

// openAIContentParts normalizes a tool message's content[] array into the
// same ordered text/image segment sequence used for user content. Unsupported
// part kinds return nil so the legacy raw handling remains the fallback.
func openAIContentParts(content OpenAIContent) []core.ContentPart {
	if !content.IsArray || len(content.Parts) == 0 {
		return nil
	}
	parts := make([]core.ContentPart, 0, len(content.Parts))
	for _, part := range content.Parts {
		switch {
		case part.StringValue != nil:
			if *part.StringValue != "" {
				parts = append(parts, wire.TextContentPart(*part.StringValue))
			}
		case part.Type == "text" && part.Text != nil:
			if *part.Text != "" {
				parts = append(parts, wire.TextContentPart(*part.Text))
			}
		case part.Type == "image_url":
			url := ""
			if part.ImageURL != nil {
				url = part.ImageURL.URL
			}
			if url == "" {
				return nil
			}
			if mediaType, data, ok := parseDataURL(url); ok {
				parts = append(parts, wire.ImageContentPartFromBase64(data, mediaType))
				continue
			}
			parts = append(parts, wire.ImageContentPartFromSeed(url, ""))
		default:
			return nil
		}
	}
	if len(parts) == 0 {
		return nil
	}
	return parts
}

func openAIContentHasNonText(content OpenAIContent) bool {
	if !content.IsArray {
		return false
	}
	for _, part := range content.Parts {
		if part.StringValue != nil || (part.Type == "text" && part.Text != nil) {
			continue
		}
		return true
	}
	return false
}

func noteOpenAIImageURL(msg *BiliMessage, url string) {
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

func noteOpenAIOpaqueParts(msg *BiliMessage, parts []OpenAIContentPart) {
	for _, part := range parts {
		if part.Type == "image_url" {
			url := ""
			if part.ImageURL != nil {
				url = part.ImageURL.URL
			}
			noteOpenAIImageURL(msg, url)
			continue
		}
		var raw map[string]jsonkit.RawMessage
		if len(part.Raw) == 0 || jsonkit.Unmarshal(part.Raw, &raw) != nil {
			wire.AddMediaSeed(msg, string(part.Raw))
			wire.MarkMediaUnrecoverable(msg)
			continue
		}
		wire.MarkMedia(msg)
		kind, _ := jsonString(raw["type"])
		recoverable := false
		switch kind {
		case "image_url":
			var image map[string]jsonkit.RawMessage
			if jsonkit.Unmarshal(raw["image_url"], &image) == nil {
				if url, ok := jsonString(image["url"]); ok {
					noteOpenAIImageURL(msg, url)
					recoverable = true
				}
			}
		case "file":
			for _, key := range []string{"file_id", "url"} {
				if value, ok := jsonString(raw[key]); ok {
					before := len(msg.MediaRefs)
					wire.AddMediaRef(msg, value)
					if len(msg.MediaRefs) > before {
						recoverable = true
					}
				}
			}
		}
		if !recoverable {
			wire.AddMediaSeed(msg, string(part.Raw))
			wire.MarkMediaUnrecoverable(msg)
		}
	}
}

type demotedThinking struct {
	Reasoning string
	Text      string
}

func splitDemotedThinking(content string) (demotedThinking, bool) {
	rest := content
	parts := []string{}
	for {
		matched := false
		for _, form := range demotedThinkingForms {
			open, closing := form[0], form[1]
			if !strings.HasPrefix(rest, open) {
				continue
			}
			offset := strings.Index(rest[len(open):], closing)
			if offset < 0 {
				continue
			}
			inner := rest[len(open) : len(open)+offset]
			if len(inner) == 0 {
				continue
			}
			parts = append(parts, inner)
			rest = rest[len(open)+offset+len(closing):]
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
		return demotedThinking{}, false
	}
	return demotedThinking{Reasoning: strings.Join(parts, "\n"), Text: rest}, true
}

func stringContent(content OpenAIContent) string {
	switch {
	case content.IsString:
		return content.Str
	case content.IsArray:
		values := make([]string, 0, len(content.Parts))
		for _, part := range content.Parts {
			if part.StringValue != nil {
				values = append(values, *part.StringValue)
				continue
			}
			if part.Type == "text" && part.Text != nil {
				values = append(values, *part.Text)
				continue
			}
			values = append(values, "")
		}
		return strings.Join(values, "\n")
	default:
		return ""
	}
}

func textContentPart(text string) OpenAIContentPart {
	value := text
	return OpenAIContentPart{Type: "text", Text: &value}
}

func imageContentPart(url string) OpenAIContentPart {
	return OpenAIContentPart{Type: "image_url", ImageURL: &OpenAIImageURL{URL: url}}
}

func stringContentValue(text string) OpenAIContent {
	return OpenAIContent{IsString: true, Str: text}
}

func partsContentValue(parts []OpenAIContentPart) OpenAIContent {
	if parts == nil {
		parts = []OpenAIContentPart{}
	}
	return OpenAIContent{IsArray: true, Parts: parts}
}

func nullContent() OpenAIContent {
	return OpenAIContent{IsNull: true}
}

func isSummaryMessageID(id string) bool {
	return strings.HasPrefix(id, summaryIDPrefix)
}

func newBiliMessage(role core.MessageRole, contentType core.MessageContentType, text string) BiliMessage {
	value := text
	return BiliMessage{Role: role, ContentType: contentType, Text: &value}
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

func jsTrim(s string) string {
	return strings.TrimFunc(s, isJSSpace)
}

func isJSSpace(r rune) bool {
	switch r {
	case 0x09, 0x0a, 0x0b, 0x0c, 0x0d, 0x20, 0xa0, 0x1680,
		0x2000, 0x2001, 0x2002, 0x2003, 0x2004, 0x2005, 0x2006, 0x2007,
		0x2008, 0x2009, 0x200a, 0x2028, 0x2029, 0x202f, 0x205f,
		0x3000, 0xfeff:
		return true
	}
	return false
}
