package jsonkit

// Document-level helpers: validity, compaction, indentation, and the streaming
// Encoder and Decoder. Parsing is silentjson's job; this file only reshapes a
// document, so nothing here knows about protocols or messages.

import (
	"bytes"
	"io"
	"reflect"

	silentjson "github.com/GenshIv/silentjson/v2"
)

// Valid reports whether data is exactly one well-formed JSON value.
func Valid(data []byte) bool {
	_, err := silentjson.ParseDoc(data)
	return err == nil
}

// Compact appends the compacted form of src to dst.
func Compact(dst *bytes.Buffer, src []byte) error {
	if _, err := silentjson.ParseDoc(src); err != nil {
		return &SyntaxError{msg: err.Error()}
	}
	dst.Write(appendCompact(nil, src, false))
	return nil
}

// Indent appends the indented form of src to dst.
func Indent(dst *bytes.Buffer, src []byte, prefix, indent string) error {
	if _, err := silentjson.ParseDoc(src); err != nil {
		return &SyntaxError{msg: err.Error()}
	}
	dst.Write(appendIndent(nil, src, prefix, indent))
	return nil
}

func isSpaceByte(b byte) bool {
	return b == ' ' || b == '\t' || b == '\n' || b == '\r'
}

// appendCompact drops whitespace outside strings and, when asked, escapes the
// HTML-sensitive bytes inside them, exactly like encoding/json's compact.
func appendCompact(dst, src []byte, escapeHTML bool) []byte {
	for i := 0; i < len(src); i++ {
		c := src[i]
		switch c {
		case ' ', '\t', '\n', '\r':
			continue
		case '"':
			dst = append(dst, c)
			for i++; i < len(src); i++ {
				b := src[i]
				if b == '\\' {
					dst = append(dst, b)
					i++
					dst = append(dst, src[i])
					continue
				}
				if b == '"' {
					dst = append(dst, b)
					break
				}
				if escapeHTML && (b == '<' || b == '>' || b == '&') {
					dst = append(dst, '\\', 'u', '0', '0', hexDigits[b>>4], hexDigits[b&0xF])
					continue
				}
				if escapeHTML && b == 0xE2 && i+2 < len(src) && src[i+1] == 0x80 && (src[i+2] == 0xA8 || src[i+2] == 0xA9) {
					// U+2028 and U+2029 stay escaped, like encoding/json.
					dst = append(dst, '\\', 'u', '2', '0', '2', hexDigits[src[i+2]&0xF])
					i += 2
					continue
				}
				dst = append(dst, b)
			}
		default:
			dst = append(dst, c)
		}
	}
	return dst
}

// appendIndent reformats src with one value per line.
func appendIndent(dst, src []byte, prefix, indent string) []byte {
	var empty []bool
	depth := 0
	line := func(d int) []byte {
		dst = append(dst, '\n')
		dst = append(dst, prefix...)
		for i := 0; i < d; i++ {
			dst = append(dst, indent...)
		}
		return dst
	}
	for i := 0; i < len(src); i++ {
		c := src[i]
		switch c {
		case ' ', '\t', '\n', '\r':
			continue
		case '{', '[':
			dst = append(dst, c)
			blank := containerIsEmpty(src, i+1)
			empty = append(empty, blank)
			if !blank {
				depth++
				dst = line(depth)
			}
		case '}', ']':
			n := len(empty)
			blank := empty[n-1]
			empty = empty[:n-1]
			if !blank {
				depth--
				dst = line(depth)
			}
			dst = append(dst, c)
		case ',':
			dst = append(dst, c)
			dst = line(depth)
		case ':':
			dst = append(dst, c, ' ')
		case '"':
			dst = append(dst, c)
			for i++; i < len(src); i++ {
				b := src[i]
				dst = append(dst, b)
				if b == '\\' {
					i++
					dst = append(dst, src[i])
					continue
				}
				if b == '"' {
					break
				}
			}
		default:
			dst = append(dst, c)
		}
	}
	return dst
}

func containerIsEmpty(src []byte, i int) bool {
	for ; i < len(src); i++ {
		switch src[i] {
		case ' ', '\t', '\n', '\r':
			continue
		case '}', ']':
			return true
		}
		return false
	}
	return false
}

// Encoder writes JSON values to an io.Writer.
type Encoder struct {
	w          io.Writer
	prefix     string
	indent     string
	escapeHTML bool
}

// NewEncoder returns an Encoder that writes to w.
func NewEncoder(w io.Writer) *Encoder { return &Encoder{w: w, escapeHTML: true} }

// SetEscapeHTML turns HTML escaping of <, > and & on or off.
func (e *Encoder) SetEscapeHTML(on bool) { e.escapeHTML = on }

// SetIndent sets the prefix and indentation for each line.
func (e *Encoder) SetIndent(prefix, indent string) {
	e.prefix = prefix
	e.indent = indent
}

// Encode writes v followed by a newline.
func (e *Encoder) Encode(v any) error {
	b, err := marshalValue(v, e.escapeHTML)
	if err != nil {
		return err
	}
	if e.indent != "" {
		b = appendIndent(nil, b, e.prefix, e.indent)
	}
	b = append(b, '\n')
	_, err = e.w.Write(b)
	return err
}

// Decoder reads a stream of JSON values from an io.Reader.
type Decoder struct {
	r         io.Reader
	buf       []byte
	off       int
	useNumber bool
}

// NewDecoder returns a Decoder that reads from r.
func NewDecoder(r io.Reader) *Decoder { return &Decoder{r: r} }

// UseNumber keeps numbers as Number instead of float64 when decoding into any.
func (d *Decoder) UseNumber() { d.useNumber = true }

// Decode reads the next JSON value and stores it in v. It returns io.EOF at
// the end of the stream.
func (d *Decoder) Decode(v any) error {
	if d.buf == nil {
		buf, err := io.ReadAll(d.r)
		if err != nil {
			return err
		}
		d.buf = buf
	}
	for d.off < len(d.buf) && isSpaceByte(d.buf[d.off]) {
		d.off++
	}
	if d.off >= len(d.buf) {
		return io.EOF
	}
	start := d.off
	doc, n, err := silentjson.ParseDocPrefix(d.buf[start:])
	if err != nil {
		return &SyntaxError{msg: err.Error()}
	}
	d.off = start + n
	rv := reflect.ValueOf(v)
	if rv.Kind() != reflect.Pointer || rv.IsNil() {
		return &InvalidUnmarshalError{reflect.TypeOf(v)}
	}
	ds := &decodeState{src: d.buf[start:], useNumber: d.useNumber}
	return ds.value(doc, rv.Elem())
}
