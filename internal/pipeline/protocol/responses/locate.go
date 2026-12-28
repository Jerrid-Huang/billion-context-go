package responses

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"log"
	"unicode/utf8"

	"billioncontext/internal/identity"
	"billioncontext/internal/pipeline/rawjson"
)

// Stage 1 of the Responses parse: locate top-level input items and their raw
// content/output payload fragments. No hashes are computed here.

type rItemKind int

const (
	rItemMessage rItemKind = iota
	rItemReasoning
	rItemCall
	rItemResult
	rItemUnplanned
)

type rLocatedPart struct {
	payload []byte // content entry or output value used for hashing
}

type rLocatedItem struct {
	kind            rItemKind
	role            string
	typ             string // protocol type for unplanned items
	family          string // function_call, custom_tool_call, or web_search_call
	itemRaw         []byte
	contentFieldRaw []byte // message: complete `"content":<value>` field fragment
	inputStringRaw  []byte // bare string input: complete JSON string token
	parts           []rLocatedPart
	index           int

	// Raw field spans collected by the stage-1 scan. Last duplicate key wins,
	// matching fieldOf. They let stage 2 run without rescanning the item JSON.
	callID    string // decoded call_id for tool result items
	callIDRaw []byte
	nameRaw   []byte
	argsRaw   []byte // arguments for function_call, input for custom_tool_call
}

// rspItemFields holds the item field value spans the locate pass cares about.
type rspItemFields struct {
	typeRaw         []byte
	roleRaw         []byte
	contentRaw      []byte
	contentFieldRaw []byte
	contentParts    []rLocatedPart
	callIDRaw       []byte
	outputRaw       []byte
	outputParts     []rLocatedPart
	nameRaw         []byte
	argumentsRaw    []byte
	inputRaw        []byte
}

type rspPendingLog struct {
	typ   string
	index int
}

type rspLocateState struct {
	items          []rLocatedItem
	inputWasString bool
	semanticErr    error
	itemIndex      int
	pendingLogs    []rspPendingLog
}

func (st *rspLocateState) resetInput() {
	st.items = nil
	st.inputWasString = false
	st.semanticErr = nil
	st.itemIndex = 0
	st.pendingLogs = nil
}

func locateResponses(body []byte) ([]rawjson.Field, []rLocatedItem, bool, error) {
	var st rspLocateState
	fields, err := rspScanTop(body, &st)
	if err != nil {
		return nil, nil, false, fmt.Errorf("responses: invalid request body: %w", err)
	}
	// The original implementation validated the whole body with
	// rawjson.ObjectFields before locating items, so item warnings only appear
	// after a syntactically valid body. Replay them now.
	for _, pending := range st.pendingLogs {
		log.Printf("warn: responses: unplanned input item type %q at index %d", pending.typ, pending.index)
	}
	if st.semanticErr != nil {
		return nil, nil, false, st.semanticErr
	}
	return fields, st.items, st.inputWasString, nil
}

// rspScanTop scans the top-level request object once, reproducing
// rawjson.ObjectFields' exact JSON errors while collecting items from the
// last "input" field.
func rspScanTop(body []byte, st *rspLocateState) ([]rawjson.Field, error) {
	i := rspSkipSpace(body, 0)
	if i >= len(body) || body[i] != '{' {
		return nil, errors.New("rawjson: not an object")
	}
	i++
	i = rspSkipSpace(body, i)
	if i < len(body) && body[i] == '}' {
		if rspSkipSpace(body, i+1) != len(body) {
			return nil, errors.New("rawjson: trailing data")
		}
		return []rawjson.Field{}, nil
	}
	var out []rawjson.Field
	for {
		i = rspSkipSpace(body, i)
		if i >= len(body) || body[i] != '"' {
			return nil, errors.New("rawjson: expected key")
		}
		keyStart := i
		keyEnd, err := rspScanString(body, i)
		if err != nil {
			return nil, err
		}
		key, err := rspDecodeKey(body[keyStart:keyEnd])
		if err != nil {
			return nil, err
		}
		i = rspSkipSpace(body, keyEnd)
		if i >= len(body) || body[i] != ':' {
			return nil, errors.New("rawjson: expected colon")
		}
		valueStart := rspSkipSpace(body, i+1)
		var valueEnd int
		if key == "input" {
			st.resetInput()
			valueEnd, err = rspScanInputValue(body, valueStart, st)
		} else {
			valueEnd, err = rspScanValue(body, valueStart)
		}
		if err != nil {
			return nil, err
		}
		out = append(out, rawjson.Field{
			Key:      key,
			KeyRaw:   body[keyStart:keyEnd],
			ValueRaw: body[valueStart:valueEnd],
		})
		i = rspSkipSpace(body, valueEnd)
		if i >= len(body) {
			return nil, errors.New("rawjson: unterminated object")
		}
		if body[i] == ',' {
			i++
			continue
		}
		if body[i] == '}' {
			i++
			if rspSkipSpace(body, i) != len(body) {
				return nil, errors.New("rawjson: trailing data")
			}
			return out, nil
		}
		return nil, errors.New("rawjson: bad object")
	}
}

func rspScanInputValue(body []byte, valueStart int, st *rspLocateState) (int, error) {
	if valueStart >= len(body) {
		return rspScanValue(body, valueStart)
	}
	switch body[valueStart] {
	case '"':
		end, err := rspScanString(body, valueStart)
		if err != nil {
			return 0, err
		}
		raw := body[valueStart:end]
		st.inputWasString = true
		st.items = append(st.items, rLocatedItem{
			kind:           rItemMessage,
			role:           "user",
			inputStringRaw: raw,
			parts:          []rLocatedPart{{payload: raw}},
		})
		return end, nil
	case '[':
		st.items = make([]rLocatedItem, 0, 0)
		return rspScanInputArray(body, valueStart, st)
	default:
		end, err := rspScanValue(body, valueStart)
		if err != nil {
			return 0, err
		}
		if body[valueStart] != 'n' {
			st.semanticErr = errors.New("responses: input must be a string or an array")
		}
		return end, nil
	}
}

// rspScanInputArray scans an input array while locating item objects inline.
// It reproduces rawjson's array-scan errors; semantic item errors are deferred
// so later JSON syntax errors keep precedence over earlier item errors.
func rspScanInputArray(body []byte, start int, st *rspLocateState) (int, error) {
	i := start + 1 // '['
	i = rspSkipSpace(body, i)
	if i < len(body) && body[i] == ']' {
		return i + 1, nil
	}
	for {
		i = rspSkipSpace(body, i)
		var end int
		var err error
		if st.semanticErr == nil && i < len(body) && body[i] == '{' {
			itemStart := i
			var fields rspItemFields
			end, fields, err = rspScanItemObject(body, i)
			if err != nil {
				return 0, err
			}
			st.processItem(&fields, body[itemStart:end])
			st.itemIndex++
		} else {
			end, err = rspScanValue(body, i)
			if err != nil {
				return 0, err
			}
			if st.semanticErr == nil {
				st.semanticErr = errors.New("responses: input item must be an object")
			}
			st.itemIndex++
		}
		i = rspSkipSpace(body, end)
		if i >= len(body) {
			return 0, errors.New("rawjson: unterminated array")
		}
		if body[i] == ',' {
			i++
			continue
		}
		if body[i] == ']' {
			return i + 1, nil
		}
		return 0, errors.New("rawjson: bad array")
	}
}

// rspScanItemObject mimics rawjson.scanValue's object branch while recording
// the field spans the item semantics and stage 2 need.
func rspScanItemObject(body []byte, start int) (int, rspItemFields, error) {
	var fields rspItemFields
	i := start + 1 // '{'
	i = rspSkipSpace(body, i)
	if i < len(body) && body[i] == '}' {
		return i + 1, fields, nil
	}
	for {
		i = rspSkipSpace(body, i)
		keyStart := i
		keyEnd, err := rspScanString(body, i)
		if err != nil {
			return 0, fields, err
		}
		kind := rspItemFieldKind(body[keyStart:keyEnd])
		i = rspSkipSpace(body, keyEnd)
		if i >= len(body) || body[i] != ':' {
			return 0, fields, errors.New("rawjson: missing colon")
		}
		valueStart := rspSkipSpace(body, i+1)
		var valueEnd int
		switch kind {
		case rspItemFieldContent:
			if valueStart < len(body) && body[valueStart] == '[' {
				var parts []rLocatedPart
				valueEnd, parts, err = rspScanPartEntries(body, valueStart)
				if err != nil {
					return 0, fields, err
				}
				fields.contentRaw = body[valueStart:valueEnd]
				fields.contentParts = parts
			} else {
				valueEnd, err = rspScanValue(body, valueStart)
				if err != nil {
					return 0, fields, err
				}
				fields.contentRaw = body[valueStart:valueEnd]
				fields.contentParts = nil
			}
			fields.contentFieldRaw = body[keyStart:valueEnd]
		case rspItemFieldOutput:
			if valueStart < len(body) && body[valueStart] == '[' {
				var parts []rLocatedPart
				valueEnd, parts, err = rspScanPartEntries(body, valueStart)
				if err != nil {
					return 0, fields, err
				}
				fields.outputRaw = body[valueStart:valueEnd]
				fields.outputParts = parts
			} else {
				valueEnd, err = rspScanValue(body, valueStart)
				if err != nil {
					return 0, fields, err
				}
				fields.outputRaw = body[valueStart:valueEnd]
				fields.outputParts = nil
			}
		default:
			valueEnd, err = rspScanValue(body, valueStart)
			if err != nil {
				return 0, fields, err
			}
			raw := body[valueStart:valueEnd]
			switch kind {
			case rspItemFieldType:
				fields.typeRaw = raw
			case rspItemFieldRole:
				fields.roleRaw = raw
			case rspItemFieldCallID:
				fields.callIDRaw = raw
			case rspItemFieldName:
				fields.nameRaw = raw
			case rspItemFieldArguments:
				fields.argumentsRaw = raw
			case rspItemFieldInput:
				fields.inputRaw = raw
			}
		}
		i = rspSkipSpace(body, valueEnd)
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

// processItem applies the same validation and item construction as the old
// locateResponsesItem, using spans from the single scan. Errors are recorded
// instead of returned so the enclosing body scan can finish first.
func (st *rspLocateState) processItem(f *rspItemFields, raw []byte) {
	item := rLocatedItem{itemRaw: raw, index: st.itemIndex}
	typ, err := itemTypeFromRaw(f.typeRaw)
	if err != nil {
		st.semanticErr = err
		return
	}
	if typ == "" {
		if f.roleRaw != nil {
			typ = "message"
		} else {
			st.semanticErr = errors.New("responses: input item missing type")
			return
		}
	}
	switch typ {
	case "message":
		roleRaw := f.roleRaw
		if roleRaw == nil {
			st.semanticErr = errors.New("responses: message item missing role")
			return
		}
		if firstByte(roleRaw) != '"' {
			st.semanticErr = errors.New("responses: message role must be a string")
			return
		}
		role, err := rspRoleFromRaw(roleRaw)
		if err != nil {
			st.semanticErr = fmt.Errorf("responses: invalid message role: %w", err)
			return
		}
		contentRaw := f.contentRaw
		if contentRaw == nil {
			st.semanticErr = errors.New("responses: message item missing content")
			return
		}
		if isJSONNull(contentRaw) {
			st.semanticErr = errors.New("responses: message content must not be null")
			return
		}
		item.kind = rItemMessage
		item.role = role
		item.contentFieldRaw = f.contentFieldRaw
		switch firstByte(contentRaw) {
		case '"':
			item.parts = []rLocatedPart{{payload: contentRaw}}
		case '[':
			parts := f.contentParts
			if parts == nil {
				parts = make([]rLocatedPart, 0, 0)
			}
			item.parts = parts
		default:
			st.semanticErr = errors.New("responses: message content must be a string or an array")
			return
		}
		st.items = append(st.items, item)
	case "reasoning":
		item.kind = rItemReasoning
		st.items = append(st.items, item)
	case "function_call", "custom_tool_call":
		item.kind = rItemCall
		item.family = typ
		item.callIDRaw = f.callIDRaw
		item.nameRaw = f.nameRaw
		if typ == "function_call" {
			item.argsRaw = f.argumentsRaw
		} else if typ == "custom_tool_call" {
			item.argsRaw = f.inputRaw
		}
		st.items = append(st.items, item)
	case "function_call_output", "custom_tool_call_output":
		item.kind = rItemResult
		if typ == "custom_tool_call_output" {
			item.family = "custom_tool_call"
		} else {
			item.family = "function_call"
		}
		callID, err := requiredStringSpan(f.callIDRaw, "call_id")
		if err != nil {
			st.semanticErr = fmt.Errorf("responses: tool result %w", err)
			return
		}
		item.callID = callID
		outputRaw := f.outputRaw
		if outputRaw == nil {
			st.semanticErr = errors.New("responses: tool result missing output")
			return
		}
		if isJSONNull(outputRaw) {
			st.semanticErr = errors.New("responses: tool output must not be null")
			return
		}
		switch firstByte(outputRaw) {
		case '"':
			item.parts = []rLocatedPart{{payload: outputRaw}}
		case '[':
			parts := f.outputParts
			if parts == nil {
				parts = make([]rLocatedPart, 0, 0)
			}
			item.parts = parts
		case '{':
			item.parts = []rLocatedPart{{payload: outputRaw}}
		default:
			st.semanticErr = errors.New("responses: tool output must be a string, array, or content part")
			return
		}
		st.items = append(st.items, item)
	default:
		item.kind = rItemUnplanned
		item.typ = typ
		st.items = append(st.items, item)
		st.pendingLogs = append(st.pendingLogs, rspPendingLog{typ: typ, index: st.itemIndex})
	}
}

// rspDecodeString decodes a JSON string token produced by the validated scan.
// Tokens without escapes and with valid UTF-8 take a fast path that matches
// identity.DecodeStringToken's result; everything else uses the slow decoder.
func rspDecodeString(raw []byte) (string, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) >= 2 && trimmed[0] == '"' && trimmed[len(trimmed)-1] == '"' {
		inner := trimmed[1 : len(trimmed)-1]
		if bytes.IndexByte(inner, '\\') < 0 && utf8.Valid(inner) {
			return string(inner), nil
		}
	}
	return identity.DecodeStringToken(trimmed)
}

// requiredStringSpan is requiredStringField for an already-located value span;
// nil means the field is absent.
func requiredStringSpan(raw []byte, key string) (string, error) {
	if raw == nil {
		return "", fmt.Errorf("missing %s", key)
	}
	if firstByte(raw) != '"' {
		return "", fmt.Errorf("%s must be a string", key)
	}
	s, err := rspDecodeString(raw)
	if err != nil {
		return "", fmt.Errorf("invalid %s: %w", key, err)
	}
	return s, nil
}

// rspStringTokenEquals compares a raw JSON string token with a literal body
// (no quotes). Tokens from the validated scan have no surrounding whitespace.
func rspStringTokenEquals(raw []byte, lit string) bool {
	if len(raw) != len(lit)+2 || raw[0] != '"' || raw[len(raw)-1] != '"' {
		return false
	}
	for i := 0; i < len(lit); i++ {
		if raw[1+i] != lit[i] {
			return false
		}
	}
	return true
}

// itemTypeFromRaw is itemTypeString for an already-located value span; nil
// means the field is absent. Known item and content-part types match as raw
// tokens without allocating a decoded string.
func itemTypeFromRaw(raw []byte) (string, error) {
	if raw == nil {
		return "", nil
	}
	if firstByte(raw) != '"' {
		return "", errors.New("responses: item type must be a string")
	}
	switch len(raw) {
	case 6:
		if rspStringTokenEquals(raw, "text") {
			return "text", nil
		}
	case 7:
		if rspStringTokenEquals(raw, "image") {
			return "image", nil
		}
	case 9:
		if rspStringTokenEquals(raw, "message") {
			return "message", nil
		}
		if rspStringTokenEquals(raw, "refusal") {
			return "refusal", nil
		}
	case 11:
		if rspStringTokenEquals(raw, "reasoning") {
			return "reasoning", nil
		}
	case 12:
		if rspStringTokenEquals(raw, "input_file") {
			return "input_file", nil
		}
		if rspStringTokenEquals(raw, "input_text") {
			return "input_text", nil
		}
	case 13:
		if rspStringTokenEquals(raw, "output_text") {
			return "output_text", nil
		}
		if rspStringTokenEquals(raw, "input_image") {
			return "input_image", nil
		}
	case 15:
		if rspStringTokenEquals(raw, "function_call") {
			return "function_call", nil
		}
	case 16:
		if rspStringTokenEquals(raw, "reasoning_text") {
			return "reasoning_text", nil
		}
	case 18:
		if rspStringTokenEquals(raw, "custom_tool_call") {
			return "custom_tool_call", nil
		}
	case 22:
		if rspStringTokenEquals(raw, "function_call_output") {
			return "function_call_output", nil
		}
	case 25:
		if rspStringTokenEquals(raw, "custom_tool_call_output") {
			return "custom_tool_call_output", nil
		}
	}
	s, err := rspDecodeString(raw)
	if err != nil {
		return "", fmt.Errorf("responses: invalid item type: %w", err)
	}
	return s, nil
}

// rspRoleFromRaw decodes a message role token, returning constants for the
// common roles without allocating.
func rspRoleFromRaw(raw []byte) (string, error) {
	switch len(raw) {
	case 6:
		if rspStringTokenEquals(raw, "user") {
			return "user", nil
		}
	case 8:
		if rspStringTokenEquals(raw, "system") {
			return "system", nil
		}
	case 11:
		if rspStringTokenEquals(raw, "assistant") {
			return "assistant", nil
		}
		if rspStringTokenEquals(raw, "developer") {
			return "developer", nil
		}
	}
	return rspDecodeString(raw)
}

// --- Fast, non-copying JSON scanning (identical errors to rawjson) ---

const (
	rspSWARLSB = 0x0101010101010101
	rspSWARMSB = 0x8080808080808080
)

// rspHasSpecialByte reports whether w contains a double quote, backslash, or a
// byte below 0x20. False positives are possible, false negatives are not.
func rspHasSpecialByte(w uint64) bool {
	const (
		quote     = 0x2222222222222222
		backslash = 0x5c5c5c5c5c5c5c5c
		high3     = 0xe0e0e0e0e0e0e0e0
	)
	q := w ^ quote
	b := w ^ backslash
	c := w & high3
	m := (q-rspSWARLSB)&^q | (b-rspSWARLSB)&^b | (c-rspSWARLSB)&^c
	return m&rspSWARMSB != 0
}

func rspIsSpace(c byte) bool {
	return c == ' ' || c == '\t' || c == '\n' || c == '\r'
}

func rspSkipSpace(b []byte, i int) int {
	for i < len(b) && rspIsSpace(b[i]) {
		i++
	}
	return i
}

func rspScanString(b []byte, i int) (int, error) {
	if i >= len(b) || b[i] != '"' {
		return 0, errors.New("rawjson: expected string")
	}
	i++
scan:
	for i < len(b) {
		for i+8 <= len(b) {
			w := binary.LittleEndian.Uint64(b[i:])
			if rspHasSpecialByte(w) {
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

func rspScanNumber(b []byte, i int) (int, error) {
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

func rspScanValue(b []byte, i int) (int, error) {
	i = rspSkipSpace(b, i)
	if i >= len(b) {
		return 0, errors.New("rawjson: missing value")
	}
	switch b[i] {
	case '"':
		return rspScanString(b, i)
	case '{':
		i++
		i = rspSkipSpace(b, i)
		if i < len(b) && b[i] == '}' {
			return i + 1, nil
		}
		for {
			i = rspSkipSpace(b, i)
			end, err := rspScanString(b, i)
			if err != nil {
				return 0, err
			}
			i = end
			i = rspSkipSpace(b, i)
			if i >= len(b) || b[i] != ':' {
				return 0, errors.New("rawjson: missing colon")
			}
			i, err = rspScanValue(b, i+1)
			if err != nil {
				return 0, err
			}
			i = rspSkipSpace(b, i)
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
		i = rspSkipSpace(b, i)
		if i < len(b) && b[i] == ']' {
			return i + 1, nil
		}
		for {
			end, err := rspScanValue(b, i)
			if err != nil {
				return 0, err
			}
			i = rspSkipSpace(b, end)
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
		return rspScanNumber(b, i)
	}
	return 0, errors.New("rawjson: invalid literal")
}

// rspScanPartEntries mimics rawjson.scanValue's array branch and returns each
// element's raw span (without leading whitespace) already shaped as a part.
// The item scan fills in the part's raw item fragment afterwards, so entries
// are not copied between slices. It does not check for trailing data: the
// value is embedded.
func rspScanPartEntries(b []byte, i int) (int, []rLocatedPart, error) {
	i++ // '['
	i = rspSkipSpace(b, i)
	if i < len(b) && b[i] == ']' {
		return i + 1, nil, nil
	}
	var out []rLocatedPart
	for {
		i = rspSkipSpace(b, i)
		start := i
		end, err := rspScanValue(b, i)
		if err != nil {
			return 0, nil, err
		}
		out = append(out, rLocatedPart{payload: b[start:end]})
		i = rspSkipSpace(b, end)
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

func rspDecodeKey(raw []byte) (string, error) {
	if len(raw) >= 2 && raw[0] == '"' && raw[len(raw)-1] == '"' {
		inner := raw[1 : len(raw)-1]
		if bytes.IndexByte(inner, '\\') < 0 && utf8.Valid(inner) {
			return string(inner), nil
		}
	}
	return rawjson.DecodeString(raw)
}

func rspBytesEqualString(b []byte, s string) bool {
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

type rspItemFieldID uint8

const (
	rspItemFieldOther rspItemFieldID = iota
	rspItemFieldType
	rspItemFieldRole
	rspItemFieldContent
	rspItemFieldCallID
	rspItemFieldOutput
	rspItemFieldName
	rspItemFieldArguments
	rspItemFieldInput
)

// rspItemFieldKind matches an item key token against the known field names.
// Escaped keys are decoded, matching ObjectFields + fieldOf.
func rspItemFieldKind(raw []byte) rspItemFieldID {
	if len(raw) >= 2 {
		inner := raw[1 : len(raw)-1]
		switch len(inner) {
		case 4:
			if rspBytesEqualString(inner, "type") {
				return rspItemFieldType
			}
			if rspBytesEqualString(inner, "role") {
				return rspItemFieldRole
			}
			if rspBytesEqualString(inner, "name") {
				return rspItemFieldName
			}
		case 5:
			if rspBytesEqualString(inner, "input") {
				return rspItemFieldInput
			}
		case 6:
			if rspBytesEqualString(inner, "output") {
				return rspItemFieldOutput
			}
		case 7:
			if rspBytesEqualString(inner, "content") {
				return rspItemFieldContent
			}
			if rspBytesEqualString(inner, "call_id") {
				return rspItemFieldCallID
			}
		case 9:
			if rspBytesEqualString(inner, "arguments") {
				return rspItemFieldArguments
			}
		}
	}
	if bytes.IndexByte(raw, '\\') >= 0 {
		decoded, err := rawjson.DecodeString(raw)
		if err != nil {
			return rspItemFieldOther
		}
		switch decoded {
		case "type":
			return rspItemFieldType
		case "role":
			return rspItemFieldRole
		case "content":
			return rspItemFieldContent
		case "call_id":
			return rspItemFieldCallID
		case "output":
			return rspItemFieldOutput
		case "name":
			return rspItemFieldName
		case "arguments":
			return rspItemFieldArguments
		case "input":
			return rspItemFieldInput
		}
	}
	return rspItemFieldOther
}
