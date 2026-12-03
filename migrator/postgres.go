package migrator

import (
	"context"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"
)

// Postgres reads and writes one PostgreSQL database through pgx.
type Postgres struct {
	conn *pgx.Conn
}

// OpenPostgres connects to dsn.
func OpenPostgres(ctx context.Context, dsn string) (*Postgres, error) {
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		return nil, err
	}
	return &Postgres{conn: conn}, nil
}

// Dialect reports the SQL flavor.
func (p *Postgres) Dialect() Dialect { return DialectPostgres }

// Close releases the connection.
func (p *Postgres) Close(ctx context.Context) error { return p.conn.Close(ctx) }

// Tables discovers the tables of the current schema, including primary keys.
func (p *Postgres) Tables(ctx context.Context) ([]Table, error) {
	keys, err := p.primaryKeys(ctx)
	if err != nil {
		return nil, err
	}
	unique, err := p.uniqueIndexes(ctx)
	if err != nil {
		return nil, err
	}
	rows, err := p.conn.Query(ctx, `
		SELECT table_name, column_name, data_type, udt_name, is_nullable, column_default
		FROM information_schema.columns
		WHERE table_schema = current_schema()
		ORDER BY table_name, ordinal_position`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	index := map[string]int{}
	var tables []Table
	for rows.Next() {
		var tableName, columnName, dataType, udtName, nullable string
		var fallback *string
		if err := rows.Scan(&tableName, &columnName, &dataType, &udtName, &nullable, &fallback); err != nil {
			return nil, err
		}
		position, ok := index[tableName]
		if !ok {
			position = len(tables)
			index[tableName] = position
			tables = append(tables, Table{Name: tableName})
		}
		column := Column{
			Name:       columnName,
			Type:       ParsePostgresType(dataType, udtName),
			NotNull:    nullable == "NO",
			PrimaryKey: keys[tableName][columnName],
		}
		if fallback != nil {
			column.Default = *fallback
		}
		tables[position].Columns = append(tables[position].Columns, column)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for i := range tables {
		tables[i].Unique = unique[tables[i].Name]
	}
	return tables, nil
}

func (p *Postgres) uniqueIndexes(ctx context.Context) (map[string][]UniqueKey, error) {
	rows, err := p.conn.Query(ctx, "SELECT t.relname, i.relname, a.attname FROM pg_index ix JOIN pg_class i ON i.oid = ix.indexrelid JOIN pg_class t ON t.oid = ix.indrelid JOIN pg_namespace n ON n.oid = t.relnamespace JOIN pg_attribute a ON a.attrelid = t.oid AND a.attnum = ANY(ix.indkey) WHERE n.nspname = current_schema() AND ix.indisunique AND NOT ix.indisprimary AND ix.indexprs IS NULL AND ix.indpred IS NULL ORDER BY t.relname, i.relname, array_position(ix.indkey::smallint[], a.attnum)")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string][]UniqueKey{}
	for rows.Next() {
		var table, index, column string
		if err := rows.Scan(&table, &index, &column); err != nil {
			return nil, err
		}
		keys := out[table]
		if len(keys) > 0 && keys[len(keys)-1].Name == index {
			keys[len(keys)-1].Columns = append(keys[len(keys)-1].Columns, column)
		} else {
			keys = append(keys, UniqueKey{Name: index, Columns: []string{column}})
		}
		out[table] = keys
	}
	return out, rows.Err()
}

func (p *Postgres) primaryKeys(ctx context.Context) (map[string]map[string]bool, error) {
	rows, err := p.conn.Query(ctx, `
		SELECT tc.table_name, kcu.column_name
		FROM information_schema.table_constraints tc
		JOIN information_schema.key_column_usage kcu
		  ON kcu.constraint_name = tc.constraint_name
		 AND kcu.table_name = tc.table_name
		 AND kcu.table_schema = tc.table_schema
		WHERE tc.constraint_type = 'PRIMARY KEY' AND tc.table_schema = current_schema()`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]map[string]bool{}
	for rows.Next() {
		var table, column string
		if err := rows.Scan(&table, &column); err != nil {
			return nil, err
		}
		if out[table] == nil {
			out[table] = map[string]bool{}
		}
		out[table][column] = true
	}
	return out, rows.Err()
}

// Count returns the row count of one table.
func (p *Postgres) Count(ctx context.Context, table string) (int64, error) {
	var count int64
	err := p.conn.QueryRow(ctx, "SELECT count(*) FROM "+quoteIdent(DialectPostgres, table)).Scan(&count)
	return count, err
}

// Read returns up to limit rows ordered by primary key, starting strictly after
// the given key values.
func (p *Postgres) Read(ctx context.Context, table Table, after []Value, limit int) ([]Row, error) {
	if limit <= 0 {
		limit = 500
	}
	primary := table.PrimaryKey()
	if len(primary) == 0 {
		return nil, fmt.Errorf("table %s has no primary key", table.Name)
	}
	names := make([]string, 0, len(table.Columns))
	for _, column := range table.Columns {
		names = append(names, quoteIdent(DialectPostgres, column.Name))
	}
	sql := "SELECT " + strings.Join(names, ", ") + " FROM " + quoteIdent(DialectPostgres, table.Name)
	var args []any
	if len(after) > 0 {
		if len(after) != len(primary) {
			return nil, fmt.Errorf("table %s: cursor has %d values for %d key columns", table.Name, len(after), len(primary))
		}
		keyNames := make([]string, 0, len(primary))
		placeholders := make([]string, 0, len(primary))
		for i, name := range primary {
			keyNames = append(keyNames, quoteIdent(DialectPostgres, name))
			placeholders = append(placeholders, fmt.Sprintf("$%d", i+1))
			value, err := after[i].PG()
			if err != nil {
				return nil, err
			}
			args = append(args, value)
		}
		sql += " WHERE (" + strings.Join(keyNames, ", ") + ") > (" + strings.Join(placeholders, ", ") + ")"
	}
	sql += " ORDER BY " + strings.Join(quotedList(DialectPostgres, primary), ", ")
	sql += fmt.Sprintf(" LIMIT %d", limit)
	rows, err := p.conn.Query(ctx, sql, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Row
	for rows.Next() {
		values, err := rows.Values()
		if err != nil {
			return nil, err
		}
		row := make(Row, len(table.Columns))
		for i, column := range table.Columns {
			value, err := ValueFromAny(values[i], column.Type)
			if err != nil {
				return nil, fmt.Errorf("table %s column %s: %w", table.Name, column.Name, err)
			}
			row[i] = value
		}
		out = append(out, row)
	}
	return out, rows.Err()
}

// Ensure creates the table when it does not exist.
func (p *Postgres) Ensure(ctx context.Context, table Table) error {
	ddl, err := table.DDL(DialectPostgres)
	if err != nil {
		return err
	}
	_, err = p.conn.Exec(ctx, ddl)
	return err
}

// Write upserts one batch.
func (p *Postgres) Write(ctx context.Context, table Table, rows []Row) error {
	if len(rows) == 0 {
		return nil
	}
	names := quotedList(DialectPostgres, columnNames(table))
	var values []string
	var args []any
	position := 0
	for _, row := range rows {
		if len(row) != len(table.Columns) {
			return fmt.Errorf("table %s: row has %d values for %d columns", table.Name, len(row), len(table.Columns))
		}
		placeholders := make([]string, 0, len(row))
		for _, value := range row {
			position++
			placeholders = append(placeholders, fmt.Sprintf("$%d", position))
			encoded, err := value.PG()
			if err != nil {
				return err
			}
			args = append(args, encoded)
		}
		values = append(values, "("+strings.Join(placeholders, ", ")+")")
	}
	sql := "INSERT INTO " + quoteIdent(DialectPostgres, table.Name) + " (" + strings.Join(names, ", ") + ") VALUES " + strings.Join(values, ", ")
	if primary := table.PrimaryKey(); len(primary) > 0 {
		var updates []string
		for _, column := range table.Columns {
			if column.PrimaryKey {
				continue
			}
			updates = append(updates, quoteIdent(DialectPostgres, column.Name)+"=EXCLUDED."+quoteIdent(DialectPostgres, column.Name))
		}
		sql += " ON CONFLICT (" + strings.Join(quotedList(DialectPostgres, primary), ", ") + ")"
		if len(updates) > 0 {
			sql += " DO UPDATE SET " + strings.Join(updates, ", ")
		} else {
			sql += " DO NOTHING"
		}
	}
	_, err := p.conn.Exec(ctx, sql, args...)
	return err
}

func quotedList(dialect Dialect, names []string) []string {
	out := make([]string, 0, len(names))
	for _, name := range names {
		out = append(out, quoteIdent(dialect, name))
	}
	return out
}

func columnNames(table Table) []string {
	out := make([]string, 0, len(table.Columns))
	for _, column := range table.Columns {
		out = append(out, column.Name)
	}
	return out
}
