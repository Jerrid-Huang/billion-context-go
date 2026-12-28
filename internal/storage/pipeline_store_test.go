package storage

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"billioncontext/internal/pipeline/ledger"
)

type pgTestEnv struct {
	ctx    context.Context
	st     *Store
	schema string
	dsn    string
}

func newPGTestEnv(t *testing.T, migrate bool) *pgTestEnv {
	t.Helper()
	ctx := context.Background()
	var candidates []string
	if dsn := os.Getenv("BILI_TEST_DSN"); dsn != "" {
		candidates = []string{dsn}
	} else {
		candidates = []string{
			"postgres:///postgres?sslmode=disable",
			"host=/var/run/postgresql dbname=postgres sslmode=disable",
		}
	}
	var admin *pgx.Conn
	var lastErr error
	var dsn string
	for _, candidate := range candidates {
		cctx, cancel := context.WithTimeout(ctx, 3*time.Second)
		conn, err := pgx.Connect(cctx, candidate)
		cancel()
		if err == nil {
			admin = conn
			dsn = candidate
			lastErr = nil
			break
		}
		lastErr = err
	}
	if admin == nil {
		t.Skipf("PostgreSQL unavailable (set BILI_TEST_DSN to run): %v", lastErr)
	}
	var suffix [6]byte
	if _, err := rand.Read(suffix[:]); err != nil {
		_ = admin.Close(ctx)
		t.Fatal(err)
	}
	schema := fmt.Sprintf("bc_test_%d_%s", os.Getpid(), hex.EncodeToString(suffix[:]))
	schemaSQL := pgx.Identifier{schema}.Sanitize()
	if _, err := admin.Exec(ctx, "CREATE SCHEMA "+schemaSQL); err != nil {
		_ = admin.Close(ctx)
		t.Fatalf("create test schema: %v", err)
	}
	t.Cleanup(func() {
		cctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, _ = admin.Exec(cctx, "DROP SCHEMA IF EXISTS "+schemaSQL+" CASCADE")
		_ = admin.Close(cctx)
	})
	st, err := Open(ctx, dsn, Options{Schema: schema})
	if err != nil {
		t.Fatalf("open test store: %v", err)
	}
	t.Cleanup(st.Close)
	env := &pgTestEnv{ctx: ctx, st: st, schema: schema, dsn: dsn}
	if migrate {
		if err := st.Migrate(ctx); err != nil {
			t.Fatalf("migrate test store: %v", err)
		}
	}
	return env
}

func (e *pgTestEnv) openStore(t *testing.T) *Store {
	t.Helper()
	st, err := Open(e.ctx, e.dsn, Options{Schema: e.schema})
	if err != nil {
		t.Fatalf("open second test store: %v", err)
	}
	t.Cleanup(st.Close)
	return st
}

func hashByte(b byte) ledger.Hash {
	var h ledger.Hash
	for i := range h {
		h[i] = b
	}
	return h
}

func hashBytes(b byte) []byte {
	h := hashByte(b)
	return h[:]
}

func hashSlice(h ledger.Hash) []byte {
	return h[:]
}

func blockFor(idByte byte, units []ledger.Hash, last ledger.Hash, summary string) ledger.Block {
	var id ledger.Hash
	for i := range id {
		id[i] = idByte
	}
	return ledger.Block{Units: units, LastID: last, Summary: summary, IDValue: id}
}

func objectExists(t *testing.T, env *pgTestEnv, name string) bool {
	t.Helper()
	var ok bool
	if err := env.st.pool.QueryRow(env.ctx, "SELECT to_regclass($1) IS NOT NULL", name).Scan(&ok); err != nil {
		t.Fatalf("to_regclass(%q): %v", name, err)
	}
	return ok
}

func insertPipelineRaw(env *pgTestEnv, id []byte, units [][]byte, last []byte, summary string) error {
	_, err := env.st.pool.Exec(env.ctx,
		"INSERT INTO pipeline_blocks (block_id, units, last_id, summary) VALUES ($1,$2,$3,$4)",
		id, units, last, summary)
	return err
}

func loadByID(t *testing.T, env *pgTestEnv, id ledger.Hash) (ledger.Block, bool) {
	t.Helper()
	blocks, err := env.st.LoadPipelineBlocks(env.ctx)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	for _, b := range blocks {
		if b.ID() == id {
			return b, true
		}
	}
	return ledger.Block{}, false
}

func TestMigration0020RenamesLegacyAndIsIdempotent(t *testing.T) {
	env := newPGTestEnv(t, false)
	migrations, err := loadMigrations()
	if err != nil {
		t.Fatal(err)
	}
	var mig20 string
	for _, m := range migrations {
		if m.version < 20 {
			if _, err := env.st.pool.Exec(env.ctx, m.sql); err != nil {
				t.Fatalf("apply migration %s: %v", m.name, err)
			}
		}
		if m.version == 20 {
			mig20 = m.sql
		}
	}
	if mig20 == "" {
		t.Fatal("migration 0020 not embedded")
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
	if !objectExists(t, env, "summary_blocks") || !objectExists(t, env, "idx_summary_blocks_last_id") {
		t.Fatal("legacy table/index missing before 0020")
	}

	for pass := 1; pass <= 2; pass++ {
		if _, err := env.st.pool.Exec(env.ctx, mig20); err != nil {
			t.Fatalf("apply migration 0020 pass %d: %v", pass, err)
		}
		if !objectExists(t, env, "pipeline_blocks") {
			t.Fatalf("pipeline_blocks missing after pass %d", pass)
		}
	}
	if objectExists(t, env, "summary_blocks") {
		t.Fatal("summary_blocks still exists after rename")
	}
	if !objectExists(t, env, "summary_blocks_legacy") {
		t.Fatal("summary_blocks_legacy missing after rename")
	}
	if objectExists(t, env, "idx_summary_blocks_last_id") {
		t.Fatal("old index name survived")
	}
	if !objectExists(t, env, "idx_summary_blocks_legacy_last_id") {
		t.Fatal("legacy index was not renamed")
	}
	var units [][]byte
	var last []byte
	var summary string
	if err := env.st.pool.QueryRow(env.ctx,
		"SELECT units, last_id, summary FROM summary_blocks_legacy WHERE block_id=$1", legacyID[:]).Scan(&units, &last, &summary); err != nil {
		t.Fatalf("read legacy row: %v", err)
	}
	if summary != "legacy summary" || len(last) != 32 || string(last) != string(legacyLast[:]) || len(units) != 1 || string(units[0]) != string(legacyUnit[:]) {
		t.Fatalf("legacy row changed: summary=%q last=%x units=%x", summary, last, units)
	}

	// New schema constraints reject bad lengths and duplicate tails directly.
	validID := hashByte(0x61)
	validLast := hashByte(0x62)
	validUnit := hashByte(0x63)
	if err := insertPipelineRaw(env, validID[:31], [][]byte{}, validLast[:], "bad id"); err == nil {
		t.Fatal("bad block_id length accepted")
	}
	if err := insertPipelineRaw(env, validID[:], [][]byte{}, validLast[:31], "bad last"); err == nil {
		t.Fatal("bad last_id length accepted")
	}
	if err := insertPipelineRaw(env, validID[:], [][]byte{validUnit[:31]}, validLast[:], "bad unit"); err == nil {
		t.Fatal("bad units element length accepted")
	}
	if err := insertPipelineRaw(env, validID[:], [][]byte{validUnit[:]}, validLast[:], "ok"); err != nil {
		t.Fatalf("valid row rejected: %v", err)
	}
	otherID := hashByte(0x64)
	if err := insertPipelineRaw(env, otherID[:], [][]byte{}, validLast[:], "duplicate tail"); err == nil {
		t.Fatal("duplicate last_id accepted")
	}
	var gotSummary string
	if err := env.st.pool.QueryRow(env.ctx,
		"SELECT summary FROM summary_blocks_legacy WHERE block_id=$1", legacyID[:]).Scan(&gotSummary); err != nil || gotSummary != "legacy summary" {
		t.Fatalf("legacy row lost after rerun: %q, %v", gotSummary, err)
	}
}

func TestMigrationFreshSchema(t *testing.T) {
	env := newPGTestEnv(t, true)
	if !objectExists(t, env, "pipeline_blocks") {
		t.Fatal("pipeline_blocks missing on fresh migrate")
	}
	if objectExists(t, env, "summary_blocks") {
		t.Fatal("fresh schema still has summary_blocks")
	}
	var version int
	if err := env.st.pool.QueryRow(env.ctx, "SELECT MAX(version) FROM schema_version").Scan(&version); err != nil {
		t.Fatal(err)
	}
	migrations, err := loadMigrations()
	if err != nil {
		t.Fatal(err)
	}
	wantVersion := 0
	for _, m := range migrations {
		if m.version > wantVersion {
			wantVersion = m.version
		}
	}
	if version != wantVersion || version < 20 {
		t.Fatalf("schema version = %d, want %d", version, wantVersion)
	}
	if err := env.st.Migrate(env.ctx); err != nil {
		t.Fatalf("second migrate: %v", err)
	}
	if err := insertPipelineRaw(env, hashBytes(0x71), [][]byte{hashBytes(0x72)}, hashBytes(0x73), "ok"); err != nil {
		t.Fatalf("valid insert on fresh schema: %v", err)
	}
}

func TestPipelineBlockLoadAndSaveValidation(t *testing.T) {
	env := newPGTestEnv(t, true)
	b1 := blockFor(0x10, []ledger.Hash{hashByte(0xa1), hashByte(0xa2)}, hashByte(0xa3), "one")
	if err := env.st.SavePipelineBlock(env.ctx, b1); err != nil {
		t.Fatalf("save valid: %v", err)
	}
	blocks, err := env.st.LoadPipelineBlocks(env.ctx)
	if err != nil || len(blocks) != 1 || !reflect.DeepEqual(blocks[0], b1) {
		t.Fatalf("load = %+v, %v", blocks, err)
	}
	dupTail := blockFor(0x11, nil, hashByte(0xa3), "dup tail")
	if err := env.st.SavePipelineBlock(env.ctx, dupTail); !errors.Is(err, ErrPipelineDuplicateLastID) {
		t.Fatalf("duplicate tail save err = %v", err)
	}
	dupID := blockFor(0x10, nil, hashByte(0xa4), "dup id")
	if err := env.st.SavePipelineBlock(env.ctx, dupID); !errors.Is(err, ErrPipelineBlockExists) {
		t.Fatalf("duplicate id save err = %v", err)
	}
	blocks, err = env.st.LoadPipelineBlocks(env.ctx)
	if err != nil || len(blocks) != 1 || !reflect.DeepEqual(blocks[0], b1) {
		t.Fatalf("rejected saves changed state: %+v, %v", blocks, err)
	}
	emptyUnits := blockFor(0x12, nil, hashByte(0xa5), "empty units")
	if err := env.st.SavePipelineBlock(env.ctx, emptyUnits); err != nil {
		t.Fatalf("save empty units: %v", err)
	}
	blocks, err = env.st.LoadPipelineBlocks(env.ctx)
	if err != nil || len(blocks) != 2 {
		t.Fatalf("load after empty units = %+v, %v", blocks, err)
	}
	for _, b := range blocks {
		if b.ID() == emptyUnits.ID() && !reflect.DeepEqual(b, emptyUnits) {
			t.Fatalf("empty-units block round trip = %+v, want %+v", b, emptyUnits)
		}
	}
	if _, err := env.st.pool.Exec(env.ctx, "TRUNCATE pipeline_blocks"); err != nil {
		t.Fatal(err)
	}

	rows, err := env.st.pool.Query(env.ctx,
		"SELECT conname FROM pg_constraint WHERE conrelid = 'pipeline_blocks'::regclass AND contype = 'c'")
	if err != nil {
		t.Fatal(err)
	}
	var constraints []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			rows.Close()
			t.Fatal(err)
		}
		constraints = append(constraints, name)
	}
	rows.Close()
	for _, name := range constraints {
		if _, err := env.st.pool.Exec(env.ctx, "ALTER TABLE pipeline_blocks DROP CONSTRAINT "+pgx.Identifier{name}.Sanitize()); err != nil {
			t.Fatalf("drop constraint %s: %v", name, err)
		}
	}
	if _, err := env.st.pool.Exec(env.ctx, "DROP INDEX idx_pipeline_blocks_last_id"); err != nil {
		t.Fatal(err)
	}

	t.Run("bad block id length", func(t *testing.T) {
		if _, err := env.st.pool.Exec(env.ctx, "TRUNCATE pipeline_blocks"); err != nil {
			t.Fatal(err)
		}
		if err := insertPipelineRaw(env, make([]byte, 31), [][]byte{}, hashBytes(0x81), "bad id"); err != nil {
			t.Fatalf("raw insert: %v", err)
		}
		if _, err := env.st.LoadPipelineBlocks(env.ctx); err == nil || !strings.Contains(err.Error(), "invalid hash length") {
			t.Fatalf("load err = %v", err)
		}
	})
	t.Run("bad last id length", func(t *testing.T) {
		if _, err := env.st.pool.Exec(env.ctx, "TRUNCATE pipeline_blocks"); err != nil {
			t.Fatal(err)
		}
		if err := insertPipelineRaw(env, hashBytes(0x82), [][]byte{}, make([]byte, 33), "bad last"); err != nil {
			t.Fatalf("raw insert: %v", err)
		}
		if _, err := env.st.LoadPipelineBlocks(env.ctx); err == nil || !strings.Contains(err.Error(), "invalid hash length") {
			t.Fatalf("load err = %v", err)
		}
	})
	t.Run("bad unit length", func(t *testing.T) {
		if _, err := env.st.pool.Exec(env.ctx, "TRUNCATE pipeline_blocks"); err != nil {
			t.Fatal(err)
		}
		if err := insertPipelineRaw(env, hashBytes(0x83), [][]byte{make([]byte, 31)}, hashBytes(0x84), "bad unit"); err != nil {
			t.Fatalf("raw insert: %v", err)
		}
		if _, err := env.st.LoadPipelineBlocks(env.ctx); err == nil || !strings.Contains(err.Error(), "invalid unit hash length") {
			t.Fatalf("load err = %v", err)
		}
	})
	t.Run("duplicate last id", func(t *testing.T) {
		if _, err := env.st.pool.Exec(env.ctx, "TRUNCATE pipeline_blocks"); err != nil {
			t.Fatal(err)
		}
		last := hashByte(0x85)
		if err := insertPipelineRaw(env, hashBytes(0x86), [][]byte{}, last[:], "a"); err != nil {
			t.Fatalf("raw insert a: %v", err)
		}
		if err := insertPipelineRaw(env, hashBytes(0x87), [][]byte{}, last[:], "b"); err != nil {
			t.Fatalf("raw insert b: %v", err)
		}
		if _, err := env.st.LoadPipelineBlocks(env.ctx); !errors.Is(err, ErrPipelineDuplicateLastID) {
			t.Fatalf("load err = %v", err)
		}
	})
}

func TestApplyPipelineDeleteExpandsDatabaseState(t *testing.T) {
	env := newPGTestEnv(t, true)
	target := blockFor(0x10, []ledger.Hash{hashByte(0xb1), hashByte(0xb2)}, hashByte(0xb3), "target summary")
	parentUnits := blockFor(0x20, []ledger.Hash{hashByte(0xc0), target.ID(), hashByte(0xc1), target.ID()}, hashByte(0xc2), "parent summary")
	parentTail := blockFor(0x21, []ledger.Hash{hashByte(0xc3)}, target.ID(), "tail summary")
	unrelated := blockFor(0x22, []ledger.Hash{hashByte(0xc4)}, hashByte(0xc5), "unrelated")
	for _, b := range []ledger.Block{target, parentUnits, parentTail, unrelated} {
		if err := env.st.SavePipelineBlock(env.ctx, b); err != nil {
			t.Fatalf("save %s: %v", b.Summary, err)
		}
	}
	deleted, parents, err := env.st.ApplyPipelineDelete(env.ctx, target.ID())
	if err != nil {
		t.Fatalf("delete: %v", err)
	}
	if !reflect.DeepEqual(deleted, target) {
		t.Fatalf("deleted = %+v, want %+v", deleted, target)
	}
	if len(parents) != 2 {
		t.Fatalf("parents = %+v", parents)
	}
	wantParentUnits := parentUnits
	wantParentUnits.Units = []ledger.Hash{
		hashByte(0xc0), hashByte(0xb1), hashByte(0xb2), hashByte(0xb3),
		hashByte(0xc1), hashByte(0xb1), hashByte(0xb2), hashByte(0xb3),
	}
	wantParentTail := parentTail
	wantParentTail.Units = []ledger.Hash{hashByte(0xc3), hashByte(0xb1), hashByte(0xb2)}
	wantParentTail.LastID = hashByte(0xb3)
	gotParents := make(map[ledger.Hash]ledger.Block, len(parents))
	for _, p := range parents {
		gotParents[p.ID()] = p
	}
	if got := gotParents[parentUnits.ID()]; !reflect.DeepEqual(got, wantParentUnits) {
		t.Fatalf("updated parent units = %+v, want %+v", got, wantParentUnits)
	}
	if got := gotParents[parentTail.ID()]; !reflect.DeepEqual(got, wantParentTail) {
		t.Fatalf("updated tail parent = %+v, want %+v", got, wantParentTail)
	}
	blocks, err := env.st.LoadPipelineBlocks(env.ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(blocks) != 3 {
		t.Fatalf("rows after delete = %d, want 3: %+v", len(blocks), blocks)
	}
	byID := make(map[ledger.Hash]ledger.Block, len(blocks))
	for _, b := range blocks {
		byID[b.ID()] = b
	}
	if _, ok := byID[target.ID()]; ok {
		t.Fatal("deleted target still present")
	}
	if !reflect.DeepEqual(byID[parentUnits.ID()], wantParentUnits) {
		t.Fatalf("db parent units = %+v", byID[parentUnits.ID()])
	}
	if !reflect.DeepEqual(byID[parentTail.ID()], wantParentTail) {
		t.Fatalf("db tail parent = %+v", byID[parentTail.ID()])
	}
	if !reflect.DeepEqual(byID[unrelated.ID()], unrelated) {
		t.Fatalf("unrelated changed = %+v", byID[unrelated.ID()])
	}
	var cnt int
	if err := env.st.pool.QueryRow(env.ctx, "SELECT count(*) FROM pipeline_blocks WHERE block_id=$1", hashSlice(target.ID())).Scan(&cnt); err != nil || cnt != 0 {
		t.Fatalf("physical row count = %d, %v", cnt, err)
	}
	if _, _, err := env.st.ApplyPipelineDelete(env.ctx, target.ID()); !errors.Is(err, ErrPipelineBlockNotFound) {
		t.Fatalf("second delete err = %v", err)
	}
	blocks, err = env.st.LoadPipelineBlocks(env.ctx)
	if err != nil || len(blocks) != 3 {
		t.Fatalf("state changed after missing delete: %+v, %v", blocks, err)
	}
}

func TestApplyPipelineDeleteRollsBackMissingTargetAndParent(t *testing.T) {
	env := newPGTestEnv(t, true)
	missing := hashByte(0x77)
	orphanParent := blockFor(0x30, []ledger.Hash{missing}, hashByte(0x91), "orphan parent")
	if err := env.st.SavePipelineBlock(env.ctx, orphanParent); err != nil {
		t.Fatal(err)
	}
	if _, _, err := env.st.ApplyPipelineDelete(env.ctx, missing); !errors.Is(err, ErrPipelineBlockNotFound) {
		t.Fatalf("missing target err = %v", err)
	}
	got, ok := loadByID(t, env, orphanParent.ID())
	if !ok || !reflect.DeepEqual(got, orphanParent) {
		t.Fatalf("orphan parent changed on missing target: %+v, %v", got, ok)
	}

	target := blockFor(0x40, []ledger.Hash{hashByte(0xd1)}, hashByte(0xd2), "target2")
	parent := blockFor(0x41, []ledger.Hash{hashByte(0xd3)}, target.ID(), "parent2")
	if err := env.st.SavePipelineBlock(env.ctx, target); err != nil {
		t.Fatal(err)
	}
	if err := env.st.SavePipelineBlock(env.ctx, parent); err != nil {
		t.Fatal(err)
	}
	targetHex := hex.EncodeToString(hashSlice(target.ID()))
	parentHex := hex.EncodeToString(hashSlice(parent.ID()))
	triggerSQL := fmt.Sprintf(`
CREATE OR REPLACE FUNCTION pipeline_test_drop_parent() RETURNS trigger LANGUAGE plpgsql AS $fn$
BEGIN
  IF OLD.block_id = decode('%s','hex') THEN
    DELETE FROM pipeline_blocks WHERE block_id = decode('%s','hex');
  END IF;
  RETURN OLD;
END
$fn$;
CREATE TRIGGER pipeline_test_drop_parent_trg BEFORE DELETE ON pipeline_blocks FOR EACH ROW EXECUTE FUNCTION pipeline_test_drop_parent();
`, targetHex, parentHex)
	if _, err := env.st.pool.Exec(env.ctx, triggerSQL); err != nil {
		t.Fatalf("install trigger: %v", err)
	}
	_, _, err := env.st.ApplyPipelineDelete(env.ctx, target.ID())
	if err == nil {
		t.Fatal("delete succeeded despite parent row disappearing")
	}
	if !strings.Contains(err.Error(), "parent row missing") {
		t.Fatalf("delete err = %v", err)
	}
	if gotTarget, ok := loadByID(t, env, target.ID()); !ok || !reflect.DeepEqual(gotTarget, target) {
		t.Fatalf("target not rolled back: %+v, %v", gotTarget, ok)
	}
	if gotParent, ok := loadByID(t, env, parent.ID()); !ok || !reflect.DeepEqual(gotParent, parent) {
		t.Fatalf("parent not rolled back: %+v, %v", gotParent, ok)
	}
	if _, err := env.st.pool.Exec(env.ctx, "DROP TRIGGER pipeline_test_drop_parent_trg ON pipeline_blocks"); err != nil {
		t.Fatal(err)
	}
	if _, err := env.st.pool.Exec(env.ctx, "DROP FUNCTION pipeline_test_drop_parent()"); err != nil {
		t.Fatal(err)
	}
}

func TestApplyPipelineDeleteSerializesConcurrentWriters(t *testing.T) {
	env := newPGTestEnv(t, true)
	other := env.openStore(t)
	targetA := blockFor(0x50, []ledger.Hash{hashByte(0xe1)}, hashByte(0xe2), "A")
	targetB := blockFor(0x51, []ledger.Hash{hashByte(0xe3)}, hashByte(0xe4), "B")
	parent := blockFor(0x52, []ledger.Hash{targetA.ID(), hashByte(0xe5), targetB.ID()}, hashByte(0xe6), "P")
	for _, b := range []ledger.Block{targetA, targetB, parent} {
		if err := env.st.SavePipelineBlock(env.ctx, b); err != nil {
			t.Fatal(err)
		}
	}
	parentHex := hex.EncodeToString(hashSlice(parent.ID()))
	triggerSQL := fmt.Sprintf(`
CREATE OR REPLACE FUNCTION pipeline_test_slow_update() RETURNS trigger LANGUAGE plpgsql AS $fn$
BEGIN
  IF NEW.block_id = decode('%s','hex') THEN
    PERFORM pg_sleep(0.2);
  END IF;
  RETURN NEW;
END
$fn$;
CREATE TRIGGER pipeline_test_slow_update_trg BEFORE UPDATE ON pipeline_blocks FOR EACH ROW EXECUTE FUNCTION pipeline_test_slow_update();
`, parentHex)
	if _, err := env.st.pool.Exec(env.ctx, triggerSQL); err != nil {
		t.Fatalf("install slow trigger: %v", err)
	}
	callCtx, cancel := context.WithTimeout(env.ctx, 5*time.Second)
	defer cancel()
	start := make(chan struct{})
	errs := make(chan error, 2)
	go func() {
		<-start
		_, _, err := env.st.ApplyPipelineDelete(callCtx, targetA.ID())
		errs <- err
	}()
	go func() {
		<-start
		_, _, err := other.ApplyPipelineDelete(callCtx, targetB.ID())
		errs <- err
	}()
	close(start)
	for i := 0; i < 2; i++ {
		if err := <-errs; err != nil {
			t.Fatalf("concurrent delete: %v", err)
		}
	}
	wantParent := parent
	wantParent.Units = []ledger.Hash{
		hashByte(0xe1), hashByte(0xe2), hashByte(0xe5), hashByte(0xe3), hashByte(0xe4),
	}
	gotParent, ok := loadByID(t, env, parent.ID())
	if !ok || !reflect.DeepEqual(gotParent, wantParent) {
		t.Fatalf("parent after concurrent deletes = %+v, want %+v", gotParent, wantParent)
	}
	blocks, err := env.st.LoadPipelineBlocks(env.ctx)
	if err != nil || len(blocks) != 1 {
		t.Fatalf("rows after concurrent deletes = %+v, %v", blocks, err)
	}
}

func TestSavePipelineBlockConcurrentDuplicateTail(t *testing.T) {
	env := newPGTestEnv(t, true)
	other := env.openStore(t)
	blockA := blockFor(0x60, nil, hashByte(0xf1), "A")
	blockB := blockFor(0x61, nil, hashByte(0xf1), "B")
	callCtx, cancel := context.WithTimeout(env.ctx, 5*time.Second)
	defer cancel()
	start := make(chan struct{})
	errs := make(chan error, 2)
	go func() {
		<-start
		errs <- env.st.SavePipelineBlock(callCtx, blockA)
	}()
	go func() {
		<-start
		errs <- other.SavePipelineBlock(callCtx, blockB)
	}()
	close(start)
	okCount := 0
	dupCount := 0
	for i := 0; i < 2; i++ {
		err := <-errs
		if err == nil {
			okCount++
		} else if errors.Is(err, ErrPipelineDuplicateLastID) {
			dupCount++
		} else {
			t.Fatalf("unexpected save err: %v", err)
		}
	}
	if okCount != 1 || dupCount != 1 {
		t.Fatalf("ok=%d dup=%d", okCount, dupCount)
	}
	blocks, err := env.st.LoadPipelineBlocks(env.ctx)
	if err != nil || len(blocks) != 1 {
		t.Fatalf("rows after concurrent save = %+v, %v", blocks, err)
	}
	// Distinct tails still save concurrently under the same lock discipline.
	blockC := blockFor(0x62, nil, hashByte(0xf2), "C")
	blockD := blockFor(0x63, nil, hashByte(0xf3), "D")
	start2 := make(chan struct{})
	errs2 := make(chan error, 2)
	go func() {
		<-start2
		errs2 <- env.st.SavePipelineBlock(callCtx, blockC)
	}()
	go func() {
		<-start2
		errs2 <- other.SavePipelineBlock(callCtx, blockD)
	}()
	close(start2)
	for i := 0; i < 2; i++ {
		if err := <-errs2; err != nil {
			t.Fatalf("concurrent distinct save: %v", err)
		}
	}
	blocks, err = env.st.LoadPipelineBlocks(env.ctx)
	if err != nil || len(blocks) != 3 {
		t.Fatalf("rows after distinct saves = %+v, %v", blocks, err)
	}
}
