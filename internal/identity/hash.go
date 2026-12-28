package identity

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"hash"
	"math/big"
	"net/url"
	"sort"
	"strings"
	"unicode/utf8"

	"billioncontext/internal/jsonkit"
)

// MessageType is the CoreMessage kind that participates in unit hashing.
// It is a string alias: known kinds use the constants below and protocol
// unplanned types keep their original protocol type string.
type MessageType = string

const (
	MessageTypeMessage   MessageType = "message"
	MessageTypeReasoning MessageType = "reasoning"
	MessageTypeToolCall  MessageType = "toolcall"
)

// sanitizeUTF8 replaces every invalid UTF-8 byte with U+FFFD, matching
// encoding/json's decoding of JSON strings and object keys.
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

// DecodeStringToken decodes a raw JSON string token (including its quotes).
func DecodeStringToken(raw []byte) (string, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '"' {
		return "", errors.New("identity: expected JSON string")
	}
	var s string
	if err := jsonkit.Unmarshal(trimmed, &s); err != nil {
		return "", err
	}
	return s, nil
}

// DecodeStringField decodes a JSON string field value; JSON null behaves like
// encoding/json decoding into a string (empty, ok).
func DecodeStringField(raw []byte) (string, bool) {
	var s string
	if err := jsonkit.Unmarshal(raw, &s); err != nil {
		return "", false
	}
	return s, true
}

// StripLFCR removes only the real LF and CR bytes from decoded text.
func StripLFCR(s string) string {
	if !strings.ContainsAny(s, "\r\n") {
		return s
	}
	out := make([]byte, 0, len(s))
	for i := 0; i < len(s); i++ {
		if s[i] != '\r' && s[i] != '\n' {
			out = append(out, s[i])
		}
	}
	return string(out)
}

// TextHash hashes message/reasoning text: JSON-decode the string token and
// remove real LF/CR bytes before SHA-256.
func TextHash(raw []byte) ([32]byte, error) {
	decoded, err := DecodeStringToken(raw)
	if err != nil {
		return [32]byte{}, err
	}
	return sha256.Sum256([]byte(StripLFCR(decoded))), nil
}

// ExactTextHash hashes tool-result text: JSON-decode the string token and
// SHA-256 the exact decoded UTF-8 bytes (no LF/CR removal).
func ExactTextHash(raw []byte) ([32]byte, error) {
	decoded, err := DecodeStringToken(raw)
	if err != nil {
		return [32]byte{}, err
	}
	return sha256.Sum256([]byte(decoded)), nil
}

// IsEmptyTextPart reports whether a decoded message/reasoning text part
// contains only LF/CR (or is empty). Tool-result text never uses this rule.
func IsEmptyTextPart(raw []byte) (bool, error) {
	decoded, err := DecodeStringToken(raw)
	if err != nil {
		return false, err
	}
	for i := 0; i < len(decoded); i++ {
		if decoded[i] != '\r' && decoded[i] != '\n' {
			return false, nil
		}
	}
	return true, nil
}

// StringValueHash hashes a decoded UTF-8 string as a §5.3 JSON string value:
// SHA256("s" || utf8_bytes). Invalid UTF-8 is folded to U+FFFD first.
func StringValueHash(s string) [32]byte {
	s = sanitizeUTF8(s)
	h := sha256.New()
	_, _ = h.Write([]byte{'s'})
	_, _ = h.Write([]byte(s))
	var out [32]byte
	copy(out[:], h.Sum(nil))
	return out
}

// URLHash decodes a URL JSON string and hashes it. A data URL is reported as
// data=true so the caller must hash it as image data instead.
func URLHash(raw []byte) ([32]byte, bool, error) {
	decoded, err := DecodeStringToken(raw)
	if err != nil {
		return [32]byte{}, false, err
	}
	if isDataURL(decoded) {
		return [32]byte{}, true, nil
	}
	return sha256.Sum256([]byte(decoded)), false, nil
}

func isDataURL(s string) bool {
	return len(s) >= 5 && strings.EqualFold(s[:5], "data:")
}

func decodeDataURLPayload(decoded string) ([]byte, error) {
	if !isDataURL(decoded) {
		return nil, errors.New("identity: not a data URL")
	}
	comma := strings.IndexByte(decoded, ',')
	if comma < 0 {
		return nil, errors.New("identity: invalid data URL: missing comma")
	}
	meta := decoded[5:comma]
	payload := decoded[comma+1:]
	base64Encoded := false
	for _, part := range strings.Split(meta, ";") {
		if strings.EqualFold(strings.TrimSpace(part), "base64") {
			base64Encoded = true
		}
	}
	if base64Encoded {
		data, err := base64.StdEncoding.DecodeString(payload)
		if err != nil {
			return nil, fmt.Errorf("identity: invalid base64 image data: %w", err)
		}
		return data, nil
	}
	data, err := url.PathUnescape(payload)
	if err != nil {
		return nil, fmt.Errorf("identity: invalid data URL payload: %w", err)
	}
	return []byte(data), nil
}

// DataURLImageHash decodes a data URL's payload and hashes the decoded bytes.
func DataURLImageHash(decoded string) ([32]byte, error) {
	data, err := decodeDataURLPayload(decoded)
	if err != nil {
		return [32]byte{}, err
	}
	return sha256.Sum256(data), nil
}

// Base64ImageHash decodes a bare base64 payload and hashes the image bytes.
func Base64ImageHash(decodedBase64 string) ([32]byte, error) {
	data, err := base64.StdEncoding.DecodeString(decodedBase64)
	if err != nil {
		return [32]byte{}, fmt.Errorf("identity: invalid base64 image data: %w", err)
	}
	return sha256.Sum256(data), nil
}

// ImageURLHash hashes an image URL string: data URLs hash decoded data; other
// URLs hash their decoded UTF-8 bytes.
func ImageURLHash(decoded string) ([32]byte, error) {
	if isDataURL(decoded) {
		return DataURLImageHash(decoded)
	}
	return sha256.Sum256([]byte(decoded)), nil
}

// HashFileData hashes decoded file content bytes (bare base64 or data URL)
// followed, when present, by the UTF-8 filename bytes, with no prefix or
// separator. Invalid base64 or data URLs are errors.
func HashFileData(decoded string, filename string, hasFilename bool) ([32]byte, error) {
	var data []byte
	var err error
	if isDataURL(decoded) {
		data, err = decodeDataURLPayload(decoded)
	} else {
		data, err = base64.StdEncoding.DecodeString(decoded)
	}
	if err != nil {
		return [32]byte{}, err
	}
	return hashBytesWithOptionalName(data, filename, hasFilename), nil
}

// HashFileReference hashes a decoded file identifier or URL UTF-8 bytes
// followed, when present, by the UTF-8 filename bytes.
func HashFileReference(decoded string, filename string, hasFilename bool) [32]byte {
	return hashBytesWithOptionalName([]byte(decoded), filename, hasFilename)
}

func hashBytesWithOptionalName(content []byte, filename string, hasFilename bool) [32]byte {
	h := sha256.New()
	_, _ = h.Write(content)
	if hasFilename {
		_, _ = h.Write([]byte(sanitizeUTF8(filename)))
	}
	var out [32]byte
	copy(out[:], h.Sum(nil))
	return out
}

// ToolCallHash combines tool_name bytes with the 32-byte args hash.
func ToolCallHash(toolName string, argsHash [32]byte) [32]byte {
	name := sanitizeUTF8(toolName)
	buf := make([]byte, 0, len(name)+len(argsHash))
	buf = append(buf, []byte(name)...)
	buf = append(buf, argsHash[:]...)
	return sha256.Sum256(buf)
}

// ToolArgsHash parses args JSON and hashes its values recursively.
func ToolArgsHash(raw []byte) ([32]byte, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return [32]byte{}, errors.New("identity: empty tool arguments")
	}
	v, err := jsonkit.ParseDocument(string(trimmed))
	if err != nil {
		return [32]byte{}, fmt.Errorf("identity: invalid tool arguments JSON: %w", err)
	}
	return valueHash(v)
}

func valueHash(v jsonkit.Value) ([32]byte, error) {
	switch v.Kind {
	case jsonkit.KindNull:
		var out [32]byte
		out[31] = 2
		return out, nil
	case jsonkit.KindBool:
		var out [32]byte
		if v.Bool {
			out[31] = 1
		}
		return out, nil
	case jsonkit.KindNumber:
		return hashCanonicalNumber(v.Number)
	case jsonkit.KindString:
		return StringValueHash(v.String), nil
	case jsonkit.KindArray:
		h := sha256.New()
		for i := range v.Array {
			itemHash, err := valueHash(v.Array[i])
			if err != nil {
				return [32]byte{}, err
			}
			_, _ = h.Write(itemHash[:])
		}
		var out [32]byte
		copy(out[:], h.Sum(nil))
		return out, nil
	case jsonkit.KindObject:
		fields := dedupeFields(v.Object)
		entries := make([][32]byte, 0, len(fields))
		for _, f := range fields {
			vh, err := valueHash(f.Value)
			if err != nil {
				return [32]byte{}, err
			}
			entryHash := sha256.New()
			_, _ = entryHash.Write([]byte(f.Key))
			_, _ = entryHash.Write(vh[:])
			var entry [32]byte
			copy(entry[:], entryHash.Sum(nil))
			entries = append(entries, entry)
		}
		sort.Slice(entries, func(i, j int) bool {
			return bytes.Compare(entries[i][:], entries[j][:]) < 0
		})
		h := sha256.New()
		for i := range entries {
			_, _ = h.Write(entries[i][:])
		}
		var out [32]byte
		copy(out[:], h.Sum(nil))
		return out, nil
	}
	return [32]byte{}, errors.New("identity: unsupported JSON value kind")
}

func dedupeFields(fields []jsonkit.Field) []jsonkit.Field {
	index := make(map[string]int, len(fields))
	out := make([]jsonkit.Field, 0, len(fields))
	for _, f := range fields {
		key := sanitizeUTF8(f.Key)
		if pos, ok := index[key]; ok {
			out[pos].Value = f.Value
			continue
		}
		index[key] = len(out)
		out = append(out, jsonkit.Field{Key: key, Value: f.Value})
	}
	return out
}

// maxNumberCanonicalBytes bounds the materialized plain-decimal form of a
// JSON number so a hostile exponent cannot cause an OOM or hang.
const maxNumberCanonicalBytes = 64 << 20

type decimalForm struct {
	neg bool
	dig string // significant digits, no leading or trailing zeros; "" means zero
	pos *big.Int
}

func parseDecimalForm(literal string) (decimalForm, error) {
	s := strings.TrimSpace(literal)
	if s == "" {
		return decimalForm{}, errors.New("identity: empty number")
	}
	neg := false
	if s[0] == '-' {
		neg = true
		s = s[1:]
	}
	if s == "" {
		return decimalForm{}, errors.New("identity: invalid number")
	}
	expDigits := "0"
	expNeg := false
	if i := strings.IndexAny(s, "eE"); i >= 0 {
		expPart := s[i+1:]
		s = s[:i]
		if expPart == "" {
			return decimalForm{}, errors.New("identity: invalid number exponent")
		}
		if expPart[0] == '+' || expPart[0] == '-' {
			expNeg = expPart[0] == '-'
			expPart = expPart[1:]
		}
		if expPart == "" || !allDigits(expPart) {
			return decimalForm{}, errors.New("identity: invalid number exponent")
		}
		trimmed := strings.TrimLeft(expPart, "0")
		if trimmed == "" {
			trimmed = "0"
		}
		expDigits = trimmed
	}
	intPart, fracPart := s, ""
	if dot := strings.IndexByte(s, '.'); dot >= 0 {
		intPart, fracPart = s[:dot], s[dot+1:]
	}
	if intPart == "" && fracPart == "" {
		return decimalForm{}, errors.New("identity: invalid number")
	}
	if !allDigits(intPart) || !allDigits(fracPart) {
		return decimalForm{}, errors.New("identity: invalid number")
	}
	digits := intPart + fracPart
	if strings.Trim(digits, "0") == "" {
		return decimalForm{neg: false, dig: "", pos: big.NewInt(0)}, nil
	}
	lead := 0
	for lead < len(digits) && digits[lead] == '0' {
		lead++
	}
	digits = digits[lead:]
	digits = strings.TrimRight(digits, "0")
	exp := new(big.Int)
	if expDigits != "0" {
		var ok bool
		exp, ok = new(big.Int).SetString(expDigits, 10)
		if !ok {
			return decimalForm{}, errors.New("identity: invalid number exponent")
		}
		if expNeg {
			exp.Neg(exp)
		}
	}
	pos := new(big.Int).SetInt64(int64(len(intPart) - lead))
	pos.Add(pos, exp)
	return decimalForm{neg: neg, dig: digits, pos: pos}, nil
}

func allDigits(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func (f decimalForm) length() *big.Int {
	if f.dig == "" {
		return big.NewInt(1)
	}
	lenD64 := int64(len(f.dig))
	signLen := int64(0)
	if f.neg {
		signLen = 1
	}
	pos := f.pos
	switch {
	case pos.Sign() <= 0:
		// [-]0.<-pos zeros><digits>
		total := big.NewInt(signLen + 2 + lenD64)
		return total.Add(total, new(big.Int).Neg(pos))
	case pos.Cmp(big.NewInt(lenD64)) >= 0:
		// [-]digits<zeros>
		total := big.NewInt(signLen + lenD64)
		zeros := new(big.Int).Sub(pos, big.NewInt(lenD64))
		return total.Add(total, zeros)
	default:
		// [-]d.d
		return big.NewInt(signLen + lenD64 + 1)
	}
}

func (f decimalForm) writeTo(w hash.Hash) {
	if f.dig == "" {
		_, _ = w.Write([]byte("0"))
		return
	}
	if f.neg {
		_, _ = w.Write([]byte{'-'})
	}
	lenD := big.NewInt(int64(len(f.dig)))
	chunk := make([]byte, 4096)
	for i := range chunk {
		chunk[i] = '0'
	}
	writeZeros := func(count *big.Int) {
		for count.Sign() > 0 {
			n := int64(len(chunk))
			if count.Cmp(big.NewInt(n)) < 0 {
				n = count.Int64()
			}
			_, _ = w.Write(chunk[:n])
			count.Sub(count, big.NewInt(n))
		}
	}
	switch {
	case f.pos.Sign() <= 0:
		_, _ = w.Write([]byte("0."))
		zeros := new(big.Int).Neg(f.pos)
		writeZeros(zeros)
		_, _ = w.Write([]byte(f.dig))
	case f.pos.Cmp(lenD) >= 0:
		_, _ = w.Write([]byte(f.dig))
		zeros := new(big.Int).Sub(f.pos, lenD)
		writeZeros(zeros)
	default:
		split := int(f.pos.Int64())
		_, _ = w.Write([]byte(f.dig[:split]))
		_, _ = w.Write([]byte{'.'})
		_, _ = w.Write([]byte(f.dig[split:]))
	}
}

func hashCanonicalNumber(literal string) ([32]byte, error) {
	f, err := parseDecimalForm(literal)
	if err != nil {
		return [32]byte{}, err
	}
	limit := big.NewInt(maxNumberCanonicalBytes)
	if f.length().Cmp(limit) > 0 {
		return [32]byte{}, errors.New("identity: number canonical decimal too large")
	}
	h := sha256.New()
	f.writeTo(h)
	var out [32]byte
	copy(out[:], h.Sum(nil))
	return out, nil
}

// canonicalDecimal renders a JSON number literal as a plain decimal string,
// without exponent, trailing fractional zeros or a trailing decimal point.
func canonicalDecimal(literal string) (string, error) {
	f, err := parseDecimalForm(literal)
	if err != nil {
		return "", err
	}
	limit := big.NewInt(maxNumberCanonicalBytes)
	if f.length().Cmp(limit) > 0 {
		return "", errors.New("identity: number canonical decimal too large")
	}
	if f.dig == "" {
		return "0", nil
	}
	var sb strings.Builder
	if f.neg {
		sb.WriteByte('-')
	}
	lenD := big.NewInt(int64(len(f.dig)))
	writeZeros := func(count int) {
		if count > 0 {
			sb.WriteString(strings.Repeat("0", count))
		}
	}
	switch {
	case f.pos.Sign() <= 0:
		sb.WriteString("0.")
		writeZeros(int(new(big.Int).Neg(f.pos).Int64()))
		sb.WriteString(f.dig)
	case f.pos.Cmp(lenD) >= 0:
		sb.WriteString(f.dig)
		writeZeros(int(new(big.Int).Sub(f.pos, lenD).Int64()))
	default:
		split := int(f.pos.Int64())
		sb.WriteString(f.dig[:split])
		sb.WriteByte('.')
		sb.WriteString(f.dig[split:])
	}
	return sb.String(), nil
}

// UnitHash hashes only the body: type UTF-8 bytes, role bytes, optional
// tool_call hash (32 raw bytes), then every part hash (32 raw bytes each),
// then SHA-256.
func UnitHash(typ MessageType, role string, toolCall *[32]byte, partHashes [][32]byte) [32]byte {
	typBytes := []byte(typ)
	roleBytes := []byte(role)
	buf := make([]byte, 0, len(typBytes)+len(roleBytes)+32+len(partHashes)*32)
	buf = append(buf, typBytes...)
	buf = append(buf, roleBytes...)
	if toolCall != nil {
		buf = append(buf, toolCall[:]...)
	}
	for i := range partHashes {
		buf = append(buf, partHashes[i][:]...)
	}
	return sha256.Sum256(buf)
}
