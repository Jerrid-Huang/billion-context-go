package anthropic

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"unicode/utf8"

	"billioncontext/internal/pipeline/rawjson"
)

// Stage 1 of the Anthropic parse: locate top-level fields, each message's role,
// and the complete raw content blocks. Content-part internals are left to the
// hash stage.

type anthLocatedPart struct {
	raw            []byte
	objectRequired bool
}

type anthLocatedMessage struct {
	role  string
	parts []anthLocatedPart
}

// anthLocateState accumulates the scan of the last "messages" field. Semantic
// errors are deferred until the whole body has been validated, matching the
// original two-pass implementation where rawjson.ObjectFields rejected any
// JSON syntax error before message semantics were checked.
type anthLocateState struct {
	located         []anthLocatedMessage
	semanticErr     error
	messagesSeen    bool
	messagesIsArray bool
	originalSystem  []byte
	hasSystem       bool
}

func (st *anthLocateState) resetMessages() {
	st.located = nil
	st.semanticErr = nil
}

func locateAnthropic(body []byte) ([]rawjson.Field, []anthLocatedMessage, []byte, bool, error) {
	var st anthLocateState
	fields, err := anthScanTop(body, &st)
	if err != nil {
		return nil, nil, nil, false, fmt.Errorf("anthropic: invalid request body: %w", err)
	}
	if !st.messagesSeen {
		return nil, nil, nil, false, errors.New("anthropic: missing messages field")
	}
	if !st.messagesIsArray {
		return nil, nil, nil, false, errors.New("anthropic: messages must be an array")
	}
	if st.semanticErr != nil {
		return nil, nil, nil, false, st.semanticErr
	}
	return fields, st.located, st.originalSystem, st.hasSystem, nil
}

// anthScanTop scans the top-level request object once, recording the raw spans
// of its fields and running message semantics while scanning the last
// "messages" array. It reproduces rawjson.ObjectFields' exact JSON errors.
func anthScanTop(body []byte, st *anthLocateState) ([]rawjson.Field, error) {
	i := anthSkipSpace(body, 0)
	if i >= len(body) || body[i] != '{' {
		return nil, errors.New("rawjson: not an object")
	}
	i++
	i = anthSkipSpace(body, i)
	if i < len(body) && body[i] == '}' {
		if anthSkipSpace(body, i+1) != len(body) {
			return nil, errors.New("rawjson: trailing data")
		}
		return []rawjson.Field{}, nil
	}
	var out []rawjson.Field
	for {
		i = anthSkipSpace(body, i)
		if i >= len(body) || body[i] != '"' {
			return nil, errors.New("rawjson: expected key")
		}
		keyStart := i
		keyEnd, err := anthScanString(body, i)
		if err != nil {
			return nil, err
		}
		key, err := anthDecodeKey(body[keyStart:keyEnd])
		if err != nil {
			return nil, err
		}
		i = anthSkipSpace(body, keyEnd)
		if i >= len(body) || body[i] != ':' {
			return nil, errors.New("rawjson: expected colon")
		}
		valueStart := anthSkipSpace(body, i+1)
		var valueEnd int
		switch key {
		case "messages":
			st.resetMessages()
			st.messagesSeen = true
			if valueStart < len(body) && body[valueStart] == '[' {
				st.messagesIsArray = true
				st.located = make([]anthLocatedMessage, 0, 0)
				valueEnd, err = st.scanMessagesArray(body, valueStart)
			} else {
				st.messagesIsArray = false
				valueEnd, err = anthScanValue(body, valueStart)
			}
		case "system":
			valueEnd, err = anthScanValue(body, valueStart)
			if err == nil {
				st.originalSystem = body[valueStart:valueEnd]
				st.hasSystem = true
			}
		default:
			valueEnd, err = anthScanValue(body, valueStart)
		}
		if err != nil {
			return nil, err
		}
		out = append(out, rawjson.Field{
			Key:      key,
			KeyRaw:   body[keyStart:keyEnd],
			ValueRaw: body[valueStart:valueEnd],
		})
		i = anthSkipSpace(body, valueEnd)
		if i >= len(body) {
			return nil, errors.New("rawjson: unterminated object")
		}
		if body[i] == ',' {
			i++
			continue
		}
		if body[i] == '}' {
			i++
			if anthSkipSpace(body, i) != len(body) {
				return nil, errors.New("rawjson: trailing data")
			}
			return out, nil
		}
		return nil, errors.New("rawjson: bad object")
	}
}

// scanMessagesArray mimics rawjson.scanValue's array branch over the messages
// value while locating each message object. Item semantics are evaluated in
// order, but errors are deferred so JSON errors keep precedence.
func (st *anthLocateState) scanMessagesArray(body []byte, i int) (int, error) {
	i++ // '['
	i = anthSkipSpace(body, i)
	if i < len(body) && body[i] == ']' {
		return i + 1, nil
	}
	for {
		i = anthSkipSpace(body, i)
		if i < len(body) && body[i] == '{' {
			end, fields, err := anthScanMessageObject(body, i)
			if err != nil {
				return 0, err
			}
			if st.semanticErr == nil {
				msg, err := anthMessageFromFields(&fields)
				if err != nil {
					st.semanticErr = err
				} else {
					st.located = append(st.located, msg)
				}
			}
			i = end
		} else {
			end, err := anthScanValue(body, i)
			if err != nil {
				return 0, err
			}
			if st.semanticErr == nil {
				st.semanticErr = fmt.Errorf("anthropic: invalid message: %w", errors.New("rawjson: not an object"))
			}
			i = end
		}
		i = anthSkipSpace(body, i)
		if i >= len(body) {
			return 0, errors.New("rawjson: unterminated array")
		}
		if body[i] == ',' {
			i++
			continue
		}
		if body[i] == ']' {
			// Match the capacity of the original make(..., len(items)) slice.
			if st.semanticErr == nil {
				st.located = st.located[:len(st.located):len(st.located)]
			}
			return i + 1, nil
		}
		return 0, errors.New("rawjson: bad array")
	}
}

// anthMessageFields holds the last-wins raw spans of the message fields this
// stage reads. contentParts captures the block array item spans in the same
// scan, so locate never rescans a content array.
type anthMessageFields struct {
	roleRaw      []byte
	contentRaw   []byte
	contentParts []anthLocatedPart
}

// anthScanMessageObject mimics rawjson.scanValue's object branch (the scan the
// top-level object performs over the messages array) while recording the raw
// spans of role/content and the raw content block items.
func anthScanMessageObject(body []byte, i int) (int, anthMessageFields, error) {
	var fields anthMessageFields
	i++ // '{'
	i = anthSkipSpace(body, i)
	if i < len(body) && body[i] == '}' {
		return i + 1, fields, nil
	}
	for {
		i = anthSkipSpace(body, i)
		keyStart := i
		keyEnd, err := anthScanString(body, i)
		if err != nil {
			return 0, fields, err
		}
		id := anthMessageFieldKind(body[keyStart:keyEnd])
		i = anthSkipSpace(body, keyEnd)
		if i >= len(body) || body[i] != ':' {
			return 0, fields, errors.New("rawjson: missing colon")
		}
		valueStart := anthSkipSpace(body, i+1)
		var valueEnd int
		switch id {
		case anthMsgFieldContent:
			if valueStart < len(body) && body[valueStart] == '[' {
				var parts []anthLocatedPart
				valueEnd, parts, err = anthScanContentParts(body, valueStart)
				if err != nil {
					return 0, fields, err
				}
				fields.contentRaw = body[valueStart:valueEnd]
				fields.contentParts = parts
			} else {
				valueEnd, err = anthScanValue(body, valueStart)
				if err != nil {
					return 0, fields, err
				}
				fields.contentRaw = body[valueStart:valueEnd]
				fields.contentParts = nil
			}
		default:
			valueEnd, err = anthScanValue(body, valueStart)
			if err != nil {
				return 0, fields, err
			}
			if id == anthMsgFieldRole {
				fields.roleRaw = body[valueStart:valueEnd]
			}
		}
		i = anthSkipSpace(body, valueEnd)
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

// anthScanContentParts mimics rawjson.scanValue's array branch and records
// each item's raw span as a located part with the same capacity as the
// original make(..., len(items)) slice.
func anthScanContentParts(body []byte, i int) (int, []anthLocatedPart, error) {
	i++ // '['
	i = anthSkipSpace(body, i)
	if i < len(body) && body[i] == ']' {
		return i + 1, make([]anthLocatedPart, 0, 0), nil
	}
	parts := make([]anthLocatedPart, 0, 0)
	for {
		i = anthSkipSpace(body, i)
		start := i
		end, err := anthScanValue(body, i)
		if err != nil {
			return 0, nil, err
		}
		parts = append(parts, anthLocatedPart{raw: body[start:end], objectRequired: true})
		i = anthSkipSpace(body, end)
		if i >= len(body) {
			return 0, nil, errors.New("rawjson: unterminated array")
		}
		if body[i] == ',' {
			i++
			continue
		}
		if body[i] == ']' {
			return i + 1, parts[:len(parts):len(parts)], nil
		}
		return 0, nil, errors.New("rawjson: bad array")
	}
}

func anthMessageFromFields(fields *anthMessageFields) (anthLocatedMessage, error) {
	if fields.roleRaw == nil {
		return anthLocatedMessage{}, errors.New("anthropic: message missing role")
	}
	role, err := anthDecodeRole(fields.roleRaw)
	if err != nil {
		return anthLocatedMessage{}, fmt.Errorf("anthropic: invalid message role: %w", err)
	}
	if fields.contentRaw == nil {
		return anthLocatedMessage{}, errors.New("anthropic: message missing content")
	}
	msg := anthLocatedMessage{role: role}
	switch trimmedFirst(fields.contentRaw) {
	case '"':
		msg.parts = []anthLocatedPart{{raw: fields.contentRaw}}
	case '[':
		msg.parts = fields.contentParts
	default:
		return anthLocatedMessage{}, errors.New("anthropic: message content must be a string or block array")
	}
	return msg, nil
}

// --- Fast, non-copying JSON scanning (identical errors to rawjson) ---

const (
	anthSWARLSB = 0x0101010101010101
	anthSWARMSB = 0x8080808080808080
)

// anthHasSpecialByte reports whether w contains a double quote, backslash, or
// a byte below 0x20. False positives are possible, false negatives are not.
func anthHasSpecialByte(w uint64) bool {
	const (
		quote     = 0x2222222222222222
		backslash = 0x5c5c5c5c5c5c5c5c
		high3     = 0xe0e0e0e0e0e0e0e0
	)
	q := w ^ quote
	bs := w ^ backslash
	c := w & high3
	m := (q-anthSWARLSB)&^q | (bs-anthSWARLSB)&^bs | (c-anthSWARLSB)&^c
	return m&anthSWARMSB != 0
}

func anthIsSpace(c byte) bool {
	return c == ' ' || c == '\t' || c == '\n' || c == '\r'
}

func anthSkipSpace(b []byte, i int) int {
	for i < len(b) && anthIsSpace(b[i]) {
		i++
	}
	return i
}

func anthScanString(b []byte, i int) (int, error) {
	if i >= len(b) || b[i] != '"' {
		return 0, errors.New("rawjson: expected string")
	}
	i++
scan:
	for i < len(b) {
		for i+8 <= len(b) {
			w := binary.LittleEndian.Uint64(b[i:])
			if anthHasSpecialByte(w) {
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

func anthScanNumber(b []byte, i int) (int, error) {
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

func anthScanValue(b []byte, i int) (int, error) {
	i = anthSkipSpace(b, i)
	if i >= len(b) {
		return 0, errors.New("rawjson: missing value")
	}
	switch b[i] {
	case '"':
		return anthScanString(b, i)
	case '{':
		i++
		i = anthSkipSpace(b, i)
		if i < len(b) && b[i] == '}' {
			return i + 1, nil
		}
		for {
			i = anthSkipSpace(b, i)
			end, err := anthScanString(b, i)
			if err != nil {
				return 0, err
			}
			i = end
			i = anthSkipSpace(b, i)
			if i >= len(b) || b[i] != ':' {
				return 0, errors.New("rawjson: missing colon")
			}
			i, err = anthScanValue(b, i+1)
			if err != nil {
				return 0, err
			}
			i = anthSkipSpace(b, i)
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
		i = anthSkipSpace(b, i)
		if i < len(b) && b[i] == ']' {
			return i + 1, nil
		}
		for {
			end, err := anthScanValue(b, i)
			if err != nil {
				return 0, err
			}
			i = anthSkipSpace(b, end)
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
		if i+4 <= len(b) && b[i+1] == 'r' && b[i+2] == 'u' && b[i+3] == 'e' {
			return i + 4, nil
		}
	case 'f':
		if i+5 <= len(b) && b[i+1] == 'a' && b[i+2] == 'l' && b[i+3] == 's' && b[i+4] == 'e' {
			return i + 5, nil
		}
	case 'n':
		if i+4 <= len(b) && b[i+1] == 'u' && b[i+2] == 'l' && b[i+3] == 'l' {
			return i + 4, nil
		}
	default:
		return anthScanNumber(b, i)
	}
	return 0, errors.New("rawjson: invalid literal")
}

// --- String/key helpers (fast paths preserve identity.DecodeStringToken) ---

// anthSimpleStringInner returns the bytes of a validated JSON string token when
// it has no escapes and is valid UTF-8, so decoding is the identity function.
// Callers only pass tokens already validated by the scanner above.
func anthSimpleStringInner(trimmed []byte) ([]byte, bool) {
	if len(trimmed) < 2 || trimmed[0] != '"' || trimmed[len(trimmed)-1] != '"' {
		return nil, false
	}
	inner := trimmed[1 : len(trimmed)-1]
	if bytes.IndexByte(inner, '\\') >= 0 || !utf8.Valid(inner) {
		return nil, false
	}
	return inner, true
}

func anthDecodeKey(raw []byte) (string, error) {
	if inner, ok := anthSimpleStringInner(raw); ok {
		return string(inner), nil
	}
	return rawjson.DecodeString(raw)
}

func anthDecodeStringToken(raw []byte) (string, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '"' {
		return "", errors.New("expected JSON string")
	}
	if inner, ok := anthSimpleStringInner(trimmed); ok {
		return string(inner), nil
	}
	return rawjson.DecodeString(trimmed)
}

// anthTokenIs reports whether raw is exactly the JSON token for the literal
// string lit. It is only used on scanner-produced value spans, which have no
// surrounding whitespace.
func anthTokenIs(raw []byte, lit string) bool {
	if len(raw) != len(lit)+2 || raw[0] != '"' || raw[len(raw)-1] != '"' {
		return false
	}
	for i := 0; i < len(lit); i++ {
		if raw[i+1] != lit[i] {
			return false
		}
	}
	return true
}

func anthDecodeRole(raw []byte) (string, error) {
	switch {
	case anthTokenIs(raw, "user"):
		return "user", nil
	case anthTokenIs(raw, "assistant"):
		return "assistant", nil
	case anthTokenIs(raw, "system"):
		return "system", nil
	}
	return anthDecodeStringToken(raw)
}

func anthBytesEqualString(b []byte, s string) bool {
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

type anthMessageFieldID uint8

const (
	anthMsgFieldOther anthMessageFieldID = iota
	anthMsgFieldRole
	anthMsgFieldContent
)

// anthMessageFieldKind matches a message key token against the known field
// names. Escaped keys are decoded so "\u0072ole" still matches "role".
func anthMessageFieldKind(raw []byte) anthMessageFieldID {
	if len(raw) >= 2 {
		inner := raw[1 : len(raw)-1]
		switch len(inner) {
		case 4:
			if anthBytesEqualString(inner, "role") {
				return anthMsgFieldRole
			}
		case 7:
			if anthBytesEqualString(inner, "content") {
				return anthMsgFieldContent
			}
		}
	}
	if bytes.IndexByte(raw, '\\') >= 0 {
		if decoded, err := rawjson.DecodeString(raw); err == nil {
			switch decoded {
			case "role":
				return anthMsgFieldRole
			case "content":
				return anthMsgFieldContent
			}
		}
	}
	return anthMsgFieldOther
}
