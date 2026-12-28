package storage

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"billioncontext/internal/pipeline/ledger"
)

const (
	pipelineBlocksTable = "pipeline_blocks"
	pipelineBlockCols   = "block_id, units, last_id, summary"
)

var (
	// ErrPipelineBlockNotFound reports a missing target during delete.
	ErrPipelineBlockNotFound = errors.New("pipeline block not found")
	// ErrPipelineDuplicateLastID reports a row whose tail is already owned.
	ErrPipelineDuplicateLastID = errors.New("pipeline block: duplicate last_id")
	// ErrPipelineBlockExists reports an insert colliding with an existing id.
	ErrPipelineBlockExists = errors.New("pipeline block: already exists")
	// ErrPipelineMultipleTailParents reports a violated unique-tail assumption.
	ErrPipelineMultipleTailParents = errors.New("pipeline block: multiple parent blocks share the deleted tail")
)

func pipelineTableSQL() string {
	return pgx.Identifier{pipelineBlocksTable}.Sanitize()
}

type pipelineRowScanner interface {
	Scan(dest ...any) error
}

func scanPipelineBlock(row pipelineRowScanner) (ledger.Block, error) {
	var block ledger.Block
	var id, last []byte
	var units [][]byte
	if err := row.Scan(&id, &units, &last, &block.Summary); err != nil {
		return ledger.Block{}, err
	}
	if len(id) != 32 || len(last) != 32 {
		return ledger.Block{}, fmt.Errorf("pipeline block: invalid hash length")
	}
	copy(block.IDValue[:], id)
	copy(block.LastID[:], last)
	for _, unit := range units {
		if len(unit) != 32 {
			return ledger.Block{}, fmt.Errorf("pipeline block: invalid unit hash length")
		}
		var h ledger.Hash
		copy(h[:], unit)
		block.Units = append(block.Units, h)
	}
	return block, nil
}

func validatePipelineBlock(block ledger.Block) error {
	if len(block.IDValue) != 32 {
		return fmt.Errorf("pipeline block: invalid block id length %d", len(block.IDValue))
	}
	if len(block.LastID) != 32 {
		return fmt.Errorf("pipeline block: invalid last_id length %d", len(block.LastID))
	}
	for _, unit := range block.Units {
		if len(unit) != 32 {
			return fmt.Errorf("pipeline block: invalid unit hash length %d", len(unit))
		}
	}
	return nil
}

func pipelineUnitBytes(hashes []ledger.Hash) [][]byte {
	out := make([][]byte, len(hashes))
	for i, h := range hashes {
		v := make([]byte, 32)
		copy(v, h[:])
		out[i] = v
	}
	return out
}

// LoadPipelineBlocks reads every new-ledger row. Legacy summary_blocks rows are
// retained under summary_blocks_legacy and are never read here. Malformed rows
// and duplicate tails are rejected even if the schema constraints are absent.
func (s *Store) LoadPipelineBlocks(ctx context.Context) ([]ledger.Block, error) {
	if err := s.ready("load pipeline blocks"); err != nil {
		return nil, err
	}
	rows, err := s.pool.Query(ctx, fmt.Sprintf(`SELECT %s FROM %s ORDER BY block_id`, pipelineBlockCols, pipelineTableSQL()))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	blocks := make([]ledger.Block, 0, 256)
	seenLast := make(map[ledger.Hash]ledger.Hash, 256)
	seenID := make(map[ledger.Hash]bool, 256)
	for rows.Next() {
		block, err := scanPipelineBlock(rows)
		if err != nil {
			return nil, err
		}
		blockID := block.ID()
		if seenID[blockID] {
			return nil, fmt.Errorf("%w: block id %x", ErrPipelineBlockExists, blockID[:6])
		}
		seenID[blockID] = true
		if owner, ok := seenLast[block.LastID]; ok {
			return nil, fmt.Errorf("%w: tail %x shared by %x and %x", ErrPipelineDuplicateLastID, block.LastID[:6], owner[:6], blockID[:6])
		}
		seenLast[block.LastID] = blockID
		blocks = append(blocks, block)
	}
	return blocks, rows.Err()
}

func lockPipelineBlocks(ctx context.Context, tx pgx.Tx) error {
	_, err := tx.Exec(ctx, fmt.Sprintf(`LOCK TABLE %s IN EXCLUSIVE MODE`, pipelineTableSQL()))
	return err
}

// SavePipelineBlock inserts one new-ledger block under the same single-table
// lock discipline as deletes. The block id is the opaque random token; parent
// blocks store it directly in units or last_id.
func (s *Store) SavePipelineBlock(ctx context.Context, block ledger.Block) error {
	if err := s.ready("save pipeline block"); err != nil {
		return err
	}
	if err := validatePipelineBlock(block); err != nil {
		return err
	}
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	if err := lockPipelineBlocks(ctx, tx); err != nil {
		return err
	}
	id := block.ID()
	var exists bool
	if err := tx.QueryRow(ctx, fmt.Sprintf(`SELECT EXISTS (SELECT 1 FROM %s WHERE block_id=$1)`, pipelineTableSQL()), id[:]).Scan(&exists); err != nil {
		return err
	}
	if exists {
		return fmt.Errorf("%w: %x", ErrPipelineBlockExists, id[:6])
	}
	if err := tx.QueryRow(ctx, fmt.Sprintf(`SELECT EXISTS (SELECT 1 FROM %s WHERE last_id=$1)`, pipelineTableSQL()), block.LastID[:]).Scan(&exists); err != nil {
		return err
	}
	if exists {
		return fmt.Errorf("%w: %x", ErrPipelineDuplicateLastID, block.LastID[:6])
	}
	_, err = tx.Exec(ctx, fmt.Sprintf(`INSERT INTO %s (block_id, units, last_id, summary) VALUES ($1,$2,$3,$4)`, pipelineTableSQL()),
		id[:], pipelineUnitBytes(block.Units), block.LastID[:], block.Summary)
	if err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "23505" {
			if pgErr.ConstraintName == "pipeline_blocks_pkey" {
				return fmt.Errorf("%w: %x", ErrPipelineBlockExists, id[:6])
			}
			return fmt.Errorf("%w: %v", ErrPipelineDuplicateLastID, err)
		}
		return err
	}
	return tx.Commit(ctx)
}

// expandPipelineParent replaces every occurrence of deleted.ID in parent's unit
// sequence (including the last_id tail position) with deleted.Sequence() one
// level. Parent summary and id are preserved.
func expandPipelineParent(parent, deleted ledger.Block) (ledger.Block, bool) {
	id := deleted.ID()
	if parent.ID() == id {
		return parent, false
	}
	seq := deleted.Sequence()
	changed := false
	newUnits := make([]ledger.Hash, 0, len(parent.Units)+len(seq))
	for _, h := range parent.Units {
		if h == id {
			newUnits = append(newUnits, seq...)
			changed = true
		} else {
			newUnits = append(newUnits, h)
		}
	}
	if parent.LastID == id {
		newUnits = append(newUnits, seq[:len(seq)-1]...)
		parent.LastID = seq[len(seq)-1]
		changed = true
	}
	if changed {
		parent.Units = newUnits
	}
	return parent, changed
}

// ApplyPipelineDelete is one database transaction under a single-table lock.
// It reads the target and its current parents from the database inside the
// transaction, expands every occurrence of the target one level using the
// database row, deletes the target physically, updates the parents, and
// commits. Any error rolls every change back. It returns the deleted block and
// the updated parent rows from the committed database state.
func (s *Store) ApplyPipelineDelete(ctx context.Context, deleteID ledger.Hash) (deleted ledger.Block, updatedParents []ledger.Block, err error) {
	if err := s.ready("apply pipeline delete"); err != nil {
		return ledger.Block{}, nil, err
	}
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return ledger.Block{}, nil, err
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	if err := lockPipelineBlocks(ctx, tx); err != nil {
		return ledger.Block{}, nil, err
	}
	row := tx.QueryRow(ctx, fmt.Sprintf(`SELECT %s FROM %s WHERE block_id=$1`, pipelineBlockCols, pipelineTableSQL()), deleteID[:])
	deleted, err = scanPipelineBlock(row)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return ledger.Block{}, nil, ErrPipelineBlockNotFound
		}
		return ledger.Block{}, nil, err
	}
	rows, err := tx.Query(ctx, fmt.Sprintf(`SELECT %s FROM %s WHERE block_id <> $1 AND (last_id = $1 OR $1 = ANY(units)) ORDER BY block_id`, pipelineBlockCols, pipelineTableSQL()), deleteID[:])
	if err != nil {
		return ledger.Block{}, nil, err
	}
	var parents []ledger.Block
	tailParents := 0
	for rows.Next() {
		parent, scanErr := scanPipelineBlock(rows)
		if scanErr != nil {
			rows.Close()
			return ledger.Block{}, nil, scanErr
		}
		if parent.LastID == deleteID {
			tailParents++
		}
		parents = append(parents, parent)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return ledger.Block{}, nil, err
	}
	rows.Close()
	if tailParents > 1 {
		return ledger.Block{}, nil, fmt.Errorf("%w: %x", ErrPipelineMultipleTailParents, deleteID[:6])
	}
	for _, parent := range parents {
		expanded, changed := expandPipelineParent(parent, deleted)
		if changed {
			updatedParents = append(updatedParents, expanded)
		}
	}
	// Delete the target before updating parents so a parent whose tail becomes
	// deleted.LastID does not collide with the target's unique last_id row.
	tag, err := tx.Exec(ctx, fmt.Sprintf(`DELETE FROM %s WHERE block_id=$1`, pipelineTableSQL()), deleteID[:])
	if err != nil {
		return ledger.Block{}, nil, err
	}
	if tag.RowsAffected() != 1 {
		return ledger.Block{}, nil, ErrPipelineBlockNotFound
	}
	for _, parent := range updatedParents {
		id := parent.ID()
		tag, err := tx.Exec(ctx, fmt.Sprintf(`UPDATE %s SET units=$2, last_id=$3, updated_at=now() WHERE block_id=$1`, pipelineTableSQL()),
			id[:], pipelineUnitBytes(parent.Units), parent.LastID[:])
		if err != nil {
			return ledger.Block{}, nil, err
		}
		if tag.RowsAffected() != 1 {
			return ledger.Block{}, nil, fmt.Errorf("pipeline block %x: parent row missing", id[:6])
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return ledger.Block{}, nil, err
	}
	return deleted, updatedParents, nil
}
