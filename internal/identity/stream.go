package identity

import (
	"io"
	"unicode/utf16"
	"unicode/utf8"
)

var replacementUTF8 = []byte{0xef, 0xbf, 0xbd}

const decodeFlushBytes = 4096

// StreamDecodeStringToken decodes one complete JSON string token and invokes
// write with decoded chunks. Tokens that need surrounding JSON whitespace or
// are malformed report ok=false so callers can use the canonical decoder for
// the exact error. stripLFCR omits decoded CR/LF characters. scratch batches
// small decoded runs so escapes do not become individual hash writes.
func StreamDecodeStringToken(raw []byte, stripLFCR bool, write func([]byte), scratch []byte) (wrote bool, scratchOut []byte, ok bool) {
	i := 0
	for i < len(raw) && jsonSpace(raw[i]) {
		i++
	}
	start := i
	if start >= len(raw) || raw[start] != '"' {
		return false, scratch, false
	}
	end, wrote, scratchOut, ok := StreamDecodeStringAt(raw, start, stripLFCR, write, scratch)
	if !ok {
		return false, scratch, false
	}
	for end < len(raw) && jsonSpace(raw[end]) {
		end++
	}
	if end != len(raw) {
		return false, scratch, false
	}
	return wrote, scratchOut, true
}

// StreamDecodeStringAt decodes the JSON string token beginning at raw[i] and
// returns the index just past its closing quote. Large plain runs are passed
// directly to write; escapes and small runs are accumulated in scratch.
func StreamDecodeStringAt(raw []byte, i int, stripLFCR bool, write func([]byte), scratch []byte) (end int, wrote bool, scratchOut []byte, ok bool) {
	return streamDecodeStringAt(raw, i, stripLFCR, funcWriter{write: write}, scratch)
}

type funcWriter struct{ write func([]byte) }

func (w funcWriter) Write(b []byte) (int, error) {
	w.write(b)
	return len(b), nil
}

func streamDecodeStringAt(raw []byte, i int, stripLFCR bool, write io.Writer, scratch []byte) (end int, wrote bool, scratchOut []byte, ok bool) {
	if i < 0 || i >= len(raw) || raw[i] != '"' {
		return i, false, scratch, false
	}
	i++
	buf := scratch[:0]
	flush := func() {
		if len(buf) > 0 {
			_, _ = write.Write(buf)
			buf = buf[:0]
		}
	}
	put := func(b []byte) {
		if len(b) == 0 {
			return
		}
		wrote = true
		if len(buf) == 0 && len(b) >= 64 {
			_, _ = write.Write(b)
			return
		}
		buf = append(buf, b...)
		if len(buf) >= decodeFlushBytes {
			flush()
		}
	}
	fail := func(at int) (int, bool, []byte, bool) {
		return at, false, scratch, false
	}
	for i < len(raw) {
		c := raw[i]
		switch {
		case c == '"':
			flush()
			return i + 1, wrote, buf[:0], true
		case c == '\\':
			if i+1 >= len(raw) {
				return fail(i)
			}
			e := raw[i+1]
			i += 2
			var one byte
			switch e {
			case '"', '\\', '/':
				one = e
			case 'b':
				one = '\b'
			case 'f':
				one = '\f'
			case 'n':
				if stripLFCR {
					continue
				}
				one = '\n'
			case 'r':
				if stripLFCR {
					continue
				}
				one = '\r'
			case 't':
				one = '\t'
			case 'u':
				if i+4 > len(raw) {
					return fail(i)
				}
				cp, good := hex4(raw[i : i+4])
				if !good {
					return fail(i)
				}
				i += 4
				r := rune(cp)
				if utf16.IsSurrogate(r) {
					r = utf8.RuneError
					if i+6 <= len(raw) && raw[i] == '\\' && raw[i+1] == 'u' {
						if cp2, ok2 := hex4(raw[i+2 : i+6]); ok2 {
							if dec := utf16.DecodeRune(rune(cp), rune(cp2)); dec != utf8.RuneError {
								r = dec
								i += 6
							}
						}
					}
				}
				if stripLFCR && (r == '\r' || r == '\n') {
					continue
				}
				var enc [utf8.UTFMax]byte
				n := utf8.EncodeRune(enc[:], r)
				put(enc[:n])
				continue
			default:
				return fail(i)
			}
			var oneBuf [1]byte
			oneBuf[0] = one
			put(oneBuf[:])
		case c < 0x20:
			return fail(i)
		case c < 0x80:
			j := i + 1
			for j < len(raw) {
				c = raw[j]
				if c == '"' || c == '\\' || c < 0x20 {
					break
				}
				j++
			}
			put(raw[i:j])
			i = j
		default:
			r, size := utf8.DecodeRune(raw[i:])
			if r == utf8.RuneError && size == 1 {
				put(replacementUTF8)
				i++
				continue
			}
			put(raw[i : i+size])
			i += size
		}
	}
	return i, false, scratch, false
}

func jsonSpace(c byte) bool {
	return c == ' ' || c == '\t' || c == '\n' || c == '\r'
}

func hex4(b []byte) (uint16, bool) {
	var v uint16
	for _, c := range b {
		var h uint16
		switch {
		case c >= '0' && c <= '9':
			h = uint16(c - '0')
		case c >= 'a' && c <= 'f':
			h = uint16(c-'a') + 10
		case c >= 'A' && c <= 'F':
			h = uint16(c-'A') + 10
		default:
			return 0, false
		}
		v = v<<4 | h
	}
	return v, true
}
