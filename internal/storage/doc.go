// Package storage is the PostgreSQL persistence layer for billion-context.
//
// It owns exactly three tables: the schema version, the stored summary
// segments (an ordered message-identity sequence mapped to one summary), and a
// single global statistics row. No transcript, session, block, ref or cache
// ledger is stored.
//
// Open builds a pgxpool, verifies connectivity, and Migrate applies the
// embedded DDL in numeric filename order inside one transaction, recording each
// version in schema_version. A transaction-scoped advisory lock serializes
// migrations across processes. A missing stats row reads as zeros.
package storage
