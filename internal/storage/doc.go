// Package storage is the PostgreSQL persistence layer for billion-context.
//
// It owns the new pipeline ledger table pipeline_blocks (raw 32-byte unit and
// block hashes, physical delete, no alive flag), one global stats row holding
// only protocol-reported input (cached + uncached) and output totals, and
// schema_version. The previous flat ledger table is kept renamed as
// summary_blocks_legacy without migration or reads; old databases are not
// rewritten. No transcript, session, request or cache ledger is stored.
//
// Open builds a pgxpool, verifies connectivity, and Migrate applies the
// embedded DDL in numeric filename order inside one transaction, recording each
// version in schema_version. A transaction-scoped advisory lock serializes
// migrations across processes. A missing stats row reads as zeros.
package storage
