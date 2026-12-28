// Package rawjson locates raw JSON value bounding boxes without copying.
package rawjson

import (
	"errors"

	"billioncontext/internal/identity"
)

// Field is one top-level object entry. KeyRaw includes quotes; ValueRaw is the
// exact value slice in the original body.
type Field struct {
	Key      string
	KeyRaw   []byte
	ValueRaw []byte
}

func isSpace(c byte) bool { return c == ' ' || c == '\t' || c == '\n' || c == '\r' }

func skipSpace(b []byte, i int) int {
	for i < len(b) && isSpace(b[i]) {
		i++
	}
	return i
}

func scanString(b []byte, i int) (int, error) {
	if i >= len(b) || b[i] != '"' {
		return 0, errors.New("rawjson: expected string")
	}
	i++
	for i < len(b) {
		switch c := b[i]; {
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
		case c < 0x20:
			return 0, errors.New("rawjson: control in string")
		default:
			i++
		}
	}
	return 0, errors.New("rawjson: unterminated string")
}

func scanNumber(b []byte, i int) (int, error) {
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

func scanValue(b []byte, i int) (int, error) {
	i = skipSpace(b, i)
	if i >= len(b) {
		return 0, errors.New("rawjson: missing value")
	}
	switch b[i] {
	case '"':
		return scanString(b, i)
	case '{':
		i++
		i = skipSpace(b, i)
		if i < len(b) && b[i] == '}' {
			return i + 1, nil
		}
		for {
			i = skipSpace(b, i)
			end, err := scanString(b, i)
			if err != nil {
				return 0, err
			}
			i = end
			i = skipSpace(b, i)
			if i >= len(b) || b[i] != ':' {
				return 0, errors.New("rawjson: missing colon")
			}
			i, err = scanValue(b, i+1)
			if err != nil {
				return 0, err
			}
			i = skipSpace(b, i)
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
		i = skipSpace(b, i)
		if i < len(b) && b[i] == ']' {
			return i + 1, nil
		}
		for {
			end, err := scanValue(b, i)
			if err != nil {
				return 0, err
			}
			i = skipSpace(b, end)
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
		return scanNumber(b, i)
	}
	return 0, errors.New("rawjson: invalid literal")
}

// ObjectFields returns all fields of a JSON object in document order.
func ObjectFields(raw []byte) ([]Field, error) {
	i := skipSpace(raw, 0)
	if i >= len(raw) || raw[i] != '{' {
		return nil, errors.New("rawjson: not an object")
	}
	i++
	i = skipSpace(raw, i)
	if i < len(raw) && raw[i] == '}' {
		if skipSpace(raw, i+1) != len(raw) {
			return nil, errors.New("rawjson: trailing data")
		}
		return []Field{}, nil
	}
	var out []Field
	for {
		i = skipSpace(raw, i)
		if i >= len(raw) || raw[i] != '"' {
			return nil, errors.New("rawjson: expected key")
		}
		keyStart := i
		keyEnd, err := scanString(raw, i)
		if err != nil {
			return nil, err
		}
		key, err := identity.DecodeStringToken(raw[keyStart:keyEnd])
		if err != nil {
			return nil, err
		}
		i = skipSpace(raw, keyEnd)
		if i >= len(raw) || raw[i] != ':' {
			return nil, errors.New("rawjson: expected colon")
		}
		valueStart := skipSpace(raw, i+1)
		valueEnd, err := scanValue(raw, valueStart)
		if err != nil {
			return nil, err
		}
		out = append(out, Field{Key: key, KeyRaw: raw[keyStart:keyEnd], ValueRaw: raw[valueStart:valueEnd]})
		i = skipSpace(raw, valueEnd)
		if i >= len(raw) {
			return nil, errors.New("rawjson: unterminated object")
		}
		if raw[i] == ',' {
			i++
			continue
		}
		if raw[i] == '}' {
			i++
			if skipSpace(raw, i) != len(raw) {
				return nil, errors.New("rawjson: trailing data")
			}
			return out, nil
		}
		return nil, errors.New("rawjson: bad object")
	}
}

// FieldValue returns the last top-level value for key.
func FieldValue(raw []byte, key string) ([]byte, bool) {
	fields, err := ObjectFields(raw)
	if err != nil {
		return nil, false
	}
	var out []byte
	for _, f := range fields {
		if f.Key == key {
			out = f.ValueRaw
		}
	}
	return out, out != nil
}

// ArrayItems returns each element slice of a JSON array.
func ArrayItems(raw []byte) ([][]byte, error) {
	i := skipSpace(raw, 0)
	if i >= len(raw) || raw[i] != '[' {
		return nil, errors.New("rawjson: not an array")
	}
	i++
	i = skipSpace(raw, i)
	if i < len(raw) && raw[i] == ']' {
		if skipSpace(raw, i+1) != len(raw) {
			return nil, errors.New("rawjson: trailing data")
		}
		return [][]byte{}, nil
	}
	var out [][]byte
	for {
		i = skipSpace(raw, i)
		start := i
		end, err := scanValue(raw, i)
		if err != nil {
			return nil, err
		}
		out = append(out, raw[start:end])
		i = skipSpace(raw, end)
		if i >= len(raw) {
			return nil, errors.New("rawjson: unterminated array")
		}
		if raw[i] == ',' {
			i++
			continue
		}
		if raw[i] == ']' {
			i++
			if skipSpace(raw, i) != len(raw) {
				return nil, errors.New("rawjson: trailing data")
			}
			return out, nil
		}
		return nil, errors.New("rawjson: bad array")
	}
}

// DecodeString decodes one complete JSON string token.
func DecodeString(raw []byte) (string, error) {
	return identity.DecodeStringToken(raw)
}
