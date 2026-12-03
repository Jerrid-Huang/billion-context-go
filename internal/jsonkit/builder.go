package jsonkit

// Assembly: Builder writes JSON text in call order so wire code can keep a
// client's own field order while rewriting a body. Punctuation and quoting
// live here; the caller owns the order and the values. Strings are escaped by
// silentjson (EscapeStringInto) after invalid UTF-8 folds to U+FFFD, which is
// the JSON.stringify byte sequence the identity format pins.

import (
	"unicode/utf8"

	silentjson "github.com/GenshIv/silentjson/v2"
)

// Builder accumulates one JSON value. Containers are opened and closed
// explicitly, so the bytes follow the call order exactly.
type Builder struct {
	buf      []byte
	stack    []bool
	afterKey bool
}

// NewBuilder returns an empty builder.
func NewBuilder() *Builder { return &Builder{} }

// sliceWriter appends what silentjson escapes into the builder's buffer.
type sliceWriter struct{ dst *[]byte }

func (w sliceWriter) Write(p []byte) (int, error) {
	*w.dst = append(*w.dst, p...)
	return len(p), nil
}

// AppendString appends s as a JSON string literal: quotes, backslash and C0
// controls are escaped, '<', '>', '&' and U+2028/U+2029 stay literal, and an
// invalid UTF-8 byte becomes U+FFFD.
func AppendString(dst []byte, s string) []byte {
	dst = append(dst, '"')
	if s != "" {
		if !utf8.ValidString(s) {
			s = sanitizeUTF8(s)
		}
		silentjson.EscapeStringInto(sliceWriter{dst: &dst}, s)
	}
	return append(dst, '"')
}

// BeginObject opens an object.
func (b *Builder) BeginObject() *Builder {
	b.element()
	b.buf = append(b.buf, '{')
	b.stack = append(b.stack, false)
	return b
}

// EndObject closes the innermost object.
func (b *Builder) EndObject() *Builder {
	if n := len(b.stack); n > 0 {
		b.stack = b.stack[:n-1]
	}
	b.buf = append(b.buf, '}')
	return b
}

// BeginArray opens an array.
func (b *Builder) BeginArray() *Builder {
	b.element()
	b.buf = append(b.buf, '[')
	b.stack = append(b.stack, false)
	return b
}

// EndArray closes the innermost array.
func (b *Builder) EndArray() *Builder {
	if n := len(b.stack); n > 0 {
		b.stack = b.stack[:n-1]
	}
	b.buf = append(b.buf, ']')
	return b
}

// Key writes an object member name; the next call writes its value.
func (b *Builder) Key(key string) *Builder {
	b.element()
	b.buf = AppendString(b.buf, key)
	b.buf = append(b.buf, ':')
	b.afterKey = true
	return b
}

// String writes a string value.
func (b *Builder) String(value string) *Builder {
	b.element()
	b.buf = AppendString(b.buf, value)
	return b
}

// Bool writes true or false.
func (b *Builder) Bool(value bool) *Builder {
	b.element()
	if value {
		b.buf = append(b.buf, "true"...)
	} else {
		b.buf = append(b.buf, "false"...)
	}
	return b
}

// Null writes null.
func (b *Builder) Null() *Builder {
	b.element()
	b.buf = append(b.buf, "null"...)
	return b
}

// Number writes a number literal the caller already rendered.
func (b *Builder) Number(literal string) *Builder {
	b.element()
	b.buf = append(b.buf, literal...)
	return b
}

// Raw writes a value the caller encoded already. The bytes are copied as they
// are; an empty slice writes nothing, so callers decide what a missing value
// becomes.
func (b *Builder) Raw(raw []byte) *Builder {
	b.element()
	b.buf = append(b.buf, raw...)
	return b
}

// Value encodes v with the wire escaping rules and writes it.
func (b *Builder) Value(v any) error {
	encoded, err := MarshalNoEscapeHTML(v)
	if err != nil {
		return err
	}
	b.Raw(encoded)
	return nil
}

// Bytes returns the text built so far.
func (b *Builder) Bytes() []byte { return b.buf }

// element starts a member or element: a comma separates it from the previous
// one, and a value right after a key needs no separator at all.
func (b *Builder) element() {
	if b.afterKey {
		b.afterKey = false
		return
	}
	if n := len(b.stack); n > 0 {
		if b.stack[n-1] {
			b.buf = append(b.buf, ',')
		}
		b.stack[n-1] = true
	}
}
