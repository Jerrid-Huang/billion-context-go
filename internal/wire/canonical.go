package wire

// Canonical JSON rendering for message identity.
//
// Canonicalization is deliberately separate from parsing (internal/jsonkit):
// object keys are ordered by UTF-16 code unit, duplicate keys resolve to the
// last value at the first position, numbers render the way JavaScript's
// String(number) does, and strings use the JSON.stringify escaping rules.
// These bytes feed the identity hash, so any change here invalidates every
// stored ledger block; canonical_test.go pins them against golden output.
//
// The JSON text itself (punctuation, quoting, escaping) comes from
// internal/jsonkit's Builder, which escapes through silentjson. Only the
// identity policy (order, duplicates, number spelling, scalar fallbacks) lives
// in this file.

import (
	"billioncontext/internal/jsonkit"
	"errors"
	"math"
	"sort"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// CanonicalToolArgs sorts object keys recursively and re-serializes; non-JSON text passes through.
func CanonicalToolArgs(argsText string) string {
	trimmed := identityTrimSpace(argsText)
	if !strings.HasPrefix(trimmed, "{") && !strings.HasPrefix(trimmed, "[") {
		return argsText
	}
	v, err := jsonkit.ParseDocument(trimmed)
	if err != nil {
		return argsText
	}
	b := jsonkit.NewBuilder()
	writeCanonicalValue(b, v, true)
	return string(b.Bytes())
}

// CanonicalOpaqueSeed hashes an opaque wire item with id/status stripped.
func CanonicalOpaqueSeed(item any) string {
	switch x := item.(type) {
	case jsonkit.RawMessage:
		if v, err := jsonkit.ParseDocument(string(x)); err == nil {
			return canonicalOpaqueSeedValue(v, false)
		}
		return identityHashID(string(x))
	case []byte:
		if v, err := jsonkit.ParseDocument(string(x)); err == nil {
			return canonicalOpaqueSeedValue(v, false)
		}
		return identityHashID(string(x))
	case map[string]any:
		v, ok := anyToJSONValue(x)
		if !ok {
			return identityHashID("[object Object]")
		}
		return canonicalOpaqueSeedValue(v, true)
	case []any:
		v, ok := anyToJSONValue(x)
		if !ok {
			return identityHashID("[object Object]")
		}
		return canonicalOpaqueSeedValue(v, true)
	}
	return identityHashID(identityJSString(item))
}

func canonicalOpaqueSeedValue(v jsonkit.Value, sortKeys bool) string {
	switch v.Kind {
	case jsonkit.KindObject:
		fields := make([]jsonkit.Field, 0, len(v.Object))
		for _, f := range v.Object {
			if f.Key == "id" || f.Key == "status" {
				continue
			}
			fields = append(fields, f)
		}
		fields = dedupeFields(fields)
		if sortKeys {
			sortFields(fields)
		}
		b := jsonkit.NewBuilder()
		writeCanonicalFields(b, fields, sortKeys)
		return identityHashID(string(b.Bytes()))
	case jsonkit.KindArray:
		fields := make([]jsonkit.Field, len(v.Array))
		for i := range v.Array {
			fields[i] = jsonkit.Field{Key: strconv.Itoa(i), Value: v.Array[i]}
		}
		b := jsonkit.NewBuilder()
		writeCanonicalFields(b, fields, sortKeys)
		return identityHashID(string(b.Bytes()))
	default:
		return identityHashID(scalarString(v))
	}
}

func anyToJSONValue(v any) (jsonkit.Value, bool) {
	switch x := v.(type) {
	case nil:
		return jsonkit.Value{Kind: jsonkit.KindNull}, true
	case bool:
		return jsonkit.Value{Kind: jsonkit.KindBool, Bool: x}, true
	case string:
		return jsonkit.Value{Kind: jsonkit.KindString, String: x}, true
	case jsonkit.Number:
		return jsonkit.Value{Kind: jsonkit.KindNumber, Number: string(x)}, true
	case float32:
		return jsonkit.Value{Kind: jsonkit.KindNumber, Number: strconv.FormatFloat(float64(x), 'g', -1, 32)}, true
	case float64:
		return jsonkit.Value{Kind: jsonkit.KindNumber, Number: strconv.FormatFloat(x, 'g', -1, 64)}, true
	case int:
		return jsonkit.Value{Kind: jsonkit.KindNumber, Number: strconv.FormatInt(int64(x), 10)}, true
	case int8, int16, int32, int64:
		return jsonkit.Value{Kind: jsonkit.KindNumber, Number: strconv.FormatInt(reflectInt64(x), 10)}, true
	case uint, uint8, uint16, uint32, uint64:
		return jsonkit.Value{Kind: jsonkit.KindNumber, Number: strconv.FormatUint(reflectUint64(x), 10)}, true
	case []any:
		arr := make([]jsonkit.Value, len(x))
		for i := range x {
			val, ok := anyToJSONValue(x[i])
			if !ok {
				return jsonkit.Value{}, false
			}
			arr[i] = val
		}
		return jsonkit.Value{Kind: jsonkit.KindArray, Array: arr}, true
	case map[string]any:
		fields := make([]jsonkit.Field, 0, len(x))
		for k, raw := range x {
			val, ok := anyToJSONValue(raw)
			if !ok {
				return jsonkit.Value{}, false
			}
			fields = append(fields, jsonkit.Field{Key: k, Value: val})
		}
		sortFields(fields)
		return jsonkit.Value{Kind: jsonkit.KindObject, Object: fields}, true
	}
	return jsonkit.Value{}, false
}

func reflectInt64(v any) int64 {
	switch x := v.(type) {
	case int8:
		return int64(x)
	case int16:
		return int64(x)
	case int32:
		return int64(x)
	case int64:
		return x
	}
	return 0
}

func reflectUint64(v any) uint64 {
	switch x := v.(type) {
	case uint:
		return uint64(x)
	case uint8:
		return uint64(x)
	case uint16:
		return uint64(x)
	case uint32:
		return uint64(x)
	case uint64:
		return x
	}
	return 0
}

// writeCanonicalValue renders v through the JSON builder. sortKeys selects the
// identity order for nested objects; it is policy, not text.
func writeCanonicalValue(b *jsonkit.Builder, v jsonkit.Value, sortKeys bool) {
	switch v.Kind {
	case jsonkit.KindNull:
		b.Null()
	case jsonkit.KindBool:
		b.Bool(v.Bool)
	case jsonkit.KindNumber:
		b.Number(jsonNumberText(v.Number))
	case jsonkit.KindString:
		b.String(v.String)
	case jsonkit.KindArray:
		b.BeginArray()
		for i := range v.Array {
			writeCanonicalValue(b, v.Array[i], sortKeys)
		}
		b.EndArray()
	case jsonkit.KindObject:
		// JSON.parse resolves duplicate keys before anything is rendered: the
		// last value wins at the first position. Flatten in document order
		// first, then sort the flattened slice, so the visible order never
		// depends on which backing array the sort sees. Copy before dedupe so
		// rendering does not mutate the parsed tree.
		fields := dedupeFields(append([]jsonkit.Field(nil), v.Object...))
		if sortKeys {
			sortFields(fields)
		}
		writeCanonicalFields(b, fields, sortKeys)
	}
}

// writeCanonicalFields renders an object in the given field order. The order is
// already decided (document order, UTF-16 order, or array indices).
func writeCanonicalFields(b *jsonkit.Builder, fields []jsonkit.Field, sortKeys bool) {
	b.BeginObject()
	for i := range fields {
		b.Key(fields[i].Key)
		writeCanonicalValue(b, fields[i].Value, sortKeys)
	}
	b.EndObject()
}

// dedupeFields keeps the first position of each key with the last value seen.
func dedupeFields(fields []jsonkit.Field) []jsonkit.Field {
	index := make(map[string]int, len(fields))
	out := fields[:0]
	for _, f := range fields {
		if pos, seen := index[f.Key]; seen {
			out[pos].Value = f.Value
			continue
		}
		index[f.Key] = len(out)
		out = append(out, f)
	}
	return out
}

func scalarString(v jsonkit.Value) string {
	switch v.Kind {
	case jsonkit.KindNull:
		return "null"
	case jsonkit.KindBool:
		if v.Bool {
			return "true"
		}
		return "false"
	case jsonkit.KindNumber:
		return jsonNumberText(v.Number)
	case jsonkit.KindString:
		return v.String
	}
	return "[object Object]"
}

func jsonNumberText(n string) string {
	s := n
	if fast, ok := jsIntegerLiteral(s); ok {
		return fast
	}
	f, err := strconv.ParseFloat(s, 64)
	if err != nil && !errors.Is(err, strconv.ErrRange) {
		return "null"
	}
	if math.IsInf(f, 0) {
		return "null"
	}
	return jsNumberString(f)
}

// jsIntegerLiteral renders an exact integer literal the way String(number)
// does. A literal of at most 15 digits is exactly representable in a float64
// and prints back unchanged; longer or non-integer literals take the general
// float path.
func jsIntegerLiteral(s string) (string, bool) {
	digits := s
	negative := false
	if len(digits) > 0 && digits[0] == '-' {
		negative = true
		digits = digits[1:]
	}
	if digits == "" || len(digits) > 15 {
		return "", false
	}
	if len(digits) > 1 && digits[0] == '0' {
		return "", false
	}
	for i := 0; i < len(digits); i++ {
		if digits[i] < '0' || digits[i] > '9' {
			return "", false
		}
	}
	if negative && digits == "0" {
		return "0", true
	}
	return s, true
}

func sortFields(fields []jsonkit.Field) {
	sort.SliceStable(fields, func(i, j int) bool {
		return utf16Less(fields[i].Key, fields[j].Key)
	})
}

// utf16Less orders strings by UTF-16 code unit, matching the default
// JavaScript sort. It compares runes in place and only applies the one
// difference between code-point and UTF-16 order: a supplementary rune sorts
// before BMP code points at or above U+E000.
func utf16Less(a, b string) bool {
	for len(a) > 0 && len(b) > 0 {
		ra, na := utf8.DecodeRuneInString(a)
		rb, nb := utf8.DecodeRuneInString(b)
		if ra != rb {
			switch {
			case ra <= 0xFFFF && rb > 0xFFFF:
				return ra < 0xE000
			case ra > 0xFFFF && rb <= 0xFFFF:
				return rb >= 0xE000
			default:
				return ra < rb
			}
		}
		a, b = a[na:], b[nb:]
	}
	return len(a) < len(b)
}

func jsNumberString(f float64) string {
	if math.IsNaN(f) {
		return "NaN"
	}
	if f == 0 {
		return "0"
	}
	if math.IsInf(f, 1) {
		return "Infinity"
	}
	if math.IsInf(f, -1) {
		return "-Infinity"
	}
	neg := math.Signbit(f)
	if neg {
		f = -f
	}
	e := strconv.FormatFloat(f, 'e', -1, 64)
	mant, expPart, _ := strings.Cut(e, "e")
	exp, _ := strconv.Atoi(expPart)
	digits := strings.Replace(mant, ".", "", 1)
	n := exp + 1
	k := len(digits)
	var out string
	switch {
	case k <= n && n <= 21:
		out = digits + strings.Repeat("0", n-k)
	case 0 < n && n <= 21:
		out = digits[:n] + "." + digits[n:]
	case -6 < n && n <= 0:
		out = "0." + strings.Repeat("0", -n) + digits
	default:
		if k == 1 {
			out = digits + "e" + jsExponentSign(n-1)
		} else {
			out = digits[:1] + "." + digits[1:] + "e" + jsExponentSign(n-1)
		}
	}
	if neg {
		out = "-" + out
	}
	return out
}

func jsExponentSign(exp int) string {
	if exp >= 0 {
		return "+" + strconv.Itoa(exp)
	}
	return strconv.Itoa(exp)
}

func identityTrimSpace(s string) string {
	return strings.TrimFunc(s, func(r rune) bool {
		switch r {
		case '\t', '\n', '\v', '\f', '\r', ' ', 0x00a0, 0xfeff, 0x2028, 0x2029:
			return true
		}
		return unicode.Is(unicode.Zs, r)
	})
}

func identityJSString(v any) string {
	switch x := v.(type) {
	case nil:
		return "null"
	case string:
		return x
	case bool:
		if x {
			return "true"
		}
		return "false"
	case float32:
		return jsNumberString(float64(x))
	case float64:
		return jsNumberString(x)
	case int:
		return jsNumberString(float64(x))
	case int8, int16, int32, int64:
		return jsNumberString(float64(reflectInt64(x)))
	case uint, uint8, uint16, uint32, uint64:
		return jsNumberString(float64(reflectUint64(x)))
	case jsonkit.Number:
		f, err := x.Float64()
		if err != nil && !errors.Is(err, strconv.ErrRange) {
			return "null"
		}
		return jsNumberString(f)
	case []any:
		parts := make([]string, len(x))
		for i := range x {
			parts[i] = identityJSElementString(x[i])
		}
		return strings.Join(parts, ",")
	}
	return "[object Object]"
}

func identityJSElementString(v any) string {
	if v == nil {
		return ""
	}
	switch v.(type) {
	case []any:
		return identityJSString(v)
	}
	return identityJSString(v)
}

// FormatJSNumber renders a float the way JavaScript's String(number) does.
func FormatJSNumber(f float64) string { return jsNumberString(f) }

// FormatJSNumberLiteral renders a JSON number literal the way String(number)
// does, so a parsed body can be re-emitted with the same spelling.
func FormatJSNumberLiteral(literal string) string { return jsonNumberText(literal) }

// QuoteJSJSONString renders s the way JSON.stringify renders a string.
func QuoteJSJSONString(s string) string {
	return string(jsonkit.AppendString(nil, s))
}

// UTF16Less orders strings by UTF-16 code unit, matching JS default sort.
func UTF16Less(a, b string) bool { return utf16Less(a, b) }
