// Copyright (c) 2026 Visvasity LLC

// Package gobdb stores gob-encoded objects under caller-chosen string keys in a
// github.com/visvasity/kv database and maintains secondary indexes for designated
// struct fields automatically. See SPEC.md for the normative specification.
//
// # Model
//
// A Store is configuration only — a single keyspace plus an index registry — and
// performs no I/O; storage flows in per call. Every stored type is registered
// with [WithType] under a caller-assigned, stable type id, and each index with
// [WithField] (global) or [WithScopedField] (account-scoped) under a
// stable index id, or [WithIndex] (a name-addressed composite index over a tuple
// of fields, optionally partial via a keep predicate). On-disk identity is
// decoupled from Go identifiers: the package
// path, type name, and field names never appear in keys, so renaming a type or
// field, or moving a package, does not change the stored layout. Scans, however,
// address an index by its source field name.
//
// Registrations are passed to [New], and more may be added with [Register] so
// that independent packages can each contribute their own to one shared Store.
// Register may run at any time, even concurrently with other operations, but an
// index registered after objects were written needs a [Reindex] to cover them;
// Register reports when it added an index to an already registered type.
//
// # Two planes
//
// Data-plane operations — [Set], [Get], [Delete], and the scans — take a caller
// kv.Reader/kv.ReadWriter and compose into the caller's transaction; they own no
// transactions and do no retry. A Set or Delete commits atomically with the
// caller's other writes in the same transaction. Scans return object keys, not
// decoded objects; the caller materializes with [Get], ideally under the scan's
// reader for a consistent view.
//
// Maintenance-plane operations — [Reindex], [CheckIndexes], [SyncIndexes] — take a
// kv.Database and manage their own transactions. [CheckIndexes] reports how the
// registered indexes differ from the persisted baseline (per type id), [Reindex]
// reconciles one type's index and manifest records with its primaries (in
// batches bounded per transaction), and [SyncIndexes] records the accepted
// baseline for one type.
//
// # Correctness
//
// Each object carries a manifest recording the exact index entries it occupies.
// Set and Delete read that manifest — never the previously-stored object — to
// remove stale index links, so the primary, its index entries, and its manifest
// never drift, even after the registered index set changes.
package gobdb
