package silentjson

// Generic document parsing for callers that must inspect arbitrary JSON:
// unknown keys, duplicate keys, keys in document order, and numbers kept as
// their exact source text. Typed payloads keep using Registry/ParseObject;
// this is the dynamic counterpart and adds no reflection. Strings alias the
// input when they contain no escapes (same contract as ParseObject with
// copyStrings=false): the caller keeps raw alive for as long as the Doc is in
// use.

import (
	"fmt"
	"unsafe"
)

// DocKind identifies the JSON type of a Doc.
type DocKind uint8

const (
	DocNull DocKind = iota
	DocBool
	DocNumber
	DocString
	DocArray
	DocObject
)

// DocField is one object member. Duplicated keys keep every occurrence in
// document order; deciding which one wins is the caller's policy.
type DocField struct {
	Key   string
	Value Doc
}

// Doc is one parsed JSON value. Number holds the exact literal text;
// rendering it (float formatting, integer fast paths) is caller policy.
// Start and End are byte offsets into the parsed input, so a binder can hand
// the exact source bytes of a value to json.Unmarshaler or a RawMessage
// field. Start/End are zero for the empty input.
type Doc struct {
	Kind   DocKind
	Bool   bool
	Number string
	String string
	Array  []Doc
	Object []DocField
	Start  int
	End    int
}

// maxDocDepth bounds recursion so a hostile document cannot exhaust the
// stack. It matches the depth limit the request parsers use.
const maxDocDepth = 10000

// ParseDoc decodes exactly one JSON value into an ordered Doc tree and
// rejects trailing content.
func ParseDoc(raw []byte) (Doc, error) {
	i := skipSpaceRaw(raw, 0)
	d, next, err := parseDocValue(raw, i, 0)
	if err != nil {
		return Doc{}, err
	}
	next = skipSpaceRaw(raw, next)
	if next != len(raw) {
		return Doc{}, fmt.Errorf("%w: trailing content at %d", ErrTypeMismatch, next)
	}
	return d, nil
}

// ParseDocPrefix decodes one JSON value that starts at the first non-space
// byte and reports how many bytes that value occupies. Bytes after it are
// left alone, which is what a streaming decoder needs.
func ParseDocPrefix(raw []byte) (Doc, int, error) {
	i := skipSpaceRaw(raw, 0)
	d, next, err := parseDocValue(raw, i, 0)
	if err != nil {
		return Doc{}, 0, err
	}
	return d, next, nil
}

// checkRawString rejects control characters that appear inside a string
// literal without an escape. start is the opening quote, end is one past the
// closing quote. Escaped bytes are skipped: "\n" and "\u0001" stay legal.
func checkRawString(raw []byte, start, end int) error {
	for i := start + 1; i < end-1; i++ {
		c := raw[i]
		if c == '\\' {
			i++
			continue
		}
		if c < 0x20 {
			return fmt.Errorf("%w: unescaped control character %#x in string at %d", ErrTypeMismatch, c, i)
		}
	}
	return nil
}

// ParseDocString is ParseDoc for a string body without copying it. The
// returned Doc may alias s, which stays immutable for its whole lifetime.
func ParseDocString(s string) (Doc, error) {
	if len(s) == 0 {
		return ParseDoc(nil)
	}
	return ParseDoc(unsafe.Slice(unsafe.StringData(s), len(s)))
}

func parseDocValue(raw []byte, i, depth int) (Doc, int, error) {
	if i >= len(raw) {
		return Doc{}, 0, ErrUnexpectedEOF
	}
	if depth > maxDocDepth {
		return Doc{}, 0, fmt.Errorf("%w: document nesting exceeds %d at %d", ErrTypeMismatch, maxDocDepth, i)
	}
	switch raw[i] {
	case '"':
		s, _, consumed, err := readJSONString(raw[i+1:], false)
		if err != nil {
			return Doc{}, 0, err
		}
		end := i + 1 + int(consumed)
		if err := checkRawString(raw, i, end); err != nil {
			return Doc{}, 0, err
		}
		return Doc{Kind: DocString, String: s, Start: i, End: end}, end, nil
	case '{':
		start := i
		obj := make([]DocField, 0, 4)
		i++
		i = skipSpaceRaw(raw, i)
		if i >= len(raw) {
			return Doc{}, 0, ErrUnexpectedEOF
		}
		if raw[i] == '}' {
			return Doc{Kind: DocObject, Object: obj, Start: start, End: i + 1}, i + 1, nil
		}
		for {
			if raw[i] != '"' {
				return Doc{}, 0, fmt.Errorf("%w: expected object key at %d", ErrTypeMismatch, i)
			}
			key, _, consumed, err := readJSONString(raw[i+1:], false)
			if err != nil {
				return Doc{}, 0, err
			}
			if err := checkRawString(raw, i, i+1+int(consumed)); err != nil {
				return Doc{}, 0, err
			}
			i += 1 + int(consumed)
			i = skipSpaceRaw(raw, i)
			if i >= len(raw) {
				return Doc{}, 0, ErrUnexpectedEOF
			}
			if raw[i] != ':' {
				return Doc{}, 0, fmt.Errorf("%w: expected ':' at %d", ErrTypeMismatch, i)
			}
			i = skipSpaceRaw(raw, i+1)
			val, next, err := parseDocValue(raw, i, depth+1)
			if err != nil {
				return Doc{}, 0, err
			}
			obj = append(obj, DocField{Key: key, Value: val})
			i = skipSpaceRaw(raw, next)
			if i >= len(raw) {
				return Doc{}, 0, ErrUnexpectedEOF
			}
			if raw[i] == ',' {
				i = skipSpaceRaw(raw, i+1)
				if i >= len(raw) {
					return Doc{}, 0, ErrUnexpectedEOF
				}
				continue
			}
			if raw[i] == '}' {
				return Doc{Kind: DocObject, Object: obj, Start: start, End: i + 1}, i + 1, nil
			}
			return Doc{}, 0, fmt.Errorf("%w: expected ',' or '}' at %d", ErrTypeMismatch, i)
		}
	case '[':
		start := i
		arr := make([]Doc, 0, 4)
		i++
		i = skipSpaceRaw(raw, i)
		if i >= len(raw) {
			return Doc{}, 0, ErrUnexpectedEOF
		}
		if raw[i] == ']' {
			return Doc{Kind: DocArray, Array: arr, Start: start, End: i + 1}, i + 1, nil
		}
		for {
			val, next, err := parseDocValue(raw, i, depth+1)
			if err != nil {
				return Doc{}, 0, err
			}
			arr = append(arr, val)
			i = skipSpaceRaw(raw, next)
			if i >= len(raw) {
				return Doc{}, 0, ErrUnexpectedEOF
			}
			if raw[i] == ',' {
				i = skipSpaceRaw(raw, i+1)
				if i >= len(raw) {
					return Doc{}, 0, ErrUnexpectedEOF
				}
				continue
			}
			if raw[i] == ']' {
				return Doc{Kind: DocArray, Array: arr, Start: start, End: i + 1}, i + 1, nil
			}
			return Doc{}, 0, fmt.Errorf("%w: expected ',' or ']' at %d", ErrTypeMismatch, i)
		}
	case 't', 'f':
		next, err := consumeLiteral(raw, i)
		if err != nil {
			return Doc{}, 0, err
		}
		return Doc{Kind: DocBool, Bool: raw[i] == 't', Start: i, End: next}, next, nil
	case 'n':
		next, err := consumeLiteral(raw, i)
		if err != nil {
			return Doc{}, 0, err
		}
		return Doc{Kind: DocNull, Start: i, End: next}, next, nil
	default:
		start := i
		for i < len(raw) && (charTable[raw[i]]&maskValueEnd) == 0 {
			i++
		}
		if !validJSONNumber(raw[start:i]) {
			if i >= len(raw) && incompleteNumber(raw[start:i]) {
				return Doc{}, 0, fmt.Errorf("%w: truncated number %q at %d", ErrUnexpectedEOF, raw[start:i], start)
			}
			return Doc{}, 0, fmt.Errorf("%w: invalid number %q at %d", ErrTypeMismatch, raw[start:i], start)
		}
		return Doc{Kind: DocNumber, Number: string(raw[start:i]), Start: start, End: i}, i, nil
	}
}
