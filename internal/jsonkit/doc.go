// Package jsonkit is the JSON boundary: parsing only.
//
// It knows nothing about messages, identities, media, or any wire protocol;
// callers keep that logic in their own packages. The parser itself is
// silentjson's document API, so the repository has exactly one JSON
// implementation; this package only names the tree types for wire code.
package jsonkit

import silentjson "github.com/GenshIv/silentjson/v2"

// Kind identifies the JSON type of a Value.
type Kind = silentjson.DocKind

const (
	KindNull   = silentjson.DocNull
	KindBool   = silentjson.DocBool
	KindNumber = silentjson.DocNumber
	KindString = silentjson.DocString
	KindArray  = silentjson.DocArray
	KindObject = silentjson.DocObject
)

// Field is one object member. Duplicated keys keep every occurrence in
// document order; the caller decides which occurrence wins.
type Field = silentjson.DocField

// Value is a parsed JSON value: object keys keep document order and numbers
// keep their exact source text. A Value may alias the string it was parsed
// from for unescaped strings; the caller keeps that string alive while the
// Value is in use.
type Value = silentjson.Doc

// RawMessage is a raw encoded JSON value. It implements Marshaler and
// Unmarshaler, so a struct field of this type keeps the value verbatim.
type RawMessage = silentjson.RawMessage

// ParseDocument decodes exactly one JSON value and rejects trailing content.
func ParseDocument(s string) (Value, error) {
	return silentjson.ParseDocString(s)
}

// ParseBytes is ParseDocument for a byte slice. Strings in the returned Value
// alias raw when they contain no escapes, so raw must stay unchanged and
// reachable while the Value is in use.
func ParseBytes(raw []byte) (Value, error) {
	return silentjson.ParseDoc(raw)
}
