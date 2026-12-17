package google

import (
	"billioncontext/internal/jsonkit"
	"bytes"
	"sort"
	"strings"
	"unicode/utf8"

	"billioncontext/internal/core"
	"billioncontext/internal/wire"
)

// BiliMessage is a core message carrying the google wire sidecars.
type BiliMessage = core.CoreMessage

// GoogleFlat is the conversion result: core messages plus the flattened system text.
type GoogleFlat struct {
	Msgs       []BiliMessage
	SystemText string
}

type GooglePart struct {
	Text                    *string
	Thought                 *bool
	ThoughtSignature        *string
	FunctionCall            *GoogleFunctionCall
	FunctionCallPresent     bool
	FunctionResponse        *GoogleFunctionResponse
	FunctionResponsePresent bool
	InlineData              *GoogleInlineData
	Extra                   map[string]jsonkit.RawMessage
	raw                     jsonkit.RawMessage
}

type GoogleContent struct {
	Role         *string
	Parts        []GooglePart
	PartsPresent bool
	PartsRaw     jsonkit.RawMessage
	Extra        map[string]jsonkit.RawMessage
	raw          jsonkit.RawMessage
}

type GoogleFunctionDeclaration struct {
	Name                 *string
	Description          *string
	Parameters           jsonkit.RawMessage
	ParametersJSONSchema jsonkit.RawMessage
	Response             jsonkit.RawMessage
	Extra                map[string]jsonkit.RawMessage
	raw                  jsonkit.RawMessage
}

type GoogleTool struct {
	FunctionDeclarations []GoogleFunctionDeclaration
	DeclarationsPresent  bool
	DeclarationsRaw      jsonkit.RawMessage
	Extra                map[string]jsonkit.RawMessage
	raw                  jsonkit.RawMessage
}

type GoogleSystemInstruction struct {
	Parts        []GooglePart
	PartsPresent bool
	PartsRaw     jsonkit.RawMessage
	Role         *string
	Extra        map[string]jsonkit.RawMessage
	raw          jsonkit.RawMessage
}

type GoogleRequestBody struct {
	Contents          []GoogleContent
	ContentsPresent   bool
	ContentsRaw       jsonkit.RawMessage
	SystemInstruction *GoogleSystemInstruction
	Tools             []GoogleTool
	ToolsPresent      bool
	ToolsRaw          jsonkit.RawMessage
	ToolConfig        jsonkit.RawMessage
	GenerationConfig  jsonkit.RawMessage
	CachedContent     *string
	Extra             map[string]jsonkit.RawMessage
}

type GoogleFunctionCall struct {
	Name  *string
	Args  jsonkit.RawMessage
	ID    *string
	Extra map[string]jsonkit.RawMessage
	raw   jsonkit.RawMessage
}

type GoogleFunctionResponse struct {
	Name     *string
	Response jsonkit.RawMessage
	ID       *string
	Extra    map[string]jsonkit.RawMessage
	raw      jsonkit.RawMessage
}

type GoogleInlineData struct {
	MimeType *string
	Data     *string
	Extra    map[string]jsonkit.RawMessage
	raw      jsonkit.RawMessage
}

type orderedField struct {
	name string
	raw  jsonkit.RawMessage
}

func addExtra(extra map[string]jsonkit.RawMessage, key string, raw jsonkit.RawMessage) map[string]jsonkit.RawMessage {
	if extra == nil {
		extra = map[string]jsonkit.RawMessage{}
	}
	extra[key] = raw
	return extra
}

// eachField visits the members of an object document, keeping only the last
// occurrence of a duplicated key so binding follows encoding/json's last-wins
// rule exactly like the map decoder it replaces.
func eachField(doc jsonkit.Value, fn func(key string, value jsonkit.Value)) {
	if doc.Kind != jsonkit.KindObject {
		return
	}
	if len(doc.Object) < 2 {
		for _, field := range doc.Object {
			fn(fieldKey(field.Key), field.Value)
		}
		return
	}
	seen := make(map[string]struct{}, len(doc.Object))
	for i := len(doc.Object) - 1; i >= 0; i-- {
		field := doc.Object[i]
		key := fieldKey(field.Key)
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		fn(key, field.Value)
	}
}

// fieldKey returns an object key the way map binding would: invalid UTF-8
// becomes one U+FFFD per byte and the string is copied instead of aliasing the
// request body.
func fieldKey(key string) string {
	if utf8.ValidString(key) {
		return strings.Clone(key)
	}
	out := make([]byte, 0, len(key)+8)
	for i := 0; i < len(key); {
		r, size := utf8.DecodeRuneInString(key[i:])
		if r == utf8.RuneError && size == 1 {
			out = append(out, "\uFFFD"...)
			i++
			continue
		}
		out = append(out, key[i:i+size]...)
		i += size
	}
	return string(out)
}

// decodeStringValue binds a string from the parsed document with the lenient
// rule the byte decoder had: null is an empty string, every other non-string is
// a type error the caller keeps in Extra.
func decodeStringValue(src []byte, doc jsonkit.Value, alias bool) (string, bool) {
	var s string
	if jsonkit.BindValue(src, doc, &s, alias) != nil {
		return "", false
	}
	return s, true
}

func decodeBoolValue(src []byte, doc jsonkit.Value, alias bool) (bool, bool) {
	var b bool
	if jsonkit.BindValue(src, doc, &b, alias) != nil {
		return false, false
	}
	return b, true
}

func stringRaw(s string) jsonkit.RawMessage {
	encoded, err := jsonkit.MarshalNoEscapeHTML(s)
	if err != nil {
		return jsonkit.RawMessage("\"\"")
	}
	return encoded
}

func boolRaw(b bool) jsonkit.RawMessage {
	if b {
		return jsonkit.RawMessage("true")
	}
	return jsonkit.RawMessage("false")
}

func marshalRawValue(v interface{}) (jsonkit.RawMessage, error) {
	encoded, err := jsonkit.MarshalNoEscapeHTML(v)
	if err != nil {
		return nil, err
	}
	return encoded, nil
}

func marshalOrdered(fields []orderedField, extra map[string]jsonkit.RawMessage) ([]byte, error) {
	b := jsonkit.NewBuilder()
	b.BeginObject()
	emitted := make(map[string]bool, len(fields))
	for _, f := range fields {
		if len(f.raw) == 0 {
			continue
		}
		b.Key(f.name)
		b.Raw(f.raw)
		emitted[f.name] = true
	}
	if len(extra) > 0 {
		keys := make([]string, 0, len(extra))
		for k := range extra {
			if emitted[k] || len(extra[k]) == 0 {
				continue
			}
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			b.Key(k)
			b.Raw(extra[k])
		}
	}
	b.EndObject()
	return b.Bytes(), nil
}

func marshalPartArray(parts []GooglePart) (jsonkit.RawMessage, error) {
	if parts == nil {
		return jsonkit.RawMessage("[]"), nil
	}
	return marshalRawValue(parts)
}

func marshalContentArray(contents []GoogleContent) (jsonkit.RawMessage, error) {
	if contents == nil {
		return jsonkit.RawMessage("[]"), nil
	}
	return marshalRawValue(contents)
}

func marshalToolArray(tools []GoogleTool) (jsonkit.RawMessage, error) {
	if tools == nil {
		return jsonkit.RawMessage("[]"), nil
	}
	return marshalRawValue(tools)
}

func marshalDeclarationArray(decls []GoogleFunctionDeclaration) (jsonkit.RawMessage, error) {
	if decls == nil {
		return jsonkit.RawMessage("[]"), nil
	}
	return marshalRawValue(decls)
}

func (p *GooglePart) UnmarshalJSON(data []byte) error {
	doc, err := jsonkit.ParseBytes(data)
	if err != nil {
		return err
	}
	return p.UnmarshalJSONValue(data, doc, false)
}

// UnmarshalJSONValue decodes a part from the document already parsed for it, so
// the part bytes are never parsed a second time.
func (p *GooglePart) UnmarshalJSONValue(src []byte, doc jsonkit.Value, alias bool) error {
	*p = GooglePart{raw: jsonkit.RawOf(src, doc, alias)}
	eachField(doc, func(key string, val jsonkit.Value) {
		switch key {
		case "text":
			if s, ok := decodeStringValue(src, val, alias); ok {
				p.Text = &s
			} else {
				p.Extra = addExtra(p.Extra, key, jsonkit.RawOf(src, val, alias))
			}
		case "thought":
			if b, ok := decodeBoolValue(src, val, alias); ok {
				p.Thought = &b
			} else {
				p.Extra = addExtra(p.Extra, key, jsonkit.RawOf(src, val, alias))
			}
		case "thoughtSignature":
			if s, ok := decodeStringValue(src, val, alias); ok {
				p.ThoughtSignature = &s
			} else {
				p.Extra = addExtra(p.Extra, key, jsonkit.RawOf(src, val, alias))
			}
		case "functionCall":
			p.FunctionCallPresent = true
			if val.Kind == jsonkit.KindObject {
				var fc GoogleFunctionCall
				if jsonkit.BindValue(src, val, &fc, alias) == nil {
					p.FunctionCall = &fc
				} else {
					p.Extra = addExtra(p.Extra, key, jsonkit.RawOf(src, val, alias))
				}
			} else {
				p.Extra = addExtra(p.Extra, key, jsonkit.RawOf(src, val, alias))
			}
		case "functionResponse":
			p.FunctionResponsePresent = true
			if val.Kind == jsonkit.KindObject {
				var fr GoogleFunctionResponse
				if jsonkit.BindValue(src, val, &fr, alias) == nil {
					p.FunctionResponse = &fr
				} else {
					p.Extra = addExtra(p.Extra, key, jsonkit.RawOf(src, val, alias))
				}
			} else {
				p.Extra = addExtra(p.Extra, key, jsonkit.RawOf(src, val, alias))
			}
		case "inlineData":
			if val.Kind == jsonkit.KindObject {
				var inline GoogleInlineData
				if jsonkit.BindValue(src, val, &inline, alias) == nil {
					p.InlineData = &inline
				} else {
					p.Extra = addExtra(p.Extra, key, jsonkit.RawOf(src, val, alias))
				}
			} else {
				p.Extra = addExtra(p.Extra, key, jsonkit.RawOf(src, val, alias))
			}
		default:
			p.Extra = addExtra(p.Extra, key, jsonkit.RawOf(src, val, alias))
		}
	})
	return nil
}

func (p GooglePart) MarshalJSON() ([]byte, error) {
	if p.raw != nil {
		return p.raw, nil
	}
	fields := make([]orderedField, 0, 6)
	if p.Text != nil {
		fields = append(fields, orderedField{"text", stringRaw(*p.Text)})
	}
	if p.Thought != nil {
		fields = append(fields, orderedField{"thought", boolRaw(*p.Thought)})
	}
	if p.FunctionCall != nil {
		encoded, err := marshalRawValue(p.FunctionCall)
		if err != nil {
			return nil, err
		}
		fields = append(fields, orderedField{"functionCall", encoded})
	}
	if p.FunctionResponse != nil {
		encoded, err := marshalRawValue(p.FunctionResponse)
		if err != nil {
			return nil, err
		}
		fields = append(fields, orderedField{"functionResponse", encoded})
	}
	if p.InlineData != nil {
		encoded, err := marshalRawValue(p.InlineData)
		if err != nil {
			return nil, err
		}
		fields = append(fields, orderedField{"inlineData", encoded})
	}
	if p.ThoughtSignature != nil {
		fields = append(fields, orderedField{"thoughtSignature", stringRaw(*p.ThoughtSignature)})
	}
	return marshalOrdered(fields, p.Extra)
}

func (c *GoogleContent) UnmarshalJSON(data []byte) error {
	doc, err := jsonkit.ParseBytes(data)
	if err != nil {
		return err
	}
	return c.UnmarshalJSONValue(data, doc, false)
}

// UnmarshalJSONValue decodes content from the document already parsed for it.
func (c *GoogleContent) UnmarshalJSONValue(src []byte, doc jsonkit.Value, alias bool) error {
	*c = GoogleContent{raw: jsonkit.RawOf(src, doc, alias)}
	eachField(doc, func(key string, val jsonkit.Value) {
		switch key {
		case "role":
			if s, ok := decodeStringValue(src, val, alias); ok {
				c.Role = &s
			} else {
				c.Extra = addExtra(c.Extra, key, jsonkit.RawOf(src, val, alias))
			}
		case "parts":
			c.PartsPresent = true
			if val.Kind == jsonkit.KindArray {
				var parts []GooglePart
				if jsonkit.BindValue(src, val, &parts, alias) == nil {
					c.Parts = parts
				} else {
					c.PartsRaw = jsonkit.RawOf(src, val, alias)
				}
			} else {
				c.PartsRaw = jsonkit.RawOf(src, val, alias)
			}
		default:
			c.Extra = addExtra(c.Extra, key, jsonkit.RawOf(src, val, alias))
		}
	})
	return nil
}

func (c GoogleContent) MarshalJSON() ([]byte, error) {
	if c.raw != nil {
		return c.raw, nil
	}
	fields := make([]orderedField, 0, 2)
	if c.Role != nil {
		fields = append(fields, orderedField{"role", stringRaw(*c.Role)})
	}
	if c.PartsRaw != nil {
		fields = append(fields, orderedField{"parts", c.PartsRaw})
	} else if c.PartsPresent || c.Parts != nil {
		encoded, err := marshalPartArray(c.Parts)
		if err != nil {
			return nil, err
		}
		fields = append(fields, orderedField{"parts", encoded})
	}
	return marshalOrdered(fields, c.Extra)
}

func (s *GoogleSystemInstruction) UnmarshalJSON(data []byte) error {
	doc, err := jsonkit.ParseBytes(data)
	if err != nil {
		return err
	}
	return s.UnmarshalJSONValue(data, doc, false)
}

// UnmarshalJSONValue decodes the system instruction from the parsed document.
func (s *GoogleSystemInstruction) UnmarshalJSONValue(src []byte, doc jsonkit.Value, alias bool) error {
	*s = GoogleSystemInstruction{raw: jsonkit.RawOf(src, doc, alias)}
	eachField(doc, func(key string, val jsonkit.Value) {
		switch key {
		case "parts":
			s.PartsPresent = true
			if val.Kind == jsonkit.KindArray {
				var parts []GooglePart
				if jsonkit.BindValue(src, val, &parts, alias) == nil {
					s.Parts = parts
				} else {
					s.PartsRaw = jsonkit.RawOf(src, val, alias)
				}
			} else {
				s.PartsRaw = jsonkit.RawOf(src, val, alias)
			}
		case "role":
			if v, ok := decodeStringValue(src, val, alias); ok {
				s.Role = &v
			} else {
				s.Extra = addExtra(s.Extra, key, jsonkit.RawOf(src, val, alias))
			}
		default:
			s.Extra = addExtra(s.Extra, key, jsonkit.RawOf(src, val, alias))
		}
	})
	return nil
}

func (s GoogleSystemInstruction) MarshalJSON() ([]byte, error) {
	if s.raw != nil {
		return s.raw, nil
	}
	fields := make([]orderedField, 0, 2)
	if s.Role != nil {
		fields = append(fields, orderedField{"role", stringRaw(*s.Role)})
	}
	if s.PartsRaw != nil {
		fields = append(fields, orderedField{"parts", s.PartsRaw})
	} else if s.PartsPresent || s.Parts != nil {
		encoded, err := marshalPartArray(s.Parts)
		if err != nil {
			return nil, err
		}
		fields = append(fields, orderedField{"parts", encoded})
	}
	return marshalOrdered(fields, s.Extra)
}

func (f *GoogleFunctionDeclaration) UnmarshalJSON(data []byte) error {
	doc, err := jsonkit.ParseBytes(data)
	if err != nil {
		return err
	}
	return f.UnmarshalJSONValue(data, doc, false)
}

// UnmarshalJSONValue decodes a declaration from the parsed document.
func (f *GoogleFunctionDeclaration) UnmarshalJSONValue(src []byte, doc jsonkit.Value, alias bool) error {
	*f = GoogleFunctionDeclaration{raw: jsonkit.RawOf(src, doc, alias)}
	eachField(doc, func(key string, val jsonkit.Value) {
		switch key {
		case "name":
			if s, ok := decodeStringValue(src, val, alias); ok {
				f.Name = &s
			} else {
				f.Extra = addExtra(f.Extra, key, jsonkit.RawOf(src, val, alias))
			}
		case "description":
			if s, ok := decodeStringValue(src, val, alias); ok {
				f.Description = &s
			} else {
				f.Extra = addExtra(f.Extra, key, jsonkit.RawOf(src, val, alias))
			}
		case "parameters":
			f.Parameters = jsonkit.RawOf(src, val, alias)
		case "parametersJsonSchema":
			f.ParametersJSONSchema = jsonkit.RawOf(src, val, alias)
		case "response":
			f.Response = jsonkit.RawOf(src, val, alias)
		default:
			f.Extra = addExtra(f.Extra, key, jsonkit.RawOf(src, val, alias))
		}
	})
	return nil
}

func (f GoogleFunctionDeclaration) MarshalJSON() ([]byte, error) {
	if f.raw != nil {
		return f.raw, nil
	}
	fields := make([]orderedField, 0, 5)
	if f.Name != nil {
		fields = append(fields, orderedField{"name", stringRaw(*f.Name)})
	}
	if f.Description != nil {
		fields = append(fields, orderedField{"description", stringRaw(*f.Description)})
	}
	fields = append(fields, orderedField{"parameters", f.Parameters})
	fields = append(fields, orderedField{"parametersJsonSchema", f.ParametersJSONSchema})
	fields = append(fields, orderedField{"response", f.Response})
	return marshalOrdered(fields, f.Extra)
}

func (t *GoogleTool) UnmarshalJSON(data []byte) error {
	doc, err := jsonkit.ParseBytes(data)
	if err != nil {
		return err
	}
	return t.UnmarshalJSONValue(data, doc, false)
}

// UnmarshalJSONValue decodes a tool from the document already parsed for it.
func (t *GoogleTool) UnmarshalJSONValue(src []byte, doc jsonkit.Value, alias bool) error {
	*t = GoogleTool{raw: jsonkit.RawOf(src, doc, alias)}
	eachField(doc, func(key string, val jsonkit.Value) {
		switch key {
		case "functionDeclarations":
			t.DeclarationsPresent = true
			if val.Kind == jsonkit.KindArray {
				var decls []GoogleFunctionDeclaration
				if jsonkit.BindValue(src, val, &decls, alias) == nil {
					t.FunctionDeclarations = decls
				} else {
					t.DeclarationsRaw = jsonkit.RawOf(src, val, alias)
				}
			} else {
				t.DeclarationsRaw = jsonkit.RawOf(src, val, alias)
			}
		default:
			t.Extra = addExtra(t.Extra, key, jsonkit.RawOf(src, val, alias))
		}
	})
	return nil
}

func (t GoogleTool) MarshalJSON() ([]byte, error) {
	if t.raw != nil {
		return t.raw, nil
	}
	fields := make([]orderedField, 0, 1)
	if t.DeclarationsRaw != nil {
		fields = append(fields, orderedField{"functionDeclarations", t.DeclarationsRaw})
	} else if t.DeclarationsPresent || t.FunctionDeclarations != nil {
		encoded, err := marshalDeclarationArray(t.FunctionDeclarations)
		if err != nil {
			return nil, err
		}
		fields = append(fields, orderedField{"functionDeclarations", encoded})
	}
	return marshalOrdered(fields, t.Extra)
}

func (c *GoogleFunctionCall) UnmarshalJSON(data []byte) error {
	doc, err := jsonkit.ParseBytes(data)
	if err != nil {
		return err
	}
	return c.UnmarshalJSONValue(data, doc, false)
}

// UnmarshalJSONValue decodes a function call from the parsed document.
func (c *GoogleFunctionCall) UnmarshalJSONValue(src []byte, doc jsonkit.Value, alias bool) error {
	*c = GoogleFunctionCall{raw: jsonkit.RawOf(src, doc, alias)}
	eachField(doc, func(key string, val jsonkit.Value) {
		switch key {
		case "name":
			if s, ok := decodeStringValue(src, val, alias); ok {
				c.Name = &s
			} else {
				c.Extra = addExtra(c.Extra, key, jsonkit.RawOf(src, val, alias))
			}
		case "args":
			c.Args = jsonkit.RawOf(src, val, alias)
		case "id":
			if s, ok := decodeStringValue(src, val, alias); ok {
				c.ID = &s
			} else {
				c.Extra = addExtra(c.Extra, key, jsonkit.RawOf(src, val, alias))
			}
		default:
			c.Extra = addExtra(c.Extra, key, jsonkit.RawOf(src, val, alias))
		}
	})
	return nil
}

func (c GoogleFunctionCall) MarshalJSON() ([]byte, error) {
	if c.raw != nil {
		return c.raw, nil
	}
	fields := make([]orderedField, 0, 3)
	if c.Name != nil {
		fields = append(fields, orderedField{"name", stringRaw(*c.Name)})
	}
	fields = append(fields, orderedField{"args", c.Args})
	if c.ID != nil {
		fields = append(fields, orderedField{"id", stringRaw(*c.ID)})
	}
	return marshalOrdered(fields, c.Extra)
}

func (r *GoogleFunctionResponse) UnmarshalJSON(data []byte) error {
	doc, err := jsonkit.ParseBytes(data)
	if err != nil {
		return err
	}
	return r.UnmarshalJSONValue(data, doc, false)
}

// UnmarshalJSONValue decodes a function response from the parsed document.
func (r *GoogleFunctionResponse) UnmarshalJSONValue(src []byte, doc jsonkit.Value, alias bool) error {
	*r = GoogleFunctionResponse{raw: jsonkit.RawOf(src, doc, alias)}
	eachField(doc, func(key string, val jsonkit.Value) {
		switch key {
		case "name":
			if s, ok := decodeStringValue(src, val, alias); ok {
				r.Name = &s
			} else {
				r.Extra = addExtra(r.Extra, key, jsonkit.RawOf(src, val, alias))
			}
		case "response":
			r.Response = jsonkit.RawOf(src, val, alias)
		case "id":
			if s, ok := decodeStringValue(src, val, alias); ok {
				r.ID = &s
			} else {
				r.Extra = addExtra(r.Extra, key, jsonkit.RawOf(src, val, alias))
			}
		default:
			r.Extra = addExtra(r.Extra, key, jsonkit.RawOf(src, val, alias))
		}
	})
	return nil
}

func (r GoogleFunctionResponse) MarshalJSON() ([]byte, error) {
	if r.raw != nil {
		return r.raw, nil
	}
	fields := make([]orderedField, 0, 3)
	if r.Name != nil {
		fields = append(fields, orderedField{"name", stringRaw(*r.Name)})
	}
	fields = append(fields, orderedField{"response", r.Response})
	if r.ID != nil {
		fields = append(fields, orderedField{"id", stringRaw(*r.ID)})
	}
	return marshalOrdered(fields, r.Extra)
}

func (i *GoogleInlineData) UnmarshalJSON(data []byte) error {
	doc, err := jsonkit.ParseBytes(data)
	if err != nil {
		return err
	}
	return i.UnmarshalJSONValue(data, doc, false)
}

// UnmarshalJSONValue decodes inline data from the parsed document.
func (i *GoogleInlineData) UnmarshalJSONValue(src []byte, doc jsonkit.Value, alias bool) error {
	*i = GoogleInlineData{raw: jsonkit.RawOf(src, doc, alias)}
	eachField(doc, func(key string, val jsonkit.Value) {
		switch key {
		case "mimeType":
			if s, ok := decodeStringValue(src, val, alias); ok {
				i.MimeType = &s
			} else {
				i.Extra = addExtra(i.Extra, key, jsonkit.RawOf(src, val, alias))
			}
		case "data":
			if s, ok := decodeStringValue(src, val, alias); ok {
				i.Data = &s
			} else {
				i.Extra = addExtra(i.Extra, key, jsonkit.RawOf(src, val, alias))
			}
		default:
			i.Extra = addExtra(i.Extra, key, jsonkit.RawOf(src, val, alias))
		}
	})
	return nil
}

func (i GoogleInlineData) MarshalJSON() ([]byte, error) {
	if i.raw != nil {
		return i.raw, nil
	}
	fields := make([]orderedField, 0, 2)
	if i.MimeType != nil {
		fields = append(fields, orderedField{"mimeType", stringRaw(*i.MimeType)})
	}
	if i.Data != nil {
		fields = append(fields, orderedField{"data", stringRaw(*i.Data)})
	}
	return marshalOrdered(fields, i.Extra)
}

func (b *GoogleRequestBody) UnmarshalJSON(data []byte) error {
	doc, err := jsonkit.ParseBytes(data)
	if err != nil {
		return err
	}
	return b.UnmarshalJSONValue(data, doc, false)
}

// UnmarshalJSONValue decodes the request from the document already parsed for
// it, walking the top-level object once instead of rebuilding a raw map.
func (b *GoogleRequestBody) UnmarshalJSONValue(src []byte, doc jsonkit.Value, alias bool) error {
	*b = GoogleRequestBody{}
	eachField(doc, func(key string, val jsonkit.Value) {
		switch key {
		case "contents":
			b.ContentsPresent = true
			if val.Kind == jsonkit.KindArray {
				var contents []GoogleContent
				if jsonkit.BindValue(src, val, &contents, alias) == nil {
					b.Contents = contents
				} else {
					b.ContentsRaw = jsonkit.RawOf(src, val, alias)
				}
			} else {
				b.ContentsRaw = jsonkit.RawOf(src, val, alias)
			}
		case "systemInstruction":
			if val.Kind == jsonkit.KindObject {
				var si GoogleSystemInstruction
				if jsonkit.BindValue(src, val, &si, alias) == nil {
					b.SystemInstruction = &si
				} else {
					b.Extra = addExtra(b.Extra, key, jsonkit.RawOf(src, val, alias))
				}
			} else {
				b.Extra = addExtra(b.Extra, key, jsonkit.RawOf(src, val, alias))
			}
		case "tools":
			b.ToolsPresent = true
			if val.Kind == jsonkit.KindArray {
				var tools []GoogleTool
				if jsonkit.BindValue(src, val, &tools, alias) == nil {
					b.Tools = tools
				} else {
					b.ToolsRaw = jsonkit.RawOf(src, val, alias)
				}
			} else {
				b.ToolsRaw = jsonkit.RawOf(src, val, alias)
			}
		case "toolConfig":
			b.ToolConfig = jsonkit.RawOf(src, val, alias)
		case "generationConfig":
			b.GenerationConfig = jsonkit.RawOf(src, val, alias)
		case "cachedContent":
			if s, ok := decodeStringValue(src, val, alias); ok {
				b.CachedContent = &s
			} else {
				b.Extra = addExtra(b.Extra, key, jsonkit.RawOf(src, val, alias))
			}
		default:
			b.Extra = addExtra(b.Extra, key, jsonkit.RawOf(src, val, alias))
		}
	})
	return nil
}

func (b GoogleRequestBody) MarshalJSON() ([]byte, error) {
	fields := make([]orderedField, 0, 6)
	if b.ContentsRaw != nil {
		fields = append(fields, orderedField{"contents", b.ContentsRaw})
	} else if b.ContentsPresent || b.Contents != nil {
		encoded, err := marshalContentArray(b.Contents)
		if err != nil {
			return nil, err
		}
		fields = append(fields, orderedField{"contents", encoded})
	}
	if b.SystemInstruction != nil {
		encoded, err := marshalRawValue(b.SystemInstruction)
		if err != nil {
			return nil, err
		}
		fields = append(fields, orderedField{"systemInstruction", encoded})
	}
	if b.ToolsRaw != nil {
		fields = append(fields, orderedField{"tools", b.ToolsRaw})
	} else if b.ToolsPresent || b.Tools != nil {
		encoded, err := marshalToolArray(b.Tools)
		if err != nil {
			return nil, err
		}
		fields = append(fields, orderedField{"tools", encoded})
	}
	fields = append(fields, orderedField{"toolConfig", b.ToolConfig})
	fields = append(fields, orderedField{"generationConfig", b.GenerationConfig})
	if b.CachedContent != nil {
		fields = append(fields, orderedField{"cachedContent", stringRaw(*b.CachedContent)})
	}
	return marshalOrdered(fields, b.Extra)
}

func strPtr(s string) *string {
	return &s
}

func boolPtr(b bool) *bool {
	return &b
}

func (p GooglePart) isThoughtText() bool {
	return p.Thought != nil && *p.Thought && p.Text != nil
}

func rawParts(m BiliMessage) []GooglePart {
	out := make([]GooglePart, 0, len(m.RawGoogleParts))
	for _, raw := range m.RawGoogleParts {
		var part GooglePart
		if err := jsonkit.Unmarshal(raw, &part); err != nil {
			continue
		}
		trimmed := bytes.TrimSpace(part.raw)
		if len(trimmed) == 0 || (trimmed[0] != '{' && trimmed[0] != '[') {
			continue
		}
		out = append(out, part)
	}
	return out
}

func textPartsOf(parts []GooglePart) []GooglePart {
	out := make([]GooglePart, 0, len(parts))
	for _, part := range parts {
		if part.Text != nil && !(part.Thought != nil && *part.Thought) {
			out = append(out, part)
		}
	}
	return out
}

func joinedPartText(parts []GooglePart) string {
	texts := make([]string, 0, len(parts))
	for _, part := range parts {
		if part.Text != nil {
			texts = append(texts, *part.Text)
		}
	}
	return strings.Join(texts, "\n")
}

// GoogleSystemText flattens the system instruction parts; thought text is included.
func GoogleSystemText(body *GoogleRequestBody) string {
	if body == nil || body.SystemInstruction == nil {
		return ""
	}
	instruction := body.SystemInstruction
	if instruction.PartsRaw != nil {
		return ""
	}
	texts := make([]string, 0, len(instruction.Parts))
	for _, part := range instruction.Parts {
		if part.Text != nil && *part.Text != "" {
			texts = append(texts, *part.Text)
		}
	}
	return strings.Join(texts, "\n\n")
}

type orderedJSONKind int

const (
	orderedNull orderedJSONKind = iota
	orderedBool
	orderedNumber
	orderedString
	orderedArray
	orderedObject
)

type orderedJSON struct {
	kind    orderedJSONKind
	boolean bool
	number  string
	str     string
	array   []orderedJSON
	keys    []string
	values  []orderedJSON
}

func parseOrderedJSON(data []byte) (orderedJSON, error) {
	// Keep the source alive: unescaped strings in the Doc alias it.
	source := append([]byte(nil), data...)
	doc, err := jsonkit.ParseBytes(source)
	if err != nil {
		return orderedJSON{}, err
	}
	return orderedFromDoc(doc), nil
}

func orderedFromDoc(doc jsonkit.Value) orderedJSON {
	switch doc.Kind {
	case jsonkit.KindNull:
		return orderedJSON{kind: orderedNull}
	case jsonkit.KindBool:
		return orderedJSON{kind: orderedBool, boolean: doc.Bool}
	case jsonkit.KindNumber:
		return orderedJSON{kind: orderedNumber, number: doc.Number}
	case jsonkit.KindString:
		return orderedJSON{kind: orderedString, str: doc.String}
	case jsonkit.KindArray:
		value := orderedJSON{kind: orderedArray, array: make([]orderedJSON, 0, len(doc.Array))}
		for _, child := range doc.Array {
			value.array = append(value.array, orderedFromDoc(child))
		}
		return value
	case jsonkit.KindObject:
		value := orderedJSON{kind: orderedObject}
		for _, field := range doc.Object {
			child := orderedFromDoc(field.Value)
			replaced := false
			for i := range value.keys {
				if value.keys[i] == field.Key {
					value.values[i] = child
					replaced = true
					break
				}
			}
			if !replaced {
				value.keys = append(value.keys, field.Key)
				value.values = append(value.values, child)
			}
		}
		return value
	}
	return orderedJSON{}
}

func (v orderedJSON) appendJSON(b *jsonkit.Builder) {
	switch v.kind {
	case orderedNull:
		b.Null()
	case orderedBool:
		b.Bool(v.boolean)
	case orderedNumber:
		b.Number(wire.FormatJSNumberLiteral(v.number))
	case orderedString:
		b.String(v.str)
	case orderedArray:
		b.BeginArray()
		for i := range v.array {
			v.array[i].appendJSON(b)
		}
		b.EndArray()
	case orderedObject:
		b.BeginObject()
		for i := range v.keys {
			b.Key(v.keys[i])
			v.values[i].appendJSON(b)
		}
		b.EndObject()
	}
}

func orderedText(v orderedJSON) string {
	b := jsonkit.NewBuilder()
	v.appendJSON(b)
	return string(b.Bytes())
}

func jsonTextRaw(raw jsonkit.RawMessage) string {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return "{}"
	}
	value, err := parseOrderedJSON(trimmed)
	if err != nil {
		return "{}"
	}
	return orderedText(value)
}

func noteGoogleResponseMedia(msg *BiliMessage, response *GoogleFunctionResponse) {
	if len(response.raw) > 0 {
		scanGoogleMediaRaw(msg, response.raw)
		return
	}
	scanGoogleMediaRaw(msg, response.Response)
	for _, raw := range response.Extra {
		scanGoogleMediaRaw(msg, raw)
	}
}

func noteGooglePartMedia(msg *BiliMessage, part GooglePart) {
	if part.InlineData != nil {
		wire.MarkMedia(msg)
		if part.InlineData.Data != nil {
			wire.AddMediaSeed(msg, wire.MediaSeedOfBase64(*part.InlineData.Data))
		}
	}
	if len(part.raw) > 0 {
		scanGoogleMediaRaw(msg, part.raw)
		return
	}
	for _, raw := range part.Extra {
		scanGoogleMediaRaw(msg, raw)
	}
}

func scanGoogleMediaRaw(msg *BiliMessage, raw jsonkit.RawMessage) {
	if len(raw) == 0 {
		return
	}
	var value any
	if jsonkit.Unmarshal(raw, &value) != nil {
		return
	}
	scanGoogleMediaValue(msg, value)
}

func scanGoogleMediaValue(msg *BiliMessage, value any) {
	switch typed := value.(type) {
	case []any:
		for _, item := range typed {
			scanGoogleMediaValue(msg, item)
		}
	case map[string]any:
		for key, child := range typed {
			switch key {
			case "fileData":
				wire.MarkMedia(msg)
				found := false
				if object, ok := child.(map[string]any); ok {
					for _, name := range []string{"fileUri", "file_uri"} {
						if uri, ok := object[name].(string); ok {
							before := len(msg.MediaSeeds)
							wire.AddMediaRef(msg, uri)
							if len(msg.MediaSeeds) > before {
								found = true
							}
						}
					}
				}
				if !found {
					wire.AddMediaSeed(msg, wire.CanonicalOpaqueSeed(child))
					wire.MarkMediaUnrecoverable(msg)
				}
			case "videoMetadata":
				wire.AddMediaSeed(msg, wire.CanonicalOpaqueSeed(child))
				wire.MarkMediaUnrecoverable(msg)
			case "inlineData":
				wire.MarkMedia(msg)
			default:
				scanGoogleMediaValue(msg, child)
			}
		}
	}
}

func toolResponseTextRaw(raw jsonkit.RawMessage) string {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return "{}"
	}
	value, err := parseOrderedJSON(trimmed)
	if err != nil {
		return "{}"
	}
	if value.kind == orderedObject && len(value.keys) == 1 && value.keys[0] == "output" && value.values[0].kind == orderedString {
		return value.values[0].str
	}
	return orderedText(value)
}

func googleResponseContentParts(response *GoogleFunctionResponse) []core.ContentPart {
	parts := make([]core.ContentPart, 0, 2)
	if text := toolResponseTextRaw(response.Response); text != "" && text != "{}" {
		parts = append(parts, wire.TextContentPart(text))
	}
	if len(response.raw) > 0 {
		if value, err := parseOrderedJSON(response.raw); err == nil {
			googleResponseImageParts(&parts, value)
		}
	}
	if len(parts) == 0 {
		return nil
	}
	return parts
}

func googleResponseImageParts(parts *[]core.ContentPart, value orderedJSON) {
	switch value.kind {
	case orderedArray:
		for _, child := range value.array {
			googleResponseImageParts(parts, child)
		}
	case orderedObject:
		for i, key := range value.keys {
			child := value.values[i]
			switch key {
			case "inlineData":
				if data, mediaType, ok := googleInlineDataPart(child); ok {
					*parts = append(*parts, wire.ImageContentPartFromBase64(data, mediaType))
					continue
				}
			case "fileData":
				if seed, ok := googleFileDataSeed(child); ok {
					*parts = append(*parts, wire.ImageContentPartFromSeed(seed, ""))
					continue
				}
			}
			googleResponseImageParts(parts, child)
		}
	}
}

func googleInlineDataPart(value orderedJSON) (string, string, bool) {
	if value.kind != orderedObject {
		return "", "", false
	}
	data, mediaType := "", ""
	for i, key := range value.keys {
		child := value.values[i]
		if child.kind != orderedString {
			continue
		}
		switch key {
		case "data":
			data = child.str
		case "mimeType", "mediaType":
			mediaType = child.str
		}
	}
	if data == "" {
		return "", "", false
	}
	return data, mediaType, true
}

func googleFileDataSeed(value orderedJSON) (string, bool) {
	if value.kind != orderedObject {
		return "", false
	}
	for i, key := range value.keys {
		if (key == "fileUri" || key == "file_uri") && value.values[i].kind == orderedString && value.values[i].str != "" {
			return value.values[i].str, true
		}
	}
	return "", false
}

func marshalPartRaw(part GooglePart) jsonkit.RawMessage {
	encoded, err := jsonkit.MarshalNoEscapeHTML(part)
	if err != nil {
		return nil
	}
	return encoded
}

func partsArray(content GoogleContent) []GooglePart {
	if content.PartsRaw != nil {
		return nil
	}
	return content.Parts
}

// GoogleToCore converts google contents to core messages.
func GoogleToCore(body *GoogleRequestBody) GoogleFlat {
	flat := GoogleFlat{Msgs: make([]BiliMessage, 0)}
	if body == nil {
		return flat
	}
	flat.SystemText = GoogleSystemText(body)
	contents := body.Contents
	if body.ContentsRaw != nil {
		contents = nil
	}
	clusters := &clusterCounter{counts: map[string]int{}}
	unmatchedCalls := map[string][]string{}
	msgs := flat.Msgs
	for contentIndex, content := range contents {
		before := len(msgs)
		parts := partsArray(content)
		isModel := content.Role != nil && *content.Role == "model"
		role := core.RoleUser
		if isModel {
			role = core.RoleAssistant
		}
		hadThought := false
		for _, part := range parts {
			if part.isThoughtText() {
				hadThought = true
				break
			}
		}

		for _, part := range parts {
			response := part.FunctionResponse
			if response == nil || response.Name == nil {
				continue
			}
			name := *response.Name
			text := toolResponseTextRaw(response.Response)
			var wireID *string
			if response.ID != nil {
				id := *response.ID
				wireID = &id
			}
			queue := unmatchedCalls[name]
			var paired string
			hasPaired := false
			if wireID != nil {
				if queue != nil {
					for i, candidate := range queue {
						if candidate == *wireID {
							queue = append(queue[:i], queue[i+1:]...)
							break
						}
					}
					unmatchedCalls[name] = queue
				}
			} else if len(queue) > 0 {
				paired = queue[0]
				hasPaired = true
				unmatchedCalls[name] = queue[1:]
			}
			msg := newBiliMessage(core.RoleTool, core.ContentToolResult, text)
			msg.ToolName = &name
			callID := ""
			if wireID != nil {
				callID = *wireID
			} else if hasPaired {
				callID = paired
			}
			msg.ToolCallID = &callID
			msg.RawGoogleParts = []jsonkit.RawMessage{marshalPartRaw(part)}
			noteGoogleResponseMedia(&msg, response)
			msg.ContentParts = googleResponseContentParts(response)
			msg.ID = clusters.next(wire.MessageIdentity(msg))
			if callID == "" {
				callID = msg.ID
			}
			msgs = append(msgs, msg)
		}

		for _, part := range parts {
			if !part.isThoughtText() {
				continue
			}
			text := *part.Text
			msg := newBiliMessage(core.RoleAssistant, core.ContentReasoning, text)
			msg.ID = clusters.next(wire.MessageIdentity(msg))
			msg.RawGoogleParts = []jsonkit.RawMessage{marshalPartRaw(part)}
			if part.ThoughtSignature != nil {
				msg.GoogleThoughtSignature = *part.ThoughtSignature
			}
			msgs = append(msgs, msg)
		}

		rest := make([]GooglePart, 0, len(parts))
		for _, part := range parts {
			if part.FunctionCallPresent || part.FunctionResponsePresent {
				continue
			}
			if part.isThoughtText() {
				continue
			}
			rest = append(rest, part)
		}
		lastTextIndex := -1
		leftover := make([]GooglePart, 0)
		for _, part := range rest {
			if part.Text != nil && !(part.Thought != nil && *part.Thought) {
				if lastTextIndex >= 0 {
					msgs[lastTextIndex].ID = clusters.next(wire.MessageIdentity(msgs[lastTextIndex]))
				}
				text := *part.Text
				msg := newBiliMessage(role, core.ContentText, text)
				msg.RawGoogleParts = []jsonkit.RawMessage{marshalPartRaw(part)}
				if part.ThoughtSignature != nil {
					msg.GoogleThoughtSignature = *part.ThoughtSignature
				}
				noteGooglePartMedia(&msg, part)
				msgs = append(msgs, msg)
				lastTextIndex = len(msgs) - 1
				continue
			}
			if part.InlineData != nil && part.InlineData.MimeType != nil && part.InlineData.Data != nil {
				mimeType := *part.InlineData.MimeType
				data := *part.InlineData.Data
				msg := newBiliMessage(role, core.ContentText, wire.CanonicalImageText)
				msg.ImagePart = true
				msg.ImageMediaType = mimeType
				msg.ImageBase64 = data
				msg.RawGoogleParts = []jsonkit.RawMessage{marshalPartRaw(part)}
				wire.MarkMedia(&msg)
				facts := wire.ImageFactsOfBase64(data)
				if facts.Seed != "" {
					wire.AddMediaSeed(&msg, facts.Seed)
				}
				msg.ImageWidth = facts.Width
				msg.ImageHeight = facts.Height
				msg.ID = clusters.next(wire.MessageIdentity(msg))
				msgs = append(msgs, msg)
				continue
			}
			if lastTextIndex >= 0 {
				msgs[lastTextIndex].RawGoogleParts = append(msgs[lastTextIndex].RawGoogleParts, marshalPartRaw(part))
				noteGooglePartMedia(&msgs[lastTextIndex], part)
			} else {
				leftover = append(leftover, part)
			}
		}
		if lastTextIndex >= 0 {
			msgs[lastTextIndex].ID = clusters.next(wire.MessageIdentity(msgs[lastTextIndex]))
		}
		if len(leftover) > 0 {
			text := joinedPartText(textPartsOf(leftover))
			msg := newBiliMessage(role, core.ContentText, text)
			raws := make([]jsonkit.RawMessage, 0, len(leftover))
			for _, part := range leftover {
				raws = append(raws, marshalPartRaw(part))
			}
			msg.RawGoogleParts = raws
			for _, part := range leftover {
				noteGooglePartMedia(&msg, part)
			}
			msg.ID = clusters.next(wire.MessageIdentity(msg))
			msgs = append(msgs, msg)
		}

		for _, part := range parts {
			call := part.FunctionCall
			if call == nil || call.Name == nil {
				continue
			}
			name := *call.Name
			text := jsonTextRaw(call.Args)
			callID := ""
			if call.ID != nil {
				callID = *call.ID
			}
			msg := newBiliMessage(core.RoleAssistant, core.ContentToolCall, text)
			msg.CanonicalArgs = wire.CanonicalToolArgs(text)
			msg.ToolName = &name
			msg.ToolCallID = &callID
			msg.RawGoogleParts = []jsonkit.RawMessage{marshalPartRaw(part)}
			// A function call split from a thought-bearing model turn keeps
			// the knowledge that thinking existed, so its unit can render an
			// empty thought part if it does not own the thought unit.
			msg.ReasoningPresent = hadThought
			if part.ThoughtSignature != nil {
				msg.GoogleThoughtSignature = *part.ThoughtSignature
			}
			noteGooglePartMedia(&msg, part)
			msg.ID = clusters.next(wire.MessageIdentity(msg))
			callID = msg.ID
			if call.ID != nil {
				callID = *call.ID
				msg.ToolCallID = &callID
			}
			msgs = append(msgs, msg)
			unmatchedCalls[name] = append(unmatchedCalls[name], callID)
		}

		for i := before; i < len(msgs); i++ {
			index := contentIndex
			msgs[i].WireIndex = &index
		}
	}
	flat.Msgs = msgs
	return flat
}

// NormalizeGoogleUserPartOrder moves plain text parts ahead of the first functionResponse part.
func NormalizeGoogleUserPartOrder(parts []GooglePart, model string) []GooglePart {
	if model != "" && strings.Contains(strings.ToLower(model), "claude") {
		return parts
	}
	firstResponse := -1
	for i, part := range parts {
		if part.FunctionResponsePresent {
			firstResponse = i
			break
		}
	}
	if firstResponse < 0 {
		return parts
	}
	movable := func(part GooglePart) bool {
		return part.Text != nil && !(part.Thought != nil && *part.Thought) && part.ThoughtSignature == nil
	}
	hasMovable := false
	for _, part := range parts[firstResponse:] {
		if movable(part) {
			hasMovable = true
			break
		}
	}
	if !hasMovable {
		return parts
	}
	moved := make([]GooglePart, 0, len(parts))
	rest := make([]GooglePart, 0, len(parts))
	for _, part := range parts {
		if movable(part) {
			moved = append(moved, part)
		} else {
			rest = append(rest, part)
		}
	}
	return append(moved, rest...)
}

// CoreToGoogle rebuilds google contents, merging consecutive same-role messages.
func CoreToGoogle(messages []BiliMessage, model string) []GoogleContent {
	out := make([]GoogleContent, 0, len(messages))
	type modelAccumulator struct {
		reasoning []GooglePart
		text      []GooglePart
		calls     []GooglePart
	}
	type userAccumulator struct {
		responses []GooglePart
		content   []GooglePart
	}
	var modelParts *modelAccumulator
	var userParts *userAccumulator
	flushModel := func() {
		if modelParts == nil {
			return
		}
		parts := make([]GooglePart, 0, len(modelParts.reasoning)+len(modelParts.text)+len(modelParts.calls))
		parts = append(parts, modelParts.reasoning...)
		parts = append(parts, modelParts.text...)
		parts = append(parts, modelParts.calls...)
		modelParts = nil
		if len(parts) > 0 {
			out = append(out, GoogleContent{Role: strPtr("model"), Parts: parts, PartsPresent: true})
		}
	}
	flushUser := func() {
		if userParts == nil {
			return
		}
		combined := make([]GooglePart, 0, len(userParts.responses)+len(userParts.content))
		combined = append(combined, userParts.responses...)
		combined = append(combined, userParts.content...)
		parts := NormalizeGoogleUserPartOrder(combined, model)
		userParts = nil
		if len(parts) > 0 {
			out = append(out, GoogleContent{Role: strPtr("user"), Parts: parts, PartsPresent: true})
		}
	}
	for _, message := range messages {
		if message.Role == core.RoleAssistant {
			flushUser()
			if modelParts == nil {
				modelParts = &modelAccumulator{}
			}
			switch message.ContentType {
			case core.ContentReasoning:
				if message.TextBody() == "" && message.ReasoningPresent && len(modelParts.reasoning) > 0 {
					break
				}
				modelParts.reasoning = append(modelParts.reasoning, reasoningPart(message))
			case core.ContentToolCall:
				if message.ACPPrefix != "" {
					prefix := message.ACPPrefix
					modelParts.text = append(modelParts.text, GooglePart{Text: &prefix})
				}
				modelParts.calls = append(modelParts.calls, toolCallPart(message))
			default:
				if message.ACPPrefix != "" {
					prefix := message.ACPPrefix
					modelParts.text = append(modelParts.text, GooglePart{Text: &prefix})
				}
				modelParts.text = append(modelParts.text, contentParts(message)...)
			}
			continue
		}
		flushModel()
		if userParts == nil {
			userParts = &userAccumulator{}
		}
		if message.Role == core.RoleTool || message.ContentType == core.ContentToolResult {
			if message.ACPPrefix != "" {
				prefix := message.ACPPrefix
				userParts.responses = append(userParts.responses, GooglePart{Text: &prefix})
			}
			userParts.responses = append(userParts.responses, toolResultParts(message)...)
		} else {
			if message.ACPPrefix != "" {
				prefix := message.ACPPrefix
				userParts.content = append(userParts.content, GooglePart{Text: &prefix})
			}
			userParts.content = append(userParts.content, contentParts(message)...)
		}
	}
	flushModel()
	flushUser()
	return out
}

func googleSignature(message BiliMessage) *string {
	if message.GoogleThoughtSignature == "" {
		return nil
	}
	signature := message.GoogleThoughtSignature
	return &signature
}

func reasoningPart(message BiliMessage) GooglePart {
	text := message.TextOrEmpty()
	raw := rawParts(message)
	if len(raw) > 0 {
		head := raw[0]
		head.Text = &text
		head.Thought = boolPtr(true)
		head.raw = nil
		return head
	}
	return GooglePart{Text: &text, Thought: boolPtr(true), ThoughtSignature: googleSignature(message)}
}

func toolCallPart(message BiliMessage) GooglePart {
	raw := rawParts(message)
	if len(raw) > 0 && raw[0].FunctionCall != nil {
		return raw[0]
	}
	name := "unknown"
	if message.ToolName != nil {
		name = *message.ToolName
	}
	call := &GoogleFunctionCall{Name: &name, Args: jsonValue(message.TextBody())}
	if message.ToolCallID != nil && *message.ToolCallID != "" {
		call.ID = message.ToolCallID
	}
	return GooglePart{FunctionCall: call, FunctionCallPresent: true, ThoughtSignature: googleSignature(message)}
}

func toolResultParts(message BiliMessage) []GooglePart {
	raw := rawParts(message)
	if len(raw) > 0 {
		allResponses := true
		for _, part := range raw {
			if part.FunctionResponse == nil {
				allResponses = false
				break
			}
		}
		if allResponses {
			return raw
		}
	}
	name := "unknown"
	if message.ToolName != nil {
		name = *message.ToolName
	}
	response := &GoogleFunctionResponse{Name: &name, Response: jsonValue(message.TextOrEmpty())}
	if message.ToolCallID != nil && *message.ToolCallID != "" {
		response.ID = message.ToolCallID
	}
	return []GooglePart{{FunctionResponse: response, FunctionResponsePresent: true}}
}

func contentParts(message BiliMessage) []GooglePart {
	text := message.TextOrEmpty()
	raw := rawParts(message)
	wantsText := text != "" && text != wire.CanonicalImageText && !message.ImagePart
	if len(raw) == 0 {
		parts := make([]GooglePart, 0, 2)
		if wantsText {
			parts = append(parts, GooglePart{Text: &text, ThoughtSignature: googleSignature(message)})
		}
		if message.ImageBase64 != "" && message.ImageMediaType != "" {
			mimeType := message.ImageMediaType
			data := message.ImageBase64
			parts = append(parts, GooglePart{InlineData: &GoogleInlineData{MimeType: &mimeType, Data: &data}})
		}
		return parts
	}
	rawTexts := textPartsOf(raw)
	if joinedPartText(rawTexts) == text {
		return raw
	}
	parts := make([]GooglePart, 0, len(raw)+1)
	if wantsText {
		parts = append(parts, GooglePart{Text: &text, ThoughtSignature: googleSignature(message)})
	}
	for _, part := range raw {
		if part.Text != nil && !(part.Thought != nil && *part.Thought) {
			continue
		}
		parts = append(parts, part)
	}
	return parts
}

// InjectGoogleSystem prepends system text to a user head content or as a new user content.
func InjectGoogleSystem(contents []GoogleContent, parts []string) []GoogleContent {
	if len(parts) == 0 {
		return contents
	}
	extra := strings.Join(parts, "\n\n")
	if len(contents) > 0 {
		head := contents[0]
		if head.Role != nil && *head.Role == "user" {
			combined := make([]GooglePart, 0, len(head.Parts)+1)
			combined = append(combined, GooglePart{Text: &extra})
			combined = append(combined, head.Parts...)
			head.raw = nil
			head.Parts = combined
			head.PartsPresent = true
			head.PartsRaw = nil
			out := make([]GoogleContent, 0, len(contents))
			out = append(out, head)
			out = append(out, contents[1:]...)
			return out
		}
	}
	userContent := GoogleContent{Role: strPtr("user"), Parts: []GooglePart{{Text: &extra}}, PartsPresent: true}
	out := make([]GoogleContent, 0, len(contents)+1)
	out = append(out, userContent)
	out = append(out, contents...)
	return out
}

func jsonValue(text string) jsonkit.RawMessage {
	if text == "" {
		return jsonkit.RawMessage("{}")
	}
	value, err := parseOrderedJSON([]byte(text))
	if err != nil {
		encoded, encodeErr := jsonkit.MarshalNoEscapeHTML(map[string]interface{}{"output": text})
		if encodeErr != nil {
			return jsonkit.RawMessage("{}")
		}
		return encoded
	}
	if value.kind == orderedNull {
		return jsonkit.RawMessage("{}")
	}
	return jsonkit.RawMessage(orderedText(value))
}

func newBiliMessage(role core.MessageRole, contentType core.MessageContentType, text string) BiliMessage {
	t := text
	return BiliMessage{Role: role, ContentType: contentType, Text: &t}
}

type clusterCounter struct {
	counts map[string]int
}

func (c *clusterCounter) next(baseID string) string {
	if c.counts == nil {
		c.counts = map[string]int{}
	}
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
