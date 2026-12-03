// Package tokenize provides the kernel's default token estimator. It is the
// fallback used whenever a host does not supply its own token counter, and it
// matches the kernel's tokenize.ts exactly: each CJK code point (CJK Unified
// Ideographs, Hiragana/Katakana, Hangul syllables) costs one token and every
// other four UTF-16 code units cost one token. It has no I/O and no
// third-party dependencies (the kernel's optional BPE tokenizer is not ported).
package tokenize

import (
	"encoding/binary"
	"unicode/utf16"
	"unsafe"
)

// TokenCountFunc is the estimator shape accepted by the compression pipeline:
// text in, token count out.
type TokenCountFunc func(text string) int

// TokenizerVersion identifies the token estimator below. Persisted token
// counts carry it so a future estimator change cannot be mistaken for the
// current one.
const TokenizerVersion = 1

// DefaultCountTokens estimates tokens for text the way the kernel's
// defaultCountTokens does: zero for empty text, one token per CJK code point,
// and ceil(nonCJK/4) for everything else. Length is measured in UTF-16 code
// units, matching JavaScript's String.length (astral code points count as
// two), not in runes or bytes.
func DefaultCountTokens(text string) int {
	if text == "" {
		return 0
	}
	if tokens, ok := asciiTokenCount(text); ok {
		return tokens
	}
	return countTokensSlow(text)
}

// asciiTokenCount is the exact DefaultCountTokens result for strings that are
// entirely ASCII: no CJK and one UTF-16 unit per byte. The second result
// reports whether the fast path applies.
func asciiTokenCount(text string) (int, bool) {
	if !allASCII(text) {
		return 0, false
	}
	return (len(text) + 3) / 4, true
}

// allASCII scans eight bytes per iteration: OR-ing the lanes and testing the
// high bit rejects any non-ASCII byte without a branch per byte. This runs on
// every long-context message, so the word loop matters.
func allASCII(text string) bool {
	if len(text) == 0 {
		return true
	}
	// A read-only alias avoids the []byte conversion copy; the slice is never
	// mutated and does not escape.
	bytes := unsafe.Slice(unsafe.StringData(text), len(text))
	index := 0
	for ; index+8 <= len(bytes); index += 8 {
		if binary.LittleEndian.Uint64(bytes[index:])&0x8080808080808080 != 0 {
			return false
		}
	}
	for ; index < len(bytes); index++ {
		if bytes[index] >= 0x80 {
			return false
		}
	}
	return true
}

// countTokensSlow implements the general case: one token per CJK code point
// plus ceil(nonCJK UTF-16 units / 4).
func countTokensSlow(text string) int {
	cjk := 0
	units := 0
	for _, r := range text {
		if r > 0xFFFF {
			units += 2
			continue
		}
		units++
		if isCJK(r) {
			cjk++
		}
	}
	return cjk + (units-cjk+3)/4
}

// Estimate is the default estimator, spelled the way callers of the Go
// package usually reach for it. It is exactly DefaultCountTokens.
func Estimate(text string) int {
	return DefaultCountTokens(text)
}

// EstimateTokensFast is the kernel's cheapest estimate: ceil(UTF-16 length/4)
// with no CJK special case. It is not the compression pipeline's default.
func EstimateTokensFast(text string) int {
	if text == "" {
		return 0
	}
	if tokens, ok := asciiTokenCount(text); ok {
		return tokens
	}
	return (utf16Length(text) + 3) / 4
}

// ThinkingTokenValue normalizes a host-projected reasoning token count. The
// kernel only counts finite, strictly positive values; absent, zero, negative
// and NaN all read as zero.
func ThinkingTokenValue(tokens int) int {
	if tokens > 0 {
		return tokens
	}
	return 0
}

// isCJK reports whether r is in the kernel's counted ranges:
// [\u4e00-\u9fff], [\u3040-\u30ff] or [\uac00-\ud7af].
func isCJK(r rune) bool {
	switch {
	case r >= 0x4E00 && r <= 0x9FFF:
		return true
	case r >= 0x3040 && r <= 0x30FF:
		return true
	case r >= 0xAC00 && r <= 0xD7AF:
		return true
	}
	return false
}

// utf16Length returns the number of UTF-16 code units needed to represent s,
// i.e. JavaScript's String.length. Invalid UTF-8 bytes decode as U+FFFD and
// count once each, matching how a JavaScript string would surface them.
func utf16Length(s string) int {
	n := 0
	for _, r := range s {
		n += utf16.RuneLen(r)
	}
	return n
}

// utf16LengthASCIIOrSlow returns len(s) when every byte is ASCII, else the
// general UTF-16 length. The ASCII check is a word loop so long English
// messages do not pay a rune decode per byte.
func utf16LengthASCIIOrSlow(s string) int {
	if allASCII(s) {
		return len(s)
	}
	return utf16Length(s)
}
