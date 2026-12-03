package migrator

// LedgerTables is the canonical schema of the databases this project writes.
// A migration matches tables by name and uses these types, so a round trip
// through SQLite (no boolean, array or timestamp types) still recreates the
// PostgreSQL shapes on the way back.
func LedgerTables() []Table {
	big := func(name string) Column { return Column{Name: name, Type: TBigInt, NotNull: true} }
	return []Table{
		{
			Name: "summary_blocks",
			Columns: []Column{
				{Name: "block_id", Type: TBytes, NotNull: true, PrimaryKey: true},
				{Name: "units", Type: TBytesArray, NotNull: true},
				{Name: "last_id", Type: TBytes, NotNull: true},
				{Name: "summary_hash", Type: TBytes, NotNull: true},
				{Name: "summary", Type: TText, NotNull: true},
				{Name: "summary_tokens", Type: TInt, NotNull: true},
				{Name: "alive", Type: TBool, NotNull: true},
			},
			Unique: []UniqueKey{{Name: "idx_summary_blocks_last_id", Columns: []string{"last_id"}}},
		},
		{
			Name: "stats",
			Columns: []Column{
				{Name: "id", Type: TInt, NotNull: true, PrimaryKey: true},
				big("requests"),
				big("input_tokens"),
				big("cached_tokens"),
				big("output_tokens"),
				big("folds"),
				big("compressed_tokens"),
				{Name: "updated_at", Type: TTime, NotNull: true},
			},
		},
		{
			Name: "schema_version",
			Columns: []Column{
				{Name: "version", Type: TInt, NotNull: true, PrimaryKey: true},
				{Name: "name", Type: TText, NotNull: true},
				{Name: "applied_at", Type: TTime, NotNull: true},
			},
		},
	}
}
