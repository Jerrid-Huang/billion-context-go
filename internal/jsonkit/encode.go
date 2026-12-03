package jsonkit

// Encoding: this file walks Go values into JSON text with encoding/json's
// rules (tags, omitempty, embedded fields, sorted map keys, base64 for []byte,
// HTML-safe escaping, float formatting). Types that implement Marshaler hand
// back their own bytes; silentjson proves those bytes are one JSON value before
// they are compacted into the output. No wire or message logic lives here.

import (
	"bytes"
	"encoding/base64"
	"math"
	"reflect"
	"sort"
	"strconv"
	"unicode/utf8"

	silentjson "github.com/GenshIv/silentjson/v2"
)

var marshalerType = reflect.TypeOf((*Marshaler)(nil)).Elem()

// UnsupportedTypeError reports a type JSON cannot encode.
type UnsupportedTypeError struct{ Type reflect.Type }

func (e *UnsupportedTypeError) Error() string {
	return "jsonkit: unsupported type: " + e.Type.String()
}

// UnsupportedValueError reports a value JSON cannot encode: NaN, an infinity,
// or a cycle.
type UnsupportedValueError struct {
	Value reflect.Value
	Str   string
}

func (e *UnsupportedValueError) Error() string {
	return "jsonkit: unsupported value: " + e.Str
}

// MarshalerError reports a Marshaler that failed or returned invalid JSON.
type MarshalerError struct {
	Type reflect.Type
	Err  error
}

func (e *MarshalerError) Error() string {
	return "jsonkit: error calling MarshalJSON for type " + e.Type.String() + ": " + e.Err.Error()
}

func (e *MarshalerError) Unwrap() error { return e.Err }

// Marshal returns the JSON encoding of v.
func Marshal(v any) ([]byte, error) { return marshalValue(v, true) }

// MarshalNoEscapeHTML is Marshal with the HTML escapes folded back into the
// literal characters: '<', '>' and '&' survive both as themselves and as the
// \u003c, \u003e and \u0026 sequences they are written as. U+2028 and U+2029
// stay escaped. The wire lanes emit their outbound bodies this way.
func MarshalNoEscapeHTML(v any) ([]byte, error) {
	encoded, err := marshalValue(v, true)
	if err != nil {
		return nil, err
	}
	return unescapeHTML(encoded), nil
}

// unescapeHTML rewrites the three HTML escapes inside JSON strings to literal
// bytes. It is the inverse of the escaping appendString adds; an escaped
// backslash is skipped so a literal "\\u003c" stays an escape.
func unescapeHTML(data []byte) []byte {
	if !bytes.Contains(data, []byte(`\u00`)) {
		return data
	}
	out := make([]byte, 0, len(data))
	inString := false
	for i := 0; i < len(data); i++ {
		char := data[i]
		if !inString {
			if char == '"' {
				inString = true
			}
			out = append(out, char)
			continue
		}
		if char == '\\' && i+5 < len(data) && data[i+1] == 'u' {
			switch string(data[i+2 : i+6]) {
			case "003c":
				out = append(out, '<')
				i += 5
				continue
			case "003e":
				out = append(out, '>')
				i += 5
				continue
			case "0026":
				out = append(out, '&')
				i += 5
				continue
			}
		}
		if char == '\\' {
			out = append(out, char)
			if i+1 < len(data) {
				i++
				out = append(out, data[i])
			}
			continue
		}
		if char == '"' {
			inString = false
		}
		out = append(out, char)
	}
	return out
}

func marshalValue(v any, escapeHTML bool) ([]byte, error) {
	e := &encodeState{escapeHTML: escapeHTML}
	if err := e.value(reflect.ValueOf(v)); err != nil {
		return nil, err
	}
	return e.buf, nil
}

// MarshalIndent is Marshal followed by indentation with prefix and indent.
func MarshalIndent(v any, prefix, indent string) ([]byte, error) {
	b, err := Marshal(v)
	if err != nil {
		return nil, err
	}
	return appendIndent(nil, b, prefix, indent), nil
}

type encodeState struct {
	buf        []byte
	escapeHTML bool
	depth      int
	ptrSeen    map[uintptr]struct{}
}

const startDetectingCyclesAfter = 1000

// push counts nesting and, past a thousand levels, remembers the pointer so a
// cycle reports an error instead of overflowing the stack.
func (e *encodeState) push(v reflect.Value) (func(), error) {
	e.depth++
	pop := func() { e.depth-- }
	if e.depth < startDetectingCyclesAfter {
		return pop, nil
	}
	if e.ptrSeen == nil {
		e.ptrSeen = make(map[uintptr]struct{}, 8)
	}
	ptr := v.Pointer()
	if _, ok := e.ptrSeen[ptr]; ok {
		e.depth--
		return nil, &UnsupportedValueError{Value: v, Str: "encountered a cycle via " + v.Type().String()}
	}
	e.ptrSeen[ptr] = struct{}{}
	return func() {
		delete(e.ptrSeen, ptr)
		e.depth--
	}, nil
}

func (e *encodeState) value(v reflect.Value) error {
	if !v.IsValid() {
		e.buf = append(e.buf, "null"...)
		return nil
	}
	if v.Kind() == reflect.Pointer && v.IsNil() && v.Type().Implements(marshalerType) {
		e.buf = append(e.buf, "null"...)
		return nil
	}
	if v.Type().Implements(marshalerType) && v.CanInterface() {
		return e.callMarshaler(v.Interface().(Marshaler))
	}
	if v.Kind() != reflect.Pointer && v.CanAddr() && reflect.PointerTo(v.Type()).Implements(marshalerType) {
		return e.callMarshaler(v.Addr().Interface().(Marshaler))
	}
	switch v.Kind() {
	case reflect.Bool:
		if v.Bool() {
			e.buf = append(e.buf, "true"...)
		} else {
			e.buf = append(e.buf, "false"...)
		}
		return nil
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		e.buf = strconv.AppendInt(e.buf, v.Int(), 10)
		return nil
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr:
		e.buf = strconv.AppendUint(e.buf, v.Uint(), 10)
		return nil
	case reflect.Float32, reflect.Float64:
		return e.float(v)
	case reflect.String:
		if v.Type() == numberType {
			if !isJSONNumber(v.String()) {
				return &UnsupportedValueError{Value: v, Str: "invalid number literal " + strconv.Quote(v.String())}
			}
			e.buf = append(e.buf, v.String()...)
			return nil
		}
		e.buf = appendString(e.buf, v.String(), e.escapeHTML)
		return nil
	case reflect.Pointer:
		if v.IsNil() {
			e.buf = append(e.buf, "null"...)
			return nil
		}
		pop, err := e.push(v)
		if err != nil {
			return err
		}
		defer pop()
		return e.value(v.Elem())
	case reflect.Interface:
		if v.IsNil() {
			e.buf = append(e.buf, "null"...)
			return nil
		}
		return e.value(v.Elem())
	case reflect.Slice:
		if v.IsNil() {
			e.buf = append(e.buf, "null"...)
			return nil
		}
		if v.Type().Elem().Kind() == reflect.Uint8 {
			e.buf = appendString(e.buf, base64.StdEncoding.EncodeToString(v.Bytes()), e.escapeHTML)
			return nil
		}
		pop, err := e.push(v)
		if err != nil {
			return err
		}
		defer pop()
		return e.array(v)
	case reflect.Array:
		return e.array(v)
	case reflect.Map:
		return e.mapValue(v)
	case reflect.Struct:
		return e.structValue(v)
	}
	return &UnsupportedTypeError{v.Type()}
}

func (e *encodeState) callMarshaler(m Marshaler) error {
	b, err := m.MarshalJSON()
	if err != nil {
		return &MarshalerError{Type: reflect.TypeOf(m), Err: err}
	}
	if _, perr := silentjson.ParseDoc(b); perr != nil {
		return &MarshalerError{Type: reflect.TypeOf(m), Err: perr}
	}
	e.buf = appendCompact(e.buf, b, e.escapeHTML)
	return nil
}

func (e *encodeState) float(v reflect.Value) error {
	f := v.Float()
	bits := 64
	if v.Kind() == reflect.Float32 {
		bits = 32
	}
	if math.IsInf(f, 0) || math.IsNaN(f) {
		return &UnsupportedValueError{Value: v, Str: "unsupported float" + strconv.Itoa(bits) + " value: " + strconv.FormatFloat(f, 'g', -1, bits)}
	}
	abs := math.Abs(f)
	format := byte('f')
	if abs != 0 {
		if bits == 64 && (abs < 1e-6 || abs >= 1e21) {
			format = 'e'
		} else if bits == 32 && (float32(abs) < 1e-6 || float32(abs) >= 1e21) {
			format = 'e'
		}
	}
	e.buf = strconv.AppendFloat(e.buf, f, format, -1, bits)
	if format == 'e' {
		n := len(e.buf)
		if n >= 4 && e.buf[n-4] == 'e' && e.buf[n-3] == '-' && e.buf[n-2] == '0' {
			e.buf[n-2] = e.buf[n-1]
			e.buf = e.buf[:n-1]
		}
	}
	return nil
}

func (e *encodeState) array(v reflect.Value) error {
	e.buf = append(e.buf, '[')
	for i := 0; i < v.Len(); i++ {
		if i > 0 {
			e.buf = append(e.buf, ',')
		}
		if err := e.value(v.Index(i)); err != nil {
			return err
		}
	}
	e.buf = append(e.buf, ']')
	return nil
}

func (e *encodeState) structValue(v reflect.Value) error {
	fields := cachedFields(v.Type())
	e.buf = append(e.buf, '{')
	wrote := false
	for i := range fields.list {
		f := &fields.list[i]
		fv := fieldByIndexRead(v, f.index)
		if !fv.IsValid() || (f.omitEmpty && isEmptyValue(fv)) {
			continue
		}
		if wrote {
			e.buf = append(e.buf, ',')
		}
		wrote = true
		e.buf = appendString(e.buf, f.name, e.escapeHTML)
		e.buf = append(e.buf, ':')
		if err := e.value(fv); err != nil {
			return err
		}
	}
	e.buf = append(e.buf, '}')
	return nil
}

func (e *encodeState) mapValue(v reflect.Value) error {
	if v.IsNil() {
		e.buf = append(e.buf, "null"...)
		return nil
	}
	pop, err := e.push(v)
	if err != nil {
		return err
	}
	defer pop()
	kt := v.Type().Key()
	keys := v.MapKeys()
	switch kt.Kind() {
	case reflect.String:
		sort.Slice(keys, func(i, j int) bool { return keys[i].String() < keys[j].String() })
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64, reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr:
		// The key text decides the order, so 10 sorts before 2, like encoding/json.
		sort.Slice(keys, func(i, j int) bool { return mapKeyString(keys[i]) < mapKeyString(keys[j]) })
	default:
		return &UnsupportedTypeError{kt}
	}
	e.buf = append(e.buf, '{')
	for i, k := range keys {
		if i > 0 {
			e.buf = append(e.buf, ',')
		}
		switch kt.Kind() {
		case reflect.String:
			e.buf = appendString(e.buf, k.String(), e.escapeHTML)
		default:
			e.buf = appendString(e.buf, mapKeyString(k), e.escapeHTML)
		}
		e.buf = append(e.buf, ':')
		if err := e.value(v.MapIndex(k)); err != nil {
			return err
		}
	}
	e.buf = append(e.buf, '}')
	return nil
}

func isJSONNumber(s string) bool {
	if s == "" {
		return false
	}
	i := 0
	if s[i] == '-' {
		i++
		if i == len(s) {
			return false
		}
	}
	if s[i] == '0' {
		i++
	} else if s[i] >= '1' && s[i] <= '9' {
		for i < len(s) && s[i] >= '0' && s[i] <= '9' {
			i++
		}
	} else {
		return false
	}
	if i < len(s) && s[i] == '.' {
		i++
		start := i
		for i < len(s) && s[i] >= '0' && s[i] <= '9' {
			i++
		}
		if i == start {
			return false
		}
	}
	if i < len(s) && (s[i] == 'e' || s[i] == 'E') {
		i++
		if i < len(s) && (s[i] == '+' || s[i] == '-') {
			i++
		}
		start := i
		for i < len(s) && s[i] >= '0' && s[i] <= '9' {
			i++
		}
		if i == start {
			return false
		}
	}
	return i == len(s)
}

func mapKeyString(k reflect.Value) string {
	switch k.Kind() {
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return strconv.FormatInt(k.Int(), 10)
	default:
		return strconv.FormatUint(k.Uint(), 10)
	}
}

func fieldByIndexRead(v reflect.Value, index []int) reflect.Value {
	for _, i := range index {
		if v.Kind() == reflect.Pointer {
			if v.IsNil() {
				return reflect.Value{}
			}
			v = v.Elem()
		}
		v = v.Field(i)
	}
	return v
}

func isEmptyValue(v reflect.Value) bool {
	switch v.Kind() {
	case reflect.Array, reflect.Map, reflect.Slice, reflect.String:
		return v.Len() == 0
	case reflect.Bool:
		return !v.Bool()
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return v.Int() == 0
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr:
		return v.Uint() == 0
	case reflect.Float32, reflect.Float64:
		return v.Float() == 0
	case reflect.Interface, reflect.Pointer:
		return v.IsNil()
	}
	return false
}

const hexDigits = "0123456789abcdef"

// appendString writes s as a JSON string. Control characters and the quote and
// backslash are escaped; with escapeHTML, so are <, > and &. Invalid UTF-8
// becomes U+FFFD like encoding/json.
func appendString(dst []byte, s string, escapeHTML bool) []byte {
	dst = append(dst, '"')
	start := 0
	for i := 0; i < len(s); {
		if b := s[i]; b < utf8.RuneSelf {
			if b >= 0x20 && b != '"' && b != '\\' && !(escapeHTML && (b == '<' || b == '>' || b == '&')) {
				i++
				continue
			}
			dst = append(dst, s[start:i]...)
			dst = appendByteEscape(dst, b)
			i++
			start = i
			continue
		}
		c, size := utf8.DecodeRuneInString(s[i:])
		if c == utf8.RuneError && size == 1 {
			dst = append(dst, s[start:i]...)
			dst = append(dst, '\\', 'u', 'f', 'f', 'f', 'd')
			i += size
			start = i
			continue
		}
		if c == '\u2028' || c == '\u2029' {
			dst = append(dst, s[start:i]...)
			b := byte(c)
			dst = append(dst, '\\', 'u', '2', '0', '2', hexDigits[b&0xF])
			i += size
			start = i
			continue
		}
		i += size
	}
	return append(append(dst, s[start:]...), '"')
}

func appendByteEscape(dst []byte, b byte) []byte {
	switch b {
	case '\\', '"':
		return append(dst, '\\', b)
	case '\n':
		return append(dst, '\\', 'n')
	case '\r':
		return append(dst, '\\', 'r')
	case '\t':
		return append(dst, '\\', 't')
	}
	return append(dst, '\\', 'u', '0', '0', hexDigits[b>>4], hexDigits[b&0xF])
}
