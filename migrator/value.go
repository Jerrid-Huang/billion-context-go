// Package migrator moves rows directly between SQLite and PostgreSQL: readers
// and writers exchange typed rows in memory, so there is no intermediate file
// and no schema-specific marshalling layer.
package migrator

import (
	"billioncontext/internal/jsonkit"
	"encoding/hex"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// Kind is the storage class of one cell.
type Kind int

const (
	Null Kind = iota
	Int
	Float
	Bool
	Text
	Bytes
	Time
	Array
)

// Value is one typed cell. A reader produces it, a writer renders it for its
// own dialect, and nothing else is needed to move data across engines.
type Value struct {
	Kind  Kind
	Int   int64
	Float float64
	Bool  bool
	Text  string
	Bytes []byte
	Time  time.Time
	Array []Value
}

func NullValue() Value            { return Value{Kind: Null} }
func IntValue(v int64) Value      { return Value{Kind: Int, Int: v} }
func FloatValue(v float64) Value  { return Value{Kind: Float, Float: v} }
func BoolValue(v bool) Value      { return Value{Kind: Bool, Bool: v} }
func TextValue(v string) Value    { return Value{Kind: Text, Text: v} }
func BytesValue(v []byte) Value   { return Value{Kind: Bytes, Bytes: v} }
func TimeValue(v time.Time) Value { return Value{Kind: Time, Time: v} }
func ArrayValue(items ...Value) Value {
	return Value{Kind: Array, Array: items}
}

// IsNull reports the SQL NULL cell.
func (v Value) IsNull() bool { return v.Kind == Null }

// SQLiteLiteral renders the cell as a SQL literal for the sqlite3 CLI. Blobs
// become X'..' and arrays become a JSON text of hex elements: SQLite has no
// array type, and the JSON form survives a round trip losslessly.
func (v Value) SQLiteLiteral() string {
	switch v.Kind {
	case Null:
		return "NULL"
	case Int:
		return strconv.FormatInt(v.Int, 10)
	case Float:
		text := strconv.FormatFloat(v.Float, 'g', -1, 64)
		if !strings.ContainsAny(text, ".eE") {
			text += ".0"
		}
		return text
	case Bool:
		if v.Bool {
			return "1"
		}
		return "0"
	case Text:
		return quoteSQLite(v.Text)
	case Bytes:
		return "X'" + hex.EncodeToString(v.Bytes) + "'"
	case Time:
		return quoteSQLite(v.Time.UTC().Format(time.RFC3339Nano))
	case Array:
		parts := make([]string, 0, len(v.Array))
		for _, item := range v.Array {
			parts = append(parts, strconv.Quote(hex.EncodeToString(item.Bytes)))
		}
		return quoteSQLite("[" + strings.Join(parts, ",") + "]")
	}
	return "NULL"
}

// PG returns the Go value pgx binds for this cell.
func (v Value) PG() (any, error) {
	switch v.Kind {
	case Null:
		return nil, nil
	case Int:
		return v.Int, nil
	case Float:
		return v.Float, nil
	case Bool:
		return v.Bool, nil
	case Text:
		return v.Text, nil
	case Bytes:
		return v.Bytes, nil
	case Time:
		return v.Time, nil
	case Array:
		out := make([][]byte, 0, len(v.Array))
		for _, item := range v.Array {
			if item.Kind != Bytes {
				return nil, fmt.Errorf("array element is not a byte hash")
			}
			out = append(out, item.Bytes)
		}
		return out, nil
	}
	return nil, fmt.Errorf("unsupported value kind %d", v.Kind)
}

func quoteSQLite(text string) string {
	return "'" + strings.ReplaceAll(text, "'", "''") + "'"
}

// ValueFromAny converts a driver value (pgx rows.Values) into a Value using the
// declared column type. Unknown shapes are rejected instead of guessed.
func ValueFromAny(raw any, typ Type) (Value, error) {
	if raw == nil {
		return NullValue(), nil
	}
	switch typ {
	case TInt, TBigInt:
		switch n := raw.(type) {
		case int64:
			return IntValue(n), nil
		case int32:
			return IntValue(int64(n)), nil
		case int16:
			return IntValue(int64(n)), nil
		case int:
			return IntValue(int64(n)), nil
		case uint32:
			return IntValue(int64(n)), nil
		case float64:
			return IntValue(int64(n)), nil
		}
	case TFloat:
		switch n := raw.(type) {
		case float64:
			return FloatValue(n), nil
		case float32:
			return FloatValue(float64(n)), nil
		case int64:
			return FloatValue(float64(n)), nil
		}
	case TBool:
		if b, ok := raw.(bool); ok {
			return BoolValue(b), nil
		}
	case TText, TUUID, TJSON:
		switch s := raw.(type) {
		case string:
			return TextValue(s), nil
		case []byte:
			return TextValue(string(s)), nil
		case [16]byte:
			return TextValue(hex.EncodeToString(s[:])), nil
		}
	case TBytes:
		switch b := raw.(type) {
		case []byte:
			return BytesValue(append([]byte{}, b...)), nil
		case [16]byte:
			return BytesValue(append([]byte{}, b[:]...)), nil
		case string:
			return BytesValue([]byte(b)), nil
		}
	case TTime:
		switch t := raw.(type) {
		case time.Time:
			return TimeValue(t), nil
		case string:
			parsed, err := time.Parse(time.RFC3339Nano, t)
			if err != nil {
				return Value{}, err
			}
			return TimeValue(parsed), nil
		}
	case TBytesArray:
		switch items := raw.(type) {
		case [][]byte:
			values := make([]Value, 0, len(items))
			for _, item := range items {
				values = append(values, BytesValue(append([]byte{}, item...)))
			}
			return ArrayValue(values...), nil
		case []any:
			values := make([]Value, 0, len(items))
			for _, item := range items {
				switch cell := item.(type) {
				case []byte:
					values = append(values, BytesValue(append([]byte{}, cell...)))
				case string:
					values = append(values, BytesValue([]byte(cell)))
				case nil:
					values = append(values, NullValue())
				default:
					return Value{}, fmt.Errorf("array element %T is not a byte hash", item)
				}
			}
			return ArrayValue(values...), nil
		}
	}
	return Value{}, fmt.Errorf("cannot convert %T to %s", raw, typ)
}

// ValueFromSQLite converts one cell decoded from sqlite3 -json output. Blob and
// array columns are selected as hex/text by the reader and decoded here.
func ValueFromSQLite(raw any, typ Type) (Value, error) {
	if raw == nil {
		return NullValue(), nil
	}
	switch typ {
	case TInt, TBigInt:
		number, ok := raw.(jsonkit.Number)
		if !ok {
			return Value{}, fmt.Errorf("integer column received %T", raw)
		}
		value, err := number.Int64()
		if err != nil {
			return Value{}, err
		}
		return IntValue(value), nil
	case TFloat:
		number, ok := raw.(jsonkit.Number)
		if !ok {
			return Value{}, fmt.Errorf("float column received %T", raw)
		}
		value, err := number.Float64()
		if err != nil {
			return Value{}, err
		}
		return FloatValue(value), nil
	case TBool:
		number, ok := raw.(jsonkit.Number)
		if !ok {
			return Value{}, fmt.Errorf("boolean column received %T", raw)
		}
		value, err := number.Int64()
		if err != nil {
			return Value{}, err
		}
		return BoolValue(value != 0), nil
	case TText, TUUID, TJSON:
		text, ok := raw.(string)
		if !ok {
			return Value{}, fmt.Errorf("text column received %T", raw)
		}
		return TextValue(text), nil
	case TBytes:
		text, ok := raw.(string)
		if !ok {
			return Value{}, fmt.Errorf("blob column received %T", raw)
		}
		if text == "" {
			return BytesValue(nil), nil
		}
		decoded, err := hex.DecodeString(text)
		if err != nil {
			return Value{}, err
		}
		return BytesValue(decoded), nil
	case TTime:
		text, ok := raw.(string)
		if !ok {
			return Value{}, fmt.Errorf("time column received %T", raw)
		}
		parsed, err := time.Parse(time.RFC3339Nano, text)
		if err != nil {
			return Value{}, err
		}
		return TimeValue(parsed), nil
	case TBytesArray:
		text, ok := raw.(string)
		if !ok {
			return Value{}, fmt.Errorf("array column received %T", raw)
		}
		var parts []string
		if err := jsonkit.Unmarshal([]byte(text), &parts); err != nil {
			return Value{}, err
		}
		values := make([]Value, 0, len(parts))
		for _, part := range parts {
			decoded, err := hex.DecodeString(part)
			if err != nil {
				return Value{}, err
			}
			values = append(values, BytesValue(decoded))
		}
		return ArrayValue(values...), nil
	}
	return Value{}, fmt.Errorf("cannot convert sqlite %T to %s", raw, typ)
}

// Equal compares two cells by value.
func (v Value) Equal(other Value) bool {
	if v.Kind != other.Kind {
		return false
	}
	switch v.Kind {
	case Null:
		return true
	case Int:
		return v.Int == other.Int
	case Float:
		return v.Float == other.Float
	case Bool:
		return v.Bool == other.Bool
	case Text:
		return v.Text == other.Text
	case Bytes:
		return string(v.Bytes) == string(other.Bytes)
	case Time:
		return v.Time.Equal(other.Time)
	case Array:
		if len(v.Array) != len(other.Array) {
			return false
		}
		for i := range v.Array {
			if !v.Array[i].Equal(other.Array[i]) {
				return false
			}
		}
		return true
	}
	return false
}
