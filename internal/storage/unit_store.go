package storage

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"billioncontext/internal/flatledger"
)

// ErrUnitBlockLastIDTaken reports that another row already ends at the same last
// hash. Matching ignores alive and keys on last_id, so the ledger allows at
// most one row per ending; the caller reports this to the model instead of
// guessing which ending it meant.
var ErrUnitBlockLastIDTaken = errors.New("unit block: last id already taken")

// UnitBlockStore persists the flat unit ledger: one row per (hash sequence ->
// summary) in the canonical summary_blocks table. There is no scope column:
// the ledger is a global content-hash cache shared by every conversation.

// LoadUnitBlocks returns every row, alive or not: dead rows stay addressable by
// block id so a view can expand them.
func (s *Store) LoadUnitBlocks(ctx context.Context) ([]flatledger.Block, error) {
	if err := s.ready("load unit blocks"); err != nil {
		return nil, err
	}
	rows, err := s.pool.Query(ctx, fmt.Sprintf(`SELECT block_id, units, last_id, loose_units, loose_last, summary_hash, summary, summary_tokens, alive FROM %s`, unitTableSQL()))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	blocks := make([]flatledger.Block, 0, 256)
	for rows.Next() {
		var block flatledger.Block
		var id, last, looseLast, summaryHash []byte
		var units, looseUnits [][]byte
		if err := rows.Scan(&id, &units, &last, &looseUnits, &looseLast, &summaryHash, &block.Summary, &block.SummaryTokens, &block.Alive); err != nil {
			return nil, err
		}
		block.Units = hashesFromBytes(units)
		block.LastID = hashFromBytes(last)
		block.Loose = hashesFromBytes(looseUnits)
		block.LooseLast = hashFromBytes(looseLast)
		block.SummaryHash = hashFromBytes(summaryHash)
		block.IDValue = hashFromBytes(id)
		blocks = append(blocks, block)
	}
	return blocks, rows.Err()
}

// SaveUnitBlock inserts one block. A last id that is already used by another
// alive row violates idx_unit_blocks_last_alive; the caller turns that into a
// compress error so the upstream knows the ending is taken.
func (s *Store) SaveUnitBlock(ctx context.Context, block flatledger.Block) error {
	if err := s.ready("save unit block"); err != nil {
		return err
	}
	id := block.ID()
	_, err := s.pool.Exec(ctx, fmt.Sprintf(`INSERT INTO %s
		(block_id, units, last_id, loose_units, loose_last, summary_hash, summary, summary_tokens, alive)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9) ON CONFLICT (block_id) DO NOTHING`, unitTableSQL()),
		id[:], hashesToBytes(block.Units), block.LastID[:], hashesToBytes(block.Loose), block.LooseLast[:],
		block.SummaryHash[:], block.Summary, block.SummaryTokens, block.Alive)
	if err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "23505" {
			return fmt.Errorf("%w: %s", ErrUnitBlockLastIDTaken, hex.EncodeToString(block.LastID[:6]))
		}
		return fmt.Errorf("unit block %s: %w", hex.EncodeToString(id[:6]), err)
	}
	return nil
}

// LastIDTaken reports whether any block, dead or alive, already ends at this
// hash. Matching ignores alive, so the insert rule has to as well.
func (s *Store) LastIDTaken(ctx context.Context, last flatledger.Hash) (bool, error) {
	if err := s.ready("check unit block last id"); err != nil {
		return false, err
	}
	var exists bool
	err := s.pool.QueryRow(ctx, fmt.Sprintf(`SELECT EXISTS (SELECT 1 FROM %s WHERE last_id = $1)`, unitTableSQL()), last[:]).Scan(&exists)
	return exists, err
}

// SetUnitBlockAlive flips the alive flag. Killing a block also drops its
// summary: the row must stay (its ending is unique and a stored parent may
// still match through its id), but its text is unreachable once the block no
// longer folds, so keeping it would only waste space.
func (s *Store) SetUnitBlockAlive(ctx context.Context, id flatledger.Hash, alive bool) error {
	if err := s.ready("set unit block alive"); err != nil {
		return err
	}
	var (
		tag pgconn.CommandTag
		err error
	)
	if alive {
		tag, err = s.pool.Exec(ctx, fmt.Sprintf(`UPDATE %s SET alive = true WHERE block_id = $1`, unitTableSQL()), id[:])
	} else {
		zero := make([]byte, len(flatledger.Hash{}))
		tag, err = s.pool.Exec(ctx, fmt.Sprintf(`UPDATE %s SET alive = false, summary = '', summary_hash = $2, summary_tokens = 0 WHERE block_id = $1`, unitTableSQL()), id[:], zero)
	}
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return fmt.Errorf("unit block %s not found", hex.EncodeToString(id[:6]))
	}
	return nil
}

// DeleteUnitBlock removes a row permanently.
func (s *Store) DeleteUnitBlock(ctx context.Context, id flatledger.Hash) error {
	if err := s.ready("delete unit block"); err != nil {
		return err
	}
	_, err := s.pool.Exec(ctx, fmt.Sprintf(`DELETE FROM %s WHERE block_id = $1`, unitTableSQL()), id[:])
	return err
}

// The flat ledger always lives in the canonical summary_blocks table.
const unitTableName = "summary_blocks"

func unitTableSQL() string {
	return pgx.Identifier{unitTableName}.Sanitize()
}

func hashesToBytes(hashes []flatledger.Hash) [][]byte {
	out := make([][]byte, len(hashes))
	for i, hash := range hashes {
		value := make([]byte, len(hash))
		copy(value, hash[:])
		out[i] = value
	}
	return out
}

func hashesFromBytes(values [][]byte) []flatledger.Hash {
	out := make([]flatledger.Hash, len(values))
	for i, value := range values {
		copy(out[i][:], value)
	}
	return out
}

func hashFromBytes(value []byte) flatledger.Hash {
	var out flatledger.Hash
	copy(out[:], value)
	return out
}
