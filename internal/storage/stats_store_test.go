package storage

import (
	"strings"
	"testing"
)

func TestStatsMigrationDropsLegacyColumns(t *testing.T) {
	migrations, err := loadMigrations()
	if err != nil {
		t.Fatal(err)
	}
	var sql string
	for _, m := range migrations {
		if m.name == "0021_stats_drop_legacy_columns" {
			sql = m.sql
		}
	}
	if sql == "" {
		t.Fatal("0021 stats migration missing")
	}
	for _, column := range []string{"requests", "folds", "compressed_tokens"} {
		if !strings.Contains(sql, "DROP COLUMN IF EXISTS "+column) {
			t.Fatalf("stats migration does not drop %s", column)
		}
	}
}

func TestStatsUncachedTokens(t *testing.T) {
	if got := (Stats{InputTokens: 100, CachedTokens: 40}).UncachedTokens(); got != 60 {
		t.Fatalf("uncached = %d", got)
	}
	if got := (Stats{CachedTokens: 40}).UncachedTokens(); got != 0 {
		t.Fatalf("clamped uncached = %d", got)
	}
}

func columnExists(t *testing.T, env *pgTestEnv, table, column string) bool {
	t.Helper()
	var ok bool
	if err := env.st.pool.QueryRow(env.ctx, `SELECT EXISTS (
		SELECT 1 FROM information_schema.columns
		WHERE table_schema = current_schema() AND table_name = $1 AND column_name = $2)`,
		table, column).Scan(&ok); err != nil {
		t.Fatalf("columnExists(%s.%s): %v", table, column, err)
	}
	return ok
}

func TestMigration0021StatsLegacyColumnsRealDatabase(t *testing.T) {
	env := newPGTestEnv(t, false)
	migrations, err := loadMigrations()
	if err != nil {
		t.Fatal(err)
	}
	var mig20, mig21 string
	for _, m := range migrations {
		if m.version < 20 {
			if _, err := env.st.pool.Exec(env.ctx, m.sql); err != nil {
				t.Fatalf("apply migration %s: %v", m.name, err)
			}
		}
		switch m.version {
		case 20:
			mig20 = m.sql
		case 21:
			mig21 = m.sql
		}
	}
	if mig20 == "" || mig21 == "" {
		t.Fatal("migration 0020/0021 missing")
	}
	for _, col := range []string{"requests", "folds", "compressed_tokens"} {
		if !columnExists(t, env, "stats", col) {
			t.Fatalf("legacy stats column %s missing before 0021", col)
		}
	}
	if _, err := env.st.pool.Exec(env.ctx,
		"UPDATE stats SET requests=9, folds=4, compressed_tokens=55, input_tokens=100, cached_tokens=40, output_tokens=7 WHERE id=1"); err != nil {
		t.Fatalf("seed stats: %v", err)
	}
	legacyID := hashByte(0x51)
	legacyLast := hashByte(0x52)
	legacyUnit := hashByte(0x53)
	legacySummaryHash := hashByte(0x54)
	if _, err := env.st.pool.Exec(env.ctx,
		"INSERT INTO summary_blocks (block_id, units, last_id, summary_hash, summary, summary_tokens, alive) VALUES ($1,$2,$3,$4,'legacy summary',7,true)",
		legacyID[:], [][]byte{legacyUnit[:]}, legacyLast[:], legacySummaryHash[:]); err != nil {
		t.Fatalf("seed legacy summary_blocks: %v", err)
	}

	for pass := 1; pass <= 2; pass++ {
		if _, err := env.st.pool.Exec(env.ctx, mig20); err != nil {
			t.Fatalf("apply migration 0020 pass %d: %v", pass, err)
		}
	}
	for pass := 1; pass <= 2; pass++ {
		if _, err := env.st.pool.Exec(env.ctx, mig21); err != nil {
			t.Fatalf("apply migration 0021 pass %d: %v", pass, err)
		}
	}
	if objectExists(t, env, "summary_blocks") || !objectExists(t, env, "summary_blocks_legacy") {
		t.Fatal("legacy summary_blocks table not retained as summary_blocks_legacy")
	}
	if !objectExists(t, env, "idx_summary_blocks_legacy_last_id") {
		t.Fatal("legacy index not retained")
	}
	var legacySummary string
	if err := env.st.pool.QueryRow(env.ctx,
		"SELECT summary FROM summary_blocks_legacy WHERE block_id=$1", legacyID[:]).Scan(&legacySummary); err != nil || legacySummary != "legacy summary" {
		t.Fatalf("legacy row after 0020/0021 = %q, %v", legacySummary, err)
	}
	for _, col := range []string{"requests", "folds", "compressed_tokens"} {
		if columnExists(t, env, "stats", col) {
			t.Fatalf("legacy stats column %s survived 0021", col)
		}
		var dummy int
		if err := env.st.pool.QueryRow(env.ctx, "SELECT "+col+" FROM stats LIMIT 1").Scan(&dummy); err == nil {
			t.Fatalf("legacy stats column %s still selectable", col)
		}
	}
	for _, col := range []string{"id", "input_tokens", "cached_tokens", "output_tokens", "updated_at"} {
		if !columnExists(t, env, "stats", col) {
			t.Fatalf("current stats column %s missing", col)
		}
	}
	loaded, err := env.st.LoadStats(env.ctx)
	if err != nil || loaded.InputTokens != 100 || loaded.CachedTokens != 40 || loaded.OutputTokens != 7 {
		t.Fatalf("load stats after 0021 = %+v, %v", loaded, err)
	}
	want := Stats{InputTokens: 250, CachedTokens: 80, OutputTokens: 12}
	if err := env.st.SaveStats(env.ctx, want); err != nil {
		t.Fatalf("save stats after 0021: %v", err)
	}
	loaded, err = env.st.LoadStats(env.ctx)
	if err != nil || loaded != want {
		t.Fatalf("stats round trip = %+v, %v", loaded, err)
	}
	if got := loaded.UncachedTokens(); got != 170 {
		t.Fatalf("uncached = %d", got)
	}

	// Re-run both migrations after a full apply: legacy table/data and current
	// stats values must survive, and 0020 constraints must remain enforced.
	if _, err := env.st.pool.Exec(env.ctx, mig20); err != nil {
		t.Fatalf("rerun migration 0020: %v", err)
	}
	if _, err := env.st.pool.Exec(env.ctx, mig21); err != nil {
		t.Fatalf("rerun migration 0021: %v", err)
	}
	loaded, err = env.st.LoadStats(env.ctx)
	if err != nil || loaded != want {
		t.Fatalf("stats changed by rerun: %+v, %v", loaded, err)
	}
	if err := env.st.pool.QueryRow(env.ctx,
		"SELECT summary FROM summary_blocks_legacy WHERE block_id=$1", legacyID[:]).Scan(&legacySummary); err != nil || legacySummary != "legacy summary" {
		t.Fatalf("legacy row changed by rerun: %q, %v", legacySummary, err)
	}
	if err := insertPipelineRaw(env, hashBytes(0x91), [][]byte{hashBytes(0x92)}, hashBytes(0x93), "ok"); err != nil {
		t.Fatalf("valid pipeline insert after rerun: %v", err)
	}
	if err := insertPipelineRaw(env, hashBytes(0x94), [][]byte{}, hashBytes(0x93), "dup"); err == nil {
		t.Fatal("duplicate last_id accepted after migration rerun")
	}
	if err := insertPipelineRaw(env, hashBytes(0x95), [][]byte{make([]byte, 31)}, hashBytes(0x96), "bad"); err == nil {
		t.Fatal("bad unit length accepted after migration rerun")
	}
}
