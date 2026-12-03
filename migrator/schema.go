package migrator

import (
	"fmt"
	"strings"
)

// Type is the engine-neutral column type. Every reader maps its native type to
// one of these, and every writer renders it for its own dialect.
type Type string

const (
	TInt        Type = "int"
	TBigInt     Type = "bigint"
	TFloat      Type = "float"
	TBool       Type = "bool"
	TText       Type = "text"
	TBytes      Type = "bytes"
	TTime       Type = "time"
	TUUID       Type = "uuid"
	TJSON       Type = "json"
	TBytesArray Type = "bytes[]"
)

// Dialect names the SQL flavor a writer targets.
type Dialect string

const (
	DialectPostgres Dialect = "postgres"
	DialectSQLite   Dialect = "sqlite"
)

// Column is one column of a table, in engine-neutral terms.
type Column struct {
	Name       string
	Type       Type
	NotNull    bool
	Default    string
	PrimaryKey bool
}

// UniqueKey is one unique constraint (the primary key is separate).
type UniqueKey struct {
	Name    string
	Columns []string
}

// Table is one table's schema.
type Table struct {
	Name    string
	Columns []Column
	Unique  []UniqueKey
}

// PrimaryKey lists the primary-key columns in declaration order.
func (t Table) PrimaryKey() []string {
	var out []string
	for _, column := range t.Columns {
		if column.PrimaryKey {
			out = append(out, column.Name)
		}
	}
	return out
}

// Column returns the named column.
func (t Table) Column(name string) (Column, bool) {
	for _, column := range t.Columns {
		if column.Name == name {
			return column, true
		}
	}
	return Column{}, false
}

// DDL renders CREATE TABLE IF NOT EXISTS for the dialect.
func (t Table) DDL(dialect Dialect) (string, error) {
	if strings.TrimSpace(t.Name) == "" || len(t.Columns) == 0 {
		return "", fmt.Errorf("table needs a name and columns")
	}
	var parts []string
	for _, column := range t.Columns {
		sqlType, err := column.Type.SQLType(dialect)
		if err != nil {
			return "", fmt.Errorf("column %s: %w", column.Name, err)
		}
		part := quoteIdent(dialect, column.Name) + " " + sqlType
		if column.NotNull {
			part += " NOT NULL"
		}
		if column.Default != "" {
			part += " DEFAULT " + column.Default
		}
		parts = append(parts, part)
	}
	if primary := t.PrimaryKey(); len(primary) > 0 {
		names := make([]string, 0, len(primary))
		for _, name := range primary {
			names = append(names, quoteIdent(dialect, name))
		}
		parts = append(parts, "PRIMARY KEY ("+strings.Join(names, ", ")+")")
	}
	for _, unique := range t.Unique {
		names := make([]string, 0, len(unique.Columns))
		for _, name := range unique.Columns {
			names = append(names, quoteIdent(dialect, name))
		}
		parts = append(parts, "UNIQUE ("+strings.Join(names, ", ")+")")
	}
	return "CREATE TABLE IF NOT EXISTS " + quoteIdent(dialect, t.Name) + " (" + strings.Join(parts, ", ") + ")", nil
}

// SQLType renders the column type for the dialect.
func (t Type) SQLType(dialect Dialect) (string, error) {
	switch dialect {
	case DialectPostgres:
		switch t {
		case TInt:
			return "integer", nil
		case TBigInt:
			return "bigint", nil
		case TFloat:
			return "double precision", nil
		case TBool:
			return "boolean", nil
		case TText:
			return "text", nil
		case TBytes:
			return "bytea", nil
		case TTime:
			return "timestamptz", nil
		case TUUID:
			return "uuid", nil
		case TJSON:
			return "jsonb", nil
		case TBytesArray:
			return "bytea[]", nil
		}
	case DialectSQLite:
		switch t {
		case TInt, TBigInt, TBool:
			return "INTEGER", nil
		case TFloat:
			return "REAL", nil
		case TBytes:
			return "BLOB", nil
		case TText, TTime, TUUID, TJSON, TBytesArray:
			return "TEXT", nil
		}
	}
	return "", fmt.Errorf("unsupported type %q in dialect %q", t, dialect)
}

// ParseSQLiteType maps a declared SQLite type to an engine-neutral type using
// SQLite's affinity rules.
func ParseSQLiteType(declared string) Type {
	upper := strings.ToUpper(strings.TrimSpace(declared))
	switch {
	case upper == "":
		return TBytes
	case strings.Contains(upper, "BOOL"):
		return TBool
	case strings.Contains(upper, "BIGINT"):
		return TBigInt
	case strings.Contains(upper, "INT"):
		return TInt
	case strings.Contains(upper, "CHAR"), strings.Contains(upper, "CLOB"), strings.Contains(upper, "TEXT"):
		return TText
	case strings.Contains(upper, "BLOB"):
		return TBytes
	case strings.Contains(upper, "REAL"), strings.Contains(upper, "FLOA"), strings.Contains(upper, "DOUB"):
		return TFloat
	case strings.Contains(upper, "UUID"):
		return TUUID
	case strings.Contains(upper, "JSON"):
		return TJSON
	case strings.Contains(upper, "TIMESTAMP"), strings.Contains(upper, "DATETIME"), strings.Contains(upper, "DATE"), strings.Contains(upper, "TIME"):
		return TTime
	}
	return TText
}

// ParsePostgresType maps information_schema data_type/udt_name to an
// engine-neutral type.
func ParsePostgresType(dataType, udtName string) Type {
	switch strings.ToLower(dataType) {
	case "smallint", "integer", "bigint", "smallserial", "serial", "bigserial":
		if strings.Contains(strings.ToLower(dataType), "big") {
			return TBigInt
		}
		return TInt
	case "real", "double precision", "numeric", "decimal":
		return TFloat
	case "boolean":
		return TBool
	case "bytea":
		return TBytes
	case "uuid":
		return TUUID
	case "json", "jsonb":
		return TJSON
	case "timestamp with time zone", "timestamp without time zone", "date", "time with time zone", "time without time zone":
		return TTime
	case "array":
		switch strings.ToLower(udtName) {
		case "_bytea":
			return TBytesArray
		}
		return TText
	case "text", "character varying", "character", "name":
		return TText
	}
	if strings.HasPrefix(strings.ToLower(udtName), "_") {
		return TText
	}
	return TText
}

// ParseType parses an engine-neutral type name, as used by -types overrides.
func ParseType(name string) (Type, bool) {
	typ := Type(strings.ToLower(strings.TrimSpace(name)))
	switch typ {
	case TInt, TBigInt, TFloat, TBool, TText, TBytes, TTime, TUUID, TJSON, TBytesArray:
		return typ, true
	}
	return "", false
}

func quoteIdent(dialect Dialect, name string) string {
	return `"` + strings.ReplaceAll(name, `"`, `""`) + `"`
}
