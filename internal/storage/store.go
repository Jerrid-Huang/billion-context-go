// Package storage persists summary segments and aggregate statistics in
// PostgreSQL. It stores no transcripts and no session state.
package storage

import (
	"context"
	"embed"
	"fmt"
	"io/fs"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

//go:embed migrations/*.sql
var migrationsFS embed.FS

const migrateLockKey = "billioncontext:storage:migrate"

// Options configures a Store.
type Options struct {
	MaxConns       int32
	MinConns       int32
	Schema         string
	ConnectTimeout time.Duration
}

// Store is a PostgreSQL handle. It is safe for concurrent use.
type Store struct {
	pool      *pgxpool.Pool
	schema    string
	closed    atomic.Bool
	closeOnce sync.Once
}

// Open connects to dsn and verifies it with a ping. Migrate must be called
// before the store is used.
func Open(ctx context.Context, dsn string, opts Options) (*Store, error) {
	if dsn == "" {
		return nil, fmt.Errorf("%w: empty DSN", ErrInvalidArgument)
	}
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		return nil, fmt.Errorf("storage: open: parse DSN: %w", err)
	}
	if opts.MaxConns > 0 {
		cfg.MaxConns = opts.MaxConns
	}
	if opts.MinConns > 0 {
		cfg.MinConns = opts.MinConns
	}
	if opts.ConnectTimeout > 0 {
		cfg.ConnConfig.ConnectTimeout = opts.ConnectTimeout
	}
	if opts.Schema != "" {
		if cfg.ConnConfig.RuntimeParams == nil {
			cfg.ConnConfig.RuntimeParams = make(map[string]string)
		}
		cfg.ConnConfig.RuntimeParams["search_path"] = pgx.Identifier{opts.Schema}.Sanitize()
	}
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("storage: open: %w", err)
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("storage: open: ping: %w", err)
	}
	return &Store{pool: pool, schema: opts.Schema}, nil
}

// Close releases the pool. It is idempotent.
func (s *Store) Close() {
	if s == nil {
		return
	}
	s.closeOnce.Do(func() {
		s.closed.Store(true)
		s.pool.Close()
	})
}

// Migrate applies every embedded migration that is not recorded yet in one
// transaction, guarded by an advisory lock.
func (s *Store) Migrate(ctx context.Context) error {
	if err := s.ready("migrate"); err != nil {
		return err
	}
	migrations, err := loadMigrations()
	if err != nil {
		return err
	}
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return fmt.Errorf("storage: migrate: begin: %w", err)
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	lockKey := migrateLockKey
	if s.schema != "" {
		lockKey += ":" + s.schema
	}
	if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock(hashtextextended($1, 0))", lockKey); err != nil {
		return fmt.Errorf("storage: migrate: acquire lock: %w", err)
	}
	if s.schema != "" {
		if _, err := tx.Exec(ctx, "CREATE SCHEMA IF NOT EXISTS "+pgx.Identifier{s.schema}.Sanitize()); err != nil {
			return fmt.Errorf("storage: migrate: create schema: %w", err)
		}
	}
	if _, err := tx.Exec(ctx, `CREATE TABLE IF NOT EXISTS schema_version (
		version integer PRIMARY KEY,
		name text NOT NULL,
		committed_at timestamptz NOT NULL DEFAULT now())`); err != nil {
		return fmt.Errorf("storage: migrate: create schema_version: %w", err)
	}
	var currentVersion int
	if err := tx.QueryRow(ctx, `SELECT COALESCE(MAX(version), 0) FROM schema_version`).Scan(&currentVersion); err != nil {
		return fmt.Errorf("storage: migrate: read version: %w", err)
	}
	for _, m := range migrations {
		if m.version <= currentVersion {
			continue
		}
		if _, err := tx.Exec(ctx, m.sql); err != nil {
			return fmt.Errorf("storage: migrate: apply %s: %w", m.name, err)
		}
		if _, err := tx.Exec(ctx, `INSERT INTO schema_version (version, name) VALUES ($1, $2)`, m.version, m.name); err != nil {
			return fmt.Errorf("storage: migrate: record %s: %w", m.name, err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("storage: migrate: commit: %w", err)
	}
	return nil
}

func (s *Store) ready(op string) error {
	if s == nil {
		return fmt.Errorf("%w: nil store", ErrInvalidArgument)
	}
	if s.closed.Load() {
		return fmt.Errorf("storage: %s: %w", op, ErrClosed)
	}
	return nil
}

type migration struct {
	version int
	name    string
	sql     string
}

func loadMigrations() ([]migration, error) {
	entries, err := fs.ReadDir(migrationsFS, "migrations")
	if err != nil {
		return nil, fmt.Errorf("storage: read migrations: %w", err)
	}
	var out []migration
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".sql") {
			continue
		}
		base := strings.TrimSuffix(name, ".sql")
		sep := strings.IndexByte(base, '_')
		if sep <= 0 {
			return nil, fmt.Errorf("storage: migration %q: missing numeric prefix", name)
		}
		version, err := strconv.Atoi(base[:sep])
		if err != nil || version <= 0 {
			return nil, fmt.Errorf("storage: migration %q: bad version %q", name, base[:sep])
		}
		data, err := migrationsFS.ReadFile("migrations/" + name)
		if err != nil {
			return nil, fmt.Errorf("storage: read migration %q: %w", name, err)
		}
		out = append(out, migration{version: version, name: base, sql: string(data)})
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("storage: no migrations embedded")
	}
	sort.Slice(out, func(i, j int) bool { return out[i].version < out[j].version })
	for i := 1; i < len(out); i++ {
		if out[i].version == out[i-1].version {
			return nil, fmt.Errorf("storage: duplicate migration version %d", out[i].version)
		}
	}
	return out, nil
}
