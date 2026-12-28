package openai

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"fmt"
	"hash"
	"unicode/utf16"
	"unicode/utf8"

	"billioncontext/internal/identity"
	"billioncontext/internal/pipeline"
	"billioncontext/internal/pipeline/rawjson"
)

// Stage 2 of the OpenAI parse: the part/hash stream. Its only cross-part state
// is role, type and a running text hasher; raw fragments stay references into
// the original body.

type hashSegment struct {
	hash   [32]byte
	hashed bool
}

type hashedCall struct {
	tool *pipeline.ToolCall
	hash [32]byte
}

type hashedResult struct {
	id     string
	name   string
	legacy bool
}

type hashedMessage struct {
	role     string
	typ      pipeline.MessageType
	parts    []pipeline.ContentPart
	segments []hashSegment
	images   int
	call     *hashedCall
	result   *hashedResult
}

type openAIHasher struct {
	blocks []*hashedMessage

	active bool
	role   string
	typ    pipeline.MessageType
	hasher hash.Hash
	owner  *hashedMessage

	sumBuf      [32]byte
	toolArgsBuf []byte
	toolHashBuf []byte
	textBuf     []byte
}

func (h *openAIHasher) flush() {
	if !h.active {
		return
	}
	var sum [32]byte
	copy(sum[:], h.hasher.Sum(h.sumBuf[:0]))
	if h.owner != nil {
		h.owner.segments = append(h.owner.segments, hashSegment{hash: sum, hashed: true})
	}
	h.active = false
	h.owner = nil
	h.role = ""
	h.typ = ""
}

func (h *openAIHasher) begin(owner *hashedMessage, role string, typ pipeline.MessageType) {
	if !h.active || h.role != role || h.typ != typ {
		h.flush()
		h.active = true
		h.role = role
		h.typ = typ
		h.owner = owner
		if h.hasher == nil {
			h.hasher = sha256.New()
		} else {
			h.hasher.Reset()
		}
	}
}

func (h *openAIHasher) addText(owner *hashedMessage, role string, typ pipeline.MessageType, text string) {
	h.begin(owner, role, typ)
	_, _ = h.hasher.Write([]byte(text))
}

// hashTextPart hashes a bare JSON string content part directly from its raw
// token. It reports false when the token needs the full classifier (which
// also produces the canonical error for malformed input).
func (h *openAIHasher) hashTextPart(block *hashedMessage, role string, typ pipeline.MessageType, raw []byte, stripText bool) bool {
	started := false
	write := func(b []byte) {
		if !started {
			h.begin(block, role, typ)
			started = true
		}
		_, _ = h.hasher.Write(b)
	}
	_, scratch, ok := identity.StreamDecodeStringToken(raw, stripText, write, h.textBuf[:0])
	if ok {
		h.textBuf = scratch
		if !started && !stripText {
			h.begin(block, role, typ)
		}
		return true
	}
	decoded, ok := appendDecodedTextToken(h.textBuf[:0], raw, stripText)
	if !ok {
		return false
	}
	if stripText && len(decoded) == 0 {
		return true
	}
	h.textBuf = decoded
	h.begin(block, role, typ)
	_, _ = h.hasher.Write(decoded)
	return true
}

func (h *openAIHasher) hashParts(block *hashedMessage, role string, typ pipeline.MessageType, parts []locatedPart, stripText bool) error {
	for _, part := range parts {
		if !part.objectRequired && h.hashTextPart(block, role, typ, part.raw, stripText) {
			continue
		}
		info, err := classifyOpenAIPart(part.raw, stripText, part.objectRequired)
		if err != nil {
			return err
		}
		if info.isText {
			if info.token != nil {
				if !h.hashTextPart(block, role, typ, info.token, stripText) {
					text, err := identity.DecodeStringToken(bytes.TrimSpace(info.token))
					if err != nil {
						return fmt.Errorf("openai: invalid text content: %w", err)
					}
					if stripText {
						text = identity.StripLFCR(text)
						if text == "" {
							continue
						}
					}
					h.begin(block, role, typ)
					_, _ = h.hasher.Write([]byte(text))
				}
				continue
			}
			if info.drop {
				continue
			}
			h.addText(block, role, typ, info.text)
			continue
		}
		h.flush()
		block.segments = append(block.segments, hashSegment{hash: info.hash, hashed: true})
		block.images += info.images
	}
	return nil
}

func hashOpenAI(located []locatedMessage) ([]*hashedMessage, error) {
	blockCount := 0
	callCount := 0
	resultCount := 0
	for i := range located {
		msg := &located[i]
		if msg.hasReasoning {
			blockCount++
		}
		if msg.result != nil {
			blockCount++
			resultCount++
		}
		if msg.hasContentField || len(msg.parts) > 0 {
			blockCount++
		}
		blockCount += len(msg.toolCalls)
		callCount += len(msg.toolCalls)
	}
	blockArena := make([]hashedMessage, blockCount)
	callArena := make([]hashedCall, callCount)
	resultArena := make([]hashedResult, resultCount)
	h := &openAIHasher{blocks: make([]*hashedMessage, 0, blockCount)}
	blockNext, callNext, resultNext := 0, 0, 0
	for _, msg := range located {
		if msg.hasReasoning {
			h.flush()
			block := &blockArena[blockNext]
			blockNext++
			block.role = msg.role
			block.typ = pipeline.MessageTypeReasoning
			block.parts = []pipeline.ContentPart{{Raw: msg.reasoningFieldRaw, Kind: pipeline.ContentKindField}}
			h.blocks = append(h.blocks, block)
		}
		if msg.result != nil {
			h.flush()
			block := &blockArena[blockNext]
			blockNext++
			block.role = "assistant"
			block.typ = pipeline.MessageTypeToolCall
			result := &resultArena[resultNext]
			resultNext++
			result.id = msg.result.id
			result.name = msg.result.name
			result.legacy = msg.result.legacy
			block.parts = []pipeline.ContentPart{{Raw: msg.result.raw, Kind: pipeline.ContentKindObject}}
			block.result = result
			h.blocks = append(h.blocks, block)
			if err := h.hashParts(block, "assistant", pipeline.MessageTypeToolCall, msg.result.parts, false); err != nil {
				return nil, err
			}
		}
		if msg.hasContentField || len(msg.parts) > 0 {
			block := &blockArena[blockNext]
			blockNext++
			block.role = msg.role
			block.typ = pipeline.MessageTypeMessage
			block.parts = []pipeline.ContentPart{{Raw: msg.contentFieldRaw, Kind: pipeline.ContentKindField}}
			h.blocks = append(h.blocks, block)
			if err := h.hashParts(block, msg.role, pipeline.MessageTypeMessage, msg.parts, true); err != nil {
				return nil, err
			}
		}
		for _, call := range msg.toolCalls {
			h.flush()
			tool, callHash, err := parseOpenAIToolCallFragment(call.raw, call.value, call.legacy, &h.toolArgsBuf, &h.toolHashBuf)
			if err != nil {
				return nil, err
			}
			block := &blockArena[blockNext]
			blockNext++
			block.role = "assistant"
			block.typ = pipeline.MessageTypeToolCall
			call := &callArena[callNext]
			callNext++
			call.tool = tool
			call.hash = callHash
			block.call = call
			h.blocks = append(h.blocks, block)
		}
	}
	h.flush()
	return h.blocks, nil
}

type openAIPartInfo struct {
	isText bool
	drop   bool
	text   string
	token  []byte
	hash   [32]byte
	images int
}

func classifyOpenAIPart(raw []byte, stripText, objectRequired bool) (openAIPartInfo, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return openAIPartInfo{}, errors.New("openai: empty content part")
	}
	if trimmed[0] == '"' {
		if objectRequired {
			return openAIPartInfo{}, errors.New("openai: content part must be an object")
		}
		return classifyOpenAIText(raw, raw, stripText)
	}
	if trimmed[0] != '{' {
		return openAIPartInfo{}, errors.New("openai: content part must be an object")
	}
	fields, err := rawjson.ObjectFields(raw)
	if err != nil {
		return openAIPartInfo{}, err
	}
	fm := fieldsMap(fields)
	typeRaw, ok := fm["type"]
	if !ok {
		return openAIPartInfo{}, errors.New("openai: content block missing type")
	}
	typ, ok := decodeStringToken(typeRaw)
	if !ok {
		return openAIPartInfo{}, errors.New("openai: content block type must be a string")
	}
	switch typ {
	case "text":
		textRaw, ok := fm["text"]
		if !ok {
			return openAIPartInfo{}, errors.New("openai: text content block missing text")
		}
		if !isStringToken(textRaw) {
			return openAIPartInfo{}, errors.New("openai: text content block has non-string text")
		}
		return openAIPartInfo{isText: true, token: textRaw}, nil
	case "image_url":
		imageURLRaw, ok := fm["image_url"]
		if !ok {
			return openAIPartInfo{}, errors.New("openai: image_url content block missing image_url")
		}
		urlToken, err := imageURLToken(imageURLRaw)
		if err != nil {
			return openAIPartInfo{}, err
		}
		hash, err := makeImageURLPart(urlToken)
		if err != nil {
			return openAIPartInfo{}, err
		}
		return openAIPartInfo{hash: hash, images: 1}, nil
	case "input_audio":
		hash, err := parseInputAudioBlock(fm)
		if err != nil {
			return openAIPartInfo{}, err
		}
		return openAIPartInfo{hash: hash}, nil
	case "file":
		hash, err := parseFileBlock(fm)
		if err != nil {
			return openAIPartInfo{}, err
		}
		return openAIPartInfo{hash: hash}, nil
	default:
		return openAIPartInfo{}, fmt.Errorf("openai: unsupported content block type %q", typ)
	}
}

func classifyOpenAIText(textRaw, partRaw []byte, stripText bool) (openAIPartInfo, error) {
	if !isStringToken(textRaw) {
		return openAIPartInfo{}, errors.New("openai: text content block has non-string text")
	}
	decoded, err := identity.DecodeStringToken(bytes.TrimSpace(textRaw))
	if err != nil {
		return openAIPartInfo{}, fmt.Errorf("openai: invalid text content: %w", err)
	}
	if !stripText {
		return openAIPartInfo{isText: true, text: decoded}, nil
	}
	stripped := identity.StripLFCR(decoded)
	if stripped == "" {
		return openAIPartInfo{isText: true, drop: true}, nil
	}
	return openAIPartInfo{isText: true, text: stripped}, nil
}

func parseOpenAIToolCall(raw []byte, legacy bool) (*pipeline.ToolCall, [32]byte, error) {
	return parseOpenAIToolCallWith(raw, legacy, nil, nil)
}

// parseOpenAIToolCallFragment parses metadata from valueRaw (the tool call or
// function_call value object) and stores renderRaw (the whole array element or
// "function_call":{...} member fragment) in ToolCall.Raw.
func parseOpenAIToolCallFragment(renderRaw, valueRaw []byte, legacy bool, argsScratch, hashScratch *[]byte) (*pipeline.ToolCall, [32]byte, error) {
	tool, callHash, err := parseOpenAIToolCallWith(valueRaw, legacy, argsScratch, hashScratch)
	if err != nil {
		return tool, callHash, err
	}
	if tool != nil {
		tool.Raw = renderRaw
	}
	return tool, callHash, nil
}

func parseOpenAIToolCallWith(raw []byte, legacy bool, argsScratch, hashScratch *[]byte) (*pipeline.ToolCall, [32]byte, error) {
	if tool, callHash, ok := parseOpenAIToolCallFast(raw, legacy, argsScratch, hashScratch); ok {
		return tool, callHash, nil
	}
	return parseOpenAIToolCallSlow(raw, legacy)
}

func parseOpenAIToolCallSlow(raw []byte, legacy bool) (*pipeline.ToolCall, [32]byte, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return nil, [32]byte{}, errors.New("openai: tool call must be an object")
	}
	fields, err := rawjson.ObjectFields(raw)
	if err != nil {
		return nil, [32]byte{}, err
	}
	fm := fieldsMap(fields)
	if legacy {
		name, args, err := toolCallNameArgs(fm)
		if err != nil {
			return nil, [32]byte{}, err
		}
		argsHash, err := identity.ToolArgsHash([]byte(args))
		if err != nil {
			return nil, [32]byte{}, fmt.Errorf("openai: function_call invalid arguments: %w", err)
		}
		callHash := identity.ToolCallHash(name, argsHash)
		return &pipeline.ToolCall{Raw: raw, Kind: "function_call", Name: name}, callHash, nil
	}
	idRaw, ok := fm["id"]
	if !ok {
		return nil, [32]byte{}, errors.New("openai: tool call missing id")
	}
	id, ok := decodeStringToken(idRaw)
	if !ok {
		return nil, [32]byte{}, errors.New("openai: tool call id must be a string")
	}
	fnRaw, ok := fm["function"]
	if !ok {
		return nil, [32]byte{}, errors.New("openai: tool call missing function")
	}
	fnFields, err := rawjson.ObjectFields(fnRaw)
	if err != nil {
		return nil, [32]byte{}, err
	}
	name, args, err := toolCallNameArgs(fieldsMap(fnFields))
	if err != nil {
		return nil, [32]byte{}, err
	}
	argsHash, err := identity.ToolArgsHash([]byte(args))
	if err != nil {
		return nil, [32]byte{}, fmt.Errorf("openai: tool call invalid arguments: %w", err)
	}
	callHash := identity.ToolCallHash(name, argsHash)
	return &pipeline.ToolCall{Raw: raw, Kind: "tool_calls", ID: id, Name: name}, callHash, nil
}

func toolCallNameArgs(fm map[string][]byte) (string, string, error) {
	nameRaw, ok := fm["name"]
	if !ok {
		return "", "", errors.New("openai: tool call missing name")
	}
	name, ok := decodeStringToken(nameRaw)
	if !ok || name == "" {
		return "", "", errors.New("openai: tool call name must be a non-empty string")
	}
	argsRaw, ok := fm["arguments"]
	if !ok {
		return "", "", errors.New("openai: tool call missing arguments")
	}
	args, ok := decodeStringToken(argsRaw)
	if !ok {
		return "", "", errors.New("openai: tool call arguments must be a string")
	}
	return name, args, nil
}

type fastToolCallFields struct {
	idRaw       []byte
	hasID       bool
	nameRaw     []byte
	hasName     bool
	argsDecoded []byte
	hasArgs     bool
	fnNameRaw   []byte
	hasFnName   bool
	hasFunction bool
	fnValid     bool
}

func parseOpenAIToolCallFast(raw []byte, legacy bool, argsScratch, hashScratch *[]byte) (*pipeline.ToolCall, [32]byte, bool) {
	fc, ok := scanToolCallFast(raw, legacy, argsScratch)
	if !ok {
		return nil, [32]byte{}, false
	}
	if legacy {
		if !fc.hasName || !fc.hasArgs {
			return nil, [32]byte{}, false
		}
		name, ok := decodeJSONStringToString(fc.nameRaw)
		if !ok || name == "" {
			return nil, [32]byte{}, false
		}
		argsHash, ok := openAIToolArgsHash(fc.argsDecoded, hashScratch)
		if !ok {
			return nil, [32]byte{}, false
		}
		callHash := identity.ToolCallHash(name, argsHash)
		return &pipeline.ToolCall{Raw: raw, Kind: "function_call", Name: name}, callHash, true
	}
	if !fc.hasID || !fc.hasFunction || !fc.fnValid || !fc.hasFnName || !fc.hasArgs {
		return nil, [32]byte{}, false
	}
	id, ok := decodeJSONStringToString(fc.idRaw)
	if !ok {
		return nil, [32]byte{}, false
	}
	name, ok := decodeJSONStringToString(fc.fnNameRaw)
	if !ok || name == "" {
		return nil, [32]byte{}, false
	}
	argsHash, ok := openAIToolArgsHash(fc.argsDecoded, hashScratch)
	if !ok {
		return nil, [32]byte{}, false
	}
	callHash := identity.ToolCallHash(name, argsHash)
	return &pipeline.ToolCall{Raw: raw, Kind: "tool_calls", ID: id, Name: name}, callHash, true
}

func openAIToolArgsHash(args []byte, scratch *[]byte) ([32]byte, bool) {
	if h, ok := fastToolArgsHash(args, scratch); ok {
		return h, true
	}
	h, err := identity.ToolArgsHash(args)
	if err != nil {
		return [32]byte{}, false
	}
	return h, true
}

type argObjectEntry struct {
	key  []byte
	hash [32]byte
}

type toolArgsHasher struct {
	raw   []byte
	buf   []byte
	depth int
}

// fastToolArgsHash reproduces identity.ToolArgsHash for the common shape of
// tool arguments (objects of strings and plain integers, arrays, booleans and
// null). It reports false for anything else so the canonical implementation
// keeps producing the exact hash and error.
func fastToolArgsHash(raw []byte, scratch *[]byte) ([32]byte, bool) {
	p := toolArgsHasher{raw: raw}
	if scratch != nil {
		p.buf = (*scratch)[:0]
	}
	i := skipJSONSpace(raw, 0)
	if i >= len(raw) {
		return [32]byte{}, false
	}
	i, h, ok := p.value(i)
	if !ok || skipJSONSpace(raw, i) != len(raw) {
		return [32]byte{}, false
	}
	if scratch != nil {
		*scratch = p.buf
	}
	return h, true
}

func (p *toolArgsHasher) value(i int) (int, [32]byte, bool) {
	raw := p.raw
	i = skipJSONSpace(raw, i)
	if i >= len(raw) {
		return 0, [32]byte{}, false
	}
	switch c := raw[i]; c {
	case '"':
		return p.stringValue(i)
	case '{':
		if p.depth >= 512 {
			return 0, [32]byte{}, false
		}
		p.depth++
		end, h, ok := p.object(i)
		p.depth--
		return end, h, ok
	case '[':
		if p.depth >= 512 {
			return 0, [32]byte{}, false
		}
		p.depth++
		end, h, ok := p.array(i)
		p.depth--
		return end, h, ok
	case 't':
		if i+4 <= len(raw) && raw[i+1] == 'r' && raw[i+2] == 'u' && raw[i+3] == 'e' {
			var h [32]byte
			h[31] = 1
			return i + 4, h, true
		}
	case 'f':
		if i+5 <= len(raw) && raw[i+1] == 'a' && raw[i+2] == 'l' && raw[i+3] == 's' && raw[i+4] == 'e' {
			return i + 5, [32]byte{}, true
		}
	case 'n':
		if i+4 <= len(raw) && raw[i+1] == 'u' && raw[i+2] == 'l' && raw[i+3] == 'l' {
			var h [32]byte
			h[31] = 2
			return i + 4, h, true
		}
	default:
		return p.number(i)
	}
	return 0, [32]byte{}, false
}

func (p *toolArgsHasher) stringValue(i int) (int, [32]byte, bool) {
	dst := append(p.buf[:0], 's')
	out, end, ok := appendDecodedJSONStringAt(dst, p.raw, i)
	if !ok {
		return 0, [32]byte{}, false
	}
	p.buf = out
	return end, sha256.Sum256(out), true
}

func (p *toolArgsHasher) number(i int) (int, [32]byte, bool) {
	raw := p.raw
	start := i
	if raw[i] == '-' {
		i++
		if i >= len(raw) {
			return 0, [32]byte{}, false
		}
	}
	if raw[i] == '0' {
		i++
	} else if raw[i] >= '1' && raw[i] <= '9' {
		i++
		for i < len(raw) && raw[i] >= '0' && raw[i] <= '9' {
			i++
		}
	} else {
		return 0, [32]byte{}, false
	}
	token := raw[start:i]
	if len(token) == 2 && token[0] == '-' && token[1] == '0' {
		return i, sha256.Sum256([]byte("0")), true
	}
	return i, sha256.Sum256(token), true
}

func (p *toolArgsHasher) object(i int) (int, [32]byte, bool) {
	raw := p.raw
	i++
	i = skipJSONSpace(raw, i)
	if i < len(raw) && raw[i] == '}' {
		return i + 1, sha256.Sum256(nil), true
	}
	var stack [8]argObjectEntry
	entries := stack[:0]
	for {
		i = skipJSONSpace(raw, i)
		if i >= len(raw) || raw[i] != '"' {
			return 0, [32]byte{}, false
		}
		keyStart := i
		keyEnd, hasEscape, ok := scanJSONStringFast(raw, i)
		if !ok || hasEscape {
			return 0, [32]byte{}, false
		}
		key := raw[keyStart+1 : keyEnd-1]
		if !utf8.Valid(key) {
			return 0, [32]byte{}, false
		}
		i = skipJSONSpace(raw, keyEnd)
		if i >= len(raw) || raw[i] != ':' {
			return 0, [32]byte{}, false
		}
		vend, vh, ok := p.value(i + 1)
		if !ok {
			return 0, [32]byte{}, false
		}
		buf := append(p.buf[:0], key...)
		buf = append(buf, vh[:]...)
		eh := sha256.Sum256(buf)
		p.buf = buf
		found := false
		for j := range entries {
			if bytes.Equal(entries[j].key, key) {
				entries[j].hash = eh
				found = true
				break
			}
		}
		if !found {
			entries = append(entries, argObjectEntry{key: key, hash: eh})
		}
		i = skipJSONSpace(raw, vend)
		if i >= len(raw) {
			return 0, [32]byte{}, false
		}
		if raw[i] == ',' {
			i++
			continue
		}
		if raw[i] == '}' {
			i++
			break
		}
		return 0, [32]byte{}, false
	}
	for a := 1; a < len(entries); a++ {
		cur := entries[a]
		b := a - 1
		for b >= 0 && bytes.Compare(entries[b].hash[:], cur.hash[:]) > 0 {
			entries[b+1] = entries[b]
			b--
		}
		entries[b+1] = cur
	}
	buf := p.buf[:0]
	for j := range entries {
		buf = append(buf, entries[j].hash[:]...)
	}
	out := sha256.Sum256(buf)
	p.buf = buf
	return i, out, true
}

func (p *toolArgsHasher) array(i int) (int, [32]byte, bool) {
	raw := p.raw
	i++
	i = skipJSONSpace(raw, i)
	if i < len(raw) && raw[i] == ']' {
		return i + 1, sha256.Sum256(nil), true
	}
	var stack [8][32]byte
	hashes := stack[:0]
	for {
		vend, vh, ok := p.value(i)
		if !ok {
			return 0, [32]byte{}, false
		}
		hashes = append(hashes, vh)
		i = skipJSONSpace(raw, vend)
		if i >= len(raw) {
			return 0, [32]byte{}, false
		}
		if raw[i] == ',' {
			i++
			continue
		}
		if raw[i] == ']' {
			i++
			break
		}
		return 0, [32]byte{}, false
	}
	buf := p.buf[:0]
	for j := range hashes {
		buf = append(buf, hashes[j][:]...)
	}
	out := sha256.Sum256(buf)
	p.buf = buf
	return i, out, true
}

// appendDecodedJSONStringAt appends the decoded content of the JSON string
// starting at raw[i] and returns the index just past its closing quote.
func appendDecodedJSONStringAt(dst, raw []byte, i int) ([]byte, int, bool) {
	if i >= len(raw) || raw[i] != '"' {
		return nil, 0, false
	}
	i++
	for i < len(raw) {
		c := raw[i]
		switch {
		case c == '"':
			return dst, i + 1, true
		case c == '\\':
			if i+1 >= len(raw) {
				return nil, 0, false
			}
			e := raw[i+1]
			i += 2
			switch e {
			case '"':
				dst = append(dst, '"')
			case '\\':
				dst = append(dst, '\\')
			case '/':
				dst = append(dst, '/')
			case 'b':
				dst = append(dst, '\b')
			case 'f':
				dst = append(dst, '\f')
			case 'n':
				dst = append(dst, '\n')
			case 'r':
				dst = append(dst, '\r')
			case 't':
				dst = append(dst, '\t')
			case 'u':
				if i+4 > len(raw) {
					return nil, 0, false
				}
				cp, ok := parseHex4Fast(raw[i : i+4])
				if !ok {
					return nil, 0, false
				}
				i += 4
				if utf16.IsSurrogate(cp) {
					if i+6 <= len(raw) && raw[i] == '\\' && raw[i+1] == 'u' {
						if cp2, ok2 := parseHex4Fast(raw[i+2 : i+6]); ok2 {
							if dec := utf16.DecodeRune(cp, cp2); dec != utf8.RuneError {
								dst = utf8.AppendRune(dst, dec)
								i += 6
								continue
							}
						}
					}
					dst = utf8.AppendRune(dst, utf8.RuneError)
					continue
				}
				dst = utf8.AppendRune(dst, cp)
			default:
				return nil, 0, false
			}
		case c < 0x20:
			return nil, 0, false
		default:
			j := i
			for j < len(raw) && jsonStringPlain[raw[j]] {
				j++
			}
			if j > i {
				dst = append(dst, raw[i:j]...)
				i = j
				continue
			}
			r, size := utf8.DecodeRune(raw[i:])
			if r == utf8.RuneError && size == 1 {
				return nil, 0, false
			}
			dst = append(dst, raw[i:i+size]...)
			i += size
		}
	}
	return nil, 0, false
}

func decodeJSONStringToString(raw []byte) (string, bool) {
	start := skipJSONSpace(raw, 0)
	if start >= len(raw) || raw[start] != '"' {
		return "", false
	}
	end, hasEscape, ok := scanJSONStringFast(raw, start)
	if !ok || skipJSONSpace(raw, end) != len(raw) {
		return "", false
	}
	if !hasEscape {
		inner := raw[start+1 : end-1]
		if !utf8.Valid(inner) {
			return "", false
		}
		return string(inner), true
	}
	decoded, ok := appendDecodedJSONString(nil, raw)
	if !ok {
		return "", false
	}
	return string(decoded), true
}

func jsonSpace(c byte) bool { return c == ' ' || c == '\t' || c == '\n' || c == '\r' }

// jsonStringPlain is set for ASCII bytes that can be copied verbatim from a
// JSON string body: printable ASCII other than quote and backslash.
var jsonStringPlain = func() [256]bool {
	var t [256]bool
	for c := 0x20; c <= 0x7e; c++ {
		t[c] = true
	}
	t['"'] = false
	t['\\'] = false
	return t
}()

func skipJSONSpace(b []byte, i int) int {
	for i < len(b) && jsonSpace(b[i]) {
		i++
	}
	return i
}

func parseHex4Fast(b []byte) (rune, bool) {
	var v rune
	for _, c := range b {
		v <<= 4
		switch {
		case c >= '0' && c <= '9':
			v |= rune(c - '0')
		case c >= 'a' && c <= 'f':
			v |= rune(c-'a') + 10
		case c >= 'A' && c <= 'F':
			v |= rune(c-'A') + 10
		default:
			return 0, false
		}
	}
	return v, true
}

// appendDecodedTextToken decodes a JSON string token into dst, removing real
// LF/CR bytes when stripText is set. It reports false when the token needs the
// canonical classifier (invalid or unusual input).
func appendDecodedTextToken(dst, raw []byte, stripText bool) ([]byte, bool) {
	i := skipJSONSpace(raw, 0)
	if i >= len(raw) || raw[i] != '"' {
		return nil, false
	}
	i++
	for i < len(raw) {
		c := raw[i]
		switch {
		case c == '"':
			if skipJSONSpace(raw, i+1) != len(raw) {
				return nil, false
			}
			return dst, true
		case c == '\\':
			if i+1 >= len(raw) {
				return nil, false
			}
			e := raw[i+1]
			i += 2
			switch e {
			case '"':
				dst = append(dst, '"')
			case '\\':
				dst = append(dst, '\\')
			case '/':
				dst = append(dst, '/')
			case 'b':
				dst = append(dst, '\b')
			case 'f':
				dst = append(dst, '\f')
			case 'n':
				if !stripText {
					dst = append(dst, '\n')
				}
			case 'r':
				if !stripText {
					dst = append(dst, '\r')
				}
			case 't':
				dst = append(dst, '\t')
			case 'u':
				if i+4 > len(raw) {
					return nil, false
				}
				cp, ok := parseHex4Fast(raw[i : i+4])
				if !ok {
					return nil, false
				}
				i += 4
				if utf16.IsSurrogate(cp) {
					if i+6 <= len(raw) && raw[i] == '\\' && raw[i+1] == 'u' {
						if cp2, ok2 := parseHex4Fast(raw[i+2 : i+6]); ok2 {
							if dec := utf16.DecodeRune(cp, cp2); dec != utf8.RuneError {
								if !(stripText && (dec == '\r' || dec == '\n')) {
									dst = utf8.AppendRune(dst, dec)
								}
								i += 6
								continue
							}
						}
					}
					dst = utf8.AppendRune(dst, utf8.RuneError)
					continue
				}
				if !(stripText && (cp == '\r' || cp == '\n')) {
					dst = utf8.AppendRune(dst, cp)
				}
			default:
				return nil, false
			}
		case c < 0x20:
			return nil, false
		default:
			j := i
			for j < len(raw) && jsonStringPlain[raw[j]] {
				j++
			}
			if j > i {
				dst = append(dst, raw[i:j]...)
				i = j
				continue
			}
			r, size := utf8.DecodeRune(raw[i:])
			if r == utf8.RuneError && size == 1 {
				return nil, false
			}
			dst = append(dst, raw[i:i+size]...)
			i += size
		}
	}
	return nil, false
}

// appendDecodedJSONString appends the decoded value of a JSON string token to
// dst. It reports false (so callers can use the canonical decoder) for inputs
// that need UTF-8 sanitizing, non-JSON whitespace, or invalid escapes.
func appendDecodedJSONString(dst, raw []byte) ([]byte, bool) {
	i := skipJSONSpace(raw, 0)
	if i >= len(raw) || raw[i] != '"' {
		return nil, false
	}
	i++
	for i < len(raw) {
		c := raw[i]
		switch {
		case c == '"':
			if skipJSONSpace(raw, i+1) != len(raw) {
				return nil, false
			}
			return dst, true
		case c == '\\':
			if i+1 >= len(raw) {
				return nil, false
			}
			e := raw[i+1]
			i += 2
			switch e {
			case '"':
				dst = append(dst, '"')
			case '\\':
				dst = append(dst, '\\')
			case '/':
				dst = append(dst, '/')
			case 'b':
				dst = append(dst, '\b')
			case 'f':
				dst = append(dst, '\f')
			case 'n':
				dst = append(dst, '\n')
			case 'r':
				dst = append(dst, '\r')
			case 't':
				dst = append(dst, '\t')
			case 'u':
				if i+4 > len(raw) {
					return nil, false
				}
				cp, ok := parseHex4Fast(raw[i : i+4])
				if !ok {
					return nil, false
				}
				i += 4
				if utf16.IsSurrogate(cp) {
					if i+6 <= len(raw) && raw[i] == '\\' && raw[i+1] == 'u' {
						if cp2, ok2 := parseHex4Fast(raw[i+2 : i+6]); ok2 {
							if dec := utf16.DecodeRune(cp, cp2); dec != utf8.RuneError {
								dst = utf8.AppendRune(dst, dec)
								i += 6
								continue
							}
						}
					}
					dst = utf8.AppendRune(dst, utf8.RuneError)
					continue
				}
				dst = utf8.AppendRune(dst, cp)
			default:
				return nil, false
			}
		case c < 0x20:
			return nil, false
		default:
			if c < 0x80 {
				dst = append(dst, c)
				i++
			} else {
				r, size := utf8.DecodeRune(raw[i:])
				if r == utf8.RuneError && size == 1 {
					return nil, false
				}
				dst = append(dst, raw[i:i+size]...)
				i += size
			}
		}
	}
	return nil, false
}

func scanJSONStringFast(b []byte, i int) (end int, hasEscape, ok bool) {
	if i >= len(b) || b[i] != '"' {
		return 0, false, false
	}
	i++
	for i < len(b) {
		switch c := b[i]; {
		case c == '"':
			return i + 1, hasEscape, true
		case c == '\\':
			hasEscape = true
			i++
			if i >= len(b) {
				return 0, false, false
			}
			switch b[i] {
			case '"', '\\', '/', 'b', 'f', 'n', 'r', 't':
				i++
			case 'u':
				if i+4 >= len(b) {
					return 0, false, false
				}
				for j := 1; j <= 4; j++ {
					c := b[i+j]
					if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')) {
						return 0, false, false
					}
				}
				i += 5
			default:
				return 0, false, false
			}
		case c < 0x20:
			return 0, false, false
		default:
			i++
		}
	}
	return 0, false, false
}

func scanNumberFast(b []byte, i int) (int, bool) {
	start := i
	if i < len(b) && b[i] == '-' {
		i++
	}
	if i >= len(b) {
		return 0, false
	}
	if b[i] == '0' {
		i++
	} else if b[i] >= '1' && b[i] <= '9' {
		for i < len(b) && b[i] >= '0' && b[i] <= '9' {
			i++
		}
	} else {
		return 0, false
	}
	if i < len(b) && b[i] == '.' {
		i++
		if i >= len(b) || b[i] < '0' || b[i] > '9' {
			return 0, false
		}
		for i < len(b) && b[i] >= '0' && b[i] <= '9' {
			i++
		}
	}
	if i < len(b) && (b[i] == 'e' || b[i] == 'E') {
		i++
		if i < len(b) && (b[i] == '+' || b[i] == '-') {
			i++
		}
		if i >= len(b) || b[i] < '0' || b[i] > '9' {
			return 0, false
		}
		for i < len(b) && b[i] >= '0' && b[i] <= '9' {
			i++
		}
	}
	if i == start {
		return 0, false
	}
	return i, true
}

func scanJSONValueFast(b []byte, i int) (int, bool) {
	i = skipJSONSpace(b, i)
	if i >= len(b) {
		return 0, false
	}
	switch b[i] {
	case '"':
		end, _, ok := scanJSONStringFast(b, i)
		return end, ok
	case '{':
		i++
		i = skipJSONSpace(b, i)
		if i < len(b) && b[i] == '}' {
			return i + 1, true
		}
		for {
			i = skipJSONSpace(b, i)
			end, _, ok := scanJSONStringFast(b, i)
			if !ok {
				return 0, false
			}
			i = skipJSONSpace(b, end)
			if i >= len(b) || b[i] != ':' {
				return 0, false
			}
			i, ok = scanJSONValueFast(b, i+1)
			if !ok {
				return 0, false
			}
			i = skipJSONSpace(b, i)
			if i >= len(b) {
				return 0, false
			}
			if b[i] == ',' {
				i++
				continue
			}
			if b[i] == '}' {
				return i + 1, true
			}
			return 0, false
		}
	case '[':
		i++
		i = skipJSONSpace(b, i)
		if i < len(b) && b[i] == ']' {
			return i + 1, true
		}
		for {
			var ok bool
			i, ok = scanJSONValueFast(b, i)
			if !ok {
				return 0, false
			}
			i = skipJSONSpace(b, i)
			if i >= len(b) {
				return 0, false
			}
			if b[i] == ',' {
				i++
				continue
			}
			if b[i] == ']' {
				return i + 1, true
			}
			return 0, false
		}
	case 't':
		if i+4 <= len(b) && b[i+1] == 'r' && b[i+2] == 'u' && b[i+3] == 'e' {
			return i + 4, true
		}
	case 'f':
		if i+5 <= len(b) && b[i+1] == 'a' && b[i+2] == 'l' && b[i+3] == 's' && b[i+4] == 'e' {
			return i + 5, true
		}
	case 'n':
		if i+4 <= len(b) && b[i+1] == 'u' && b[i+2] == 'l' && b[i+3] == 'l' {
			return i + 4, true
		}
	default:
		return scanNumberFast(b, i)
	}
	return 0, false
}

func fastKeyIs(raw []byte, start, end int, name string) bool {
	if end-start != len(name)+2 || raw[start] != '"' || raw[end-1] != '"' {
		return false
	}
	inner := raw[start+1 : end-1]
	for i := 0; i < len(name); i++ {
		if inner[i] != name[i] {
			return false
		}
	}
	return true
}

func decodeArgsAt(raw []byte, valueStart int, argsScratch *[]byte) ([]byte, int, bool) {
	var dst []byte
	if argsScratch != nil {
		dst = (*argsScratch)[:0]
	}
	out, end, ok := appendDecodedJSONStringAt(dst, raw, valueStart)
	if ok && argsScratch != nil {
		*argsScratch = out
	}
	return out, end, ok
}

func scanFunctionObjectFast(raw []byte, i int, fc *fastToolCallFields, argsScratch *[]byte) (int, bool) {
	fc.fnNameRaw = nil
	fc.hasFnName = false
	fc.argsDecoded = nil
	fc.hasArgs = false
	if i >= len(raw) || raw[i] != '{' {
		return 0, false
	}
	i++
	i = skipJSONSpace(raw, i)
	if i < len(raw) && raw[i] == '}' {
		return i + 1, true
	}
	for {
		i = skipJSONSpace(raw, i)
		if i >= len(raw) || raw[i] != '"' {
			return 0, false
		}
		keyStart := i
		keyEnd, hasEscape, ok := scanJSONStringFast(raw, i)
		if !ok || hasEscape {
			return 0, false
		}
		i = skipJSONSpace(raw, keyEnd)
		if i >= len(raw) || raw[i] != ':' {
			return 0, false
		}
		valueStart := skipJSONSpace(raw, i+1)
		var end int
		if fastKeyIs(raw, keyStart, keyEnd, "name") {
			end, ok = scanJSONValueFast(raw, valueStart)
			if !ok {
				return 0, false
			}
			fc.fnNameRaw = raw[valueStart:end]
			fc.hasFnName = true
		} else if fastKeyIs(raw, keyStart, keyEnd, "arguments") {
			var ok2 bool
			fc.argsDecoded, end, ok2 = decodeArgsAt(raw, valueStart, argsScratch)
			if !ok2 {
				return 0, false
			}
			fc.hasArgs = true
		} else {
			end, ok = scanJSONValueFast(raw, valueStart)
			if !ok {
				return 0, false
			}
		}
		i = skipJSONSpace(raw, end)
		if i >= len(raw) {
			return 0, false
		}
		if raw[i] == ',' {
			i++
			continue
		}
		if raw[i] == '}' {
			return i + 1, true
		}
		return 0, false
	}
}

func scanToolCallFast(raw []byte, legacy bool, argsScratch *[]byte) (fastToolCallFields, bool) {
	var fc fastToolCallFields
	i := skipJSONSpace(raw, 0)
	if i >= len(raw) || raw[i] != '{' {
		return fc, false
	}
	i++
	i = skipJSONSpace(raw, i)
	if i < len(raw) && raw[i] == '}' {
		if skipJSONSpace(raw, i+1) != len(raw) {
			return fc, false
		}
		return fc, true
	}
	for {
		i = skipJSONSpace(raw, i)
		if i >= len(raw) || raw[i] != '"' {
			return fc, false
		}
		keyStart := i
		keyEnd, hasEscape, ok := scanJSONStringFast(raw, i)
		if !ok || hasEscape {
			return fc, false
		}
		i = skipJSONSpace(raw, keyEnd)
		if i >= len(raw) || raw[i] != ':' {
			return fc, false
		}
		valueStart := skipJSONSpace(raw, i+1)
		var end int
		switch {
		case fastKeyIs(raw, keyStart, keyEnd, "id"):
			end, ok = scanJSONValueFast(raw, valueStart)
			if !ok {
				return fc, false
			}
			fc.idRaw = raw[valueStart:end]
			fc.hasID = true
		case !legacy && fastKeyIs(raw, keyStart, keyEnd, "function"):
			if valueStart < len(raw) && raw[valueStart] == '{' {
				end, ok = scanFunctionObjectFast(raw, valueStart, &fc, argsScratch)
				if !ok {
					return fc, false
				}
				fc.hasFunction = true
				fc.fnValid = true
			} else {
				end, ok = scanJSONValueFast(raw, valueStart)
				if !ok {
					return fc, false
				}
				fc.hasFunction = true
				fc.fnValid = false
				fc.fnNameRaw = nil
				fc.hasFnName = false
				fc.argsDecoded = nil
				fc.hasArgs = false
			}
		case fastKeyIs(raw, keyStart, keyEnd, "name"):
			end, ok = scanJSONValueFast(raw, valueStart)
			if !ok {
				return fc, false
			}
			fc.nameRaw = raw[valueStart:end]
			fc.hasName = true
		case legacy && fastKeyIs(raw, keyStart, keyEnd, "arguments"):
			var ok2 bool
			fc.argsDecoded, end, ok2 = decodeArgsAt(raw, valueStart, argsScratch)
			if !ok2 {
				return fc, false
			}
			fc.hasArgs = true
		default:
			end, ok = scanJSONValueFast(raw, valueStart)
			if !ok {
				return fc, false
			}
		}
		i = skipJSONSpace(raw, end)
		if i >= len(raw) {
			return fc, false
		}
		if raw[i] == ',' {
			i++
			continue
		}
		if raw[i] == '}' {
			i++
			if skipJSONSpace(raw, i) != len(raw) {
				return fc, false
			}
			return fc, true
		}
		return fc, false
	}
}
