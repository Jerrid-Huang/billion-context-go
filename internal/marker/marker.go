package marker

import (
	"fmt"
	"math"
	"math/big"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const (
	RefWidth = 5
	// MinRefIndex is the smallest legal ref index. Refs are zero-based over the
	// input messages, so m00000 is a legal ref.
	MinRefIndex = 0
	// MaxRefIndex is the largest legal ref index.
	MaxRefIndex = 9_999_999
	// BlockedRef marks a raw id that may not be cited by a numeric ref.
	BlockedRef = "BLOCKED"
)

// refPattern mirrors the kernel's /^m0*(\d{1,7})$/ (applied after trimming
// and lowercasing). Go's regexp [0-9] is ASCII-only, matching JavaScript's
// \d.
var refPattern = regexp.MustCompile("^m0*([0-9]{1,7})$")

// IndexToRef renders a ref index as its canonical tag form. Indices outside
// 0..9999999 are rejected.
func IndexToRef(index int) (string, error) {
	if index < MinRefIndex || index > MaxRefIndex {
		return "", fmt.Errorf("ref index out of bounds: %d (allowed %d-%d)", index, MinRefIndex, MaxRefIndex)
	}
	s := strconv.Itoa(index)
	for len(s) < RefWidth {
		s = "0" + s
	}
	return "m" + s, nil
}

// RefToIndex parses a ref back to its index, trimming surrounding whitespace
// and lowercasing first, then bounds-checking against 1..9999999. The boolean
// reports whether ref was a valid numeric ref.
//
// Because the kernel trims before matching, " m00001 " is accepted and yields
// 1; that is intentional parity, not an oversight.
func RefToIndex(ref string) (int, bool) {
	m := refPattern.FindStringSubmatch(strings.ToLower(strings.TrimSpace(ref)))
	if m == nil {
		return 0, false
	}
	index, err := strconv.Atoi(m[1])
	if err != nil || index < MinRefIndex || index > MaxRefIndex {
		return 0, false
	}
	return index, true
}

// FormatTokens renders a token count the way the kernel's formatTokens does:
// below 1000 raw, below 10000 as one decimal plus "K", otherwise rounded to
// the nearest thousand plus "K". The one-decimal branch reproduces
// JavaScript's Number.prototype.toFixed rounding (nearest tenth of the exact
// IEEE-754 value, exact ties rounding away from zero) rather than Go's
// round-half-to-even.
func FormatTokens(tokens int) string {
	if tokens < 1000 {
		return strconv.Itoa(tokens)
	}
	if tokens < 10000 {
		return formatOneDecimal(tokens) + "K"
	}
	return strconv.FormatInt(int64(math.Round(float64(tokens)/1000)), 10) + "K"
}

// formatOneDecimal renders tokens/1000 with exactly one decimal. toFixed(1)
// picks the decimal n/10 closest to the exact IEEE-754 value of tokens/1000,
// preferring the larger n on an exact tie; math/big reproduces that exactly.
func formatOneDecimal(tokens int) string {
	r := new(big.Rat).SetFloat64(float64(tokens) / 1000)
	r.Mul(r, big.NewRat(10, 1))
	num, den := r.Num(), r.Denom()
	q, rem := new(big.Int).QuoRem(num, den, new(big.Int))
	rem.Abs(rem)
	rem.Mul(rem, big.NewInt(2))
	if rem.Cmp(den) >= 0 {
		q.Add(q, big.NewInt(1))
	}
	tenths := int(q.Int64())
	return strconv.Itoa(tenths/10) + "." + strconv.Itoa(tenths%10)
}

// FormatTagTime renders an epoch-millisecond timestamp as the tag's time
// attribute value, "yyyy-mm-dd hh:mm:ss", in the process's local time zone.
// The stored value is always epoch ms; only the display is zoned, so
// re-rendering the same value produces identical bytes.
func FormatTagTime(ms int64) string {
	return time.UnixMilli(ms).In(time.Local).Format("2006-01-02 15:04:05")
}

// Tag builds the ACP tag for one message, exactly like the kernel's acpTag:
//
//	<acp tokens="N" type="TYPE">REF</acp>
//
// ts, when non-nil, adds a time="yyyy-mm-dd hh:mm:ss" attribute formatted from
// that epoch-millisecond value. A nil ts means "no attribute". Tag does not
// append a newline; use TagLine for the renderer's prefix form.
func Tag(ref string, tokens int, msgType string, ts *int64) string {
	tag := `<acp tokens="` + FormatTokens(tokens) + `" type="` + msgType + `"`
	if ts != nil {
		tag += ` time="` + FormatTagTime(*ts) + `"`
	}
	return tag + ">" + ref + "</acp>"
}

// TagLine is Tag plus the trailing newline the kernel's renderer prepends
// before the message text.
func TagLine(ref string, tokens int, msgType string, ts *int64) string {
	return Tag(ref, tokens, msgType, ts) + "\n"
}

// ClassifyType picks the tag's type attribute: tool-call and tool-result
// messages use their tool name (or "tool" when unnamed); every other content
// type uses the content type itself.
func ClassifyType(contentType, toolName string) string {
	if contentType == "tool-call" || contentType == "tool-result" {
		if toolName != "" {
			return toolName
		}
		return "tool"
	}
	return contentType
}

// RefInTag extracts the ref carried inside an ACP tag prefix such as
// "<acp tokens="7" type="text">m00002</acp>\n". It returns "" when the prefix
// is not a complete tag. Attribute values never contain '>', so the ref is the
// slice between the last '>' before the closing tag and the closing tag itself.
func RefInTag(tag string) string {
	close := strings.Index(tag, "</acp>")
	if close < 0 {
		return ""
	}
	gt := strings.LastIndexByte(tag[:close], '>')
	if gt < 0 {
		return ""
	}
	return tag[gt+1 : close]
}

// StripOwnTag removes a leading ACP tag only when it carries ref itself,
// together with one optional trailing newline. It mirrors the kernel's
// anchored ownTagRe (TAG_OPEN [^>]* > escapedRef TAG_CLOSE \n?): tags carrying
// any other ref, and tags that are not at the very start of text, are left
// untouched. Applying it twice is a no-op.
func StripOwnTag(text, ref string) string {
	_, rest := SplitOwnTag(text, ref)
	return rest
}

// SplitOwnTag separates a message's own ACP tag prefix from its body. The
// prefix includes the tag and the optional trailing newline; when the text has
// no tag for ref, prefix is empty and body is text unchanged. Callers that
// re-render can compare prefix with the desired one and skip rebuilding the
// entire body when they already match.
func SplitOwnTag(text, ref string) (prefix, body string) {
	// The anchored pattern is a plain prefix shape, so the regexp is spelled
	// out by hand. Compiling it per message dominated the render pass on long
	// transcripts; this version allocates nothing on a miss.
	const open = "<acp "
	const close = "</acp>"
	if !strings.HasPrefix(text, open) {
		return "", text
	}
	gt := strings.IndexByte(text[len(open):], '>')
	if gt < 0 {
		return "", text
	}
	start := len(open) + gt + 1
	if !strings.HasPrefix(text[start:], ref) {
		return "", text
	}
	rest := text[start+len(ref):]
	if !strings.HasPrefix(rest, close) {
		return "", text
	}
	end := start + len(ref) + len(close)
	if strings.HasPrefix(text[end:], "\n") {
		end++
	}
	return text[:end], text[end:]
}
