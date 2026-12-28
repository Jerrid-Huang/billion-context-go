package anthropic

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"fmt"
	"hash"

	"billioncontext/internal/identity"
	"billioncontext/internal/pipeline"
)

// Stage 2 of the Anthropic parse: the part/hash stream. State is role, type and
// a running text hasher; raw fragments remain references into the body.

type anthHashSegment struct {
	hash [32]byte
}

type anthHashedCall struct {
	tool *pipeline.ToolCall
	hash [32]byte
}

type anthHashedResult struct {
	id string
}

type anthHashedMessage struct {
	role     string
	typ      pipeline.MessageType
	parts    []pipeline.ContentPart
	segments []anthHashSegment
	images   int
	call     *anthHashedCall
	result   *anthHashedResult
	// noMergePrev blocks merging this message into the previous same-role
	// message when its source message contains reasoning.
	noMergePrev bool
}

type anthHasher struct {
	blocks  []*anthHashedMessage
	active  bool
	role    string
	typ     pipeline.MessageType
	hasher  hash.Hash
	owner   *anthHashedMessage
	scratch []byte
	sumBuf  [32]byte
}

func (h *anthHasher) flush() {
	if !h.active {
		return
	}
	var sum [32]byte
	copy(sum[:], h.hasher.Sum(h.sumBuf[:0]))
	if h.owner != nil {
		h.owner.segments = append(h.owner.segments, anthHashSegment{hash: sum})
	}
	h.active = false
	h.owner = nil
	h.role = ""
	h.typ = ""
}

// beginText starts (or continues) the running text segment for role/typ.
func (h *anthHasher) beginText(owner *anthHashedMessage, role string, typ pipeline.MessageType) {
	if !h.active || h.role != role || h.typ != typ {
		h.flush()
		h.active = true
		h.role = role
		h.typ = typ
		if h.hasher == nil {
			h.hasher = sha256.New()
		} else {
			h.hasher.Reset()
		}
		h.owner = owner
	}
}

// addTextToken validates and hashes one JSON string text token without
// decoding it into a Go string when it is a plain, escape-free UTF-8 string.
// strip drops real LF/CR bytes and suppresses segments whose stripped text is
// empty, mirroring anthTextValue's strip mode.
func (h *anthHasher) addTextToken(owner *anthHashedMessage, role string, typ pipeline.MessageType, token []byte, strip bool) error {
	if trimmedFirst(token) != '"' {
		return errors.New("anthropic: text must be a JSON string")
	}
	trimmed := bytes.TrimSpace(token)
	if inner, ok := anthSimpleStringInner(trimmed); ok {
		if strip {
			started := false
			start := 0
			for i, c := range inner {
				if c != '\r' && c != '\n' {
					continue
				}
				if i > start {
					if !started {
						h.beginText(owner, role, typ)
						started = true
					}
					_, _ = h.hasher.Write(inner[start:i])
				}
				start = i + 1
			}
			if start < len(inner) {
				if !started {
					h.beginText(owner, role, typ)
				}
				_, _ = h.hasher.Write(inner[start:])
			}
			return nil
		}
		h.beginText(owner, role, typ)
		if len(inner) > 0 {
			_, _ = h.hasher.Write(inner)
		}
		return nil
	}
	// Escape-heavy text streams decoded chunks directly into the running
	// hasher. Fall back to anthTextValue only for malformed/unsupported tokens
	// so the canonical error text stays unchanged.
	started := false
	write := func(b []byte) {
		if !started {
			h.beginText(owner, role, typ)
			started = true
		}
		_, _ = h.hasher.Write(b)
	}
	if _, scratch, ok := identity.StreamDecodeStringToken(trimmed, strip, write, h.scratch[:0]); ok {
		h.scratch = scratch
		if !started && !strip {
			h.beginText(owner, role, typ)
		}
		return nil
	}
	text, drop, err := anthTextValue(token, strip)
	if err != nil {
		return err
	}
	if drop {
		return nil
	}
	h.beginText(owner, role, typ)
	if len(text) > 0 {
		_, _ = h.hasher.Write([]byte(text))
	}
	return nil
}

func hashAnthropic(located []anthLocatedMessage) ([]*anthHashedMessage, error) {
	totalParts := 0
	for i := range located {
		totalParts += len(located[i].parts)
	}
	h := &anthHasher{blocks: make([]*anthHashedMessage, 0, totalParts)}
	for _, msg := range located {
		var firstMessageBlock *anthHashedMessage
		sawReasoning := false
		for _, part := range msg.parts {
			first := trimmedFirst(part.raw)
			if first == '"' {
				if part.objectRequired {
					return nil, errors.New("anthropic: content block must be an object")
				}
				block := &anthHashedMessage{
					role:  msg.role,
					typ:   pipeline.MessageTypeMessage,
					parts: []pipeline.ContentPart{{Raw: part.raw, Kind: pipeline.ContentKindString}},
				}
				if firstMessageBlock == nil {
					firstMessageBlock = block
				}
				h.blocks = append(h.blocks, block)
				if err := h.addTextToken(block, msg.role, pipeline.MessageTypeMessage, part.raw, true); err != nil {
					return nil, err
				}
				continue
			}
			if first != '{' {
				return nil, errors.New("anthropic: content block must be an object")
			}
			fields, err := anthScanBlockFields(part.raw)
			if err != nil {
				return nil, fmt.Errorf("anthropic: invalid content block: %w", err)
			}
			typ, err := anthBlockType(&fields)
			if err != nil {
				return nil, err
			}
			switch typ {
			case "text":
				if fields.text == nil {
					return nil, errors.New("anthropic: text block missing text")
				}
				doc := &anthHashedMessage{
					role:  msg.role,
					typ:   pipeline.MessageTypeMessage,
					parts: []pipeline.ContentPart{{Raw: part.raw, Kind: pipeline.ContentKindObject}},
				}
				if firstMessageBlock == nil {
					firstMessageBlock = doc
				}
				h.blocks = append(h.blocks, doc)
				if err := h.addTextToken(doc, msg.role, pipeline.MessageTypeMessage, fields.text, true); err != nil {
					return nil, err
				}
			case "image":
				hash, err := anthImageBlockHash(&fields)
				if err != nil {
					return nil, err
				}
				h.flush()
				doc := &anthHashedMessage{
					role:     msg.role,
					typ:      pipeline.MessageTypeMessage,
					parts:    []pipeline.ContentPart{{Raw: part.raw, Kind: pipeline.ContentKindObject}},
					segments: []anthHashSegment{{hash: hash}},
					images:   1,
				}
				if firstMessageBlock == nil {
					firstMessageBlock = doc
				}
				h.blocks = append(h.blocks, doc)
			case "thinking", "redacted_thinking":
				h.flush()
				sawReasoning = true
				h.blocks = append(h.blocks, &anthHashedMessage{
					role:  msg.role,
					typ:   pipeline.MessageTypeReasoning,
					parts: []pipeline.ContentPart{{Raw: part.raw, Kind: pipeline.ContentKindObject}},
				})
			case "tool_use":
				h.flush()
				call, callHash, err := anthParseToolUse(part.raw, &fields)
				if err != nil {
					return nil, err
				}
				h.blocks = append(h.blocks, &anthHashedMessage{
					role: msg.role,
					typ:  pipeline.MessageTypeToolCall,
					call: &anthHashedCall{tool: call, hash: callHash},
				})
				h.flush()
			case "tool_result":
				h.flush()
				result, err := anthParseToolResult(&fields)
				if err != nil {
					return nil, err
				}
				block := &anthHashedMessage{
					role:   "assistant",
					typ:    pipeline.MessageTypeToolCall,
					parts:  []pipeline.ContentPart{{Raw: part.raw, Kind: pipeline.ContentKindObject}},
					result: &anthHashedResult{id: result.id},
				}
				h.blocks = append(h.blocks, block)
				for _, rp := range result.parts {
					if err := h.hashResultPart(block, rp); err != nil {
						return nil, err
					}
				}
				h.flush()
			default:
				return nil, fmt.Errorf("anthropic: unsupported content block type %q", typ)
			}
		}
		if sawReasoning && firstMessageBlock != nil {
			firstMessageBlock.noMergePrev = true
		}
	}
	h.flush()
	return h.blocks, nil
}

func anthTextValue(raw []byte, strip bool) (string, bool, error) {
	if trimmedFirst(raw) != '"' {
		return "", false, errors.New("anthropic: text must be a JSON string")
	}
	decoded, err := anthDecodeStringToken(raw)
	if err != nil {
		return "", false, fmt.Errorf("anthropic: invalid text: %w", err)
	}
	if !strip {
		return decoded, false, nil
	}
	stripped := identity.StripLFCR(decoded)
	if stripped == "" {
		return "", true, nil
	}
	return stripped, false, nil
}

// --- Full content-block field scan without per-block allocations ---

type anthImageSourceFields struct {
	typ  []byte
	data []byte
	url  []byte
}

// anthBlockFields holds the last-wins raw value spans of every field the hash
// stage reads from one content block. Object-valued source and array-valued
// content (tool_result) are scanned in the same pass so hash never rescans
// block JSON.
type anthBlockFields struct {
	typ          []byte
	text         []byte
	source       []byte
	id           []byte
	name         []byte
	input        []byte
	toolUseID    []byte
	content      []byte
	contentItems [][]byte
	sourceFields anthImageSourceFields
}

// anthScanBlockFields scans one block object once. JSON errors match
// rawjson.ObjectFields, which the old hash stage used here.
func anthScanBlockFields(raw []byte) (anthBlockFields, error) {
	var fields anthBlockFields
	i := anthSkipSpace(raw, 0)
	if i >= len(raw) || raw[i] != '{' {
		return fields, errors.New("rawjson: not an object")
	}
	i++
	i = anthSkipSpace(raw, i)
	if i < len(raw) && raw[i] == '}' {
		if anthSkipSpace(raw, i+1) != len(raw) {
			return fields, errors.New("rawjson: trailing data")
		}
		return fields, nil
	}
	for {
		i = anthSkipSpace(raw, i)
		if i >= len(raw) || raw[i] != '"' {
			return fields, errors.New("rawjson: expected key")
		}
		keyStart := i
		keyEnd, err := anthScanString(raw, i)
		if err != nil {
			return fields, err
		}
		id := anthMatchBlockFieldKind(raw[keyStart:keyEnd])
		i = anthSkipSpace(raw, keyEnd)
		if i >= len(raw) || raw[i] != ':' {
			return fields, errors.New("rawjson: expected colon")
		}
		valueStart := anthSkipSpace(raw, i+1)
		var valueEnd int
		switch id {
		case anthBlockFieldSource:
			if valueStart < len(raw) && raw[valueStart] == '{' {
				var sf anthImageSourceFields
				valueEnd, sf, err = anthScanImageSourceFields(raw, valueStart)
				if err != nil {
					return fields, err
				}
				fields.source = raw[valueStart:valueEnd]
				fields.sourceFields = sf
			} else {
				valueEnd, err = anthScanValue(raw, valueStart)
				if err != nil {
					return fields, err
				}
				fields.source = raw[valueStart:valueEnd]
				fields.sourceFields = anthImageSourceFields{}
			}
		case anthBlockFieldContent:
			if valueStart < len(raw) && raw[valueStart] == '[' {
				var items [][]byte
				valueEnd, items, err = anthScanArrayItems(raw, valueStart)
				if err != nil {
					return fields, err
				}
				fields.content = raw[valueStart:valueEnd]
				fields.contentItems = items
			} else {
				valueEnd, err = anthScanValue(raw, valueStart)
				if err != nil {
					return fields, err
				}
				fields.content = raw[valueStart:valueEnd]
				fields.contentItems = nil
			}
		default:
			valueEnd, err = anthScanValue(raw, valueStart)
			if err != nil {
				return fields, err
			}
			value := raw[valueStart:valueEnd]
			switch id {
			case anthBlockFieldType:
				fields.typ = value
			case anthBlockFieldText:
				fields.text = value
			case anthBlockFieldID:
				fields.id = value
			case anthBlockFieldName:
				fields.name = value
			case anthBlockFieldInput:
				fields.input = value
			case anthBlockFieldToolUseID:
				fields.toolUseID = value
			}
		}
		i = anthSkipSpace(raw, valueEnd)
		if i >= len(raw) {
			return fields, errors.New("rawjson: unterminated object")
		}
		if raw[i] == ',' {
			i++
			continue
		}
		if raw[i] == '}' {
			i++
			if anthSkipSpace(raw, i) != len(raw) {
				return fields, errors.New("rawjson: trailing data")
			}
			return fields, nil
		}
		return fields, errors.New("rawjson: bad object")
	}
}

// anthScanImageSourceFields scans a source object, capturing the last-wins
// type/data/url spans. It follows rawjson.scanValue's nested object errors.
func anthScanImageSourceFields(raw []byte, i int) (int, anthImageSourceFields, error) {
	var fields anthImageSourceFields
	i++ // '{'
	i = anthSkipSpace(raw, i)
	if i < len(raw) && raw[i] == '}' {
		return i + 1, fields, nil
	}
	for {
		i = anthSkipSpace(raw, i)
		keyStart := i
		keyEnd, err := anthScanString(raw, i)
		if err != nil {
			return 0, fields, err
		}
		id := anthImageSourceFieldKind(raw[keyStart:keyEnd])
		i = anthSkipSpace(raw, keyEnd)
		if i >= len(raw) || raw[i] != ':' {
			return 0, fields, errors.New("rawjson: missing colon")
		}
		valueStart := anthSkipSpace(raw, i+1)
		valueEnd, err := anthScanValue(raw, valueStart)
		if err != nil {
			return 0, fields, err
		}
		value := raw[valueStart:valueEnd]
		switch id {
		case anthSourceFieldType:
			fields.typ = value
		case anthSourceFieldData:
			fields.data = value
		case anthSourceFieldURL:
			fields.url = value
		}
		i = anthSkipSpace(raw, valueEnd)
		if i >= len(raw) {
			return 0, fields, errors.New("rawjson: unterminated object")
		}
		if raw[i] == ',' {
			i++
			continue
		}
		if raw[i] == '}' {
			return i + 1, fields, nil
		}
		return 0, fields, errors.New("rawjson: bad object")
	}
}

// anthScanArrayItems mimics rawjson.scanValue's array branch and returns each
// element's raw span (without leading whitespace), matching ArrayItems item
// boundaries. It deliberately does not check for trailing data.
func anthScanArrayItems(raw []byte, i int) (int, [][]byte, error) {
	i++ // '['
	i = anthSkipSpace(raw, i)
	if i < len(raw) && raw[i] == ']' {
		return i + 1, [][]byte{}, nil
	}
	out := make([][]byte, 0, 4)
	for {
		i = anthSkipSpace(raw, i)
		start := i
		end, err := anthScanValue(raw, i)
		if err != nil {
			return 0, nil, err
		}
		out = append(out, raw[start:end])
		i = anthSkipSpace(raw, end)
		if i >= len(raw) {
			return 0, nil, errors.New("rawjson: unterminated array")
		}
		if raw[i] == ',' {
			i++
			continue
		}
		if raw[i] == ']' {
			return i + 1, out, nil
		}
		return 0, nil, errors.New("rawjson: bad array")
	}
}

func anthBlockType(fields *anthBlockFields) (string, error) {
	if fields.typ == nil {
		return "", errors.New("anthropic: content block missing type")
	}
	switch {
	case anthTokenIs(fields.typ, "text"):
		return "text", nil
	case anthTokenIs(fields.typ, "image"):
		return "image", nil
	case anthTokenIs(fields.typ, "thinking"):
		return "thinking", nil
	case anthTokenIs(fields.typ, "redacted_thinking"):
		return "redacted_thinking", nil
	case anthTokenIs(fields.typ, "tool_use"):
		return "tool_use", nil
	case anthTokenIs(fields.typ, "tool_result"):
		return "tool_result", nil
	}
	typ, err := anthDecodeStringToken(fields.typ)
	if err != nil {
		return "", fmt.Errorf("anthropic: invalid content block type: %w", err)
	}
	return typ, nil
}

func anthImageBlockHash(fields *anthBlockFields) ([32]byte, error) {
	if fields.source == nil {
		return [32]byte{}, errors.New("anthropic: image block missing source")
	}
	if trimmedFirst(fields.source) != '{' {
		return [32]byte{}, fmt.Errorf("anthropic: invalid image source: %w", errors.New("rawjson: not an object"))
	}
	source := &fields.sourceFields
	if source.typ == nil {
		return [32]byte{}, errors.New("anthropic: image source missing type")
	}
	sourceType, err := anthSourceType(source.typ)
	if err != nil {
		return [32]byte{}, fmt.Errorf("anthropic: invalid image source type: %w", err)
	}
	switch sourceType {
	case "base64":
		if source.data == nil {
			return [32]byte{}, errors.New("anthropic: base64 image source missing data")
		}
		data, err := anthDecodeStringToken(source.data)
		if err != nil {
			return [32]byte{}, fmt.Errorf("anthropic: invalid base64 image data: %w", err)
		}
		return identity.Base64ImageHash(data)
	case "url":
		if source.url == nil {
			return [32]byte{}, errors.New("anthropic: url image source missing url")
		}
		urlStr, err := anthDecodeStringToken(source.url)
		if err != nil {
			return [32]byte{}, fmt.Errorf("anthropic: invalid image url: %w", err)
		}
		return identity.ImageURLHash(urlStr)
	default:
		return [32]byte{}, fmt.Errorf("anthropic: unsupported image source type %q", sourceType)
	}
}

func anthSourceType(raw []byte) (string, error) {
	switch {
	case anthTokenIs(raw, "base64"):
		return "base64", nil
	case anthTokenIs(raw, "url"):
		return "url", nil
	}
	return anthDecodeStringToken(raw)
}

func anthParseToolUse(raw []byte, fields *anthBlockFields) (*pipeline.ToolCall, [32]byte, error) {
	if fields.id == nil {
		return nil, [32]byte{}, errors.New("anthropic: tool_use missing id")
	}
	id, err := anthDecodeStringToken(fields.id)
	if err != nil {
		return nil, [32]byte{}, fmt.Errorf("anthropic: invalid tool_use id: %w", err)
	}
	if fields.name == nil {
		return nil, [32]byte{}, errors.New("anthropic: tool_use missing name")
	}
	name, err := anthDecodeStringToken(fields.name)
	if err != nil {
		return nil, [32]byte{}, fmt.Errorf("anthropic: invalid tool_use name: %w", err)
	}
	if fields.input == nil {
		return nil, [32]byte{}, fmt.Errorf("anthropic: tool_use %q missing input", id)
	}
	if trimmedFirst(fields.input) != '{' {
		return nil, [32]byte{}, fmt.Errorf("anthropic: tool_use %q input must be an object", id)
	}
	argsHash, err := identity.ToolArgsHash(fields.input)
	if err != nil {
		return nil, [32]byte{}, fmt.Errorf("anthropic: tool_use %q invalid input: %w", id, err)
	}
	return &pipeline.ToolCall{Raw: raw, Kind: "tool_use", ID: id, Name: name}, identity.ToolCallHash(name, argsHash), nil
}

type anthResult struct {
	id    string
	parts []anthLocatedPart
}

func anthParseToolResult(fields *anthBlockFields) (anthResult, error) {
	if fields.toolUseID == nil {
		return anthResult{}, errors.New("anthropic: tool_result missing tool_use_id")
	}
	id, err := anthDecodeStringToken(fields.toolUseID)
	if err != nil {
		return anthResult{}, fmt.Errorf("anthropic: invalid tool_result tool_use_id: %w", err)
	}
	result := anthResult{id: id}
	contentRaw := fields.content
	if contentRaw == nil {
		return result, nil
	}
	switch trimmedFirst(contentRaw) {
	case 0:
		return result, nil
	case 'n':
		if bytes.Equal(bytes.TrimSpace(contentRaw), []byte("null")) {
			return result, nil
		}
		return anthResult{}, errors.New("anthropic: invalid tool_result content")
	case '"':
		result.parts = []anthLocatedPart{{raw: contentRaw}}
		return result, nil
	case '[':
		if n := len(fields.contentItems); n > 0 {
			result.parts = make([]anthLocatedPart, 0, n)
		}
		for _, itemRaw := range fields.contentItems {
			if trimmedFirst(itemRaw) != '{' {
				return anthResult{}, errors.New("anthropic: tool_result content block must be an object")
			}
			result.parts = append(result.parts, anthLocatedPart{raw: itemRaw, objectRequired: true})
		}
		return result, nil
	default:
		return anthResult{}, errors.New("anthropic: tool_result content must be a string or block array")
	}
}

func (h *anthHasher) hashResultPart(block *anthHashedMessage, part anthLocatedPart) error {
	first := trimmedFirst(part.raw)
	if first == '"' {
		if part.objectRequired {
			return errors.New("anthropic: tool_result content block must be an object")
		}
		return h.addTextToken(block, "assistant", pipeline.MessageTypeToolCall, part.raw, false)
	}
	if first != '{' {
		return errors.New("anthropic: tool_result content block must be an object")
	}
	fields, err := anthScanBlockFields(part.raw)
	if err != nil {
		return fmt.Errorf("anthropic: invalid tool_result content block: %w", err)
	}
	typ, err := anthBlockType(&fields)
	if err != nil {
		return err
	}
	switch typ {
	case "text":
		if fields.text == nil {
			return errors.New("anthropic: text block missing text")
		}
		return h.addTextToken(block, "assistant", pipeline.MessageTypeToolCall, fields.text, false)
	case "image":
		hash, err := anthImageBlockHash(&fields)
		if err != nil {
			return err
		}
		h.flush()
		block.segments = append(block.segments, anthHashSegment{hash: hash})
		block.images++
		return nil
	default:
		return fmt.Errorf("anthropic: unsupported tool_result content block type %q", typ)
	}
}

type anthBlockFieldKind uint8

const (
	anthBlockFieldOther anthBlockFieldKind = iota
	anthBlockFieldType
	anthBlockFieldText
	anthBlockFieldSource
	anthBlockFieldID
	anthBlockFieldName
	anthBlockFieldInput
	anthBlockFieldToolUseID
	anthBlockFieldContent
)

func anthMatchBlockFieldKind(raw []byte) anthBlockFieldKind {
	if len(raw) >= 2 {
		inner := raw[1 : len(raw)-1]
		switch len(inner) {
		case 2:
			if anthBytesEqualString(inner, "id") {
				return anthBlockFieldID
			}
		case 4:
			if anthBytesEqualString(inner, "type") {
				return anthBlockFieldType
			}
			if anthBytesEqualString(inner, "text") {
				return anthBlockFieldText
			}
			if anthBytesEqualString(inner, "name") {
				return anthBlockFieldName
			}
		case 5:
			if anthBytesEqualString(inner, "input") {
				return anthBlockFieldInput
			}
		case 6:
			if anthBytesEqualString(inner, "source") {
				return anthBlockFieldSource
			}
		case 7:
			if anthBytesEqualString(inner, "content") {
				return anthBlockFieldContent
			}
		case 11:
			if anthBytesEqualString(inner, "tool_use_id") {
				return anthBlockFieldToolUseID
			}
		}
	}
	if bytes.IndexByte(raw, '\\') >= 0 {
		if decoded, err := anthDecodeStringToken(raw); err == nil {
			switch decoded {
			case "type":
				return anthBlockFieldType
			case "text":
				return anthBlockFieldText
			case "source":
				return anthBlockFieldSource
			case "id":
				return anthBlockFieldID
			case "name":
				return anthBlockFieldName
			case "input":
				return anthBlockFieldInput
			case "tool_use_id":
				return anthBlockFieldToolUseID
			case "content":
				return anthBlockFieldContent
			}
		}
	}
	return anthBlockFieldOther
}

type anthSourceFieldID uint8

const (
	anthSourceFieldOther anthSourceFieldID = iota
	anthSourceFieldType
	anthSourceFieldData
	anthSourceFieldURL
)

func anthImageSourceFieldKind(raw []byte) anthSourceFieldID {
	if len(raw) >= 2 {
		inner := raw[1 : len(raw)-1]
		switch len(inner) {
		case 3:
			if anthBytesEqualString(inner, "url") {
				return anthSourceFieldURL
			}
		case 4:
			if anthBytesEqualString(inner, "type") {
				return anthSourceFieldType
			}
			if anthBytesEqualString(inner, "data") {
				return anthSourceFieldData
			}
		}
	}
	if bytes.IndexByte(raw, '\\') >= 0 {
		if decoded, err := anthDecodeStringToken(raw); err == nil {
			switch decoded {
			case "type":
				return anthSourceFieldType
			case "data":
				return anthSourceFieldData
			case "url":
				return anthSourceFieldURL
			}
		}
	}
	return anthSourceFieldOther
}
