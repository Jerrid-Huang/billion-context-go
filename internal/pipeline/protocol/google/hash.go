package google

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"hash"
	"unicode/utf8"

	"billioncontext/internal/identity"
	"billioncontext/internal/pipeline"
)

// Stage 2 of the Google parse: the part/hash stream. State is role, type and a
// running text hasher; raw fragments remain references into the body.
//
// Each raw part is scanned once for all fields the hash stage cares about
// (including nested functionCall/functionResponse/inlineData/fileData objects).
// The scans reproduce the original rawjson.FieldValue lookups: duplicate keys
// last-wins, primary/alias key precedence, and the same structural errors.
// They rely on locate already having validated the JSON syntax of every part.

type gHashSegment struct {
	hash   [32]byte
	hashed bool
}

type gHashedCall struct {
	tool *pipeline.ToolCall
	hash [32]byte
}

type gHashedResult struct {
	name string
	id   string
}

type gHashedMessage struct {
	role     string
	typ      pipeline.MessageType
	parts    []pipeline.ContentPart
	segments []gHashSegment
	images   int
	call     *gHashedCall
	result   *gHashedResult
}

type gHasher struct {
	blocks []*gHashedMessage

	active      bool
	role        string
	typ         pipeline.MessageType
	hasher      hash.Hash
	owner       *gHashedMessage
	scratch     []byte
	textScratch []byte
}

func (h *gHasher) flush() {
	if !h.active {
		return
	}
	var sum [32]byte
	h.hasher.Sum(sum[:0])
	if h.owner != nil {
		h.owner.segments = append(h.owner.segments, gHashSegment{hash: sum, hashed: true})
	}
	h.active = false
	h.owner = nil
	h.role = ""
	h.typ = ""
}

func (h *gHasher) beginText(owner *gHashedMessage, role string, typ pipeline.MessageType) {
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

func (h *gHasher) addText(owner *gHashedMessage, role string, typ pipeline.MessageType, text string) {
	h.beginText(owner, role, typ)
	_, _ = h.hasher.Write([]byte(text))
}

func (h *gHasher) addTextBytes(owner *gHashedMessage, role string, typ pipeline.MessageType, text []byte) {
	h.beginText(owner, role, typ)
	_, _ = h.hasher.Write(text)
}

func (h *gHasher) addTextToken(owner *gHashedMessage, role string, typ pipeline.MessageType, raw []byte, strip bool) error {
	started := false
	write := func(b []byte) {
		if !started {
			h.beginText(owner, role, typ)
			started = true
		}
		_, _ = h.hasher.Write(b)
	}
	if _, scratch, ok := identity.StreamDecodeStringToken(raw, strip, write, h.textScratch[:0]); ok {
		h.textScratch = scratch
		if !started && !strip {
			h.beginText(owner, role, typ)
		}
		return nil
	}
	text, drop, err := gTextBytes(raw, strip)
	if err != nil {
		return err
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

func hashGoogle(contents []gLocatedContent) ([]*gHashedMessage, error) {
	totalParts := 0
	for i := range contents {
		totalParts += len(contents[i].parts)
	}
	h := &gHasher{blocks: make([]*gHashedMessage, 0, totalParts)}
	for _, content := range contents {
		for _, part := range content.parts {
			trimmed := bytes.TrimSpace(part.raw)
			if len(trimmed) == 0 {
				return nil, errors.New("google: empty content part")
			}
			if trimmed[0] == '"' {
				block := &gHashedMessage{role: content.role, typ: pipeline.MessageTypeMessage}
				block.parts = append(block.parts, pipeline.ContentPart{Raw: trimmed, Kind: pipeline.ContentKindString})
				h.blocks = append(h.blocks, block)
				if err := h.addTextToken(block, content.role, pipeline.MessageTypeMessage, part.raw, true); err != nil {
					return nil, fmt.Errorf("google: invalid text part: %w", err)
				}
				continue
			}
			if trimmed[0] != '{' {
				return nil, fmt.Errorf("google: unsupported content part: %.32s", trimmed)
			}
			scan, err := gScanPart(trimmed)
			if err != nil {
				return nil, err
			}
			if scan.hasFR {
				h.flush()
				fr := &scan.fr
				block, err := h.prepareResultBlockScan(fr)
				if err != nil {
					return nil, err
				}
				block.parts = append(block.parts, pipeline.ContentPart{Raw: trimmed, Kind: pipeline.ContentKindObject})
				h.blocks = append(h.blocks, block)
				if err := h.hashFunctionResponseScan(block, fr); err != nil {
					return nil, err
				}
				h.flush()
				continue
			}
			thought := false
			if scan.hasThought {
				if b, ok := gDecodeBoolToken(scan.thoughtRaw); ok {
					thought = b
				}
			}
			if thought && scan.hasText {
				h.flush()
				block := &gHashedMessage{
					role:  content.role,
					typ:   pipeline.MessageTypeReasoning,
					parts: []pipeline.ContentPart{{Raw: scan.textFieldRaw, Kind: pipeline.ContentKindField}},
				}
				if scan.hasThoughtSignature {
					block.parts = append(block.parts, pipeline.ContentPart{Raw: scan.thoughtSigFieldRaw, Kind: pipeline.ContentKindThoughtSignature})
				}
				h.blocks = append(h.blocks, block)
				continue
			}
			if scan.hasFC {
				h.appendSignatureBlock(content.role, &scan)
				h.flush()
				fc := &scan.fc
				kind := "functionCall"
				if !scan.fcPrimary {
					kind = "function_call"
				}
				name, id, callHash, err := parseFunctionCallScan(fc)
				if err != nil {
					return nil, err
				}
				h.blocks = append(h.blocks, &gHashedMessage{
					role: content.role,
					typ:  pipeline.MessageTypeToolCall,
					call: &gHashedCall{
						tool: &pipeline.ToolCall{Raw: scan.fcFieldRaw, Kind: kind, ID: id, Name: name},
						hash: callHash,
					},
				})
				continue
			}
			if scan.hasInline {
				h.appendSignatureBlock(content.role, &scan)
				imageHash, err := h.hashInlineDataScan(&scan.inline)
				if err != nil {
					return nil, err
				}
				h.flush()
				block := &gHashedMessage{
					role:     content.role,
					typ:      pipeline.MessageTypeMessage,
					parts:    []pipeline.ContentPart{{Raw: scan.inlineFieldRaw, Kind: pipeline.ContentKindField}},
					segments: []gHashSegment{{hash: imageHash, hashed: true}},
					images:   1,
				}
				h.blocks = append(h.blocks, block)
				continue
			}
			if scan.hasFile {
				h.appendSignatureBlock(content.role, &scan)
				fileHash, err := hashFileDataScan(&scan.file)
				if err != nil {
					return nil, err
				}
				h.flush()
				block := &gHashedMessage{
					role:     content.role,
					typ:      pipeline.MessageTypeMessage,
					parts:    []pipeline.ContentPart{{Raw: scan.fileFieldRaw, Kind: pipeline.ContentKindField}},
					segments: []gHashSegment{{hash: fileHash, hashed: true}},
					images:   1,
				}
				h.blocks = append(h.blocks, block)
				continue
			}
			if scan.hasText {
				h.appendSignatureBlock(content.role, &scan)
				block := &gHashedMessage{role: content.role, typ: pipeline.MessageTypeMessage}
				h.blocks = append(h.blocks, block)
				block.parts = append(block.parts, pipeline.ContentPart{Raw: scan.textFieldRaw, Kind: pipeline.ContentKindField})
				if err := h.addTextToken(block, content.role, pipeline.MessageTypeMessage, scan.textRaw, true); err != nil {
					return nil, fmt.Errorf("google: invalid text part: %w", err)
				}
				continue
			}
			return nil, fmt.Errorf("google: unsupported content part: %.64s", trimmed)
		}
	}
	h.flush()
	return h.blocks, nil
}

// appendSignatureBlock emits one reasoning block holding a part's
// thoughtSignature field fragment. It is placed before the part's body block so
// the signature stays at the end of the reasoning attached to that body unit.
func (h *gHasher) appendSignatureBlock(role string, scan *gPartScan) {
	if !scan.hasThoughtSignature {
		return
	}
	h.flush()
	h.blocks = append(h.blocks, &gHashedMessage{
		role:  role,
		typ:   pipeline.MessageTypeReasoning,
		parts: []pipeline.ContentPart{{Raw: scan.thoughtSigFieldRaw, Kind: pipeline.ContentKindThoughtSignature}},
	})
}

func (h *gHasher) prepareResultBlockScan(fr *gFRScan) (*gHashedMessage, error) {
	name, id, err := parseFunctionResponseHeaderScan(fr)
	if err != nil {
		return nil, err
	}
	return &gHashedMessage{
		role:   "assistant",
		typ:    pipeline.MessageTypeToolCall,
		result: &gHashedResult{name: name, id: id},
	}, nil
}

func (h *gHasher) hashFunctionResponseScan(block *gHashedMessage, fr *gFRScan) error {
	if !fr.isObject {
		return errors.New("google: functionResponse must be an object")
	}
	if !fr.hasResponse {
		return errors.New("google: functionResponse missing response")
	}
	responseTrimmed := bytes.TrimSpace(fr.responseRaw)
	if len(responseTrimmed) == 0 || responseTrimmed[0] != '{' {
		return errors.New("google: functionResponse response must be an object")
	}
	responseHash, err := identity.ToolArgsHash(responseTrimmed)
	if err != nil {
		return fmt.Errorf("google: invalid functionResponse response: %w", err)
	}
	block.segments = append(block.segments, gHashSegment{hash: responseHash, hashed: true})
	if !fr.hasParts {
		return nil
	}
	if !fr.partsIsArray {
		return errors.New("google: functionResponse parts must be an array")
	}
	for i := range fr.partsItems {
		entry := &fr.partsItems[i]
		info, err := h.classifyGoogleResponseMediaScan(entry)
		if err != nil {
			return err
		}
		if info.isText {
			if err := h.addTextToken(block, "assistant", pipeline.MessageTypeToolCall, info.textRaw, false); err != nil {
				return fmt.Errorf("google: invalid functionResponse text part: %w", err)
			}
			continue
		}
		h.flush()
		block.segments = append(block.segments, gHashSegment{hash: info.hash, hashed: true})
		block.images += info.images
	}
	return nil
}

type googlePartInfo struct {
	isText  bool
	textRaw []byte
	hash    [32]byte
	images  int
}

func (h *gHasher) classifyGoogleResponseMediaScan(entry *gMediaScan) (googlePartInfo, error) {
	if !entry.isObject {
		return googlePartInfo{}, errors.New("google: functionResponse part must be an object")
	}
	hasInline := entry.hasInline
	hasFile := entry.hasFile
	if hasInline && hasFile {
		return googlePartInfo{}, errors.New("google: functionResponse part has multiple media sources")
	}
	if entry.hasText && (hasInline || hasFile) {
		return googlePartInfo{}, errors.New("google: functionResponse part mixes text and media")
	}
	if entry.hasText {
		token := bytes.TrimSpace(entry.textRaw)
		if len(token) == 0 || token[0] != '"' {
			return googlePartInfo{}, errors.New("google: invalid functionResponse text part")
		}
		return googlePartInfo{isText: true, textRaw: entry.textRaw}, nil
	}
	if hasInline {
		hash, err := h.hashInlineDataScan(&entry.inline)
		if err != nil {
			return googlePartInfo{}, err
		}
		return googlePartInfo{hash: hash, images: 1}, nil
	}
	if hasFile {
		hash, err := hashFileDataScan(&entry.file)
		if err != nil {
			return googlePartInfo{}, err
		}
		return googlePartInfo{hash: hash, images: 1}, nil
	}
	return googlePartInfo{}, errors.New("google: functionResponse part must contain inlineData or fileData")
}

func googleTextValue(raw []byte, strip bool) (string, bool, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '"' {
		return "", false, errors.New("expected a JSON string")
	}
	decoded, err := gDecodeStringToken(trimmed)
	if err != nil {
		return "", false, err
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

// gTextBytes is googleTextValue returning the text bytes directly so the hash
// stage can feed the running SHA-256 without a string/[]byte round trip. Plain
// unescaped strings (and text without CR/LF) stay a subslice of the body.
func gTextBytes(raw []byte, strip bool) ([]byte, bool, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '"' {
		return nil, false, errors.New("expected a JSON string")
	}
	if len(trimmed) >= 2 && trimmed[len(trimmed)-1] == '"' {
		inner := trimmed[1 : len(trimmed)-1]
		if bytes.IndexByte(inner, '\\') < 0 && utf8.Valid(inner) {
			if !strip {
				return inner, false, nil
			}
			if bytes.IndexByte(inner, '\r') < 0 && bytes.IndexByte(inner, '\n') < 0 {
				if len(inner) == 0 {
					return nil, true, nil
				}
				return inner, false, nil
			}
			out := make([]byte, 0, len(inner))
			for _, c := range inner {
				if c != '\r' && c != '\n' {
					out = append(out, c)
				}
			}
			if len(out) == 0 {
				return nil, true, nil
			}
			return out, false, nil
		}
	}
	decoded, err := identity.DecodeStringToken(trimmed)
	if err != nil {
		return nil, false, err
	}
	if !strip {
		return []byte(decoded), false, nil
	}
	stripped := identity.StripLFCR(decoded)
	if stripped == "" {
		return nil, true, nil
	}
	return []byte(stripped), false, nil
}

func parseFunctionCallScan(fc *gFCallScan) (string, string, [32]byte, error) {
	if !fc.isObject {
		return "", "", [32]byte{}, errors.New("google: functionCall must be an object")
	}
	if !fc.hasName {
		return "", "", [32]byte{}, errors.New("google: functionCall missing name")
	}
	name, err := gDecodeOptionalString(fc.nameRaw)
	if err != nil {
		return "", "", [32]byte{}, fmt.Errorf("google: invalid functionCall name: %w", err)
	}
	if name == "" {
		return "", "", [32]byte{}, errors.New("google: invalid functionCall name: empty")
	}
	id := ""
	if fc.hasID {
		id, err = gDecodeOptionalString(fc.idRaw)
		if err != nil {
			return "", "", [32]byte{}, fmt.Errorf("google: invalid functionCall id: %w", err)
		}
	}
	if !fc.hasArgs {
		return "", "", [32]byte{}, errors.New("google: functionCall missing args")
	}
	argsToken := bytes.TrimSpace(fc.argsRaw)
	if len(argsToken) == 0 || argsToken[0] != '{' {
		return "", "", [32]byte{}, errors.New("google: functionCall args must be an object")
	}
	argsHash, err := identity.ToolArgsHash(argsToken)
	if err != nil {
		return "", "", [32]byte{}, fmt.Errorf("google: invalid functionCall args: %w", err)
	}
	return name, id, identity.ToolCallHash(name, argsHash), nil
}

func parseFunctionResponseHeaderScan(fr *gFRScan) (string, string, error) {
	if !fr.isObject {
		return "", "", errors.New("google: functionResponse must be an object")
	}
	if !fr.hasName {
		return "", "", errors.New("google: functionResponse missing name")
	}
	name, err := gDecodeOptionalString(fr.nameRaw)
	if err != nil {
		return "", "", fmt.Errorf("google: invalid functionResponse name: %w", err)
	}
	if name == "" {
		return "", "", errors.New("google: invalid functionResponse name: empty")
	}
	id := ""
	if fr.hasID {
		id, err = gDecodeOptionalString(fr.idRaw)
		if err != nil {
			return "", "", fmt.Errorf("google: invalid functionResponse id: %w", err)
		}
	}
	return name, id, nil
}

func (h *gHasher) hashInlineDataScan(inl *gInlineScan) ([32]byte, error) {
	if !inl.isObject {
		return [32]byte{}, errors.New("google: inlineData must be an object")
	}
	if !inl.hasData {
		return [32]byte{}, errors.New("google: inlineData missing data")
	}
	return h.inlineDataHash(inl.dataRaw)
}

// inlineDataHash reproduces
// fmt.Errorf("google: invalid inlineData data: %w", decodeOptionalString(...))
// followed by identity.Base64ImageHash, decoding plain base64 tokens straight
// from the body without materializing the intermediate JSON-decoded string.
func (h *gHasher) inlineDataHash(raw []byte) ([32]byte, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '"' {
		return [32]byte{}, fmt.Errorf("google: invalid inlineData data: %w", errors.New("expected a JSON string"))
	}
	if len(trimmed) >= 2 && trimmed[len(trimmed)-1] == '"' {
		inner := trimmed[1 : len(trimmed)-1]
		if bytes.IndexByte(inner, '\\') < 0 && utf8.Valid(inner) {
			return h.base64HashBytes(inner)
		}
	}
	data, err := gDecodeStringToken(trimmed)
	if err != nil {
		return [32]byte{}, fmt.Errorf("google: invalid inlineData data: %w", err)
	}
	imageHash, err := identity.Base64ImageHash(data)
	if err != nil {
		return [32]byte{}, err
	}
	return imageHash, nil
}

func (h *gHasher) base64HashBytes(src []byte) ([32]byte, error) {
	need := base64.StdEncoding.DecodedLen(len(src))
	if cap(h.scratch) < need {
		h.scratch = make([]byte, need)
	} else {
		h.scratch = h.scratch[:need]
	}
	n, err := base64.StdEncoding.Decode(h.scratch, src)
	if err != nil {
		return [32]byte{}, fmt.Errorf("identity: invalid base64 image data: %w", err)
	}
	return sha256.Sum256(h.scratch[:n]), nil
}

func hashFileDataScan(f *gFileScan) ([32]byte, error) {
	if !f.isObject {
		return [32]byte{}, errors.New("google: fileData must be an object")
	}
	var uriRaw []byte
	if f.hasFileURI {
		uriRaw = f.fileURIRaw
	} else if f.hasFileURIAlt {
		uriRaw = f.fileURIRawAlt
	} else {
		return [32]byte{}, errors.New("google: fileData missing fileUri")
	}
	uri, err := gDecodeOptionalString(uriRaw)
	if err != nil {
		return [32]byte{}, fmt.Errorf("google: invalid fileData fileUri: %w", err)
	}
	fileHash, err := identity.ImageURLHash(uri)
	if err != nil {
		return [32]byte{}, err
	}
	return fileHash, nil
}

func gDecodeOptionalString(raw []byte) (string, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '"' {
		return "", errors.New("expected a JSON string")
	}
	return gDecodeStringToken(trimmed)
}

func gDecodeBoolToken(raw []byte) (bool, bool) {
	trimmed := bytes.TrimSpace(raw)
	if gBytesEqualString(trimmed, "true") {
		return true, true
	}
	if gBytesEqualString(trimmed, "false") {
		return false, true
	}
	return false, false
}

// --- Single-pass part field scans ---

type gPartFieldID uint8

const (
	gPartOther gPartFieldID = iota
	gPartText
	gPartThought
	gPartFunctionResponse
	gPartFunctionResponseAlt
	gPartFunctionCall
	gPartFunctionCallAlt
	gPartInlineData
	gPartInlineDataAlt
	gPartFileData
	gPartFileDataAlt
	gPartThoughtSignature
	gPartThoughtSignatureAlt
)

// gPartFieldKind matches a raw object key token against part field names.
// Escaped keys are decoded so "\u0074ext" still matches "text".
func gPartFieldKind(rawKey []byte) gPartFieldID {
	if len(rawKey) >= 2 && rawKey[0] == '"' && rawKey[len(rawKey)-1] == '"' {
		inner := rawKey[1 : len(rawKey)-1]
		if bytes.IndexByte(inner, '\\') < 0 {
			switch len(inner) {
			case 4:
				if gBytesEqualString(inner, "text") {
					return gPartText
				}
			case 7:
				if gBytesEqualString(inner, "thought") {
					return gPartThought
				}
			case 8:
				if gBytesEqualString(inner, "fileData") {
					return gPartFileData
				}
			case 9:
				if gBytesEqualString(inner, "file_data") {
					return gPartFileDataAlt
				}
			case 10:
				if gBytesEqualString(inner, "inlineData") {
					return gPartInlineData
				}
			case 11:
				if gBytesEqualString(inner, "inline_data") {
					return gPartInlineDataAlt
				}
			case 12:
				if gBytesEqualString(inner, "functionCall") {
					return gPartFunctionCall
				}
			case 13:
				if gBytesEqualString(inner, "function_call") {
					return gPartFunctionCallAlt
				}
			case 16:
				if gBytesEqualString(inner, "functionResponse") {
					return gPartFunctionResponse
				}
				if gBytesEqualString(inner, "thoughtSignature") {
					return gPartThoughtSignature
				}
			case 17:
				if gBytesEqualString(inner, "function_response") {
					return gPartFunctionResponseAlt
				}
				if gBytesEqualString(inner, "thought_signature") {
					return gPartThoughtSignatureAlt
				}
			}
			return gPartOther
		}
		if decoded, err := identity.DecodeStringToken(rawKey); err == nil {
			switch decoded {
			case "text":
				return gPartText
			case "thought":
				return gPartThought
			case "functionResponse":
				return gPartFunctionResponse
			case "function_response":
				return gPartFunctionResponseAlt
			case "thoughtSignature":
				return gPartThoughtSignature
			case "thought_signature":
				return gPartThoughtSignatureAlt
			case "functionCall":
				return gPartFunctionCall
			case "function_call":
				return gPartFunctionCallAlt
			case "inlineData":
				return gPartInlineData
			case "inline_data":
				return gPartInlineDataAlt
			case "fileData":
				return gPartFileData
			case "file_data":
				return gPartFileDataAlt
			}
		}
	}
	return gPartOther
}

type gFRFieldID uint8

const (
	gFROther gFRFieldID = iota
	gFRName
	gFRID
	gFRResponse
	gFRParts
)

func gFRFieldKind(rawKey []byte) gFRFieldID {
	if len(rawKey) >= 2 && rawKey[0] == '"' && rawKey[len(rawKey)-1] == '"' {
		inner := rawKey[1 : len(rawKey)-1]
		if bytes.IndexByte(inner, '\\') < 0 {
			switch len(inner) {
			case 2:
				if gBytesEqualString(inner, "id") {
					return gFRID
				}
			case 4:
				if gBytesEqualString(inner, "name") {
					return gFRName
				}
			case 5:
				if gBytesEqualString(inner, "parts") {
					return gFRParts
				}
			case 8:
				if gBytesEqualString(inner, "response") {
					return gFRResponse
				}
			}
			return gFROther
		}
		if decoded, err := identity.DecodeStringToken(rawKey); err == nil {
			switch decoded {
			case "name":
				return gFRName
			case "id":
				return gFRID
			case "response":
				return gFRResponse
			case "parts":
				return gFRParts
			}
		}
	}
	return gFROther
}

type gFCFieldID uint8

const (
	gFCOther gFCFieldID = iota
	gFCName
	gFCID
	gFCArgs
)

func gFCFieldKind(rawKey []byte) gFCFieldID {
	if len(rawKey) >= 2 && rawKey[0] == '"' && rawKey[len(rawKey)-1] == '"' {
		inner := rawKey[1 : len(rawKey)-1]
		if bytes.IndexByte(inner, '\\') < 0 {
			switch len(inner) {
			case 2:
				if gBytesEqualString(inner, "id") {
					return gFCID
				}
			case 4:
				if gBytesEqualString(inner, "name") {
					return gFCName
				}
				if gBytesEqualString(inner, "args") {
					return gFCArgs
				}
			}
			return gFCOther
		}
		if decoded, err := identity.DecodeStringToken(rawKey); err == nil {
			switch decoded {
			case "name":
				return gFCName
			case "id":
				return gFCID
			case "args":
				return gFCArgs
			}
		}
	}
	return gFCOther
}

func gInlineFieldKind(rawKey []byte) bool {
	if len(rawKey) >= 2 && rawKey[0] == '"' && rawKey[len(rawKey)-1] == '"' {
		inner := rawKey[1 : len(rawKey)-1]
		if bytes.IndexByte(inner, '\\') < 0 {
			return len(inner) == 4 && gBytesEqualString(inner, "data")
		}
		if decoded, err := identity.DecodeStringToken(rawKey); err == nil {
			return decoded == "data"
		}
	}
	return false
}

type gFileFieldID uint8

const (
	gFileOther gFileFieldID = iota
	gFileURI
	gFileURIAlt
)

func gFileFieldKind(rawKey []byte) gFileFieldID {
	if len(rawKey) >= 2 && rawKey[0] == '"' && rawKey[len(rawKey)-1] == '"' {
		inner := rawKey[1 : len(rawKey)-1]
		if bytes.IndexByte(inner, '\\') < 0 {
			switch len(inner) {
			case 7:
				if gBytesEqualString(inner, "fileUri") {
					return gFileURI
				}
			case 8:
				if gBytesEqualString(inner, "file_uri") {
					return gFileURIAlt
				}
			}
			return gFileOther
		}
		if decoded, err := identity.DecodeStringToken(rawKey); err == nil {
			switch decoded {
			case "fileUri":
				return gFileURI
			case "file_uri":
				return gFileURIAlt
			}
		}
	}
	return gFileOther
}

type gInlineScan struct {
	isObject bool
	dataRaw  []byte
	hasData  bool
}

type gFileScan struct {
	isObject      bool
	fileURIRaw    []byte
	hasFileURI    bool
	fileURIRawAlt []byte
	hasFileURIAlt bool
	_             struct{}
}

type gFCallScan struct {
	isObject bool
	nameRaw  []byte
	hasName  bool
	idRaw    []byte
	hasID    bool
	argsRaw  []byte
	hasArgs  bool
}

type gFRScan struct {
	isObject     bool
	nameRaw      []byte
	hasName      bool
	idRaw        []byte
	hasID        bool
	responseRaw  []byte
	hasResponse  bool
	hasParts     bool
	partsIsArray bool
	partsItems   []gMediaScan
}

type gMediaScan struct {
	raw       []byte
	isObject  bool
	inline    gInlineScan
	hasInline bool
	inlinePri bool
	file      gFileScan
	hasFile   bool
	filePri   bool
	textRaw   []byte
	hasText   bool
}

type gPartScan struct {
	fr                  gFRScan
	hasFR               bool
	frPrimary           bool
	fc                  gFCallScan
	hasFC               bool
	fcPrimary           bool
	fcFieldRaw          []byte
	inline              gInlineScan
	hasInline           bool
	inlinePri           bool
	inlineFieldRaw      []byte
	file                gFileScan
	hasFile             bool
	filePri             bool
	fileFieldRaw        []byte
	thoughtRaw          []byte
	hasThought          bool
	thoughtSigFieldRaw  []byte
	hasThoughtSignature bool
	thoughtSigPri       bool
	textRaw             []byte
	hasText             bool
	textFieldRaw        []byte
}

// gReadFieldHead scans an object key, colon and the start of its value. The
// caller then advances over the value with the appropriate scanner.
func gReadFieldHead(b []byte, i int) (keyStart, keyEnd, valStart int, err error) {
	i = gSkipSpace(b, i)
	if i >= len(b) || b[i] != '"' {
		return 0, 0, 0, errors.New("rawjson: expected string")
	}
	keyStart = i
	keyEnd, err = gScanString(b, i)
	if err != nil {
		return 0, 0, 0, err
	}
	i = gSkipSpace(b, keyEnd)
	if i >= len(b) || b[i] != ':' {
		return 0, 0, 0, errors.New("rawjson: missing colon")
	}
	return keyStart, keyEnd, gSkipSpace(b, i+1), nil
}

func gScanPart(b []byte) (gPartScan, error) {
	var s gPartScan
	if len(b) == 0 || b[0] != '{' {
		return s, nil
	}
	i := 1
	i = gSkipSpace(b, i)
	if i < len(b) && b[i] == '}' {
		return s, nil
	}
	for {
		keyStart, keyEnd, valStart, err := gReadFieldHead(b, i)
		if err != nil {
			return s, err
		}
		var valueEnd int
		switch gPartFieldKind(b[keyStart:keyEnd]) {
		case gPartText:
			valueEnd, err = gScanValue(b, valStart)
			if err == nil {
				s.textRaw = b[valStart:valueEnd]
				s.hasText = true
				s.textFieldRaw = b[keyStart:valueEnd]
			}
		case gPartThought:
			valueEnd, err = gScanValue(b, valStart)
			if err == nil {
				s.thoughtRaw = b[valStart:valueEnd]
				s.hasThought = true
			}
		case gPartThoughtSignature:
			valueEnd, err = gScanValue(b, valStart)
			if err == nil {
				s.thoughtSigFieldRaw = b[keyStart:valueEnd]
				s.hasThoughtSignature = true
				s.thoughtSigPri = true
			}
		case gPartThoughtSignatureAlt:
			valueEnd, err = gScanValue(b, valStart)
			if err == nil && (!s.hasThoughtSignature || !s.thoughtSigPri) {
				s.thoughtSigFieldRaw = b[keyStart:valueEnd]
				s.hasThoughtSignature = true
				s.thoughtSigPri = false
			}
		case gPartFunctionResponse:
			var fr gFRScan
			fr, valueEnd, err = gScanFunctionResponseValue(b, valStart)
			if err == nil {
				s.fr = fr
				s.hasFR = true
				s.frPrimary = true
			}
		case gPartFunctionResponseAlt:
			var fr gFRScan
			fr, valueEnd, err = gScanFunctionResponseValue(b, valStart)
			if err == nil && (!s.hasFR || !s.frPrimary) {
				s.fr = fr
				s.hasFR = true
				s.frPrimary = false
			}
		case gPartFunctionCall:
			var fc gFCallScan
			fc, valueEnd, err = gScanFunctionCallValue(b, valStart)
			if err == nil {
				s.fc = fc
				s.hasFC = true
				s.fcPrimary = true
				s.fcFieldRaw = b[keyStart:valueEnd]
			}
		case gPartFunctionCallAlt:
			var fc gFCallScan
			fc, valueEnd, err = gScanFunctionCallValue(b, valStart)
			if err == nil && (!s.hasFC || !s.fcPrimary) {
				s.fc = fc
				s.hasFC = true
				s.fcPrimary = false
				s.fcFieldRaw = b[keyStart:valueEnd]
			}
		case gPartInlineData:
			var inl gInlineScan
			inl, valueEnd, err = gScanInlineValue(b, valStart)
			if err == nil {
				s.inline = inl
				s.hasInline = true
				s.inlinePri = true
				s.inlineFieldRaw = b[keyStart:valueEnd]
			}
		case gPartInlineDataAlt:
			var inl gInlineScan
			inl, valueEnd, err = gScanInlineValue(b, valStart)
			if err == nil && (!s.hasInline || !s.inlinePri) {
				s.inline = inl
				s.hasInline = true
				s.inlinePri = false
				s.inlineFieldRaw = b[keyStart:valueEnd]
			}
		case gPartFileData:
			var f gFileScan
			f, valueEnd, err = gScanFileValue(b, valStart)
			if err == nil {
				s.file = f
				s.hasFile = true
				s.filePri = true
				s.fileFieldRaw = b[keyStart:valueEnd]
			}
		case gPartFileDataAlt:
			var f gFileScan
			f, valueEnd, err = gScanFileValue(b, valStart)
			if err == nil && (!s.hasFile || !s.filePri) {
				s.file = f
				s.hasFile = true
				s.filePri = false
				s.fileFieldRaw = b[keyStart:valueEnd]
			}
		default:
			valueEnd, err = gScanValue(b, valStart)
		}
		if err != nil {
			return s, err
		}
		i = gSkipSpace(b, valueEnd)
		if i >= len(b) {
			return s, errors.New("rawjson: unterminated object")
		}
		if b[i] == ',' {
			i++
			continue
		}
		if b[i] == '}' {
			return s, nil
		}
		return s, errors.New("rawjson: bad object")
	}
}

func gScanFunctionResponseValue(b []byte, i int) (gFRScan, int, error) {
	var s gFRScan
	i = gSkipSpace(b, i)
	if i < len(b) && b[i] == '{' {
		s.isObject = true
		end, err := gScanFunctionResponseObject(b, i, &s)
		if err != nil {
			return s, 0, err
		}
		return s, end, nil
	}
	end, err := gScanValue(b, i)
	if err != nil {
		return s, 0, err
	}
	return s, end, nil
}

func gScanFunctionResponseObject(b []byte, i int, s *gFRScan) (int, error) {
	i++ // '{'
	i = gSkipSpace(b, i)
	if i < len(b) && b[i] == '}' {
		return i + 1, nil
	}
	for {
		keyStart, keyEnd, valStart, err := gReadFieldHead(b, i)
		if err != nil {
			return 0, err
		}
		var valueEnd int
		switch gFRFieldKind(b[keyStart:keyEnd]) {
		case gFRName:
			valueEnd, err = gScanValue(b, valStart)
			if err == nil {
				s.nameRaw = b[valStart:valueEnd]
				s.hasName = true
			}
		case gFRID:
			valueEnd, err = gScanValue(b, valStart)
			if err == nil {
				s.idRaw = b[valStart:valueEnd]
				s.hasID = true
			}
		case gFRResponse:
			valueEnd, err = gScanValue(b, valStart)
			if err == nil {
				s.responseRaw = b[valStart:valueEnd]
				s.hasResponse = true
			}
		case gFRParts:
			if valStart < len(b) && b[valStart] == '[' {
				var items []gMediaScan
				valueEnd, items, err = gScanMediaArray(b, valStart)
				if err == nil {
					s.partsItems = items
					s.hasParts = true
					s.partsIsArray = true
				}
			} else {
				valueEnd, err = gScanValue(b, valStart)
				if err == nil {
					s.partsItems = nil
					s.hasParts = true
					s.partsIsArray = false
				}
			}
		default:
			valueEnd, err = gScanValue(b, valStart)
		}
		if err != nil {
			return 0, err
		}
		i = gSkipSpace(b, valueEnd)
		if i >= len(b) {
			return 0, errors.New("rawjson: unterminated object")
		}
		if b[i] == ',' {
			i++
			continue
		}
		if b[i] == '}' {
			return i + 1, nil
		}
		return 0, errors.New("rawjson: bad object")
	}
}

func gScanMediaArray(b []byte, i int) (int, []gMediaScan, error) {
	i++ // '['
	i = gSkipSpace(b, i)
	if i < len(b) && b[i] == ']' {
		return i + 1, nil, nil
	}
	var out []gMediaScan
	for {
		i = gSkipSpace(b, i)
		start := i
		var entry gMediaScan
		var end int
		var err error
		if i < len(b) && b[i] == '{' {
			entry.isObject = true
			end, err = gScanMediaObject(b, i, &entry)
		} else {
			end, err = gScanValue(b, i)
		}
		if err != nil {
			return 0, nil, err
		}
		entry.raw = b[start:end]
		out = append(out, entry)
		i = gSkipSpace(b, end)
		if i >= len(b) {
			return 0, nil, errors.New("rawjson: unterminated array")
		}
		if b[i] == ',' {
			i++
			continue
		}
		if b[i] == ']' {
			return i + 1, out, nil
		}
		return 0, nil, errors.New("rawjson: bad array")
	}
}

func gScanMediaObject(b []byte, i int, s *gMediaScan) (int, error) {
	i++ // '{'
	i = gSkipSpace(b, i)
	if i < len(b) && b[i] == '}' {
		return i + 1, nil
	}
	for {
		keyStart, keyEnd, valStart, err := gReadFieldHead(b, i)
		if err != nil {
			return 0, err
		}
		var valueEnd int
		switch gPartFieldKind(b[keyStart:keyEnd]) {
		case gPartInlineData:
			var inl gInlineScan
			inl, valueEnd, err = gScanInlineValue(b, valStart)
			if err == nil {
				s.inline = inl
				s.hasInline = true
				s.inlinePri = true
			}
		case gPartInlineDataAlt:
			var inl gInlineScan
			inl, valueEnd, err = gScanInlineValue(b, valStart)
			if err == nil && (!s.hasInline || !s.inlinePri) {
				s.inline = inl
				s.hasInline = true
				s.inlinePri = false
			}
		case gPartFileData:
			var f gFileScan
			f, valueEnd, err = gScanFileValue(b, valStart)
			if err == nil {
				s.file = f
				s.hasFile = true
				s.filePri = true
			}
		case gPartFileDataAlt:
			var f gFileScan
			f, valueEnd, err = gScanFileValue(b, valStart)
			if err == nil && (!s.hasFile || !s.filePri) {
				s.file = f
				s.hasFile = true
				s.filePri = false
			}
		case gPartText:
			valueEnd, err = gScanValue(b, valStart)
			if err == nil {
				s.textRaw = b[valStart:valueEnd]
				s.hasText = true
			}
		default:
			valueEnd, err = gScanValue(b, valStart)
		}
		if err != nil {
			return 0, err
		}
		i = gSkipSpace(b, valueEnd)
		if i >= len(b) {
			return 0, errors.New("rawjson: unterminated object")
		}
		if b[i] == ',' {
			i++
			continue
		}
		if b[i] == '}' {
			return i + 1, nil
		}
		return 0, errors.New("rawjson: bad object")
	}
}

func gScanFunctionCallValue(b []byte, i int) (gFCallScan, int, error) {
	var s gFCallScan
	i = gSkipSpace(b, i)
	if i < len(b) && b[i] == '{' {
		s.isObject = true
		end, err := gScanFunctionCallObject(b, i, &s)
		if err != nil {
			return s, 0, err
		}
		return s, end, nil
	}
	end, err := gScanValue(b, i)
	if err != nil {
		return s, 0, err
	}
	return s, end, nil
}

func gScanFunctionCallObject(b []byte, i int, s *gFCallScan) (int, error) {
	i++ // '{'
	i = gSkipSpace(b, i)
	if i < len(b) && b[i] == '}' {
		return i + 1, nil
	}
	for {
		keyStart, keyEnd, valStart, err := gReadFieldHead(b, i)
		if err != nil {
			return 0, err
		}
		var valueEnd int
		switch gFCFieldKind(b[keyStart:keyEnd]) {
		case gFCName:
			valueEnd, err = gScanValue(b, valStart)
			if err == nil {
				s.nameRaw = b[valStart:valueEnd]
				s.hasName = true
			}
		case gFCID:
			valueEnd, err = gScanValue(b, valStart)
			if err == nil {
				s.idRaw = b[valStart:valueEnd]
				s.hasID = true
			}
		case gFCArgs:
			valueEnd, err = gScanValue(b, valStart)
			if err == nil {
				s.argsRaw = b[valStart:valueEnd]
				s.hasArgs = true
			}
		default:
			valueEnd, err = gScanValue(b, valStart)
		}
		if err != nil {
			return 0, err
		}
		i = gSkipSpace(b, valueEnd)
		if i >= len(b) {
			return 0, errors.New("rawjson: unterminated object")
		}
		if b[i] == ',' {
			i++
			continue
		}
		if b[i] == '}' {
			return i + 1, nil
		}
		return 0, errors.New("rawjson: bad object")
	}
}

func gScanInlineValue(b []byte, i int) (gInlineScan, int, error) {
	var s gInlineScan
	i = gSkipSpace(b, i)
	if i < len(b) && b[i] == '{' {
		s.isObject = true
		end, err := gScanInlineObject(b, i, &s)
		if err != nil {
			return s, 0, err
		}
		return s, end, nil
	}
	end, err := gScanValue(b, i)
	if err != nil {
		return s, 0, err
	}
	return s, end, nil
}

func gScanInlineObject(b []byte, i int, s *gInlineScan) (int, error) {
	i++ // '{'
	i = gSkipSpace(b, i)
	if i < len(b) && b[i] == '}' {
		return i + 1, nil
	}
	for {
		keyStart, keyEnd, valStart, err := gReadFieldHead(b, i)
		if err != nil {
			return 0, err
		}
		var valueEnd int
		if gInlineFieldKind(b[keyStart:keyEnd]) {
			valueEnd, err = gScanValue(b, valStart)
			if err == nil {
				s.dataRaw = b[valStart:valueEnd]
				s.hasData = true
			}
		} else {
			valueEnd, err = gScanValue(b, valStart)
		}
		if err != nil {
			return 0, err
		}
		i = gSkipSpace(b, valueEnd)
		if i >= len(b) {
			return 0, errors.New("rawjson: unterminated object")
		}
		if b[i] == ',' {
			i++
			continue
		}
		if b[i] == '}' {
			return i + 1, nil
		}
		return 0, errors.New("rawjson: bad object")
	}
}

func gScanFileValue(b []byte, i int) (gFileScan, int, error) {
	var s gFileScan
	i = gSkipSpace(b, i)
	if i < len(b) && b[i] == '{' {
		s.isObject = true
		end, err := gScanFileObject(b, i, &s)
		if err != nil {
			return s, 0, err
		}
		return s, end, nil
	}
	end, err := gScanValue(b, i)
	if err != nil {
		return s, 0, err
	}
	return s, end, nil
}

func gScanFileObject(b []byte, i int, s *gFileScan) (int, error) {
	i++ // '{'
	i = gSkipSpace(b, i)
	if i < len(b) && b[i] == '}' {
		return i + 1, nil
	}
	for {
		keyStart, keyEnd, valStart, err := gReadFieldHead(b, i)
		if err != nil {
			return 0, err
		}
		var valueEnd int
		switch gFileFieldKind(b[keyStart:keyEnd]) {
		case gFileURI:
			valueEnd, err = gScanValue(b, valStart)
			if err == nil {
				s.fileURIRaw = b[valStart:valueEnd]
				s.hasFileURI = true
			}
		case gFileURIAlt:
			valueEnd, err = gScanValue(b, valStart)
			if err == nil {
				s.fileURIRawAlt = b[valStart:valueEnd]
				s.hasFileURIAlt = true
			}
		default:
			valueEnd, err = gScanValue(b, valStart)
		}
		if err != nil {
			return 0, err
		}
		i = gSkipSpace(b, valueEnd)
		if i >= len(b) {
			return 0, errors.New("rawjson: unterminated object")
		}
		if b[i] == ',' {
			i++
			continue
		}
		if b[i] == '}' {
			return i + 1, nil
		}
		return 0, errors.New("rawjson: bad object")
	}
}
