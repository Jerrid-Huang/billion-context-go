# bili-migrate

`cmd/bili-migrate` moves the ledger database between SQLite and PostgreSQL in
either direction. It streams typed rows from a reader to a writer, so nothing
is written to a temporary file and no per-table Go code is needed.

```
bili-migrate -from postgres:///bili_live -to sqlite:/tmp/bili-copy.db
bili-migrate -from sqlite:/tmp/bili-copy.db -to postgres:///bili_live
bili-migrate -from postgres:///bili_live -to sqlite:/tmp/x.db -tables summary_blocks -batch 200
bili-migrate -from postgres:///bili_live -to sqlite:/tmp/x.db -dry-run
```

## Options

| flag | meaning |
|---|---|
| `-from` / `-to` | `sqlite:PATH` or `postgres:DSN` (a full `postgres://...` URL works) |
| `-tables` | comma-separated names; empty copies every table |
| `-types` | `table.column=type` overrides, e.g. `summary_blocks.alive=bool` |
| `-schema` | `auto` (default) uses the built-in ledger schema; `none` trusts discovery |
| `-batch` | rows per batch (default 500) |
| `-dry-run` | report schemas and counts, write nothing |

## How a table moves

1. The source discovers tables, columns, primary keys and unique constraints.
2. A canonical schema (`migrator.LedgerTables`) replaces discovery for the
   tables this project owns, so SQLite's missing boolean/array/time types do
   not degrade a round trip. `-types` overrides still win.
3. The target gets `CREATE TABLE IF NOT EXISTS` (defaults are dropped when the
   dialects differ, because `now()` and `nextval()` do not parse on SQLite).
4. Rows are read in primary-key order with keyset paging and upserted in
   batches, so rerunning after a failure repairs the copy instead of
   duplicating rows.

## SQLite transport

There is no SQLite driver in the module: the backend runs the `sqlite3` CLI and
decodes its JSON output. That fixes the row shapes:

| value | SQLite form |
|---|---|
| byte hash | `BLOB` (`X'..'` literals) |
| `bytea[]` | `TEXT` holding a JSON array of hex strings |
| boolean | `INTEGER` 0/1 |
| time | `TEXT` RFC3339Nano, UTC |

## Limits

- Keyset paging needs a single-column primary key (all ledger tables have one).
  A table without a primary key, or with a composite one in the SQLite backend,
  is rejected instead of copied incorrectly.
- Unique constraints are recreated inline; non-unique indexes, partial indexes
  and expression indexes are not migrated.
- SQLite cannot represent the PostgreSQL types themselves: the canonical
  schema is what restores them on the way back.

## Verified

Against the live ledger (`postgres:///bili_live`, 1117 blocks):

```
PG -> SQLite            1128 rows copied, counts and token sums match
SQLite -> PG (roundtrip) identical md5 over (block_id,last_hash,tokens,alive,summary)
                         identical md5 over the units array
```
