package openai

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"unicode/utf8"

	"billioncontext/internal/pipeline/rawjson"
)

// Stage 1 of the OpenAI parse: locate complete raw message and content-part
// fragments. This stage does not compute hashes and does not interpret content
// block internals; role and message shape are the only outer fields it reads.

type locatedPart struct {
	raw            []byte
	objectRequired bool
}

type locatedToolCall struct {
	raw    []byte // render fragment: modern item object or legacy "function_call" field
	value  []byte // legacy/function value object used for metadata and hashing
	legacy bool
}

type locatedResult struct {
	id     string
	name   string
	legacy bool
	raw    []byte // the complete tool/function result message object
	parts  []locatedPart
}

type locatedMessage struct {
	role string
	// hasReasoning/content fields preserve raw member fragments for render.
	hasReasoning      bool
	reasoningFieldRaw []byte
	hasContentField   bool
	contentFieldRaw   []byte
	parts             []locatedPart
	toolCalls         []locatedToolCall
	result            *locatedResult
}

// locateMessageFields holds the raw value spans of the message fields this
// stage cares about. Duplicate keys overwrite earlier spans (last wins), just
// like fieldsMap does. Array-valued content/tool_calls keep their item spans
// from the same scan so the semantic pass never rescans those bytes.
type locateMessageFields struct {
	roleRaw           []byte
	contentRaw        []byte
	contentFieldRaw   []byte
	contentPresent    bool
	reasoningRaw      []byte
	reasoningField    []byte
	reasoningPresent  bool
	toolCallsRaw      []byte
	functionCallRaw   []byte
	functionCallField []byte
	toolCallIDRaw     []byte
	nameRaw           []byte
	contentItems      [][]byte
	toolCallItems     [][]byte
	objectRaw         []byte
}

type locateOpenAIState struct {
	located         []locatedMessage
	legacyPending   bool
	legacyName      string
	semanticErr     error
	msgIndex        int
	messagesSeen    bool
	messagesIsArray bool
	messagesValue   []byte
}

func locateOpenAI(body []byte) ([]rawjson.Field, []locatedMessage, error) {
	var st locateOpenAIState
	fields, err := locateScanTop(body, &st)
	if err != nil {
		return nil, nil, fmt.Errorf("openai: invalid request body: %w", err)
	}
	if !st.messagesSeen {
		return nil, nil, errors.New("openai: missing messages field")
	}
	if !st.messagesIsArray {
		// Reproduce rawjson.ArrayItems' exact error ("rawjson: not an array").
		_, arrayErr := rawjson.ArrayItems(st.messagesValue)
		return nil, nil, fmt.Errorf("openai: invalid messages array: %w", arrayErr)
	}
	if st.semanticErr != nil {
		return nil, nil, st.semanticErr
	}
	return fields, st.located, nil
}

// locateScanTop scans the top-level request object once. JSON syntax errors
// match rawjson.ObjectFields exactly and are wrapped as "invalid request body"
// by locateOpenAI. Message semantics are evaluated while scanning the last
// "messages" array, but any error they produce is deferred until the whole
// body has been validated so JSON errors keep precedence.
func locateScanTop(body []byte, st *locateOpenAIState) ([]rawjson.Field, error) {
	i := locateSkipSpace(body, 0)
	if i >= len(body) || body[i] != '{' {
		return nil, errors.New("rawjson: not an object")
	}
	i++
	i = locateSkipSpace(body, i)
	if i < len(body) && body[i] == '}' {
		if locateSkipSpace(body, i+1) != len(body) {
			return nil, errors.New("rawjson: trailing data")
		}
		return []rawjson.Field{}, nil
	}
	var out []rawjson.Field
	for {
		i = locateSkipSpace(body, i)
		if i >= len(body) || body[i] != '"' {
			return nil, errors.New("rawjson: expected key")
		}
		keyStart := i
		keyEnd, err := locateScanString(body, i)
		if err != nil {
			return nil, err
		}
		key, err := locateDecodeKey(body[keyStart:keyEnd])
		if err != nil {
			return nil, err
		}
		i = locateSkipSpace(body, keyEnd)
		if i >= len(body) || body[i] != ':' {
			return nil, errors.New("rawjson: expected colon")
		}
		valueStart := locateSkipSpace(body, i+1)
		var valueEnd int
		if key == "messages" {
			st.resetMessages()
			st.messagesSeen = true
			if valueStart < len(body) && body[valueStart] == '[' {
				st.messagesIsArray = true
				st.located = make([]locatedMessage, 0, 0)
				valueEnd, err = locateScanMessagesArray(body, valueStart, st)
			} else {
				st.messagesIsArray = false
				valueEnd, err = locateScanValue(body, valueStart)
			}
		} else {
			valueEnd, err = locateScanValue(body, valueStart)
		}
		if err != nil {
			return nil, err
		}
		if key == "messages" {
			st.messagesValue = body[valueStart:valueEnd]
		}
		out = append(out, rawjson.Field{
			Key:      key,
			KeyRaw:   body[keyStart:keyEnd],
			ValueRaw: body[valueStart:valueEnd],
		})
		i = locateSkipSpace(body, valueEnd)
		if i >= len(body) {
			return nil, errors.New("rawjson: unterminated object")
		}
		if body[i] == ',' {
			i++
			continue
		}
		if body[i] == '}' {
			i++
			if locateSkipSpace(body, i) != len(body) {
				return nil, errors.New("rawjson: trailing data")
			}
			return out, nil
		}
		return nil, errors.New("rawjson: bad object")
	}
}

func (st *locateOpenAIState) resetMessages() {
	st.located = nil
	st.legacyPending = false
	st.legacyName = ""
	st.semanticErr = nil
	st.msgIndex = 0
}

// locateScanMessagesArray mimics rawjson's nested array scan (what
// ObjectFields uses for the messages value) while running message semantics
// as each complete object is validated.
func locateScanMessagesArray(body []byte, i int, st *locateOpenAIState) (int, error) {
	i++ // '['
	i = locateSkipSpace(body, i)
	if i < len(body) && body[i] == ']' {
		return i + 1, nil
	}
	for {
		i = locateSkipSpace(body, i)
		if i < len(body) && body[i] == '{' {
			start := i
			end, fields, err := locateScanMessageObject(body, i)
			if err != nil {
				return 0, err
			}
			fields.objectRaw = body[start:end]
			st.processRawMessage(&fields, true)
			i = end
		} else {
			end, err := locateScanValue(body, i)
			if err != nil {
				return 0, err
			}
			st.processRawMessage(nil, false)
			i = end
		}
		i = locateSkipSpace(body, i)
		if i >= len(body) {
			return 0, errors.New("rawjson: unterminated array")
		}
		if body[i] == ',' {
			i++
			continue
		}
		if body[i] == ']' {
			// Keep the returned capacity identical to len(items), as the
			// original make(..., len(items)) slice did.
			if st.semanticErr == nil {
				st.located = st.located[:len(st.located):len(st.located)]
			}
			return i + 1, nil
		}
		return 0, errors.New("rawjson: bad array")
	}
}

// locateScanMessageObject mimics rawjson.scanValue's object branch (the scan
// used by ObjectFields over the messages array) and records the raw spans of
// the message fields this stage reads.
func locateScanMessageObject(body []byte, i int) (int, locateMessageFields, error) {
	var fields locateMessageFields
	i++ // '{'
	i = locateSkipSpace(body, i)
	if i < len(body) && body[i] == '}' {
		return i + 1, fields, nil
	}
	for {
		i = locateSkipSpace(body, i)
		keyStart := i
		keyEnd, err := locateScanString(body, i)
		if err != nil {
			return 0, fields, err
		}
		id := locateMessageFieldKind(body[keyStart:keyEnd])
		i = locateSkipSpace(body, keyEnd)
		if i >= len(body) || body[i] != ':' {
			return 0, fields, errors.New("rawjson: missing colon")
		}
		valueStart := locateSkipSpace(body, i+1)
		var valueEnd int
		switch id {
		case locateFieldContent:
			fields.contentPresent = true
			if valueStart < len(body) && body[valueStart] == '[' {
				var items [][]byte
				valueEnd, items, err = locateScanArrayItems(body, valueStart)
				if err != nil {
					return 0, fields, err
				}
				fields.contentRaw = body[valueStart:valueEnd]
				fields.contentItems = items
				fields.contentFieldRaw = body[keyStart:valueEnd]
			} else {
				valueEnd, err = locateScanValue(body, valueStart)
				if err != nil {
					return 0, fields, err
				}
				fields.contentRaw = body[valueStart:valueEnd]
				fields.contentItems = nil
				fields.contentFieldRaw = body[keyStart:valueEnd]
			}
		case locateFieldToolCalls:
			if valueStart < len(body) && body[valueStart] == '[' {
				var items [][]byte
				valueEnd, items, err = locateScanArrayItems(body, valueStart)
				if err != nil {
					return 0, fields, err
				}
				fields.toolCallsRaw = body[valueStart:valueEnd]
				fields.toolCallItems = items
			} else {
				valueEnd, err = locateScanValue(body, valueStart)
				if err != nil {
					return 0, fields, err
				}
				fields.toolCallsRaw = body[valueStart:valueEnd]
				fields.toolCallItems = nil
			}
		default:
			valueEnd, err = locateScanValue(body, valueStart)
			if err != nil {
				return 0, fields, err
			}
			raw := body[valueStart:valueEnd]
			switch id {
			case locateFieldRole:
				fields.roleRaw = raw
			case locateFieldReasoningContent:
				fields.reasoningRaw = raw
				fields.reasoningField = body[keyStart:valueEnd]
				fields.reasoningPresent = true
			case locateFieldFunctionCall:
				fields.functionCallRaw = raw
				fields.functionCallField = body[keyStart:valueEnd]
			case locateFieldToolCallID:
				fields.toolCallIDRaw = raw
			case locateFieldName:
				fields.nameRaw = raw
			}
		}
		i = locateSkipSpace(body, valueEnd)
		if i >= len(body) {
			return 0, fields, errors.New("rawjson: unterminated object")
		}
		if body[i] == ',' {
			i++
			continue
		}
		if body[i] == '}' {
			return i + 1, fields, nil
		}
		return 0, fields, errors.New("rawjson: bad object")
	}
}

func (st *locateOpenAIState) processRawMessage(fields *locateMessageFields, isObject bool) {
	if st.semanticErr != nil {
		return
	}
	index := st.msgIndex
	if !isObject {
		st.semanticErr = fmt.Errorf("openai: messages[%d] must be an object: %w", index, errors.New("rawjson: not an object"))
		return
	}
	msg, err := locateMessageFromFields(fields, index)
	if err != nil {
		st.semanticErr = err
		return
	}
	if st.legacyPending && msg.role != "function" {
		st.semanticErr = fmt.Errorf("openai: messages[%d] missing function result for function call %q", index, st.legacyName)
		return
	}
	hasLegacy := false
	for _, call := range msg.toolCalls {
		if call.legacy {
			hasLegacy = true
			st.legacyName = ""
		}
	}
	if st.legacyPending && msg.role == "function" {
		st.legacyPending = false
	}
	if hasLegacy {
		st.legacyPending = true
	}
	st.located = append(st.located, msg)
	st.msgIndex++
}

func locateMessageFromFields(fields *locateMessageFields, index int) (locatedMessage, error) {
	roleRaw := fields.roleRaw
	if roleRaw == nil {
		return locatedMessage{}, fmt.Errorf("openai: messages[%d] missing role", index)
	}
	role, ok := locateRoleToken(roleRaw)
	if !ok {
		return locatedMessage{}, fmt.Errorf("openai: messages[%d].role must be a string", index)
	}
	msg := locatedMessage{role: role}
	switch role {
	case "tool":
		idRaw := fields.toolCallIDRaw
		if idRaw == nil {
			return locatedMessage{}, fmt.Errorf("openai: messages[%d] tool result missing tool_call_id", index)
		}
		id, ok := locateDecodeStringToken(idRaw)
		if !ok {
			return locatedMessage{}, fmt.Errorf("openai: messages[%d].tool_call_id must be a string", index)
		}
		parts, err := locateRequiredContent(fields.contentRaw, fields.contentItems, index)
		if err != nil {
			return locatedMessage{}, err
		}
		msg.result = &locatedResult{id: id, raw: fields.objectRaw, parts: parts}
		return msg, nil
	case "function":
		nameRaw := fields.nameRaw
		if nameRaw == nil {
			return locatedMessage{}, fmt.Errorf("openai: messages[%d] function result missing name", index)
		}
		name, ok := locateDecodeStringToken(nameRaw)
		if !ok || name == "" {
			return locatedMessage{}, fmt.Errorf("openai: messages[%d] function result name must be a non-empty string", index)
		}
		contentRaw := fields.contentRaw
		if contentRaw == nil {
			return locatedMessage{}, fmt.Errorf("openai: messages[%d] function result missing content", index)
		}
		if !isStringToken(contentRaw) {
			return locatedMessage{}, fmt.Errorf("openai: messages[%d] function result content must be a string", index)
		}
		msg.result = &locatedResult{name: name, legacy: true, raw: fields.objectRaw, parts: []locatedPart{{raw: contentRaw}}}
		return msg, nil
	case "assistant":
		if fields.reasoningPresent {
			msg.hasReasoning = true
			msg.reasoningFieldRaw = fields.reasoningField
		}
		hasContent := false
		if fields.contentPresent {
			msg.hasContentField = true
			msg.contentFieldRaw = fields.contentFieldRaw
			trimmed := bytes.TrimSpace(fields.contentRaw)
			if len(trimmed) > 0 && !bytes.Equal(trimmed, []byte("null")) {
				hasContent = true
				parts, err := locateContentParts(fields.contentRaw, fields.contentItems, index)
				if err != nil {
					return locatedMessage{}, err
				}
				msg.parts = parts
			}
		}
		hasToolCalls := locateFieldNonEmpty(fields.toolCallsRaw)
		hasFunctionCall := locateFieldNonEmpty(fields.functionCallRaw)
		if !hasContent && !hasToolCalls && !hasFunctionCall && !msg.hasReasoning {
			return locatedMessage{}, fmt.Errorf("openai: messages[%d] assistant content is required unless tool_calls or function_call is present", index)
		}
		if hasToolCalls && hasFunctionCall {
			return locatedMessage{}, fmt.Errorf("openai: messages[%d] cannot contain both tool_calls and function_call", index)
		}
		if hasFunctionCall {
			callRaw := fields.functionCallRaw
			if !bytes.HasPrefix(bytes.TrimSpace(callRaw), []byte("{")) {
				return locatedMessage{}, fmt.Errorf("openai: messages[%d].function_call must be an object", index)
			}
			msg.toolCalls = append(msg.toolCalls, locatedToolCall{raw: fields.functionCallField, value: callRaw, legacy: true})
			return msg, nil
		}
		if !hasToolCalls {
			return msg, nil
		}
		toolCallsRaw := fields.toolCallsRaw
		trimmed := bytes.TrimSpace(toolCallsRaw)
		if trimmed[0] != '[' {
			return locatedMessage{}, fmt.Errorf("openai: messages[%d].tool_calls must be an array", index)
		}
		for i := range fields.toolCallItems {
			msg.toolCalls = append(msg.toolCalls, locatedToolCall{raw: fields.toolCallItems[i], value: fields.toolCallItems[i]})
		}
		return msg, nil
	default:
		parts, err := locateRequiredContent(fields.contentRaw, fields.contentItems, index)
		if err != nil {
			return locatedMessage{}, err
		}
		msg.parts = parts
		msg.hasContentField = fields.contentPresent
		msg.contentFieldRaw = fields.contentFieldRaw
		return msg, nil
	}
}

func locateFieldNonEmpty(raw []byte) bool {
	if raw == nil {
		return false
	}
	trimmed := bytes.TrimSpace(raw)
	return len(trimmed) > 0 && !bytes.Equal(trimmed, []byte("null"))
}

// locateRequiredContent is the map-lookup-free equivalent of the old helper:
// raw == nil means the field is absent.
func locateRequiredContent(raw []byte, items [][]byte, index int) ([]locatedPart, error) {
	if raw == nil {
		return nil, fmt.Errorf("openai: messages[%d] missing content", index)
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil, fmt.Errorf("openai: messages[%d] content must not be null", index)
	}
	return locateContentParts(raw, items, index)
}

func locateContentParts(raw []byte, items [][]byte, index int) ([]locatedPart, error) {
	if len(raw) == 0 {
		return nil, fmt.Errorf("openai: messages[%d] missing content", index)
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil, fmt.Errorf("openai: messages[%d] content must not be null", index)
	}
	switch trimmed[0] {
	case '"':
		return []locatedPart{{raw: raw}}, nil
	case '[':
		parts := make([]locatedPart, 0, len(items))
		for i := range items {
			parts = append(parts, locatedPart{raw: items[i], objectRequired: true})
		}
		return parts, nil
	default:
		return nil, fmt.Errorf("openai: messages[%d].content must be a string or array", index)
	}
}

// --- Fast, non-copying JSON scanning (identical errors to rawjson) ---

const (
	locateSWARLSB = 0x0101010101010101
	locateSWARMSB = 0x8080808080808080
)

// locateHasSpecialByte reports whether w contains a double quote, backslash,
// or a byte below 0x20. False positives are possible, false negatives are not.
func locateHasSpecialByte(w uint64) bool {
	const (
		quote     = 0x2222222222222222
		backslash = 0x5c5c5c5c5c5c5c5c
		high3     = 0xe0e0e0e0e0e0e0e0
	)
	q := w ^ quote
	b := w ^ backslash
	// A byte below 0x20 has its top three bits clear.
	c := w & high3
	m := (q-locateSWARLSB)&^q | (b-locateSWARLSB)&^b | (c-locateSWARLSB)&^c
	return m&locateSWARMSB != 0
}

func locateIsSpace(c byte) bool {
	return c == ' ' || c == '\t' || c == '\n' || c == '\r'
}

func locateSkipSpace(b []byte, i int) int {
	for i < len(b) && locateIsSpace(b[i]) {
		i++
	}
	return i
}

func locateScanString(b []byte, i int) (int, error) {
	if i >= len(b) || b[i] != '"' {
		return 0, errors.New("rawjson: expected string")
	}
	i++
scan:
	for i < len(b) {
		for i+8 <= len(b) {
			w := binary.LittleEndian.Uint64(b[i:])
			if locateHasSpecialByte(w) {
				break
			}
			i += 8
		}
		for i < len(b) {
			c := b[i]
			switch {
			case c == '"':
				return i + 1, nil
			case c == '\\':
				i++
				if i >= len(b) {
					return 0, errors.New("rawjson: unterminated escape")
				}
				switch b[i] {
				case '"', '\\', '/', 'b', 'f', 'n', 'r', 't':
					i++
				case 'u':
					if i+4 >= len(b) {
						return 0, errors.New("rawjson: short unicode escape")
					}
					for j := 1; j <= 4; j++ {
						c := b[i+j]
						if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')) {
							return 0, errors.New("rawjson: bad unicode escape")
						}
					}
					i += 5
				default:
					return 0, errors.New("rawjson: bad escape")
				}
				continue scan
			case c < 0x20:
				return 0, errors.New("rawjson: control in string")
			default:
				i++
			}
		}
		break
	}
	return 0, errors.New("rawjson: unterminated string")
}

func locateScanNumber(b []byte, i int) (int, error) {
	start := i
	if i < len(b) && b[i] == '-' {
		i++
	}
	if i >= len(b) {
		return 0, errors.New("rawjson: bad number")
	}
	if b[i] == '0' {
		i++
	} else if b[i] >= '1' && b[i] <= '9' {
		for i < len(b) && b[i] >= '0' && b[i] <= '9' {
			i++
		}
	} else {
		return 0, errors.New("rawjson: bad number")
	}
	if i < len(b) && b[i] == '.' {
		i++
		if i >= len(b) || b[i] < '0' || b[i] > '9' {
			return 0, errors.New("rawjson: bad number")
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
			return 0, errors.New("rawjson: bad number")
		}
		for i < len(b) && b[i] >= '0' && b[i] <= '9' {
			i++
		}
	}
	if i == start {
		return 0, errors.New("rawjson: bad number")
	}
	return i, nil
}

func locateScanValue(b []byte, i int) (int, error) {
	i = locateSkipSpace(b, i)
	if i >= len(b) {
		return 0, errors.New("rawjson: missing value")
	}
	switch b[i] {
	case '"':
		return locateScanString(b, i)
	case '{':
		i++
		i = locateSkipSpace(b, i)
		if i < len(b) && b[i] == '}' {
			return i + 1, nil
		}
		for {
			i = locateSkipSpace(b, i)
			end, err := locateScanString(b, i)
			if err != nil {
				return 0, err
			}
			i = end
			i = locateSkipSpace(b, i)
			if i >= len(b) || b[i] != ':' {
				return 0, errors.New("rawjson: missing colon")
			}
			i, err = locateScanValue(b, i+1)
			if err != nil {
				return 0, err
			}
			i = locateSkipSpace(b, i)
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
	case '[':
		i++
		i = locateSkipSpace(b, i)
		if i < len(b) && b[i] == ']' {
			return i + 1, nil
		}
		for {
			end, err := locateScanValue(b, i)
			if err != nil {
				return 0, err
			}
			i = locateSkipSpace(b, end)
			if i >= len(b) {
				return 0, errors.New("rawjson: unterminated array")
			}
			if b[i] == ',' {
				i++
				continue
			}
			if b[i] == ']' {
				return i + 1, nil
			}
			return 0, errors.New("rawjson: bad array")
		}
	case 't':
		if i+4 <= len(b) && string(b[i:i+4]) == "true" {
			return i + 4, nil
		}
	case 'f':
		if i+5 <= len(b) && string(b[i:i+5]) == "false" {
			return i + 5, nil
		}
	case 'n':
		if i+4 <= len(b) && string(b[i:i+4]) == "null" {
			return i + 4, nil
		}
	default:
		return locateScanNumber(b, i)
	}
	return 0, errors.New("rawjson: invalid literal")
}

// locateScanArrayItems mimics rawjson.scanValue's array branch and also
// returns each element's raw span (without leading whitespace), matching
// rawjson.ArrayItems item boundaries. It deliberately does not check for
// trailing data: the value is embedded in a larger document.
func locateScanArrayItems(b []byte, i int) (int, [][]byte, error) {
	i++ // '['
	i = locateSkipSpace(b, i)
	if i < len(b) && b[i] == ']' {
		return i + 1, nil, nil
	}
	var out [][]byte
	for {
		i = locateSkipSpace(b, i)
		start := i
		end, err := locateScanValue(b, i)
		if err != nil {
			return 0, nil, err
		}
		out = append(out, b[start:end])
		i = locateSkipSpace(b, end)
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

// --- String/key helpers (fast paths preserve identity.DecodeStringToken) ---

func locateDecodeKey(raw []byte) (string, error) {
	if len(raw) >= 2 && raw[0] == '"' && raw[len(raw)-1] == '"' {
		inner := raw[1 : len(raw)-1]
		if bytes.IndexByte(inner, '\\') < 0 && utf8.Valid(inner) {
			return string(inner), nil
		}
	}
	return rawjson.DecodeString(raw)
}

func locateDecodeStringToken(raw []byte) (string, bool) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '"' {
		return "", false
	}
	if len(trimmed) >= 2 && trimmed[len(trimmed)-1] == '"' {
		inner := trimmed[1 : len(trimmed)-1]
		if bytes.IndexByte(inner, '\\') < 0 && utf8.Valid(inner) {
			return string(inner), true
		}
	}
	decoded, err := rawjson.DecodeString(trimmed)
	if err != nil {
		return "", false
	}
	return decoded, true
}

func locateRoleToken(raw []byte) (string, bool) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '"' {
		return "", false
	}
	switch {
	case locateTokenEquals(trimmed, `"tool"`):
		return "tool", true
	case locateTokenEquals(trimmed, `"function"`):
		return "function", true
	case locateTokenEquals(trimmed, `"assistant"`):
		return "assistant", true
	case locateTokenEquals(trimmed, `"system"`):
		return "system", true
	case locateTokenEquals(trimmed, `"user"`):
		return "user", true
	case locateTokenEquals(trimmed, `"developer"`):
		return "developer", true
	}
	return locateDecodeStringToken(raw)
}

func locateTokenEquals(raw []byte, lit string) bool {
	if len(raw) != len(lit) {
		return false
	}
	for i := 0; i < len(lit); i++ {
		if raw[i] != lit[i] {
			return false
		}
	}
	return true
}

func locateBytesEqualString(b []byte, s string) bool {
	if len(b) != len(s) {
		return false
	}
	for i := 0; i < len(s); i++ {
		if b[i] != s[i] {
			return false
		}
	}
	return true
}

type locateMessageFieldID uint8

const (
	locateFieldOther locateMessageFieldID = iota
	locateFieldRole
	locateFieldContent
	locateFieldReasoningContent
	locateFieldToolCalls
	locateFieldFunctionCall
	locateFieldToolCallID
	locateFieldName
)

// locateMessageFieldKind matches a message key token against the known field
// names. Escaped keys are decoded so `"\u0072ole"` still matches "role".
func locateMessageFieldKind(raw []byte) locateMessageFieldID {
	if len(raw) >= 2 {
		inner := raw[1 : len(raw)-1]
		switch len(inner) {
		case 4:
			if locateBytesEqualString(inner, "role") {
				return locateFieldRole
			}
			if locateBytesEqualString(inner, "name") {
				return locateFieldName
			}
		case 7:
			if locateBytesEqualString(inner, "content") {
				return locateFieldContent
			}
		case 10:
			if locateBytesEqualString(inner, "tool_calls") {
				return locateFieldToolCalls
			}
		case 12:
			if locateBytesEqualString(inner, "tool_call_id") {
				return locateFieldToolCallID
			}
		case 13:
			if locateBytesEqualString(inner, "function_call") {
				return locateFieldFunctionCall
			}
		case 17:
			if locateBytesEqualString(inner, "reasoning_content") {
				return locateFieldReasoningContent
			}
		}
	}
	if bytes.IndexByte(raw, '\\') >= 0 {
		decoded, err := rawjson.DecodeString(raw)
		if err != nil {
			return locateFieldOther
		}
		switch decoded {
		case "role":
			return locateFieldRole
		case "content":
			return locateFieldContent
		case "reasoning_content":
			return locateFieldReasoningContent
		case "tool_calls":
			return locateFieldToolCalls
		case "function_call":
			return locateFieldFunctionCall
		case "tool_call_id":
			return locateFieldToolCallID
		case "name":
			return locateFieldName
		}
	}
	return locateFieldOther
}
