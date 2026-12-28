// Package openai implements the OpenAI Chat Completions lane of the new
// pipeline protocol: raw-body parsing into hunits and body rendering.
package openai

import (
	"bytes"
	"errors"
	"fmt"

	"billioncontext/internal/identity"
	"billioncontext/internal/pipeline"
	"billioncontext/internal/pipeline/protocol"
	"billioncontext/internal/pipeline/rawjson"
)

// Request is a parsed OpenAI Chat Completions request body. Every ContentPart
// raw fragment and every ToolCall raw fragment aliases the original body bytes.
type Request struct {
	fields      []rawjson.Field
	units       []pipeline.Hunit
	tail        []pipeline.CoreMessage
	systemParts []pipeline.ContentPart
	systemRole  string
	toolsRaw    []byte
	toolsSet    bool
	// bodyLen is the original request body length, used only to size the
	// render output buffer (capped at MaxRenderBytes).
	bodyLen int
}

// SetTools replaces the outbound top-level tools array.
func (r *Request) SetTools(raw []byte) { r.toolsRaw = raw; r.toolsSet = true }

var (
	_ protocol.Request = (*Request)(nil)
	_ protocol.Request = Request{}
)

// Hunits returns the parsed units (the hoisted leading system unit excluded).
func (r Request) Hunits() []pipeline.Hunit { return r.units }

// Tail returns reasoning messages that have no following non-reasoning unit.
func (r Request) Tail() []pipeline.CoreMessage { return r.tail }

// SystemParts returns the parts of the hoisted leading system/developer unit.
func (r Request) SystemParts() []pipeline.ContentPart { return r.systemParts }

// SystemRole returns the original role of the hoisted system unit, or "" when
// nothing was hoisted.
func (r Request) SystemRole() string { return r.systemRole }

// Fields returns the parsed top-level request fields.
func (r Request) Fields() []rawjson.Field { return r.fields }

// Parse scans body raw JSON without copying content fragments. All bounded raw
// fragments stored in the returned Request are subslices of body.
func Parse(body []byte) (*Request, error) {
	fields, located, err := locateOpenAI(body)
	if err != nil {
		return nil, err
	}
	blocks, err := hashOpenAI(located)
	if err != nil {
		return nil, err
	}
	messages, err := assembleOpenAIMessages(blocks)
	if err != nil {
		return nil, err
	}
	units, tail, systemParts, systemRole := buildOpenAIUnits(messages)
	return &Request{
		fields:      fields,
		units:       units,
		tail:        tail,
		systemParts: systemParts,
		systemRole:  systemRole,
		bodyLen:     len(body),
	}, nil
}

func fieldsMap(fields []rawjson.Field) map[string][]byte {
	out := make(map[string][]byte, len(fields))
	for i := range fields {
		out[fields[i].Key] = fields[i].ValueRaw
	}
	return out
}

func isStringToken(raw []byte) bool {
	trimmed := bytes.TrimSpace(raw)
	return len(trimmed) > 0 && trimmed[0] == '"'
}

func decodeStringToken(raw []byte) (string, bool) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '"' {
		return "", false
	}
	s, err := identity.DecodeStringToken(trimmed)
	if err != nil {
		return "", false
	}
	return s, true
}

func parseInputAudioBlock(fm map[string][]byte) ([32]byte, error) {
	audioRaw, ok := fm["input_audio"]
	if !ok {
		return [32]byte{}, errors.New("openai: input_audio content block missing input_audio")
	}
	trimmed := bytes.TrimSpace(audioRaw)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return [32]byte{}, errors.New("openai: input_audio must be an object")
	}
	fields, err := rawjson.ObjectFields(trimmed)
	if err != nil {
		return [32]byte{}, fmt.Errorf("openai: invalid input_audio: %w", err)
	}
	af := fieldsMap(fields)
	dataRaw, ok := af["data"]
	if !ok {
		return [32]byte{}, errors.New("openai: input_audio missing data")
	}
	data, ok := decodeStringToken(dataRaw)
	if !ok {
		return [32]byte{}, errors.New("openai: input_audio.data must be a string")
	}
	formatRaw, ok := af["format"]
	if !ok {
		return [32]byte{}, errors.New("openai: input_audio missing format")
	}
	format, ok := decodeStringToken(formatRaw)
	if !ok || format == "" {
		return [32]byte{}, errors.New("openai: input_audio.format must be a non-empty string")
	}
	h, err := identity.Base64ImageHash(data)
	if err != nil {
		return [32]byte{}, fmt.Errorf("openai: invalid input_audio data: %w", err)
	}
	return h, nil
}

func parseFileBlock(fm map[string][]byte) ([32]byte, error) {
	fileRaw, ok := fm["file"]
	if !ok {
		return [32]byte{}, errors.New("openai: file content block missing file")
	}
	trimmed := bytes.TrimSpace(fileRaw)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return [32]byte{}, errors.New("openai: file content block file must be an object")
	}
	fields, err := rawjson.ObjectFields(trimmed)
	if err != nil {
		return [32]byte{}, fmt.Errorf("openai: invalid file content block: %w", err)
	}
	ff := fieldsMap(fields)
	filename := ""
	hasFilename := false
	if nameRaw, ok := ff["filename"]; ok {
		decoded, ok := decodeStringToken(nameRaw)
		if !ok {
			return [32]byte{}, errors.New("openai: file content block filename must be a string")
		}
		filename, hasFilename = decoded, true
	}
	dataRaw, hasData := ff["file_data"]
	idRaw, hasID := ff["file_id"]
	if !hasData && !hasID {
		return [32]byte{}, errors.New("openai: file content block missing file_data or file_id")
	}
	if hasData && hasID {
		return [32]byte{}, errors.New("openai: file content block has multiple sources")
	}
	if hasData {
		decoded, ok := decodeStringToken(dataRaw)
		if !ok {
			return [32]byte{}, errors.New("openai: file content block file_data must be a string")
		}
		h, err := identity.HashFileData(decoded, filename, hasFilename)
		if err != nil {
			return [32]byte{}, fmt.Errorf("openai: invalid file_data: %w", err)
		}
		return h, nil
	}
	decoded, ok := decodeStringToken(idRaw)
	if !ok {
		return [32]byte{}, errors.New("openai: file content block file_id must be a string")
	}
	return identity.HashFileReference(decoded, filename, hasFilename), nil
}

func imageURLToken(imageURLRaw []byte) ([]byte, error) {
	trimmed := bytes.TrimSpace(imageURLRaw)
	if len(trimmed) == 0 {
		return nil, errors.New("openai: empty image_url")
	}
	switch trimmed[0] {
	case '"':
		decoded, ok := decodeStringToken(trimmed)
		if !ok {
			return nil, errors.New("openai: invalid image_url string")
		}
		if decoded == "" {
			return nil, errors.New("openai: empty image url")
		}
		return imageURLRaw, nil
	case '{':
		fields, err := rawjson.ObjectFields(trimmed)
		if err != nil {
			return nil, fmt.Errorf("openai: invalid image_url object: %w", err)
		}
		fm := fieldsMap(fields)
		urlRaw, ok := fm["url"]
		if !ok {
			return nil, errors.New("openai: image_url missing url")
		}
		decoded, ok := decodeStringToken(urlRaw)
		if !ok {
			return nil, errors.New("openai: image_url.url must be a string")
		}
		if decoded == "" {
			return nil, errors.New("openai: empty image url")
		}
		return urlRaw, nil
	default:
		return nil, errors.New("openai: image_url must be a string or object")
	}
}

func makeImageURLPart(urlToken []byte) ([32]byte, error) {
	decoded, ok := decodeStringToken(urlToken)
	if !ok {
		return [32]byte{}, errors.New("openai: image url must be a JSON string")
	}
	hash, err := identity.ImageURLHash(decoded)
	if err != nil {
		return [32]byte{}, fmt.Errorf("openai: invalid image URL: %w", err)
	}
	return hash, nil
}
