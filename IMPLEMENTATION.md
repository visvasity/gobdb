# gobdb — Implementation Plan

**Status:** Implementation plan (v1)
**Module:** `github.com/visvasity/gobdb`
**Companion:** [SPEC.md](./SPEC.md) (normative)
**Last updated:** 2026-09-27

This document describes *how* `gobdb` is built and in *what order*. It is not
normative — [SPEC.md](./SPEC.md) is. The build is phase-gated: each phase
compiles, ships with its own tests, and must satisfy a stated gate before the
next begins. The ordering is **pure (reflection + encoding) → key layout →
data-plane core → global scans → scoped scans → metadata → reindex →
hardening**, so the central correctness property (SPEC §7.2: a `Set` reconciles
indexes via the manifest, and primary/index/manifest never drift) is established
early and everything else builds on it. **Pagination is deferred** (SPEC §12).

---

## 1. Package layout

```
gobdb/
  doc.go        // package documentation (SPEC in prose)
  gobdb.go     // Store, New, Option, WithType, WithIndexField, WithScopedIndexField,
                //   IndexDescriptor/IndexDesc/IndexChange/IndexChangeKind, errors
  plan.go       // reflection: per-type index plan, field validation & extraction, stable-id validation
  encode.go     // order-preserving base64 value encoder (+ typeName diagnostic)
  keys.go       // key builders (primary, global index, scoped index, manifest, meta)
  records.go    // on-disk gob records: manifest ([]manifestEntry), descriptor
  store.go      // data plane: Set, Get, Delete
  scan.go       // data plane: Ascend/Descend/List ByField, ByScopedField, and composite ByIndex (keys)
  meta.go       // maintenance: descriptor build, CheckIndexes, SyncIndexes
  reindex.go    // maintenance: Reindex
  *_test.go     // tests, grouped per phase
```

### go.mod housekeeping

- Module `github.com/visvasity/gobdb`; Go version matching the `kv`/`kvmemdb`
  requirement (currently `go 1.26.x`).
- `require github.com/visvasity/kv`.
- Add `github.com/visvasity/kvmemdb` as a **test** dependency (in-memory backend).

---

## 2. On-disk model (recap of SPEC §4)

Everything under one keyspace `<ks>`, type-namespaced:

| Class | Key | Value (gob) |
|-------|-----|-------------|
| primary | `<ks>/o/<tid>/<key>` | `T` |
| global index | `<ks>/x/<tid>/<ix>/<enc>+<key>` | `<key>` |
| scoped index | `<ks>/s/<tid>/<ix>/<enc(sv)>+<enc(ov)>+<key>` | `<key>` |
| composite index | `<ks>/i/<tid>/<name>/<enc(f1)>+…+<enc(fN)>+<key>` | `<key>` (partial; SPEC §7.9) |
| manifest | `<ks>/m/<tid>/<key>` | `[]manifestEntry` (compact components of the index keys this object occupies; SPEC §4 note 3) |
| metadata | `<ks>/meta/<tid>` | `IndexDescriptor` |

`Set`/`Delete` reconcile indexes via the **manifest** — they never decode the
stored object. `Reindex` enumerates `o/<tid>/` to rebuild.

---

## 3. Transaction model (recap of SPEC §6)

- **Data plane** (`Set`, `Get`, `Delete`, scans) takes a caller `kv.Reader`/
  `kv.ReadWriter`: composes into the caller's transaction, no internal retry,
  scans observe the caller's snapshot. Materialize scanned keys with `Get`
  under the same reader for a consistent view.
- **Maintenance plane** (`Reindex`, `CheckIndexes`, `SyncIndexes`) takes a
  `kv.Database` and manages its own transaction(s).

Tests drive the data plane inside a `kv` transaction/snapshot over
`kv.DatabaseFrom(kvmemdb.New())`, and the maintenance plane with the `db`
directly.

---

## 4. Phases

### Phase 1 — Reflection, plan & encoding (pure, no I/O)

**Build:**
- `typeid(T)` from `reflect` (fully-qualified name).
- The per-type **index plan**: from the registered options, resolve each global
  index `{field, fieldIndex, kind}` and scoped index
  `{scopeField, orderField, fieldIndices, kinds}`. Validate `T` is a struct, the
  fields exist and are exported, and their types are in SPEC §5.
- Field-value **extraction**: given a `reflect.Value` of `T`, read an indexed
  field and hand it to the encoder.
- `encode.go`: the **order-preserving base64** value encoder over the alphabet
  `-0123456789A-Z_a-z` (SPEC §9.1) — big-endian 6-bit packing, zero-padded final
  group, no `=`. Per type: unsigned ints → `uint64` big-endian → 11 fixed chars;
  signed ints → `int64` biased by `2^63` → 11 chars; `time.Time` → `UnixNano` as
  signed; `string` → raw bytes (any bytes) base64-encoded, variable length.
- Stable-id validation (SPEC §9.2): type and index ids are caller-assigned,
  key-safe strings (`[A-Za-z0-9_.-]`, no `/`, no `+`); there is no id derived from
  Go identifiers.
- The `New` config path (`WithType` + index options, build plan, return an error
  on misuse) lives here.

**Tests:** the base64 value encoder is order-preserving (`a < b ⇔ enc(a) <
enc(b)`) across negatives, all int widths, time, and arbitrary string bytes
(incl. NUL/control — strings carry any bytes); numeric encodings are exactly 11
chars; the alphabet contains no `/`/`.`/`+`/space and the output never contains
`+`; the plan is built correctly with stable ids; a non-key-safe or duplicate
type/index id, an index before `WithType`, an unknown/unexported field, an
unsupported field type, and a duplicate index registration each make `New`
**return a non-nil error**.

**Gate:** all pure functions and `New` validation pass before any kv code.

### Phase 2 — Key layout & records

**Build:** key builders for all five classes (§2), with `<tid>` namespacing
and the `+` separators; the compact manifest record (`[]manifestEntry`) with its
full-key reconstruction, and the `IndexDescriptor` gob
records; the `Store` struct (keyspace + registry) wired by `New`.

**Tests:** key builders produce the expected strings; keyspace trailing-`/` is
trimmed; manifest and descriptor round-trip through gob.

**Gate:** layout is deterministic and records round-trip.

### Phase 3 — Data-plane core: `Set` / `Get` / `Delete` *(the heart)*

**Build:** all three first resolve `T`'s plan and fail with `ErrUnregisteredType`
if it was not registered with `WithType`.
- `Set[T]` — validate `key` (`ErrInvalidKey`); read manifest `m/<tid>/<key>`;
  compute new index keys (global + scoped) from `value`; delete stale keys (old
  manifest minus new); write primary, new index keys (value = `key`), and the new
  manifest — all in the caller's `rw`. Never decodes the old object.
- `Get[T]` — read `o/<tid>/<key>`, decode; `os.ErrNotExist` on miss.
- `Delete[T]` — read manifest; delete listed index keys, primary, and manifest;
  no-op (nil) if absent.

**Tests (kvmemdb, caller tx):** set+get round-trip; overwrite removes stale
global **and** scoped index entries (verified by a raw scan of the index
prefixes); delete removes primary + index + manifest; missing get →
`os.ErrNotExist`; invalid key → `ErrInvalidKey`; an unregistered type on
Set/Get/Delete → `ErrUnregisteredType`; a registered type with no indexes stores
with an empty manifest. Plus a reusable
**`checkConsistency`** that scans all index entries and asserts: every entry's
value resolves to a primary whose field encodes to the entry's `<enc>`; every
primary's registered fields have matching index entries; and each manifest equals
the object's actual index keys.

**Gate:** primary/index/manifest never drift; stale removal correct for global
and scoped indexes — verified structurally after every mutation.

### Phase 4 — Global scans (keys): `AscendByField` / `DescendByField` / `ListByField`

**Build:** resolve the global index by its **source field name** (via the plan's
`globalByField`; on-disk keys still use the index's stable id); encode `beg`/`end`
(`*F`) to a byte range over `x/<tid>/<ix>/`; iterate and yield each object key,
recovered by parsing it out of the composite index key (after the encoded value,
which never contains `+`). A shared `scanKeys` prefers the keys-only path when the
reader implements the `kv` `KeyRanger` optional interface (a locally-declared
`keyRanger`, matched structurally, so it compiles against any kv version) and
falls back to a value-loading range otherwise. `DescendByField` reverses;
`ListByField` is the single-value range. `field`/`F` validation → `*errp =
ErrUnknownIndex`; kv/gob errors stop iteration via `errp`.

**Tests:** ascending/descending order matches field order; `[beg, end)` bounds;
equality via `ListByField`; ties break by key; unindexed field / scoped-only field
as global / `F` mismatch → `errp`; empty range; mid-iteration error propagation;
the keys-only fast path (via a test `keyRanger` wrapper) yields the same keys as
the value path, including an object key containing `+`.

**Gate:** global scans return keys in correct field order.

### Phase 5 — Scoped scans (keys): `AscendByScopedField` / `DescendByScopedField` / `ListByScopedField`

**Build:** resolve the scoped index by its `(scopeField, orderField)` names (via
the plan's `scopedByPair`; keys still use the stable id); scan `s/<tid>/<ix>/`
confined to the encoded scope value (passed by value, `S`); yield keys;
descending and equality variants.

**Tests:** per-scope ordering; **isolation** — a scan of scope A never yields a
scope-B key (verified with interleaved data, and with prefix-related scope
values); equality within scope; `S`/`F` mismatch → `errp`; a scope with no
entries → empty.

**Gate:** scoped scans are confined to the scope and correctly ordered; isolation
holds.

### Phase 6 — Metadata: descriptors, `CheckIndexes`, `SyncIndexes`

**Build:** build a canonical (sorted) `IndexDescriptor` from the registry;
`SyncIndexes(db, typeID)` writes `meta/<tid>` for one type (identified by the
`IndexChange.TypeID` string; per-type only, no whole-store variant);
`CheckIndexes(db)` reads the stored descriptors and diffs against the registry →
`[]IndexChange` (`IndexAdded`/`IndexRemoved`/`IndexChanged`, the last for a
same-identity field-type change). A type with no stored descriptor reports its
indexes as `IndexAdded`; `CheckIndexes` writes nothing.

**Tests:** first run reports `IndexAdded`; after `SyncIndexes`, no change →
empty; adding an index → `IndexAdded`; removing → `IndexRemoved`; re-typing a
field → `IndexChanged`; per-type sync leaves an un-reconciled type's change
pending; descriptor round-trips; canonical ordering is stable.

**Gate:** drift detection is accurate and side-effect-free (except `SyncIndexes`).

### Phase 7 — `Reindex`

**Build:** `Reindex(db, typeID, opts...)` — for the single type named by `typeID`,
enumerate `o/<tid>/` (prefix scan) and **reconcile each object in place** exactly
as `Set` does (a shared `reconcile` helper): decode via the type's reflected plan
(`reflect.New(tp.rtype)` + gob-decode — non-generic, no Go type argument), write
its current index keys, delete keys its stored manifest lists that are no longer
produced (de-registered indexes, re-typed old encodings), and rewrite the
manifest. **Chunked across transactions**, each bounded by
`WithReindexNumObjectsPerTx` (a whole object never split), resuming each batch
after the previous batch's last key (`last + "\x00"`; keys carry no NUL). No
delete-everything phase, so the index stays usable and a re-run completes an
interrupted one; idempotent. Per-type only (by `IndexChange.TypeID`, no
whole-store variant). Does not GC orphans of nonexistent primaries (§12).

**Tests:** register a **new** index over objects written *before* it existed →
`Reindex` → scans now find them; de-register an index → `Reindex` drops its keys;
running `Reindex` twice yields the same state (idempotent); `Reindex` restores a
manually-deleted required index entry; manifests updated to match; **chunked** —
a tiny per-tx budget still reconciles every object; **isolation** — with two
registered types, reindexing `A` leaves type `B`'s records untouched; an empty
type is a no-op; an unknown `typeID` errors.

**Gate:** backfill populates a new index over pre-existing data; de-registered
keys dropped; idempotent; transactions bounded; a per-type reindex touches only
that type.

### Phase 8 — Hardening & docs

**Build:** `doc.go` with a runnable example; final `gofmt`/`go vet` pass.

**Tests:**
- A randomized, deterministically-seeded op sequence (`Set`/`Delete`/`Reindex`,
  and Stores built with varying index registrations over the same keyspace) that
  asserts the global invariants after each step: index↔primary↔manifest
  consistency, no orphan index entries, and every primary's registered fields
  indexed.
- A transaction-composition test: a `Set` batched with the caller's own write in
  one transaction commits/rolls back atomically together.
- The documented `kvmemdb` concurrent-create caveat (SPEC §6).

**Gate:** full suite, `go vet`, and `-race` all green.

---

## 5. Review gates

Implementation proceeds one phase at a time; after each phase the work stops for
review, and a phase begins only after the previous gate is approved. Phases 1–5
constitute a usable indexed store (put/get/delete + global and scoped ordered/
equality scans); Phases 6–7 add evolution detection and backfill.

---

## 6. Deferred / out of scope for v1 (SPEC §12)

- **Pagination** (`AscendPageByField`, scoped paged variants, opaque cursor).
- **Build-state gating** (`building`/`ready`) so scans never read a partially
  built index.
- **Resumable / throttled `Reindex`**, orphan GC, and staged online rollout
  (v1 `Reindex` is transaction-bounded but rescans on re-run and does not GC
  orphans of nonexistent primaries).
- **Unique indexes** and a single-object `GetByField` (would add `ErrConflict`).

These slot in behind the current seams (the descriptor, `Reindex`, the scan
functions) without breaking the v1 API.
