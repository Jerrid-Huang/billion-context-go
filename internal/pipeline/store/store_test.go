package store

import (
	"context"
	"errors"
	"sync"
	"testing"

	"billioncontext/internal/pipeline/ledger"
	"billioncontext/internal/storage"
)

type fakeDB struct {
	mu        sync.Mutex
	saved     []ledger.Block
	deleted   []ledger.Hash
	parents   []ledger.Block
	failSave  error
	failApply error
	rows      map[ledger.Hash]ledger.Block
	applyHook func(ledger.Hash) (ledger.Block, []ledger.Block, error)
}

func h(b byte) ledger.Hash {
	var x ledger.Hash
	x[0] = b
	return x
}

func (f *fakeDB) SavePipelineBlock(_ context.Context, block ledger.Block) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failSave != nil {
		return f.failSave
	}
	if f.rows == nil {
		f.rows = make(map[ledger.Hash]ledger.Block)
	}
	for _, existing := range f.rows {
		if existing.LastID == block.LastID {
			return storage.ErrPipelineDuplicateLastID
		}
	}
	if _, ok := f.rows[block.ID()]; ok {
		return storage.ErrPipelineBlockExists
	}
	f.saved = append(f.saved, block)
	f.rows[block.ID()] = block
	return nil
}

func (f *fakeDB) ApplyPipelineDelete(_ context.Context, deleteID ledger.Hash) (ledger.Block, []ledger.Block, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.applyHook != nil {
		return f.applyHook(deleteID)
	}
	if f.failApply != nil {
		return ledger.Block{}, nil, f.failApply
	}
	deleted, ok := f.rows[deleteID]
	if !ok {
		return ledger.Block{}, nil, storage.ErrPipelineBlockNotFound
	}
	tailParents := 0
	for id, b := range f.rows {
		if id != deleteID && b.LastID == deleteID {
			tailParents++
		}
	}
	if tailParents > 1 {
		return ledger.Block{}, nil, storage.ErrPipelineMultipleTailParents
	}
	seq := deleted.Sequence()
	var parents []ledger.Block
	for id, b := range f.rows {
		if id == deleteID {
			continue
		}
		expanded, changed := expandParent(b, deleteID, seq)
		if changed {
			f.rows[id] = expanded
			parents = append(parents, expanded)
		}
	}
	delete(f.rows, deleteID)
	f.deleted = append(f.deleted, deleteID)
	f.parents = append(f.parents, parents...)
	return deleted, parents, nil
}

func TestStoreAddDeleteExpandsParentAndPersistsBeforeSwap(t *testing.T) {
	db := &fakeDB{}
	s := New(db, nil)
	ctx := context.Background()
	leaf := ledger.NewBlock(nil, ledger.Hash{1}, "leaf")
	if err := s.Add(ctx, leaf); err != nil {
		t.Fatal(err)
	}
	parent := ledger.NewBlock([]ledger.Hash{leaf.ID()}, ledger.Hash{2}, "parent")
	if err := s.Add(ctx, parent); err != nil {
		t.Fatal(err)
	}
	deleted, found, err := s.Delete(ctx, leaf.ID())
	if err != nil || !found || deleted.ID() != leaf.ID() {
		t.Fatalf("delete = %v, %v, %v", deleted, found, err)
	}
	if len(db.saved) != 2 || len(db.deleted) != 1 || db.deleted[0] != leaf.ID() {
		t.Fatalf("db = %+v", db)
	}
	if len(db.parents) != 1 || db.parents[0].ID() != parent.ID() || len(db.parents[0].Units) != 1 || db.parents[0].Units[0] != (ledger.Hash{1}) || db.parents[0].LastID != (ledger.Hash{2}) {
		t.Fatalf("expanded parent persisted = %+v", db.parents)
	}
	if _, ok := s.Lookup(leaf.ID()); ok {
		t.Fatal("deleted block still in memory")
	}
	got, ok := s.Lookup(parent.ID())
	if !ok || len(got.Units) != 1 || got.Units[0] != (ledger.Hash{1}) || got.LastID != (ledger.Hash{2}) {
		t.Fatalf("parent in memory = %+v, %v", got, ok)
	}
}

func TestStoreAddFailureDoesNotMutateMemory(t *testing.T) {
	db := &fakeDB{failSave: errors.New("boom")}
	s := New(db, nil)
	block := ledger.NewBlock(nil, ledger.Hash{3}, "x")
	if err := s.Add(context.Background(), block); err == nil {
		t.Fatal("Add succeeded despite DB error")
	}
	if len(s.Snapshot()) != 0 {
		t.Fatal("memory changed after failed DB save")
	}
}

func TestStoreAddRejectsDuplicateTailAndID(t *testing.T) {
	ctx := context.Background()
	db := &fakeDB{}
	s := New(db, nil)
	first := ledger.NewBlock(nil, ledger.Hash{0x0a}, "first")
	if err := s.Add(ctx, first); err != nil {
		t.Fatal(err)
	}
	sameTail := ledger.NewBlock(nil, ledger.Hash{0x0a}, "same tail")
	if err := s.Add(ctx, sameTail); !errors.Is(err, ErrDuplicatePipelineTail) {
		t.Fatalf("duplicate tail err = %v", err)
	}
	if len(db.saved) != 1 {
		t.Fatalf("rejected block reached DB: %+v", db.saved)
	}
	dupID := ledger.NewBlock(nil, ledger.Hash{0x0b}, "dup id")
	dupID.IDValue = first.ID()
	if err := s.Add(ctx, dupID); !errors.Is(err, ErrPipelineBlockExists) {
		t.Fatalf("duplicate id err = %v", err)
	}
	if len(s.Snapshot()) != 1 {
		t.Fatalf("memory = %+v", s.Snapshot())
	}

	// The DB duplicate-tail error is mapped to the same store sentinel when
	// memory did not know about the other owner yet.
	pre := ledger.NewBlock(nil, ledger.Hash{0x0c}, "preloaded in db")
	db2 := &fakeDB{rows: map[ledger.Hash]ledger.Block{pre.ID(): pre}}
	s2 := New(db2, nil)
	conflict := ledger.NewBlock(nil, ledger.Hash{0x0c}, "conflict")
	if err := s2.Add(ctx, conflict); !errors.Is(err, ErrDuplicatePipelineTail) {
		t.Fatalf("db duplicate tail err = %v", err)
	}
	if _, ok := s2.Lookup(conflict.ID()); ok {
		t.Fatal("conflict block became visible in memory")
	}
}

func TestStoreDeleteDelegatesAndMirrorsDatabaseParents(t *testing.T) {
	ctx := context.Background()
	db := &fakeDB{}
	s := New(db, nil)
	child := ledger.NewBlock([]ledger.Hash{h(0x01)}, h(0x02), "child")
	if err := s.Add(ctx, child); err != nil {
		t.Fatal(err)
	}
	parent := ledger.NewBlock([]ledger.Hash{child.ID()}, ledger.Hash{0x03}, "parent")
	if err := s.Add(ctx, parent); err != nil {
		t.Fatal(err)
	}
	// Change the database state behind the store's back. The memory table still
	// holds the old parent; deletion must mirror the committed DB result, not a
	// locally precomputed expansion.
	dbParent := parent
	dbParent.Units = []ledger.Hash{child.ID(), h(0x04), child.ID()}
	dbParent.LastID = child.ID()
	db.rows[parent.ID()] = dbParent
	dbChild := child
	dbChild.Summary = "db child"
	db.rows[child.ID()] = dbChild

	deleted, found, err := s.Delete(ctx, child.ID())
	if err != nil || !found {
		t.Fatalf("delete = %v, %v", found, err)
	}
	if deleted.Summary != "db child" {
		t.Fatalf("deleted did not come from DB: %+v", deleted)
	}
	got, ok := s.Lookup(parent.ID())
	if !ok {
		t.Fatal("parent missing after delete")
	}
	wantUnits := []ledger.Hash{h(0x01), h(0x02), h(0x04), h(0x01), h(0x02), h(0x01)}
	if got.Summary != "parent" || got.LastID != h(0x02) || len(got.Units) != len(wantUnits) {
		t.Fatalf("parent = %+v", got)
	}
	for i := range wantUnits {
		if got.Units[i] != wantUnits[i] {
			t.Fatalf("parent units[%d] = %x, want %x", i, got.Units[i], wantUnits[i])
		}
	}
	if _, ok := s.Lookup(child.ID()); ok {
		t.Fatal("deleted block still in memory")
	}
}

func TestStoreDeleteNotFoundClearsStaleMemory(t *testing.T) {
	ctx := context.Background()
	db := &fakeDB{}
	s := New(db, nil)
	block := ledger.NewBlock(nil, ledger.Hash{0x11}, "leaf")
	if err := s.Add(ctx, block); err != nil {
		t.Fatal(err)
	}
	delete(db.rows, block.ID())
	deleted, found, err := s.Delete(ctx, block.ID())
	if err != nil || found || deleted.ID() != (ledger.Block{}).ID() {
		t.Fatalf("delete = %v, %v, %v", deleted.ID(), found, err)
	}
	if _, ok := s.Lookup(block.ID()); ok {
		t.Fatal("stale memory block survived DB not-found")
	}
}

func TestStoreDeleteDBErrorLeavesMemoryUnchanged(t *testing.T) {
	ctx := context.Background()
	db := &fakeDB{}
	s := New(db, nil)
	child := ledger.NewBlock(nil, ledger.Hash{0x21}, "child")
	if err := s.Add(ctx, child); err != nil {
		t.Fatal(err)
	}
	parent := ledger.NewBlock([]ledger.Hash{child.ID()}, ledger.Hash{0x22}, "parent")
	if err := s.Add(ctx, parent); err != nil {
		t.Fatal(err)
	}
	db.failApply = errors.New("boom")
	if _, _, err := s.Delete(ctx, child.ID()); err == nil {
		t.Fatal("Delete succeeded despite DB error")
	}
	if _, ok := s.Lookup(child.ID()); !ok {
		t.Fatal("deleted block removed from memory after failed DB delete")
	}
	got, ok := s.Lookup(parent.ID())
	if !ok || len(got.Units) != 1 || got.Units[0] != child.ID() || got.LastID != (ledger.Hash{0x22}) {
		t.Fatalf("parent changed after failed DB delete: %+v", got)
	}
}

func TestStoreDeleteLocalExpandsRepeatedAndTailWithoutDB(t *testing.T) {
	ctx := context.Background()
	s := New(nil, nil)
	child := ledger.NewBlock([]ledger.Hash{h(0x31)}, h(0x32), "child")
	repeat := ledger.NewBlock([]ledger.Hash{child.ID(), h(0x33), child.ID()}, h(0x34), "repeat")
	tail := ledger.NewBlock([]ledger.Hash{h(0x35)}, child.ID(), "tail")
	for _, b := range []ledger.Block{child, repeat, tail} {
		if err := s.Add(ctx, b); err != nil {
			t.Fatal(err)
		}
	}
	deleted, found, err := s.Delete(ctx, child.ID())
	if err != nil || !found || deleted.ID() != child.ID() {
		t.Fatalf("delete = %v, %v, %v", deleted, found, err)
	}
	gotRepeat, _ := s.Lookup(repeat.ID())
	wantRepeat := []ledger.Hash{h(0x31), h(0x32), h(0x33), h(0x31), h(0x32)}
	if gotRepeat.Summary != "repeat" || gotRepeat.LastID != h(0x34) || len(gotRepeat.Units) != len(wantRepeat) {
		t.Fatalf("repeat parent = %+v", gotRepeat)
	}
	for i := range wantRepeat {
		if gotRepeat.Units[i] != wantRepeat[i] {
			t.Fatalf("repeat units[%d] = %x", i, gotRepeat.Units[i])
		}
	}
	gotTail, _ := s.Lookup(tail.ID())
	if gotTail.Summary != "tail" || gotTail.LastID != h(0x32) || len(gotTail.Units) != 2 || gotTail.Units[0] != h(0x35) || gotTail.Units[1] != h(0x31) {
		t.Fatalf("tail parent = %+v", gotTail)
	}
}

func TestStoreDeleteLocalRejectsMultipleTailParents(t *testing.T) {
	ctx := context.Background()
	child := ledger.NewBlock([]ledger.Hash{h(0x41)}, h(0x42), "child")
	p1 := ledger.NewBlock(nil, child.ID(), "p1")
	p2 := ledger.NewBlock(nil, child.ID(), "p2")
	s := New(nil, []ledger.Block{child, p1, p2})
	if _, _, err := s.Delete(ctx, child.ID()); !errors.Is(err, ErrMultipleTailParents) {
		t.Fatalf("delete err = %v", err)
	}
	if _, ok := s.Lookup(child.ID()); !ok {
		t.Fatal("child removed despite tail anomaly error")
	}
	if got, _ := s.Lookup(p1.ID()); got.LastID != child.ID() {
		t.Fatalf("p1 mutated: %+v", got)
	}
	if got, _ := s.Lookup(p2.ID()); got.LastID != child.ID() {
		t.Fatalf("p2 mutated: %+v", got)
	}
}
