package responses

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

// Stage 2 of the Responses parse: the part/hash stream. State is role, type and
// a running text buffer; raw fragments remain references into the body.

type rHashSegment struct {
	hash   [32]byte
	hashed bool
}

type rHashedCall struct {
	tool *pipeline.ToolCall
	hash [32]byte
}

type rHashedResult struct {
	callID string
	family string
}

type rHashedMessage struct {
	role           string
	typ            pipeline.MessageType
	parts          []pipeline.ContentPart
	segments       []rHashSegment
	images         int
	call           *rHashedCall
	result         *rHashedResult
	requiresResult bool
}

type rHasher struct {
	blocks      []*rHashedMessage
	active      bool
	role        string
	typ         pipeline.MessageType
	hasher      hash.Hash
	sumBuf      [32]byte
	owner       *rHashedMessage
	textScratch []byte

	toolArgsBuf []byte
}

func (h *rHasher) flush() {
	if !h.active {
		return
	}
	if h.owner != nil {
		var sum [32]byte
		copy(sum[:], h.hasher.Sum(h.sumBuf[:0]))
		h.owner.segments = append(h.owner.segments, rHashSegment{hash: sum, hashed: true})
	}
	h.active = false
	h.owner = nil
	h.role = ""
	h.typ = ""
}

func (h *rHasher) beginText(owner *rHashedMessage, role string, typ pipeline.MessageType) {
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

func (h *rHasher) addTextToken(owner *rHashedMessage, role string, typ pipeline.MessageType, token []byte, strip bool, label string) error {
	started := false
	write := func(b []byte) {
		if !started {
			h.beginText(owner, role, typ)
			started = true
		}
		_, _ = h.hasher.Write(b)
	}
	if _, scratch, ok := identity.StreamDecodeStringToken(token, strip, write, h.textScratch[:0]); ok {
		h.textScratch = scratch
		if !started && !strip {
			h.beginText(owner, role, typ)
		}
		return nil
	}
	text, drop, err := decodeResponsesTextBytes(token, strip)
	if err != nil {
		if label == "" {
			return fmt.Errorf("responses: invalid text part: %w", err)
		}
		return fmt.Errorf("responses: invalid %q text: %w", label, err)
	}
	if drop {
		return nil
	}
	h.beginText(owner, role, typ)
	if len(text) > 0 {
		_, _ = h.hasher.Write(text)
	}
	return nil
}

func hashResponses(items []rLocatedItem) ([]*rHashedMessage, error) {
	callCount, resultCount := 0, 0
	for i := range items {
		switch items[i].kind {
		case rItemCall:
			callCount++
		case rItemResult:
			resultCount++
		}
	}
	// Every item produces exactly one block. Keeping blocks, calls and results
	// in arenas avoids one heap allocation per item.
	blockArena := make([]rHashedMessage, len(items))
	callArena := make([]rHashedCall, callCount)
	resultArena := make([]rHashedResult, resultCount)
	callNext, resultNext := 0, 0
	h := &rHasher{blocks: make([]*rHashedMessage, 0, len(items))}
	for i := range items {
		item := &items[i]
		block := &blockArena[i]
		switch item.kind {
		case rItemMessage:
			block.role = item.role
			block.typ = pipeline.MessageTypeMessage
			if item.inputStringRaw != nil {
				block.parts = []pipeline.ContentPart{{Raw: item.inputStringRaw, Kind: pipeline.ContentKindString}}
			} else {
				block.parts = []pipeline.ContentPart{{Raw: item.contentFieldRaw, Kind: pipeline.ContentKindField}}
			}
			h.blocks = append(h.blocks, block)
			if len(item.parts) > 0 {
				block.segments = make([]rHashSegment, 0, len(item.parts))
			}
			for _, part := range item.parts {
				info, err := classifyResponsesPart(part.payload, true)
				if err != nil {
					return nil, err
				}
				if info.isText {
					if err := h.addTextToken(block, item.role, pipeline.MessageTypeMessage, info.textToken, true, info.textLabel); err != nil {
						return nil, err
					}
					continue
				}
				h.flush()
				block.segments = append(block.segments, rHashSegment{hash: info.hash, hashed: true})
				block.images += info.images
			}
		case rItemReasoning:
			h.flush()
			block.role = ""
			block.typ = pipeline.MessageTypeReasoning
			block.parts = []pipeline.ContentPart{{Raw: item.itemRaw, Kind: pipeline.ContentKindObject}}
			h.blocks = append(h.blocks, block)
		case rItemCall:
			h.flush()
			call, callHash, err := parseResponsesToolCall(item.itemRaw, item.family, item.callIDRaw, item.nameRaw, item.argsRaw, &h.toolArgsBuf)
			if err != nil {
				return nil, err
			}
			block.call = &callArena[callNext]
			callNext++
			block.call.tool = call
			block.call.hash = callHash
			block.requiresResult = true
			block.role = ""
			block.typ = pipeline.MessageTypeToolCall
			h.blocks = append(h.blocks, block)
		case rItemResult:
			h.flush()
			block.role = ""
			block.typ = pipeline.MessageTypeToolCall
			resultRec := &resultArena[resultNext]
			resultNext++
			resultRec.callID = item.callID
			resultRec.family = item.family
			block.result = resultRec
			block.parts = []pipeline.ContentPart{{Raw: item.itemRaw, Kind: pipeline.ContentKindObject}}
			h.blocks = append(h.blocks, block)
			if len(item.parts) > 0 {
				block.segments = make([]rHashSegment, 0, len(item.parts))
			}
			for _, part := range item.parts {
				info, err := classifyResponsesPart(part.payload, false)
				if err != nil {
					return nil, err
				}
				if info.isText {
					if err := h.addTextToken(block, "", pipeline.MessageTypeToolCall, info.textToken, false, info.textLabel); err != nil {
						return nil, err
					}
					continue
				}
				h.flush()
				block.segments = append(block.segments, rHashSegment{hash: info.hash, hashed: true})
				block.images += info.images
			}
			h.flush()
		case rItemUnplanned:
			h.flush()
			hash, err := identity.ToolArgsHash(item.itemRaw)
			if err != nil {
				return nil, fmt.Errorf("responses: invalid unplanned item %q: %w", item.typ, err)
			}
			block.role = item.role
			block.typ = item.typ
			block.parts = []pipeline.ContentPart{{Raw: item.itemRaw, Kind: pipeline.ContentKindObject}}
			block.segments = []rHashSegment{{hash: hash, hashed: true}}
			h.blocks = append(h.blocks, block)
		}
	}
	h.flush()
	return h.blocks, nil
}

type responsesPartInfo struct {
	isText    bool
	drop      bool
	text      []byte
	textToken []byte
	textLabel string
	hash      [32]byte
	images    int
}

func classifyResponsesPart(payload []byte, stripText bool) (responsesPartInfo, error) {
	switch firstByte(payload) {
	case '"':
		return classifyResponsesText(payload, stripText)
	case '{':
		fields, err := rspScanPartFields(payload)
		if err != nil {
			return responsesPartInfo{}, fmt.Errorf("responses: invalid content part: %w", err)
		}
		return classifyResponsesPartFields(&fields, stripText)
	default:
		return responsesPartInfo{}, fmt.Errorf("responses: content part must be a string or an object")
	}
}

func classifyResponsesPartFields(f *rspPartFields, stripText bool) (responsesPartInfo, error) {
	typ, err := itemTypeFromRaw(f.typeRaw)
	if err != nil {
		return responsesPartInfo{}, err
	}
	switch typ {
	case "input_text", "output_text", "text", "reasoning_text":
		return classifyResponsesTextObjectRaw(f.textRaw, "text", stripText)
	case "refusal":
		if f.refusalRaw != nil {
			return classifyResponsesTextObjectRaw(f.refusalRaw, "refusal", stripText)
		}
		return classifyResponsesTextObjectRaw(f.textRaw, "text", stripText)
	case "input_image", "image":
		hash, err := parseImagePartFields(f)
		if err != nil {
			return responsesPartInfo{}, err
		}
		return responsesPartInfo{hash: hash, images: 1}, nil
	case "input_file":
		hash, err := parseFilePartFields(f)
		if err != nil {
			return responsesPartInfo{}, err
		}
		return responsesPartInfo{hash: hash}, nil
	case "":
		return responsesPartInfo{}, errors.New("responses: content part missing type")
	default:
		return responsesPartInfo{}, fmt.Errorf("responses: unsupported content part type %q", typ)
	}
}

func classifyResponsesText(token []byte, stripText bool) (responsesPartInfo, error) {
	if firstByte(token) != '"' {
		return responsesPartInfo{}, fmt.Errorf("responses: text must be a JSON string")
	}
	return responsesPartInfo{isText: true, textToken: token}, nil
}

func classifyResponsesTextObjectRaw(raw []byte, key string, stripText bool) (responsesPartInfo, error) {
	if raw == nil || firstByte(raw) != '"' {
		return responsesPartInfo{}, fmt.Errorf("responses: text content part missing string %q", key)
	}
	return responsesPartInfo{isText: true, textToken: raw, textLabel: key}, nil
}

// decodeResponsesTextBytes decodes one validated JSON string token. Tokens
// without escapes and with valid UTF-8 decode to the raw bytes, so the text can
// be hashed straight from the body slice without an intermediate allocation.
func decodeResponsesTextBytes(token []byte, stripText bool) ([]byte, bool, error) {
	trimmed := bytes.TrimSpace(token)
	if len(trimmed) >= 2 && trimmed[0] == '"' && trimmed[len(trimmed)-1] == '"' {
		inner := trimmed[1 : len(trimmed)-1]
		if bytes.IndexByte(inner, '\\') < 0 && utf8.Valid(inner) {
			if stripText && len(inner) == 0 {
				return nil, true, nil
			}
			// A validated raw JSON string cannot contain real LF/CR bytes.
			return inner, false, nil
		}
	}
	decoded, err := identity.DecodeStringToken(trimmed)
	if err != nil {
		return nil, false, err
	}
	if !stripText {
		if decoded == "" {
			return nil, false, nil
		}
		return []byte(decoded), false, nil
	}
	stripped := identity.StripLFCR(decoded)
	if stripped == "" {
		return nil, true, nil
	}
	return []byte(stripped), false, nil
}

func parseImagePartFields(f *rspPartFields) ([32]byte, error) {
	if f.dataRaw != nil {
		return [32]byte{}, errors.New("responses: input_image data field is not supported by protocol")
	}
	if v := f.imageURLRaw; v != nil {
		if firstByte(v) != '"' {
			return [32]byte{}, errors.New("responses: image_url must be a string")
		}
		decoded, err := rspDecodeString(v)
		if err != nil {
			return [32]byte{}, fmt.Errorf("responses: invalid image URL: %w", err)
		}
		h, err := identity.ImageURLHash(decoded)
		if err != nil {
			return [32]byte{}, err
		}
		if f.fileIDRaw != nil {
			return [32]byte{}, errors.New("responses: input_image must not set both image_url and file_id")
		}
		return h, nil
	}
	if v := f.fileIDRaw; v != nil {
		if firstByte(v) != '"' {
			return [32]byte{}, errors.New("responses: image file_id must be a string")
		}
		decoded, err := rspDecodeString(v)
		if err != nil {
			return [32]byte{}, fmt.Errorf("responses: invalid image file_id: %w", err)
		}
		return identity.HashFileReference(decoded, "", false), nil
	}
	return [32]byte{}, errors.New("responses: image content part missing image source")
}

func parseFilePartFields(f *rspPartFields) ([32]byte, error) {
	filename := ""
	hasFilename := false
	if v := f.filenameRaw; v != nil {
		if firstByte(v) != '"' {
			return [32]byte{}, errors.New("responses: input_file filename must be a string")
		}
		decoded, err := rspDecodeString(v)
		if err != nil {
			return [32]byte{}, fmt.Errorf("responses: invalid input_file filename: %w", err)
		}
		filename, hasFilename = decoded, true
	}
	decodeSource := func(raw []byte, key string) (string, bool, error) {
		if raw == nil {
			return "", false, nil
		}
		if firstByte(raw) != '"' {
			return "", true, fmt.Errorf("responses: input_file %s must be a string", key)
		}
		decoded, err := rspDecodeString(raw)
		if err != nil {
			return "", true, fmt.Errorf("responses: invalid input_file %s: %w", key, err)
		}
		return decoded, true, nil
	}
	fileData, hasFileData, err := decodeSource(f.fileDataRaw, "file_data")
	if err != nil {
		return [32]byte{}, err
	}
	fileID, hasFileID, err := decodeSource(f.fileIDRaw, "file_id")
	if err != nil {
		return [32]byte{}, err
	}
	fileURL, hasFileURL, err := decodeSource(f.fileURLRaw, "file_url")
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

type rspPartFields struct {
	typeRaw     []byte
	textRaw     []byte
	refusalRaw  []byte
	imageURLRaw []byte
	fileIDRaw   []byte
	dataRaw     []byte
	filenameRaw []byte
	fileDataRaw []byte
	fileURLRaw  []byte
}

type rspContentFieldID uint8

const (
	rspContentFieldOther rspContentFieldID = iota
	rspContentFieldType
	rspContentFieldText
	rspContentFieldData
	rspContentFieldFileID
	rspContentFieldRefusal
	rspContentFieldFilename
	rspContentFieldFileURL
	rspContentFieldImageURL
	rspContentFieldFileData
)

// rspContentFieldKind matches a content-part key token against the known field
// names. Escaped keys are decoded, matching ObjectFields + fieldOf.
func rspContentFieldKind(raw []byte) rspContentFieldID {
	if len(raw) >= 2 {
		inner := raw[1 : len(raw)-1]
		switch len(inner) {
		case 4:
			if rspBytesEqualString(inner, "type") {
				return rspContentFieldType
			}
			if rspBytesEqualString(inner, "text") {
				return rspContentFieldText
			}
			if rspBytesEqualString(inner, "data") {
				return rspContentFieldData
			}
		case 7:
			if rspBytesEqualString(inner, "file_id") {
				return rspContentFieldFileID
			}
			if rspBytesEqualString(inner, "refusal") {
				return rspContentFieldRefusal
			}
		case 8:
			if rspBytesEqualString(inner, "filename") {
				return rspContentFieldFilename
			}
			if rspBytesEqualString(inner, "file_url") {
				return rspContentFieldFileURL
			}
		case 9:
			if rspBytesEqualString(inner, "image_url") {
				return rspContentFieldImageURL
			}
			if rspBytesEqualString(inner, "file_data") {
				return rspContentFieldFileData
			}
		}
	}
	if bytes.IndexByte(raw, '\\') >= 0 {
		decoded, err := rawjson.DecodeString(raw)
		if err != nil {
			return rspContentFieldOther
		}
		switch decoded {
		case "type":
			return rspContentFieldType
		case "text":
			return rspContentFieldText
		case "data":
			return rspContentFieldData
		case "file_id":
			return rspContentFieldFileID
		case "refusal":
			return rspContentFieldRefusal
		case "filename":
			return rspContentFieldFilename
		case "file_url":
			return rspContentFieldFileURL
		case "image_url":
			return rspContentFieldImageURL
		case "file_data":
			return rspContentFieldFileData
		}
	}
	return rspContentFieldOther
}

// rspScanPartFields is a single-pass ObjectFields for a content part object;
// duplicate keys keep the last value span.
func rspScanPartFields(raw []byte) (rspPartFields, error) {
	var fields rspPartFields
	i := rspSkipSpace(raw, 0)
	if i >= len(raw) || raw[i] != '{' {
		return fields, errors.New("rawjson: not an object")
	}
	i++
	i = rspSkipSpace(raw, i)
	if i < len(raw) && raw[i] == '}' {
		if rspSkipSpace(raw, i+1) != len(raw) {
			return fields, errors.New("rawjson: trailing data")
		}
		return fields, nil
	}
	for {
		i = rspSkipSpace(raw, i)
		if i >= len(raw) || raw[i] != '"' {
			return fields, errors.New("rawjson: expected key")
		}
		keyStart := i
		keyEnd, err := rspScanString(raw, i)
		if err != nil {
			return fields, err
		}
		kind := rspContentFieldKind(raw[keyStart:keyEnd])
		i = rspSkipSpace(raw, keyEnd)
		if i >= len(raw) || raw[i] != ':' {
			return fields, errors.New("rawjson: expected colon")
		}
		valueStart := rspSkipSpace(raw, i+1)
		valueEnd, err := rspScanValue(raw, valueStart)
		if err != nil {
			return fields, err
		}
		value := raw[valueStart:valueEnd]
		switch kind {
		case rspContentFieldType:
			fields.typeRaw = value
		case rspContentFieldText:
			fields.textRaw = value
		case rspContentFieldData:
			fields.dataRaw = value
		case rspContentFieldFileID:
			fields.fileIDRaw = value
		case rspContentFieldRefusal:
			fields.refusalRaw = value
		case rspContentFieldFilename:
			fields.filenameRaw = value
		case rspContentFieldFileURL:
			fields.fileURLRaw = value
		case rspContentFieldImageURL:
			fields.imageURLRaw = value
		case rspContentFieldFileData:
			fields.fileDataRaw = value
		}
		i = rspSkipSpace(raw, valueEnd)
		if i >= len(raw) {
			return fields, errors.New("rawjson: unterminated object")
		}
		if raw[i] == ',' {
			i++
			continue
		}
		if raw[i] == '}' {
			i++
			if rspSkipSpace(raw, i) != len(raw) {
				return fields, errors.New("rawjson: trailing data")
			}
			return fields, nil
		}
		return fields, errors.New("rawjson: bad object")
	}
}

// The fast tool-argument hasher below reproduces identity.ToolArgsHash for the
// common argument shapes and reports false for anything else, matching the
// OpenAI lane. The canonical identity implementation remains the fallback.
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

// rspStringValueHashToken reproduces identity.StringValueHash for a validated
// JSON string token without escapes and with valid UTF-8, using a reusable
// scratch buffer. Other tokens fall back to the canonical decoder.
func rspStringValueHashToken(raw []byte, scratch *[]byte) ([32]byte, bool) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) >= 2 && trimmed[0] == '"' && trimmed[len(trimmed)-1] == '"' {
		inner := trimmed[1 : len(trimmed)-1]
		if bytes.IndexByte(inner, '\\') < 0 && utf8.Valid(inner) {
			var buf []byte
			if scratch != nil {
				buf = append((*scratch)[:0], 's')
			} else {
				buf = make([]byte, 1, len(inner)+1)
				buf[0] = 's'
			}
			buf = append(buf, inner...)
			if scratch != nil {
				*scratch = buf
			}
			return sha256.Sum256(buf), true
		}
	}
	return [32]byte{}, false
}

func parseResponsesToolCall(raw []byte, family string, callIDRaw, nameRaw, argsRaw []byte, argsBuf *[]byte) (*pipeline.ToolCall, [32]byte, error) {
	if firstByte(raw) != '{' {
		return nil, [32]byte{}, fmt.Errorf("responses: tool call must be an object")
	}
	callID, err := requiredStringSpan(callIDRaw, "call_id")
	if err != nil {
		return nil, [32]byte{}, fmt.Errorf("responses: tool call %w", err)
	}
	name, err := requiredStringSpan(nameRaw, "name")
	if err != nil {
		return nil, [32]byte{}, fmt.Errorf("responses: tool call %w", err)
	}
	var argsHash [32]byte
	if family == "function_call" {
		if argsRaw == nil {
			return nil, [32]byte{}, fmt.Errorf("responses: tool call %q missing arguments", callID)
		}
		if firstByte(argsRaw) != '{' {
			return nil, [32]byte{}, fmt.Errorf("responses: tool call %q arguments must be a JSON object", callID)
		}
		hash, ok := fastToolArgsHash(argsRaw, argsBuf)
		if !ok {
			hash, err = identity.ToolArgsHash(argsRaw)
			if err != nil {
				return nil, [32]byte{}, fmt.Errorf("responses: tool call %q invalid arguments: %w", callID, err)
			}
		}
		argsHash = hash
	} else {
		if argsRaw == nil {
			return nil, [32]byte{}, fmt.Errorf("responses: tool call %q missing input", callID)
		}
		if firstByte(argsRaw) != '"' {
			return nil, [32]byte{}, fmt.Errorf("responses: tool call %q input must be a JSON string", callID)
		}
		if hash, ok := rspStringValueHashToken(argsRaw, argsBuf); ok {
			argsHash = hash
		} else {
			decoded, err := rspDecodeString(argsRaw)
			if err != nil {
				return nil, [32]byte{}, fmt.Errorf("responses: tool call %q invalid input: %w", callID, err)
			}
			argsHash = identity.StringValueHash(decoded)
		}
	}
	toolHash := identity.ToolCallHash(name, argsHash)
	return &pipeline.ToolCall{Raw: raw, Kind: family, ID: callID, Name: name}, toolHash, nil
}
