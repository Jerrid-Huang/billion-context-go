package jsonkit

// Decoding: silentjson parses the bytes into a Doc tree, this file binds that
// tree to Go values with encoding/json-compatible rules (struct tags,
// embedded fields, map[string]T, interface{}, json.Unmarshaler and raw
// message fields). Parsing stays in silentjson; this is binding, not parsing.

import (
	"encoding/base64"
	"fmt"
	"reflect"
	"strconv"
	"strings"
	"unicode/utf8"

	silentjson "github.com/GenshIv/silentjson/v2"
)

// Unmarshaler is implemented by values that decode themselves from JSON.
type Unmarshaler interface {
	UnmarshalJSON([]byte) error
}

// ValueUnmarshaler is implemented by values that decode themselves from the
// document that was already parsed for them. src is the buffer doc was parsed
// from and alias reports whether the value may keep slices of src instead of
// copying them. A type that implements both interfaces is decoded through
// UnmarshalJSONValue, so the JSON is parsed once and the same tree is reused.
type ValueUnmarshaler interface {
	UnmarshalJSONValue(src []byte, doc Value, alias bool) error
}

// Marshaler is implemented by values that encode themselves as JSON.
type Marshaler interface {
	MarshalJSON() ([]byte, error)
}

// Number is a JSON number kept as its source text.
type Number string

func (n Number) String() string { return string(n) }

// Float64 returns the number as a float64.
func (n Number) Float64() (float64, error) { return strconv.ParseFloat(string(n), 64) }

// Int64 returns the number as an int64.
func (n Number) Int64() (int64, error) { return strconv.ParseInt(string(n), 10, 64) }

var numberType = reflect.TypeOf(Number(""))

// rawMessageType is the alias type RawMessage values bind through.
var rawMessageType = reflect.TypeOf(RawMessage(nil))

// sanitizeUTF8 replaces every invalid UTF-8 byte with U+FFFD, the way
// encoding/json decodes string values and object keys.
func sanitizeUTF8(s string) string {
	if utf8.ValidString(s) {
		return s
	}
	out := make([]byte, 0, len(s)+8)
	for i := 0; i < len(s); {
		r, size := utf8.DecodeRuneInString(s[i:])
		if r == utf8.RuneError && size == 1 {
			out = append(out, "\uFFFD"...)
			i++
			continue
		}
		out = append(out, s[i:i+size]...)
		i += size
	}
	return string(out)
}

// UnmarshalTypeError reports a value whose JSON type does not fit the target.
type UnmarshalTypeError struct {
	Value string
	Type  reflect.Type
}

func (e *UnmarshalTypeError) Error() string {
	return "jsonkit: cannot unmarshal " + e.Value + " into Go value of type " + e.Type.String()
}

// InvalidUnmarshalError reports a nil or non-pointer destination.
type InvalidUnmarshalError struct{ Type reflect.Type }

func (e *InvalidUnmarshalError) Error() string {
	if e.Type == nil {
		return "jsonkit: Unmarshal(nil)"
	}
	if e.Type.Kind() != reflect.Pointer {
		return "jsonkit: Unmarshal(non-pointer " + e.Type.String() + ")"
	}
	return "jsonkit: Unmarshal(nil " + e.Type.String() + ")"
}

// SyntaxError reports malformed JSON, with the parser's message.
type SyntaxError struct {
	msg    string
	Offset int64
}

func (e *SyntaxError) Error() string { return "jsonkit: " + e.msg }

// Unmarshal parses one JSON value and stores it in v.
func Unmarshal(data []byte, v any) error {
	d, doc, rv, err := prepareDecode(data, v, false)
	if err != nil {
		return err
	}
	return d.value(doc, rv)
}

// UnmarshalAlias is Unmarshal for callers that keep data alive for as long as
// the decoded value: RawMessage fields and map values then slice data instead
// of holding copies. Strings and object keys are still copied.
func UnmarshalAlias(data []byte, v any) error {
	d, doc, rv, err := prepareDecode(data, v, true)
	if err != nil {
		return err
	}
	return d.value(doc, rv)
}

// UnmarshalRequest parses data once, decodes it into v and returns the members
// of the top-level object as raw fragments slicing data, the way the wire lanes
// keep the client's fields. Duplicate keys follow encoding/json's last-wins
// rule; a top-level value that is not an object yields a nil map.
func UnmarshalRequest(data []byte, v any) (map[string]RawMessage, error) {
	d, doc, rv, err := prepareDecode(data, v, true)
	if err != nil {
		return nil, err
	}
	if err := d.value(doc, rv); err != nil {
		return nil, err
	}
	if doc.Kind != silentjson.DocObject {
		return nil, nil
	}
	raw := make(map[string]RawMessage, len(doc.Object))
	for _, field := range doc.Object {
		raw[strings.Clone(sanitizeUTF8(field.Key))] = d.raw(field.Value)
	}
	return raw, nil
}

// RawOf returns the source bytes of doc. With alias the bytes are a slice of
// src and the caller must keep src alive; otherwise they are a copy.
func RawOf(src []byte, doc Value, alias bool) RawMessage {
	if doc.End <= doc.Start || doc.Start < 0 || doc.End > len(src) {
		return nil
	}
	if alias {
		return src[doc.Start:doc.End]
	}
	return append(RawMessage(nil), src[doc.Start:doc.End]...)
}

// BindValue decodes an already-parsed document into v without parsing src
// again. doc must belong to src; alias reports whether v may keep slices of
// src (RawMessage fields) instead of copying them. ValueUnmarshaler values
// receive the same alias flag and the same tree, so a request body is parsed
// exactly once and bound from the top down.
func BindValue(src []byte, doc Value, v any, alias bool) error {
	rv := reflect.ValueOf(v)
	if rv.Kind() != reflect.Pointer || rv.IsNil() {
		return &InvalidUnmarshalError{reflect.TypeOf(v)}
	}
	d := &decodeState{src: src, aliasRaw: alias}
	return d.value(doc, rv.Elem())
}

// prepareDecode validates the destination and parses data once.
func prepareDecode(data []byte, v any, aliasRaw bool) (*decodeState, silentjson.Doc, reflect.Value, error) {
	rv := reflect.ValueOf(v)
	if rv.Kind() != reflect.Pointer || rv.IsNil() {
		return nil, silentjson.Doc{}, reflect.Value{}, &InvalidUnmarshalError{reflect.TypeOf(v)}
	}
	doc, err := silentjson.ParseDoc(data)
	if err != nil {
		return nil, silentjson.Doc{}, reflect.Value{}, &SyntaxError{msg: err.Error()}
	}
	return &decodeState{src: data, aliasRaw: aliasRaw}, doc, rv.Elem(), nil
}

type decodeState struct {
	src       []byte
	useNumber bool
	// aliasRaw binds RawMessage values to slices of src instead of copies.
	aliasRaw bool
}

func (d *decodeState) raw(doc silentjson.Doc) []byte {
	if doc.End <= doc.Start || doc.Start < 0 || doc.End > len(d.src) {
		return nil
	}
	return d.src[doc.Start:doc.End]
}

func (d *decodeState) typeError(doc silentjson.Doc, t reflect.Type) error {
	return &UnmarshalTypeError{Value: docKindName(doc.Kind), Type: t}
}

func docKindName(k silentjson.DocKind) string {
	switch k {
	case silentjson.DocNull:
		return "null"
	case silentjson.DocBool:
		return "bool"
	case silentjson.DocNumber:
		return "number"
	case silentjson.DocString:
		return "string"
	case silentjson.DocArray:
		return "array"
	case silentjson.DocObject:
		return "object"
	}
	return "value"
}

func (d *decodeState) value(doc silentjson.Doc, v reflect.Value) error {
	if !v.IsValid() {
		return nil
	}
	if d.aliasRaw && v.CanSet() && v.Type() == rawMessageType {
		v.SetBytes(d.raw(doc))
		return nil
	}
	u, v := indirect(v, doc.Kind == silentjson.DocNull)
	if u != nil {
		if vu, ok := u.(ValueUnmarshaler); ok {
			return vu.UnmarshalJSONValue(d.src, doc, d.aliasRaw)
		}
		return u.UnmarshalJSON(d.raw(doc))
	}
	if v.Kind() == reflect.Interface {
		if doc.Kind == silentjson.DocNull {
			v.SetZero()
			return nil
		}
		x, err := d.any(doc)
		if err != nil {
			return err
		}
		v.Set(reflect.ValueOf(x))
		return nil
	}
	switch doc.Kind {
	case silentjson.DocNull:
		return literalStore(doc, v, true)
	case silentjson.DocBool, silentjson.DocNumber, silentjson.DocString:
		return literalStore(doc, v, false)
	case silentjson.DocArray:
		return d.array(doc, v)
	case silentjson.DocObject:
		return d.object(doc, v)
	}
	return fmt.Errorf("jsonkit: unknown document kind %d", doc.Kind)
}

// indirect follows pointers and interfaces exactly like encoding/json's
// decoder: it allocates as needed and stops at an Unmarshaler.
func indirect(v reflect.Value, decodingNull bool) (Unmarshaler, reflect.Value) {
	v0 := v
	haveAddr := false
	if v.Kind() != reflect.Pointer && v.Type().Name() != "" && v.CanAddr() {
		haveAddr = true
		v = v.Addr()
	}
	for {
		if v.Kind() == reflect.Interface && !v.IsNil() {
			e := v.Elem()
			if e.Kind() == reflect.Pointer && !e.IsNil() && (!decodingNull || e.Elem().Kind() == reflect.Pointer) {
				haveAddr = false
				v = e
				continue
			}
		}
		if v.Kind() != reflect.Pointer {
			break
		}
		if decodingNull && v.CanSet() {
			break
		}
		if v.Elem().Kind() == reflect.Interface && v.Elem().Elem() == v {
			v = v.Elem()
			break
		}
		if v.IsNil() {
			if !v.CanSet() {
				break
			}
			v.Set(reflect.New(v.Type().Elem()))
		}
		if v.Type().NumMethod() > 0 && v.CanInterface() {
			if u, ok := v.Interface().(Unmarshaler); ok {
				return u, reflect.Value{}
			}
		}
		if haveAddr {
			v = v0
			haveAddr = false
		} else {
			v = v.Elem()
		}
	}
	return nil, v
}

func literalStore(doc silentjson.Doc, v reflect.Value, isNull bool) error {
	if !v.IsValid() {
		return nil
	}
	if v.Type() == numberType {
		if doc.Kind != silentjson.DocNumber {
			return &UnmarshalTypeError{Value: docKindName(doc.Kind), Type: v.Type()}
		}
		v.SetString(doc.Number)
		return nil
	}
	if isNull {
		switch v.Kind() {
		case reflect.Interface, reflect.Pointer, reflect.Map, reflect.Slice:
			v.SetZero()
		}
		return nil
	}
	switch v.Kind() {
	case reflect.Interface:
		// handled by the caller's any decoding path
		return nil
	case reflect.String:
		if doc.Kind != silentjson.DocString {
			return &UnmarshalTypeError{Value: docKindName(doc.Kind), Type: v.Type()}
		}
		v.SetString(strings.Clone(sanitizeUTF8(doc.String)))
	case reflect.Bool:
		if doc.Kind != silentjson.DocBool {
			return &UnmarshalTypeError{Value: docKindName(doc.Kind), Type: v.Type()}
		}
		v.SetBool(doc.Bool)
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		if doc.Kind != silentjson.DocNumber {
			if doc.Kind == silentjson.DocString {
				return &UnmarshalTypeError{Value: "string", Type: v.Type()}
			}
			return &UnmarshalTypeError{Value: docKindName(doc.Kind), Type: v.Type()}
		}
		n, err := strconv.ParseInt(doc.Number, 10, v.Type().Bits())
		if err != nil {
			return fmt.Errorf("jsonkit: cannot unmarshal number %s into Go value of type %s", doc.Number, v.Type())
		}
		v.SetInt(n)
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr:
		if doc.Kind != silentjson.DocNumber {
			return &UnmarshalTypeError{Value: docKindName(doc.Kind), Type: v.Type()}
		}
		n, err := strconv.ParseUint(doc.Number, 10, v.Type().Bits())
		if err != nil {
			return fmt.Errorf("jsonkit: cannot unmarshal number %s into Go value of type %s", doc.Number, v.Type())
		}
		v.SetUint(n)
	case reflect.Float32, reflect.Float64:
		if doc.Kind != silentjson.DocNumber {
			return &UnmarshalTypeError{Value: docKindName(doc.Kind), Type: v.Type()}
		}
		n, err := strconv.ParseFloat(doc.Number, v.Type().Bits())
		if err != nil {
			return fmt.Errorf("jsonkit: cannot unmarshal number %s into Go value of type %s", doc.Number, v.Type())
		}
		v.SetFloat(n)
	case reflect.Slice:
		if v.Type().Elem().Kind() != reflect.Uint8 || doc.Kind != silentjson.DocString {
			return &UnmarshalTypeError{Value: docKindName(doc.Kind), Type: v.Type()}
		}
		b, err := base64.StdEncoding.DecodeString(doc.String)
		if err != nil {
			return fmt.Errorf("jsonkit: cannot decode base64 into Go value of type %s: %w", v.Type(), err)
		}
		v.SetBytes(b)
	default:
		return &UnmarshalTypeError{Value: docKindName(doc.Kind), Type: v.Type()}
	}
	return nil
}

func isIntKind(k reflect.Kind) bool {
	switch k {
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return true
	}
	return false
}

func isUintKind(k reflect.Kind) bool {
	switch k {
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr:
		return true
	}
	return false
}

func (d *decodeState) array(doc silentjson.Doc, v reflect.Value) error {
	switch v.Kind() {
	case reflect.Interface:
		x, err := d.any(doc)
		if err != nil {
			return err
		}
		v.Set(reflect.ValueOf(x))
		return nil
	case reflect.Slice:
		if v.Type().Elem().Kind() == reflect.Uint8 {
			return &UnmarshalTypeError{Value: "array", Type: v.Type()}
		}
		out := reflect.MakeSlice(v.Type(), len(doc.Array), len(doc.Array))
		for i := range doc.Array {
			if err := d.value(doc.Array[i], out.Index(i)); err != nil {
				return err
			}
		}
		v.Set(out)
		return nil
	case reflect.Array:
		n := len(doc.Array)
		if n > v.Len() {
			n = v.Len()
		}
		for i := 0; i < n; i++ {
			if err := d.value(doc.Array[i], v.Index(i)); err != nil {
				return err
			}
		}
		return nil
	}
	return &UnmarshalTypeError{Value: "array", Type: v.Type()}
}

func (d *decodeState) object(doc silentjson.Doc, v reflect.Value) error {
	switch v.Kind() {
	case reflect.Interface:
		x, err := d.any(doc)
		if err != nil {
			return err
		}
		v.Set(reflect.ValueOf(x))
		return nil
	case reflect.Map:
		kt := v.Type().Key()
		stringKey := kt.Kind() == reflect.String
		intKey := isIntKind(kt.Kind())
		uintKey := isUintKind(kt.Kind())
		if !stringKey && !intKey && !uintKey {
			return &UnmarshalTypeError{Value: "object", Type: v.Type()}
		}
		if v.IsNil() {
			v.Set(reflect.MakeMap(v.Type()))
		}
		for _, f := range doc.Object {
			name := strings.Clone(sanitizeUTF8(f.Key))
			var key reflect.Value
			switch {
			case stringKey:
				key = reflect.ValueOf(name).Convert(kt)
			case intKey:
				n, err := strconv.ParseInt(f.Key, 10, 64)
				if err != nil {
					return fmt.Errorf("jsonkit: cannot unmarshal object key %q into Go value of type %s", f.Key, kt)
				}
				key = reflect.ValueOf(n).Convert(kt)
			default:
				n, err := strconv.ParseUint(f.Key, 10, 64)
				if err != nil {
					return fmt.Errorf("jsonkit: cannot unmarshal object key %q into Go value of type %s", f.Key, kt)
				}
				key = reflect.ValueOf(n).Convert(kt)
			}
			elem := reflect.New(v.Type().Elem()).Elem()
			if err := d.value(f.Value, elem); err != nil {
				return err
			}
			v.SetMapIndex(key, elem)
		}
		return nil
	case reflect.Struct:
		fields := cachedFields(v.Type())
		for _, f := range doc.Object {
			sf := fields.fieldByKey(sanitizeUTF8(f.Key))
			if sf == nil {
				continue
			}
			fv, ok := fieldByIndex(v, sf.index)
			if !ok {
				continue
			}
			if err := d.value(f.Value, fv); err != nil {
				return err
			}
		}
		return nil
	}
	return &UnmarshalTypeError{Value: "object", Type: v.Type()}
}

// any decodes a document into the untyped forms encoding/json produces:
// nil, bool, float64 (or Number with UseNumber), string, []any, map[string]any.
func (d *decodeState) any(doc silentjson.Doc) (any, error) {
	switch doc.Kind {
	case silentjson.DocNull:
		return nil, nil
	case silentjson.DocBool:
		return doc.Bool, nil
	case silentjson.DocNumber:
		if d.useNumber {
			return Number(doc.Number), nil
		}
		f, err := strconv.ParseFloat(doc.Number, 64)
		if err != nil {
			return nil, fmt.Errorf("jsonkit: cannot unmarshal number %s into Go value of type float64", doc.Number)
		}
		return f, nil
	case silentjson.DocString:
		return strings.Clone(sanitizeUTF8(doc.String)), nil
	case silentjson.DocArray:
		out := make([]any, len(doc.Array))
		for i := range doc.Array {
			x, err := d.any(doc.Array[i])
			if err != nil {
				return nil, err
			}
			out[i] = x
		}
		return out, nil
	case silentjson.DocObject:
		out := make(map[string]any, len(doc.Object))
		for _, f := range doc.Object {
			x, err := d.any(f.Value)
			if err != nil {
				return nil, err
			}
			out[strings.Clone(sanitizeUTF8(f.Key))] = x
		}
		return out, nil
	}
	return nil, fmt.Errorf("jsonkit: unknown document kind %d", doc.Kind)
}
