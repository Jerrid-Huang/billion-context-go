package google

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"unicode/utf8"

	"billioncontext/internal/identity"
	"billioncontext/internal/pipeline/rawjson"
)

// Stage 1 of the Google parse: locate top-level fields, each content's role,
// and each complete raw content part. Part internals are left to the hash
// stage.
//
// The scan below is a single pass over the request body. It reproduces
// rawjson.ObjectFields/ArrayItems syntax errors exactly (including the
// "google: invalid request body" wrapping and error precedence), while keeping
// every field/raw as a subslice of the body. Semantic content errors are
// deferred until the whole body has been validated, matching the original
// order where ObjectFields validated all JSON before contents/parts semantics
// were inspected. Duplicate keys still follow last-wins.

type gLocatedPart struct {
	raw []byte
}

type gLocatedContent struct {
	role  string
	parts []gLocatedPart
}

type gContentLoc struct {
	raw        []byte
	roleRaw    []byte
	hasRole    bool
	partsRaw   []byte
	hasParts   bool
	partsItems [][]byte
}

type gLocateState struct {
	fields        []rawjson.Field
	systemRaw     []byte
	systemKey     string
	contentsSeen  bool
	contentsArray bool
	contents      []gContentLoc
}

func locateGoogle(body []byte) ([]rawjson.Field, []gLocatedContent, []byte, string, error) {
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 {
		return nil, nil, nil, "", errors.New("google: empty request body")
	}
	if bytes.Equal(trimmed, []byte("null")) {
		return nil, nil, nil, "", nil
	}
	if trimmed[0] != '{' {
		return nil, nil, nil, "", errors.New("google: request body must be a JSON object")
	}
	var st gLocateState
	if err := gScanTop(trimmed, &st); err != nil {
		return nil, nil, nil, "", fmt.Errorf("google: invalid request body: %w", err)
	}
	if !st.contentsSeen {
		return st.fields, nil, st.systemRaw, st.systemKey, nil
	}
	if !st.contentsArray {
		// Reproduce rawjson.ArrayItems' exact error ("rawjson: not an array").
		return nil, nil, nil, "", fmt.Errorf("google: contents must be an array: %w", errors.New("rawjson: not an array"))
	}
	located := make([]gLocatedContent, 0, len(st.contents))
	for i := range st.contents {
		loc := &st.contents[i]
		content := bytes.TrimSpace(loc.raw)
		if len(content) == 0 || content[0] != '{' {
			return nil, nil, nil, "", errors.New("google: each content must be an object")
		}
		role := "user"
		if loc.hasRole {
			roleRaw := bytes.TrimSpace(loc.roleRaw)
			s, err := gDecodeStringToken(roleRaw)
			if err != nil {
				return nil, nil, nil, "", fmt.Errorf("google: content role must be a string: %w", err)
			}
			role = s
		}
		if !loc.hasParts {
			return nil, nil, nil, "", errors.New("google: content missing parts")
		}
		ptrim := bytes.TrimSpace(loc.partsRaw)
		if len(ptrim) == 0 || ptrim[0] != '[' {
			return nil, nil, nil, "", errors.New("google: content parts must be an array")
		}
		parts := make([]gLocatedPart, 0, len(loc.partsItems))
		for _, partRaw := range loc.partsItems {
			parts = append(parts, gLocatedPart{raw: partRaw})
		}
		located = append(located, gLocatedContent{role: role, parts: parts})
	}
	return st.fields, located, st.systemRaw, st.systemKey, nil
}

// gScanTop scans the top-level request object once, collecting the same
// rawjson.Field spans as rawjson.ObjectFields while locating the last
// "contents" array's per-content role/parts spans during the same pass.
func gScanTop(b []byte, st *gLocateState) error {
	i := gSkipSpace(b, 0)
	if i >= len(b) || b[i] != '{' {
		return errors.New("rawjson: not an object")
	}
	i++
	i = gSkipSpace(b, i)
	if i < len(b) && b[i] == '}' {
		if gSkipSpace(b, i+1) != len(b) {
			return errors.New("rawjson: trailing data")
		}
		st.fields = []rawjson.Field{}
		return nil
	}
	var out []rawjson.Field
	for {
		i = gSkipSpace(b, i)
		if i >= len(b) || b[i] != '"' {
			return errors.New("rawjson: expected key")
		}
		keyStart := i
		keyEnd, err := gScanString(b, i)
		if err != nil {
			return err
		}
		key, err := gDecodeKey(b[keyStart:keyEnd])
		if err != nil {
			return err
		}
		i = gSkipSpace(b, keyEnd)
		if i >= len(b) || b[i] != ':' {
			return errors.New("rawjson: expected colon")
		}
		valueStart := gSkipSpace(b, i+1)
		var valueEnd int
		switch key {
		case "contents":
			st.resetContents()
			st.contentsSeen = true
			if valueStart < len(b) && b[valueStart] == '[' {
				st.contentsArray = true
				valueEnd, err = gScanContentsArray(b, valueStart, st)
			} else {
				st.contentsArray = false
				valueEnd, err = gScanValue(b, valueStart)
			}
		default:
			valueEnd, err = gScanValue(b, valueStart)
		}
		if err != nil {
			return err
		}
		if key == "systemInstruction" || key == "system_instruction" {
			st.systemRaw = b[valueStart:valueEnd]
			st.systemKey = key
		}
		out = append(out, rawjson.Field{
			Key:      key,
			KeyRaw:   b[keyStart:keyEnd],
			ValueRaw: b[valueStart:valueEnd],
		})
		i = gSkipSpace(b, valueEnd)
		if i >= len(b) {
			return errors.New("rawjson: unterminated object")
		}
		if b[i] == ',' {
			i++
			continue
		}
		if b[i] == '}' {
			i++
			if gSkipSpace(b, i) != len(b) {
				return errors.New("rawjson: trailing data")
			}
			st.fields = out
			return nil
		}
		return errors.New("rawjson: bad object")
	}
}

func (st *gLocateState) resetContents() {
	st.contentsArray = false
	st.contents = nil
}

func gScanContentsArray(b []byte, i int, st *gLocateState) (int, error) {
	i++ // '['
	i = gSkipSpace(b, i)
	if i < len(b) && b[i] == ']' {
		return i + 1, nil
	}
	for {
		i = gSkipSpace(b, i)
		start := i
		var loc gContentLoc
		var end int
		var err error
		if i < len(b) && b[i] == '{' {
			end, loc, err = gScanContentObject(b, i)
			if err != nil {
				return 0, err
			}
		} else {
			end, err = gScanValue(b, i)
			if err != nil {
				return 0, err
			}
		}
		loc.raw = b[start:end]
		st.contents = append(st.contents, loc)
		i = gSkipSpace(b, end)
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
}

func gScanContentObject(b []byte, i int) (int, gContentLoc, error) {
	var loc gContentLoc
	i++ // '{'
	i = gSkipSpace(b, i)
	if i < len(b) && b[i] == '}' {
		return i + 1, loc, nil
	}
	for {
		i = gSkipSpace(b, i)
		keyStart := i
		keyEnd, err := gScanString(b, i)
		if err != nil {
			return 0, loc, err
		}
		kind := gContentFieldKind(b[keyStart:keyEnd])
		i = gSkipSpace(b, keyEnd)
		if i >= len(b) || b[i] != ':' {
			return 0, loc, errors.New("rawjson: missing colon")
		}
		valueStart := gSkipSpace(b, i+1)
		var valueEnd int
		switch kind {
		case gContentRole:
			valueEnd, err = gScanValue(b, valueStart)
			if err != nil {
				return 0, loc, err
			}
			loc.roleRaw = b[valueStart:valueEnd]
			loc.hasRole = true
		case gContentParts:
			if valueStart < len(b) && b[valueStart] == '[' {
				var items [][]byte
				valueEnd, items, err = gScanArrayItems(b, valueStart)
				if err != nil {
					return 0, loc, err
				}
				loc.partsRaw = b[valueStart:valueEnd]
				loc.partsItems = items
				loc.hasParts = true
			} else {
				valueEnd, err = gScanValue(b, valueStart)
				if err != nil {
					return 0, loc, err
				}
				loc.partsRaw = b[valueStart:valueEnd]
				loc.partsItems = nil
				loc.hasParts = true
			}
		default:
			valueEnd, err = gScanValue(b, valueStart)
			if err != nil {
				return 0, loc, err
			}
		}
		i = gSkipSpace(b, valueEnd)
		if i >= len(b) {
			return 0, loc, errors.New("rawjson: unterminated object")
		}
		if b[i] == ',' {
			i++
			continue
		}
		if b[i] == '}' {
			return i + 1, loc, nil
		}
		return 0, loc, errors.New("rawjson: bad object")
	}
}

// --- String/decoding helpers (fast paths preserve identity.DecodeStringToken) ---

func gDecodeKey(raw []byte) (string, error) {
	if len(raw) >= 2 && raw[0] == '"' && raw[len(raw)-1] == '"' {
		inner := raw[1 : len(raw)-1]
		if bytes.IndexByte(inner, '\\') < 0 && utf8.Valid(inner) {
			return string(inner), nil
		}
	}
	return identity.DecodeStringToken(raw)
}

func gDecodeStringToken(raw []byte) (string, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) >= 2 && trimmed[0] == '"' && trimmed[len(trimmed)-1] == '"' {
		inner := trimmed[1 : len(trimmed)-1]
		if bytes.IndexByte(inner, '\\') < 0 && utf8.Valid(inner) {
			return string(inner), nil
		}
	}
	return identity.DecodeStringToken(trimmed)
}

// --- Fast, non-copying JSON scanning (identical errors to rawjson) ---

const (
	gSWARLSB = 0x0101010101010101
	gSWARMSB = 0x8080808080808080
)

// gHasSpecialByte reports whether w contains a double quote, backslash, or a
// byte below 0x20. False positives are possible, false negatives are not.
func gHasSpecialByte(w uint64) bool {
	const (
		quote     = 0x2222222222222222
		backslash = 0x5c5c5c5c5c5c5c5c
		high3     = 0xe0e0e0e0e0e0e0e0
	)
	q := w ^ quote
	b := w ^ backslash
	// A byte below 0x20 has its top three bits clear.
	c := w & high3
	m := (q-gSWARLSB)&^q | (b-gSWARLSB)&^b | (c-gSWARLSB)&^c
	return m&gSWARMSB != 0
}

func gIsSpace(c byte) bool {
	return c == ' ' || c == '\t' || c == '\n' || c == '\r'
}

func gSkipSpace(b []byte, i int) int {
	for i < len(b) && gIsSpace(b[i]) {
		i++
	}
	return i
}

func gScanString(b []byte, i int) (int, error) {
	if i >= len(b) || b[i] != '"' {
		return 0, errors.New("rawjson: expected string")
	}
	i++
scan:
	for i < len(b) {
		for i+8 <= len(b) {
			w := binary.LittleEndian.Uint64(b[i:])
			if gHasSpecialByte(w) {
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

func gScanNumber(b []byte, i int) (int, error) {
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

func gScanValue(b []byte, i int) (int, error) {
	i = gSkipSpace(b, i)
	if i >= len(b) {
		return 0, errors.New("rawjson: missing value")
	}
	switch b[i] {
	case '"':
		return gScanString(b, i)
	case '{':
		i++
		i = gSkipSpace(b, i)
		if i < len(b) && b[i] == '}' {
			return i + 1, nil
		}
		for {
			i = gSkipSpace(b, i)
			end, err := gScanString(b, i)
			if err != nil {
				return 0, err
			}
			i = end
			i = gSkipSpace(b, i)
			if i >= len(b) || b[i] != ':' {
				return 0, errors.New("rawjson: missing colon")
			}
			i, err = gScanValue(b, i+1)
			if err != nil {
				return 0, err
			}
			i = gSkipSpace(b, i)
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
		i = gSkipSpace(b, i)
		if i < len(b) && b[i] == ']' {
			return i + 1, nil
		}
		for {
			end, err := gScanValue(b, i)
			if err != nil {
				return 0, err
			}
			i = gSkipSpace(b, end)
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
		return gScanNumber(b, i)
	}
	return 0, errors.New("rawjson: invalid literal")
}

// gScanArrayItems mimics rawjson.scanValue's array branch and also returns each
// element's raw span (without leading whitespace), matching rawjson.ArrayItems
// item boundaries.
func gScanArrayItems(b []byte, i int) (int, [][]byte, error) {
	i++ // '['
	i = gSkipSpace(b, i)
	if i < len(b) && b[i] == ']' {
		return i + 1, nil, nil
	}
	var out [][]byte
	for {
		i = gSkipSpace(b, i)
		start := i
		end, err := gScanValue(b, i)
		if err != nil {
			return 0, nil, err
		}
		out = append(out, b[start:end])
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

// --- Key classification (escaped keys decode to the same names) ---

func gBytesEqualString(b []byte, s string) bool {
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

type gContentFieldID uint8

const (
	gContentOther gContentFieldID = iota
	gContentRole
	gContentParts
)

func gContentFieldKind(rawKey []byte) gContentFieldID {
	if len(rawKey) >= 2 && rawKey[0] == '"' && rawKey[len(rawKey)-1] == '"' {
		inner := rawKey[1 : len(rawKey)-1]
		if bytes.IndexByte(inner, '\\') < 0 {
			switch len(inner) {
			case 4:
				if gBytesEqualString(inner, "role") {
					return gContentRole
				}
			case 5:
				if gBytesEqualString(inner, "parts") {
					return gContentParts
				}
			}
			return gContentOther
		}
		if decoded, err := identity.DecodeStringToken(rawKey); err == nil {
			switch decoded {
			case "role":
				return gContentRole
			case "parts":
				return gContentParts
			}
		}
	}
	return gContentOther
}
