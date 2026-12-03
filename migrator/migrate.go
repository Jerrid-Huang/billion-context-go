package migrator

import (
	"context"
	"fmt"
	"strings"
)

// Row is one row of a Table, aligned with Table.Columns.
type Row []Value

// DB is the reader and writer both engines implement. A migration copies rows
// from a source DB to a target DB without an intermediate file.
type DB interface {
	Dialect() Dialect
	Tables(ctx context.Context) ([]Table, error)
	Count(ctx context.Context, table string) (int64, error)
	Read(ctx context.Context, table Table, after []Value, limit int) ([]Row, error)
	Ensure(ctx context.Context, table Table) error
	Write(ctx context.Context, table Table, rows []Row) error
	Close(ctx context.Context) error
}

// Options tunes one Copy call.
type Options struct {
	Tables    []string        // nil or empty copies every table
	Schema    []Table         // canonical schemas matched by name (LedgerTables)
	Types     map[string]Type // "table.column" overrides, e.g. summary_blocks.units=bytes[]
	BatchSize int
	DryRun    bool
	Logf      func(format string, args ...any)
}

// TableReport is one table's result.
type TableReport struct {
	Name   string
	Source int64
	Target int64
}

// Report is the result of one migration.
type Report struct {
	Tables []TableReport
	Copied int64
	DryRun bool
}

// Copy streams every selected table from src to dst in primary-key order. Each
// batch is upserted, so a rerun repairs a partial migration instead of
// duplicating rows.
func Copy(ctx context.Context, src, dst DB, opt Options) (Report, error) {
	if opt.BatchSize <= 0 {
		opt.BatchSize = 500
	}
	if opt.Logf == nil {
		opt.Logf = func(string, ...any) {}
	}
	report := Report{DryRun: opt.DryRun}
	selected := make(map[string]bool, len(opt.Tables))
	for _, name := range opt.Tables {
		selected[name] = true
	}
	tables, err := src.Tables(ctx)
	if err != nil {
		return report, err
	}
	seen := make(map[string]bool, len(tables))
	for _, table := range tables {
		if !tableSelected(selected, table.Name) {
			continue
		}
		seen[table.Name] = true
		table, err = canonicalTable(table, opt.Schema)
		if err != nil {
			return report, err
		}
		table = applyTypeOverrides(table, opt.Types)
		if src.Dialect() != dst.Dialect() {
			// Defaults are written in the source dialect (now(), nextval(), SQL
			// literals) and would not parse on the other engine. Migrated rows are
			// always written explicitly, so the default carries no data.
			table = withoutDefaults(table)
		}
		if len(table.PrimaryKey()) == 0 {
			return report, fmt.Errorf("table %s has no primary key; keyset paging needs one", table.Name)
		}
		count, err := src.Count(ctx, table.Name)
		if err != nil {
			return report, fmt.Errorf("count %s: %w", table.Name, err)
		}
		opt.Logf("table %s: %d rows, %d columns", table.Name, count, len(table.Columns))
		item := TableReport{Name: table.Name, Source: count}
		if opt.DryRun {
			report.Tables = append(report.Tables, item)
			continue
		}
		if err := dst.Ensure(ctx, table); err != nil {
			return report, fmt.Errorf("ensure %s: %w", table.Name, err)
		}
		var after []Value
		var copied int64
		for {
			rows, err := src.Read(ctx, table, after, opt.BatchSize)
			if err != nil {
				return report, fmt.Errorf("read %s: %w", table.Name, err)
			}
			if len(rows) == 0 {
				break
			}
			if err := dst.Write(ctx, table, rows); err != nil {
				return report, fmt.Errorf("write %s: %w", table.Name, err)
			}
			copied += int64(len(rows))
			after = primaryKeyValues(table, rows[len(rows)-1])
			opt.Logf("table %s: +%d rows (%d/%d)", table.Name, len(rows), copied, count)
			if len(rows) < opt.BatchSize {
				break
			}
		}
		item.Target = copied
		report.Copied += copied
		report.Tables = append(report.Tables, item)
	}
	for name := range selected {
		if !seen[name] {
			return report, fmt.Errorf("table %s not found in source", name)
		}
	}
	return report, nil
}

func tableSelected(selected map[string]bool, name string) bool {
	return len(selected) == 0 || selected[name]
}

// canonicalTable replaces a discovered schema with the built-in one when the
// names match. The source must still carry every canonical column, so a schema
// drift is reported instead of silently dropped.
func canonicalTable(table Table, schema []Table) (Table, error) {
	for _, want := range schema {
		if want.Name != table.Name {
			continue
		}
		present := make(map[string]bool, len(table.Columns))
		for _, column := range table.Columns {
			present[column.Name] = true
		}
		for _, column := range want.Columns {
			if !present[column.Name] {
				return Table{}, fmt.Errorf("table %s: canonical column %s is missing in the source", table.Name, column.Name)
			}
		}
		return want, nil
	}
	return table, nil
}

func withoutDefaults(table Table) Table {
	for i := range table.Columns {
		table.Columns[i].Default = ""
	}
	return table
}

func applyTypeOverrides(table Table, overrides map[string]Type) Table {
	if len(overrides) == 0 {
		return table
	}
	for i, column := range table.Columns {
		if typ, ok := overrides[table.Name+"."+column.Name]; ok {
			table.Columns[i].Type = typ
		}
	}
	return table
}

func primaryKeyValues(table Table, row Row) []Value {
	var out []Value
	for i, column := range table.Columns {
		if column.PrimaryKey {
			out = append(out, row[i])
		}
	}
	return out
}

// Open parses "sqlite:path" or "postgres:dsn" into a DB.
func Open(ctx context.Context, spec string) (DB, error) {
	switch {
	case strings.HasPrefix(spec, "postgres://"):
		return OpenPostgres(ctx, spec)
	case strings.HasPrefix(spec, "sqlite:"):
		path := strings.TrimPrefix(spec, "sqlite:")
		if strings.TrimSpace(path) == "" {
			return nil, fmt.Errorf("sqlite spec needs a path")
		}
		return NewSQLite(path), nil
	case strings.HasPrefix(spec, "postgres:"):
		dsn := strings.TrimPrefix(spec, "postgres:")
		if strings.TrimSpace(dsn) == "" {
			return nil, fmt.Errorf("postgres spec needs a DSN")
		}
		return OpenPostgres(ctx, dsn)
	}
	return nil, fmt.Errorf("unknown database spec %q (use sqlite:path or postgres:dsn)", spec)
}
