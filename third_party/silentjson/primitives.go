package silentjson

import (
	"fmt"
	"math"
	"reflect"
	"strconv"
	"unicode"
	"unicode/utf16"
	"unicode/utf8"
	"unsafe"
)

type FieldType int

type Chunk struct {
	Start, End int
}

// Precomputed Look-Up Table (LUT) for O(1) character classification
var charTable = [256]uint16{
	' ':  charSpace,
	'\n': charSpace,
	'\t': charSpace,
	'\r': charSpace,

	'"':  charString,
	'\\': charEscape,

	'{': charOpenBrace,
	'}': charCloseBrace,
	'[': charOpenBracket,
	']': charCloseBracket,
	':': charColon,
	',': charComma,

	'0': charDigit,
	'1': charDigit,
	'2': charDigit,
	'3': charDigit,
	'4': charDigit,
	'5': charDigit,
	'6': charDigit,
	'7': charDigit,
	'8': charDigit,
	'9': charDigit,
	'.': charDot,
	'e': charLetterE,
}

const (
	charNone         uint16 = 0
	charSpace        uint16 = 1 << 0 // Spaces, tabs, newlines
	charString       uint16 = 1 << 1 // Quote "
	charEscape       uint16 = 1 << 2 // Backslash \
	charOpenBrace    uint16 = 1 << 3
	charCloseBrace   uint16 = 1 << 4
	charOpenBracket  uint16 = 1 << 5
	charCloseBracket uint16 = 1 << 6
	charColon        uint16 = 1 << 7
	charComma        uint16 = 1 << 8
	charDigit        uint16 = 1 << 9
	charDot          uint16 = 1 << 10
	charLetterE      uint16 = 1 << 11

	charStruct   = charOpenBrace | charCloseBrace | charOpenBracket | charCloseBracket | charColon | charComma
	maskValueEnd = charStruct | charSpace
)

const (
	nullMagic        = uint32(0x6C6C756E) // "null"
	trueMagic        = uint32(0x65757274) // "true"
	falsePrefixMagic = uint32(0x736C6166) // "fals"

	TypeInt FieldType = iota
	TypeString
	TypeBool
	TypeFloat
	TypeStruct
	TypeStringSlice
	TypeIntSlice
	TypeStructSlice
	// Pointer types
	TypeIntPtr
	TypeStringPtr
	TypeBoolPtr
	TypeFloatPtr
	TypeStructPtr
	// Raw JSON message
	TypeRawMessage
	// Fixed-width unsigned ints (8/16/32); uint/uint64 are rejected at build time
	TypeUint
)

// ---------- Strict JSON number parsing (P1-1 fix) ----------

// parseJSONInt parses a JSON integer token: -?(0|[1-9][0-9]*).
// It rejects fractions, exponents, leading zeros, garbage and overflow,
// matching encoding/json strictness for integer fields.
func parseJSONInt(b []byte) (int64, bool) {
	if len(b) == 0 {
		return 0, false
	}
	i := 0
	neg := b[0] == '-'
	if neg {
		i++
	}
	if i >= len(b) {
		return 0, false
	}
	if b[i] == '0' {
		if len(b)-i != 1 {
			return 0, false // leading zero: "00", "01"
		}
		return 0, true
	}
	var u uint64
	for ; i < len(b); i++ {
		c := b[i]
		if c < '0' || c > '9' {
			return 0, false
		}
		d := uint64(c - '0')
		if u > (math.MaxUint64-d)/10 {
			return 0, false // uint64 overflow
		}
		u = u*10 + d
	}
	if neg {
		if u > 1<<63 {
			return 0, false
		}
		if u == 1<<63 {
			return math.MinInt64, true
		}
		return -int64(u), true
	}
	if u > math.MaxInt64 {
		return 0, false
	}
	return int64(u), true
}

// validJSONNumber reports whether b is a valid JSON number token:
// -?(0|[1-9][0-9]*)(\.[0-9]+)?([eE][+-]?[0-9]+)?
func validJSONNumber(b []byte) bool {
	if len(b) == 0 {
		return false
	}
	i := 0
	if b[0] == '-' {
		i++
	}
	if i >= len(b) {
		return false
	}
	if b[i] == '0' {
		i++
		if i < len(b) && b[i] >= '0' && b[i] <= '9' {
			return false
		}
	} else if b[i] >= '1' && b[i] <= '9' {
		for i < len(b) && b[i] >= '0' && b[i] <= '9' {
			i++
		}
	} else {
		return false
	}
	if i < len(b) && b[i] == '.' {
		i++
		if i >= len(b) || b[i] < '0' || b[i] > '9' {
			return false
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
			return false
		}
		for i < len(b) && b[i] >= '0' && b[i] <= '9' {
			i++
		}
	}
	return i == len(b)
}

var pow10 = [23]float64{1e0, 1e1, 1e2, 1e3, 1e4, 1e5, 1e6, 1e7, 1e8, 1e9, 1e10, 1e11, 1e12, 1e13, 1e14, 1e15, 1e16, 1e17, 1e18, 1e19, 1e20, 1e21, 1e22}

func parseFloatFast(b []byte) (v float64, ok bool, truncated bool) {
	i := 0
	neg := false
	if i < len(b) && b[i] == '-' {
		neg = true
		i++
	}
	if i >= len(b) {

		return 0, false, neg
	}

	var mant uint64
	digits := 0

	// integer part ("0" alone, or [1-9][0-9]*)
	if b[i] == '0' {
		mant = 0
		digits = 1
		i++
	} else if b[i] >= '1' && b[i] <= '9' {
		for i < len(b) && b[i] >= '0' && b[i] <= '9' {
			d := uint64(b[i] - '0')
			mant = mant*10 + d
			if mant > 1<<53 {
				// float64(mant) would be inexact: the single
				// multiply/divide then double-rounds and can
				// land 1 ULP off strconv (e.g. 9007199254740995e-1).
				// mant == 2^53 stays fast: it is exact.
				return 0, false, false
			}
			digits++
			i++
		}
	} else {
		return 0, false, false
	}

	exp10 := 0
	// fraction
	if i < len(b) && b[i] == '.' {
		i++
		if i >= len(b) {

			return partialFloat(neg, mant, exp10), false, true
		}
		if b[i] < '0' || b[i] > '9' {
			return 0, false, false // "12.x": grammar broke before the input did
		}
		for i < len(b) && b[i] >= '0' && b[i] <= '9' {
			d := uint64(b[i] - '0')
			mant = mant*10 + d
			if mant > 1<<53 {
				return 0, false, false // same 2^53 boundary as above
			}
			digits++
			exp10--
			i++
		}
	}
	if digits == 0 {
		return 0, false, false
	}
	// exponent
	if i < len(b) && (b[i] == 'e' || b[i] == 'E') {
		i++
		esign := 1
		if i < len(b) && (b[i] == '+' || b[i] == '-') {
			if b[i] == '-' {
				esign = -1
			}
			i++
		}
		if i >= len(b) {

			return partialFloat(neg, mant, exp10), false, true
		}
		if b[i] < '0' || b[i] > '9' {
			return 0, false, false // "12ex"
		}
		ev := 0
		for i < len(b) && b[i] >= '0' && b[i] <= '9' {
			ev = ev*10 + int(b[i]-'0')
			if ev > 100000 {
				return 0, false, false // absurd exponent: fallback
			}
			i++
		}
		exp10 += esign * ev
	}
	if i != len(b) {
		return 0, false, false // trailing garbage: let the strict path report it
	}
	if exp10 > 22 || exp10 < -22 {
		return 0, false, false
	}

	if exp10 >= 0 {
		v = float64(mant) * pow10[exp10]
	} else {
		v = float64(mant) / pow10[-exp10]
	}
	if neg {
		v = -v
	}

	if (v == 0 && mant != 0) || v != v || v > 1.7976931348623157e308 || v < -1.7976931348623157e308 {
		return 0, false, false
	}
	return v, true, false
}

func partialFloat(neg bool, mant uint64, exp10 int) float64 {
	v := float64(mant)
	if exp10 >= 0 {
		v *= pow10[exp10]
	} else {
		v /= pow10[-exp10]
	}
	if neg {
		v = -v
	}
	return v
}

func incompleteNumber(b []byte) bool {
	i := 0
	signed := false
	if i < len(b) && b[i] == '-' {
		i++
		signed = true
	}
	if i == len(b) {
		return signed
	}
	ds := i
	for i < len(b) && b[i] >= '0' && b[i] <= '9' {
		i++
	}
	if i == ds || (i-ds > 1 && b[ds] == '0') {
		return false // no integer digit, or "01...": no continuation can fix it
	}
	if i == len(b) {
		return false // complete integer
	}
	if b[i] == '.' {
		i++
		fs := i
		for i < len(b) && b[i] >= '0' && b[i] <= '9' {
			i++
		}
		if i == fs {
			// "." with no digits yet: truncation only if the input
			// ended right here ("12."); "12.e2" is unfixable.
			return i == len(b)
		}
		if i == len(b) {
			return false // complete "12.5"
		}
	}
	if b[i] == 'e' || b[i] == 'E' {
		i++
		if i < len(b) && (b[i] == '+' || b[i] == '-') {
			i++
		}
		if i == len(b) {
			return true // "12.5e", "12e-": digits required, input ended
		}
		return false // exponent digits seen ("12e2": complete) or garbage ("12ex")
	}
	return false // trailing garbage
}

func parseJSONFloat(b []byte) (float64, bool, bool) {
	v, ok, trunc := parseFloatFast(b)
	if ok {
		return v, true, false
	}
	if !validJSONNumber(b) {

		if trunc || incompleteNumber(b) {
			return v, false, true
		}
		return 0, false, false
	}
	f, err := strconv.ParseFloat(unsafe.String(unsafe.SliceData(b), len(b)), 64)
	if err != nil {
		return 0, false, false
	}
	return f, true, false
}

// ---------- Fixed-width integer helpers (P0-1/P0-2 fix) ----------

func kindIsUnsigned(k reflect.Kind) bool {
	switch k {
	case reflect.Uint8, reflect.Uint16, reflect.Uint32:
		return true
	}
	return false
}

func kindBits(k reflect.Kind) uint8 {
	switch k {
	case reflect.Int8, reflect.Uint8:
		return 8
	case reflect.Int16, reflect.Uint16:
		return 16
	case reflect.Int32, reflect.Uint32:
		return 32
	case reflect.Float32:
		return 32
	}
	return 64
}

func intFitsWidth(v int64, bits uint8, unsigned bool) bool {
	switch bits {
	case 8:
		if unsigned {
			return v >= 0 && v <= math.MaxUint8
		}
		return v >= math.MinInt8 && v <= math.MaxInt8
	case 16:
		if unsigned {
			return v >= 0 && v <= math.MaxUint16
		}
		return v >= math.MinInt16 && v <= math.MaxInt16
	case 32:
		if unsigned {
			return v >= 0 && v <= math.MaxUint32
		}
		return v >= math.MinInt32 && v <= math.MaxInt32
	}
	if unsigned {
		return v >= 0
	}
	return true
}

func loadIntWidth(ptr unsafe.Pointer, bits uint8, unsigned bool) int64 {
	switch bits {
	case 8:
		if unsigned {
			return int64(*(*uint8)(ptr))
		}
		return int64(*(*int8)(ptr))
	case 16:
		if unsigned {
			return int64(*(*uint16)(ptr))
		}
		return int64(*(*int16)(ptr))
	case 32:
		if unsigned {
			return int64(*(*uint32)(ptr))
		}
		return int64(*(*int32)(ptr))
	}
	return *(*int64)(ptr)
}

func storeIntWidth(ptr unsafe.Pointer, v int64, bits uint8, unsigned bool) {
	switch bits {
	case 8:
		if unsigned {
			*(*uint8)(ptr) = uint8(v)
		} else {
			*(*int8)(ptr) = int8(v)
		}
	case 16:
		if unsigned {
			*(*uint16)(ptr) = uint16(v)
		} else {
			*(*int16)(ptr) = int16(v)
		}
	case 32:
		if unsigned {
			*(*uint32)(ptr) = uint32(v)
		} else {
			*(*int32)(ptr) = int32(v)
		}
	default:
		*(*int64)(ptr) = v
	}
}

// ---------- Non-mutating string decoding (P1-2/P1-3 fix) ----------

func parseHex4(b []byte) (rune, bool) {
	var v rune
	for _, c := range b {
		v <<= 4
		switch {
		case c >= '0' && c <= '9':
			v |= rune(c - '0')
		case c >= 'a' && c <= 'f':
			v |= rune(c-'a') + 10
		case c >= 'A' && c <= 'F':
			v |= rune(c-'A') + 10
		default:
			return 0, false
		}
	}
	return v, true
}

// decodeEscapedString decodes a JSON string body (src starts right after the
// opening quote) into a freshly allocated buffer. The input is NEVER modified.
// Handles \uXXXX escapes including surrogate pairs; invalid escapes are errors.
func decodeEscapedString(src []byte) ([]byte, int64, error) {
	// Capacity is the encoded length of this one string, not the rest of the
	// document: src runs to the end of the input, and sizing the buffer from it
	// makes a document with many escaped strings allocate quadratically.
	end := len(src)
	for i := 0; i < len(src); i++ {
		if src[i] == '\\' {
			i++
			continue
		}
		if src[i] == '"' {
			end = i
			break
		}
	}
	buf := make([]byte, 0, end)
	i := 0
	for {
		if i >= len(src) {
			return nil, 0, ErrUnexpectedEOF
		}
		c := src[i]
		if c == '"' {
			return buf, int64(i + 1), nil
		}
		if c == '\\' {
			if i+1 >= len(src) {
				return nil, 0, ErrUnexpectedEOF
			}
			e := src[i+1]
			i += 2
			switch e {
			case '"':
				buf = append(buf, '"')
			case '\\':
				buf = append(buf, '\\')
			case '/':
				buf = append(buf, '/')
			case 'n':
				buf = append(buf, '\n')
			case 't':
				buf = append(buf, '\t')
			case 'r':
				buf = append(buf, '\r')
			case 'b':
				buf = append(buf, '\b')
			case 'f':
				buf = append(buf, '\f')
			case 'u':
				if i+4 > len(src) {
					return nil, 0, fmt.Errorf("%w: truncated \\u escape", ErrTypeMismatch)
				}
				cp, ok := parseHex4(src[i : i+4])
				if !ok {
					return nil, 0, fmt.Errorf("%w: invalid \\u escape", ErrTypeMismatch)
				}
				i += 4
				r := cp
				if utf16.IsSurrogate(r) {
					if i+6 <= len(src) && src[i] == '\\' && src[i+1] == 'u' {
						if cp2, ok2 := parseHex4(src[i+2 : i+6]); ok2 {
							if dec := utf16.DecodeRune(r, cp2); dec != unicode.ReplacementChar {
								buf = utf8.AppendRune(buf, dec)
								i += 6
								continue
							}
						}
					}
					r = utf8.RuneError // unpaired surrogate -> U+FFFD, like encoding/json
				}
				buf = utf8.AppendRune(buf, r)
			default:
				return nil, 0, fmt.Errorf("%w: invalid escape sequence \\%c", ErrTypeMismatch, e)
			}
			continue
		}
		buf = append(buf, c)
		i++
	}
}

func readJSONString(src []byte, copyStrings bool) (s string, content []byte, consumed int64, err error) {
	idx, isEsc := findQuoteOrEscapeASM(src)
	if idx < 0 {
		return "", nil, 0, ErrUnexpectedEOF
	}
	if !isEsc {
		content = src[:idx]
		if copyStrings {
			return string(content), content, int64(idx + 1), nil
		}
		return unsafe.String(unsafe.SliceData(content), idx), content, int64(idx + 1), nil
	}
	buf, consumed, err := decodeEscapedString(src)
	if err != nil {
		return "", nil, 0, err
	}
	return unsafe.String(unsafe.SliceData(buf), len(buf)), buf, consumed, nil
}

// loadUint16 loads a uint16 from an arbitrary byte offset (safe on all architectures).
func loadUint16(b []byte, offset int) uint16 {
	return uint16(b[offset]) | (uint16(b[offset+1]) << 8)
}

// loadUint32 loads a uint32 from an arbitrary byte offset (safe on all architectures).
func loadUint32(b []byte, offset int) uint32 {
	return uint32(b[offset]) | (uint32(b[offset+1]) << 8) |
		(uint32(b[offset+2]) << 16) | (uint32(b[offset+3]) << 24)
}

// loadUint64 loads a uint64 from an arbitrary byte offset (safe on all architectures).
func loadUint64(b []byte, offset int) uint64 {
	return uint64(b[offset]) | (uint64(b[offset+1]) << 8) |
		(uint64(b[offset+2]) << 16) | (uint64(b[offset+3]) << 24) |
		(uint64(b[offset+4]) << 32) | (uint64(b[offset+5]) << 40) |
		(uint64(b[offset+6]) << 48) | (uint64(b[offset+7]) << 56)
}

func parseJSONString(raw []byte, start int, copyStrings bool) (string, int, error) {
	s, _, consumed, err := readJSONString(raw[start:], copyStrings)
	return s, int(consumed), err
}
