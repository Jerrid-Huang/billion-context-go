package migrator

import (
	"billioncontext/internal/jsonkit"
	"bytes"
	"context"
	"fmt"
	"os/exec"
	"strconv"
	"strings"
)

// SQLite reads and writes one SQLite database through the sqlite3 CLI. The Go
// standard library has no SQLite driver, so the CLI is the transport: each call
// feeds a script on stdin and decodes the JSON result.
type SQLite struct {
	Path   string
	Binary string
}

// NewSQLite opens path through the sqlite3 executable.
func NewSQLite(path string) *SQLite {
	return &SQLite{Path: path}
}

// Dialect reports the SQL flavor.
func (s *SQLite) Dialect() Dialect { return DialectSQLite }

// Close is a no-op: the CLI process exits after every call.
func (s *SQLite) Close(context.Context) error { return nil }

func (s *SQLite) binary() string {
	if s.Binary != "" {
		return s.Binary
	}
	return "sqlite3"
}

func (s *SQLite) run(ctx context.Context, script string) ([]byte, error) {
	command := exec.CommandContext(ctx, s.binary(), "-batch", "-cmd", ".timeout 5000", s.Path)
	command.Stdin = strings.NewReader(script)
	var stderr bytes.Buffer
	command.Stderr = &stderr
	output, err := command.Output()
	if err != nil {
		return nil, fmt.Errorf("sqlite3: %w: %s", err, strings.TrimSpace(stderr.String()))
	}
	return output, nil
}

func (s *SQLite) query(ctx context.Context, sql string) ([]map[string]any, error) {
	body, err := s.run(ctx, ".mode json\n"+sql+"\n")
	if err != nil {
		return nil, err
	}
	body = bytes.TrimSpace(body)
	if len(body) == 0 {
		return nil, nil
	}
	decoder := jsonkit.NewDecoder(bytes.NewReader(body))
	decoder.UseNumber()
	var rows []map[string]any
	if err := decoder.Decode(&rows); err != nil {
		return nil, fmt.Errorf("sqlite3 json: %w (%.200s)", err, body)
	}
	return rows, nil
}

// Tables discovers every user table and its column types.
func (s *SQLite) Tables(ctx context.Context) ([]Table, error) {
	rows, err := s.query(ctx, "SELECT name FROM sqlite_master WHERE type='table' AND name NOT LIKE 'sqlite_%' ORDER BY name")
	if err != nil {
		return nil, err
	}
	tables := make([]Table, 0, len(rows))
	for _, row := range rows {
		name, _ := row["name"].(string)
		if name == "" {
			continue
		}
		columns, err := s.columns(ctx, name)
		if err != nil {
			return nil, err
		}
		unique, err := s.uniqueIndexes(ctx, name)
		if err != nil {
			return nil, err
		}
		tables = append(tables, Table{Name: name, Columns: columns, Unique: unique})
	}
	return tables, nil
}

func (s *SQLite) columns(ctx context.Context, table string) ([]Column, error) {
	rows, err := s.query(ctx, "PRAGMA table_info("+quoteIdent(DialectSQLite, table)+")")
	if err != nil {
		return nil, err
	}
	columns := make([]Column, 0, len(rows))
	for _, row := range rows {
		name, _ := row["name"].(string)
		declared, _ := row["type"].(string)
		column := Column{Name: name, Type: ParseSQLiteType(declared)}
		column.NotNull = sqliteNumber(row["notnull"]) != 0
		column.PrimaryKey = sqliteNumber(row["pk"]) != 0
		if fallback, ok := row["dflt_value"].(string); ok {
			column.Default = fallback
		}
		columns = append(columns, column)
	}
	return columns, nil
}

func (s *SQLite) uniqueIndexes(ctx context.Context, table string) ([]UniqueKey, error) {
	rows, err := s.query(ctx, "PRAGMA index_list("+quoteIdent(DialectSQLite, table)+")")
	if err != nil {
		return nil, err
	}
	var out []UniqueKey
	for _, row := range rows {
		if sqliteNumber(row["unique"]) == 0 {
			continue
		}
		if origin, _ := row["origin"].(string); origin == "pk" {
			continue
		}
		name, _ := row["name"].(string)
		if name == "" {
			continue
		}
		info, err := s.query(ctx, "PRAGMA index_info("+quoteIdent(DialectSQLite, name)+")")
		if err != nil {
			return nil, err
		}
		columns := make([]string, 0, len(info))
		for _, item := range info {
			if column, ok := item["name"].(string); ok && column != "" {
				columns = append(columns, column)
			}
		}
		if len(columns) > 0 {
			out = append(out, UniqueKey{Name: name, Columns: columns})
		}
	}
	return out, nil
}

func sqliteNumber(raw any) int64 {
	if number, ok := raw.(jsonkit.Number); ok {
		value, _ := number.Int64()
		return value
	}
	return 0
}

// Count returns the row count of one table.
func (s *SQLite) Count(ctx context.Context, table string) (int64, error) {
	rows, err := s.query(ctx, "SELECT count(*) AS n FROM "+quoteIdent(DialectSQLite, table))
	if err != nil || len(rows) == 0 {
		return 0, err
	}
	return sqliteNumber(rows[0]["n"]), nil
}

// Read returns up to limit rows ordered by primary key, starting strictly after
// the given key values.
func (s *SQLite) Read(ctx context.Context, table Table, after []Value, limit int) ([]Row, error) {
	if limit <= 0 {
		limit = 500
	}
	if len(after) != 0 && len(after) != len(table.PrimaryKey()) {
		return nil, fmt.Errorf("table %s: cursor has %d values for %d key columns", table.Name, len(after), len(table.PrimaryKey()))
	}
	var selectParts []string
	for _, column := range table.Columns {
		switch column.Type {
		case TBytes:
			selectParts = append(selectParts, "hex("+quoteIdent(DialectSQLite, column.Name)+") AS "+quoteIdent(DialectSQLite, column.Name))
		default:
			selectParts = append(selectParts, quoteIdent(DialectSQLite, column.Name))
		}
	}
	sql := "SELECT " + strings.Join(selectParts, ", ") + " FROM " + quoteIdent(DialectSQLite, table.Name)
	primary := table.PrimaryKey()
	if len(primary) > 1 {
		return nil, fmt.Errorf("table %s: composite primary key paging is not supported by the sqlite backend", table.Name)
	}
	if len(primary) == 1 {
		if len(after) == 1 {
			sql += " WHERE " + quoteIdent(DialectSQLite, primary[0]) + " > " + after[0].SQLiteLiteral()
		}
		sql += " ORDER BY " + quoteIdent(DialectSQLite, primary[0])
	}
	sql += " LIMIT " + strconv.Itoa(limit)
	rows, err := s.query(ctx, sql)
	if err != nil {
		return nil, err
	}
	out := make([]Row, 0, len(rows))
	for _, raw := range rows {
		row := make(Row, len(table.Columns))
		for i, column := range table.Columns {
			value, err := ValueFromSQLite(raw[column.Name], column.Type)
			if err != nil {
				return nil, fmt.Errorf("table %s column %s: %w", table.Name, column.Name, err)
			}
			row[i] = value
		}
		out = append(out, row)
	}
	return out, nil
}

// Ensure creates the table when it does not exist.
func (s *SQLite) Ensure(ctx context.Context, table Table) error {
	ddl, err := table.DDL(DialectSQLite)
	if err != nil {
		return err
	}
	_, err = s.run(ctx, ddl+";\n")
	return err
}

// Write upserts one batch in a single transaction.
func (s *SQLite) Write(ctx context.Context, table Table, rows []Row) error {
	if len(rows) == 0 {
		return nil
	}
	names := make([]string, len(table.Columns))
	for i, column := range table.Columns {
		names[i] = quoteIdent(DialectSQLite, column.Name)
	}
	var script strings.Builder
	script.WriteString("BEGIN;\n")
	for _, row := range rows {
		literals := make([]string, len(row))
		for i, value := range row {
			literals[i] = value.SQLiteLiteral()
		}
		script.WriteString("INSERT INTO " + quoteIdent(DialectSQLite, table.Name) + " (" + strings.Join(names, ", ") + ") VALUES (" + strings.Join(literals, ", ") + ")")
		if primary := table.PrimaryKey(); len(primary) > 0 {
			var updates []string
			for _, column := range table.Columns {
				if column.PrimaryKey {
					continue
				}
				updates = append(updates, quoteIdent(DialectSQLite, column.Name)+"=excluded."+quoteIdent(DialectSQLite, column.Name))
			}
			script.WriteString(" ON CONFLICT (" + quoteIdent(DialectSQLite, primary[0]) + ")")
			if len(updates) > 0 {
				script.WriteString(" DO UPDATE SET " + strings.Join(updates, ", "))
			} else {
				script.WriteString(" DO NOTHING")
			}
		}
		script.WriteString(";\n")
	}
	script.WriteString("COMMIT;\n")
	_, err := s.run(ctx, script.String())
	return err
}
