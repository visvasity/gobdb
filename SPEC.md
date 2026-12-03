# gobdb — Auto-Indexed Gob Objects over kv

**Status:** Normative specification (v1 draft)
**Module:** `github.com/visvasity/gobdb`
**Last updated:** 2026-10-02

`gobdb` stores gob-encoded objects under string keys in a
`github.com/visvasity/kv` database and maintains **secondary indexes** for
designated struct fields automatically. It supports **global** indexes (for
listings across all objects of a type) and **account-scoped** indexes (for
per-tenant listings), returns object **keys** from scans (the caller
materializes objects on demand), composes data-plane operations into the
**caller's transaction**, and records a per-type **index descriptor** so an
upgrade can detect that a type's index definitions changed. It follows the
persistence conventions of `github.com/visvasity/namedb` and
`github.com/visvasity/userdb`.

The key words **MUST**, **MUST NOT**, **REQUIRED**, **SHALL**, **SHALL NOT**,
**SHOULD**, **SHOULD NOT**, **RECOMMENDED**, **MAY**, and **OPTIONAL** in this
document are to be interpreted as described in RFC 2119.

---

## 1. Scope

### 1.1 Goals

1. Store gob-encodable values of a **registered type** (§3.2) under caller-chosen
   string keys, read them back typed, through the `kv.Database` API only.
2. Maintain **secondary indexes** for caller-designated struct fields
   automatically on every `Set` and `Delete` — **global** (ordered across all
   objects of a type) and **account-scoped** (ordered within each value of a
   leading scope field).
3. **Remove stale index links when an indexed field changes** on overwrite — the
   central correctness property (§7.2).
4. List object **keys** in ascending/descending order of an indexed field, or by
   an exact field value; the caller materializes objects with `Get` under its own
   snapshot (§7.5, §7.6).
5. **Compose data-plane operations into the caller's transaction** (they take a
   `kv.Reader`/`kv.ReadWriter`); **maintenance operations manage their own
   transactions** (they take a `kv.Database`).
6. **Enumerate all objects of a type** (primaries are namespaced by type), so a
   newly registered index can be backfilled (§7.8).
7. Record a per-type **index descriptor** so an upgrade can **detect** index
   changes (§7.7), the seam for future migrations.

### 1.2 Non-goals (explicitly out of scope)

1. **A query planner.** Single-field ordered and equality scans only — no
   multi-field predicates, joins, aggregation, or full-text.
2. **Unique/constraint indexes.** All indexes are non-unique in v1; a field value
   MAY be shared by many objects.
3. **Pagination.** Deferred to a future revision (§12); v1 exposes streaming
   iterators only.
4. **Migration orchestration.** v1 provides index-change *detection* (§7.7) and a
   per-type, transaction-bounded `Reindex` (§7.8); build-state gating, resumable/
   throttled backfills, orphan GC, and staged rollouts are future work (§12).
5. **Value-schema validation or migration.** A value is an opaque gob blob; the
   caller owns its type's evolution.

---

## 2. Terminology

- **Object** — a gob-encodable value of a caller type `T`.
- **Key** — the caller-assigned string under which an object is stored. It
  **MUST** be non-empty and contain no NUL byte.
- **Type id** — a **caller-assigned, stable** string (`<tid>`) that namespaces all
  of a registered type's records so distinct types never collide (§9). It is
  chosen with `WithType` and is deliberately **independent of Go identifiers** —
  the package path and type name never appear in keys — so renaming the type or
  moving its package does not change the stored layout. Every stored type **MUST**
  be registered with `WithType` (§3.2), and the id **MUST** be non-empty and
  key-safe (§9).
- **Index id** — a **caller-assigned, stable** string (`<ix>`) that identifies one
  index within its type (§9). It is chosen with `WithField`/`WithSliceField`/
  `WithScopedField`/`WithScopedSliceField`, is independent of the Go field name, and
  **MUST** be key-safe and unique within the type.
- **Indexed field** — an exported struct field named (by its Go name) in a
  `With…Field` option as the *source* of an index's value. The Go field name
  resolves by reflection to extract the value, and is also how a scan **addresses**
  the index (§7.5, §7.6); it does not appear in keys, so renaming the field does not
  change the layout (§7.7, §9). A **scalar** field (§5) contributes exactly one
  index entry; a **slice** field registered with a slice option is a *multi-value*
  field, contributing one entry per distinct element (§7.10).
- **Global index** — ordered by one field across all objects of a type.
- **Scoped index** — ordered by one field *within* each value of a leading scope
  field (per-tenant listings).
- **Manifest** — the per-object record of the exact index entries the stored object
  currently occupies; the input to stale-link removal (§7.2).
- **Descriptor** — the persisted description of a type's registered indexes, used
  to detect index evolution (§7.7).
- **Store** — configuration (one keyspace + the index registry). It performs no
  I/O and owns no transactions; storage flows in per call. Its registry accepts
  registrations until the Store is first used, and is **frozen** from then on
  (§7.1.1).
- **Data plane / maintenance plane** — see §6.

---

## 3. Data model

### 3.1 Cardinality

1. Each key maps to **exactly one** stored object (per type, §3.2).
2. A **scalar** indexed field contributes **exactly one** index entry. A
   **multi-value (slice)** field contributes **one entry per distinct element** of
   the slice (an empty slice contributes none), so one object MAY occupy several
   entries of the same index (§5, §7.10).
3. A non-unique index entry for `(type, field, value)` **MAY** be shared by many
   keys.

### 3.2 Types in one Store

Records are namespaced by `<tid>`, so one Store MAY hold several types and the
**same key string MAY exist under different types** without collision. `Set`,
`Get`, and the scan functions are therefore generic over `T`, and `Delete` is
generic over `T` as well (it must know which type's records to remove, §7.4).

Every type stored through `Set`/`Get`/`Delete` **MUST** be registered with
`WithType`, which assigns its stable `<tid>`; a data-plane call naming an
unregistered type fails with `ErrUnregisteredType` (§7.2). A type registered with
`WithType` but no index fields is fully storable — it gets a primary and an empty
manifest, no index entries. Requiring registration keeps every type's on-disk
namespace a deliberate, rename-stable id rather than one derived from Go
identifiers.

### 3.3 Global vs scoped indexes

A **global** index (staff-wide listings) orders by one field across all objects
of a type. A **scoped** index (per-tenant listings) orders by one field *within*
each value of a leading scope field, so a customer's scan is confined to the
sub-range for their scope value and never reads another scope's entries. A scoped
index does **not** provide a global order (it groups by scope first), so a global
index and a scoped index over the same order field are **distinct** indexes,
maintained independently.

---

## 4. Persistence layout

All records live under the Store's single **keyspace** (a non-empty prefix; any
trailing `/` is ignored), in five type-namespaced classes:

| Class | Key | Value (gob) | Purpose |
|-------|-----|-------------|---------|
| primary | `<ks>/o/<tid>/<key>` | `T` | the object — enumerable per type (§7.8) |
| global index | `<ks>/x/<tid>/<ix>/<enc>+<key>` | `<key>` | ordered listing across all `T` |
| scoped index | `<ks>/s/<tid>/<ix>/<enc(sv)>+<enc(ov)>+<key>` | `<key>` | within scope value `<enc(sv)>`, ordered by the order field |
| composite index | `<ks>/i/<tid>/<name>/<enc(f1)>+…+<enc(fN)>+<key>` | `<key>` | ordered by the field tuple; partial (§7.9) |
| manifest | `<ks>/m/<tid>/<key>` | `[]manifestEntry` | the exact index entries object `<key>` currently occupies (compact components; §note 3) |
| metadata | `<ks>/meta/<tid>` | `IndexDescriptor` | the type's registered indexes, for evolution detection |

Where `<tid>` is the **stable type id** and `<ix>` the **stable index id** (both
caller-assigned and independent of Go identifiers, §9); `<enc>` / `<enc(...)>` is
the **order-preserving base64** encoding of a field value (§9). Keys are entirely
printable ASCII — no NUL, no binary bytes. Because the layout embeds no Go
identifier, renaming a type or field, or moving a package, never changes a key.

Notes:

1. **The separator is `+` (0x2B).** It marks the boundary after each variable
   component and before the object key. `+` sorts **below every byte of the
   order-preserving base64 alphabet** (whose lowest symbol is `-`, 0x2D), so a
   shorter encoding sorts before a longer one and prefix ordering
   (`enc("ab") < enc("abc")`) holds — the role NUL played, now printable. `+`
   never appears inside an `<enc(...)>` (base64 output), so component boundaries
   are unambiguous. Because `<enc(...)>` never contains `+`, the trailing object
   key is unambiguously recoverable from an index key alone — it is everything
   after the encoded value component(s) (the first `+` for a global entry, the
   second for a scoped one), even if the object key itself contains `+`. A scan
   therefore does not need the value: when the reader supports keys-only iteration
   (the `kv` `KeyRanger` optional interface), the scan avoids loading values
   entirely and parses the key out; otherwise it falls back to a value-loading
   range. The object key is **also** stored in the index value — the source for
   that fallback and a self-describing record — so both paths yield the same key.
2. `/` remains only as the fixed structural path separator between segments; it
   never appears inside an `<enc(...)>` value, a `<tid>`, or an `<ix>` (§9), so it
   is never confused with data. The scoped index needs no `<scope>~<order>`
   composite segment any more — the single stable `<ix>` names the index — so `~`
   is no longer part of the layout.
3. Manifests record the **actually written** index entries, so stale-link
   removal (§7.2) is correct even after the registered index set changes (§7.7,
   §7.8). To avoid storing the redundant `<ks>/<class>/<tid>/` prefix and the
   repeated trailing `+<key>` suffix in every entry, a manifest does **not** store
   full index keys; it stores, per entry, only the **variable components** — the
   class (global/scoped), the stable index id `<ix>`, and the encoded field
   value(s) (`<enc>`, or `<enc(sv)>` and `<enc(ov)>`). The full
   index key is reconstructed on read by prepending `<ks>/<class>/<tid>/` and
   appending `+<key>`, both of which are known from the manifest's own location.
   This is equivalent to storing the full keys — reconstruction reproduces exactly
   what was written, independent of the current registry — and it assumes the key
   layout (§4) is stable across a process's lifetime (a layout change is a
   migration event, reconciled by `Reindex`, §7.8). The manifest entry is an
   internal on-disk record (not part of the public Go API, §8):

   ```go
   type manifestEntry struct {
       Scoped bool   // false: global index; true: scoped index
       Index  string // stable index id <ix>
       Enc    string // <enc> (global) or <enc(sv)> (scoped)
       Enc2   string // "" (global) or <enc(ov)> (scoped)
   }
   ```

   A **multi-value (slice) field** (§7.10) occupies **one index key and one manifest
   entry per distinct element**: a `[]string` global index with elements `{a, b}`
   writes two entries, both under the same `<ix>`, differing only in `<enc>`. The
   key layout is unchanged — each element is an ordinary `<enc>` — so nothing in the
   per-entry format or in reconstruction (above) is special-cased for slices; the
   manifest simply lists more entries for that index.
4. The keyspace **MUST** be exclusive to one Store; no other component may write
   under it.

---

## 5. Indexable field types

A field registered as an index field or a scope field **MUST** be one of:

| Field type | Index order |
|------------|-------------|
| `string` | lexical by bytes (any bytes allowed; base64-encoded, §9) |
| `int`, `int8`, `int16`, `int32`, `int64` | signed numeric |
| `uint`, `uint8`, `uint16`, `uint32`, `uint64` | unsigned numeric |
| `time.Time` | chronological (by `UnixNano`) |

`New` fails (§7.1) on any other field type. String values may contain **any
bytes** (including NUL, control, or non-UTF-8) — they are base64-encoded (§9), so
no charset restriction applies and the key stays printable. The scan functions
are generic over the order-field type `F` (and, for scoped scans, the scope type
`S`); `F`/`S` **MUST** match the registered field types, else the operation
reports `ErrUnknownIndex` (§7.5, §7.6). Encodings are order-preserving and
internal (§9); the caller passes typed values, never bytes.

**Slice (multi-value) fields.** A global index field or a scoped index's *order*
field **MAY** instead be a **slice** `[]E` where `E` is one of the scalar types
above — a **multi-value index** (§7.10). The object is indexed under each distinct
element, so for such an index the scan element type `F` is the **element** type
`E`, not the slice type (e.g. `string` for a `[]string` field, `int64` for
`[]int64`, `time.Time` for `[]time.Time`). A slice field **MUST** be registered
with a slice option (`WithSliceField`/`WithScopedSliceField`) and a scalar field
with a scalar option; a mismatch fails `New` (§7.1). A **scope** field is always
scalar, and a **composite** index (§7.9) field is always scalar — neither accepts a
slice.

`[]byte` (equivalently `[]uint8`) is, to Go reflection, indistinguishable from any
other `[]uint8`, so it has **no special single-value meaning**: registered with a
slice option it is an ordinary per-byte multi-value index (element type `byte`);
registered with a *scalar* option it is **rejected** — declare the field `string`
to index the bytes as one value (a string carries any bytes), or use a slice option
for the per-byte index.

---

## 6. Consistency and transactions

`gobdb` operations split into two planes:

**Data plane** — `Set`, `Get`, `Delete`, and all scans. Each takes a
caller-supplied `kv.Reader` (reads) or `kv.ReadWriter` (writes):

1. The Store performs no transaction management and no conflict retry; the
   caller's transaction owns atomicity, isolation, commit, and retry (as in
   `userdb`). A `Set`/`Delete` therefore commits atomically with the caller's
   other writes in the same transaction.
2. For a single `Set` or `Delete`, the primary write, the manifest write, and all
   index-key writes/deletes occur within the one supplied `kv.ReadWriter`, so the
   primary and its indexes can never be observed to drift.
3. **`Set` and `Delete` never read or decode the stored object.** They read the
   object's *manifest* (§7.2) to learn which index keys the old value occupies;
   the value `T` is decoded only by `Get`.
4. A scan observes the single `kv.Reader` the caller passes for its whole
   iteration, and (item 2) a key's index entries and its object are always
   mutually consistent within any snapshot. Therefore, when a scan and the
   subsequent `Get` share the **same** `kv.Reader`, the materialized object is
   **guaranteed** to still hold the indexed value the scan matched. Materializing
   under a *different* snapshot MAY observe an object that has since changed the
   indexed field or been deleted — that staleness is the caller's responsibility.
   Callers **SHOULD** therefore reuse the scan's `kv.Reader` when materializing
   keys with `Get`.
5. Because a mutation reads the object's manifest before writing, that key enters
   the read set and concurrent mutations of the same key serialize. **Backend
   caveat:** with backends that do not record a read on a *missing* key (notably
   `github.com/visvasity/kvmemdb`), two concurrent first `Set`s of the same new
   key may both commit rather than serializing. If those two `Set`s wrote
   *different* indexed values, the loser's index entry is left behind as a **stale
   entry** — one that references the (now overwritten) object but that its manifest
   does not list. Manifest-driven stale removal (§7.2) and `Reindex` (§7.8) both
   work from the manifest, so neither removes it; only the deferred orphan/stale
   garbage collection (§12) would. Backends that record missing-key reads serialize
   the two creates and avoid this entirely.

**Maintenance plane** — `Reindex`, `CheckIndexes`, `SyncIndexes`. Each takes a
`kv.Database` and manages its **own** transaction(s), because it runs standalone
(at startup or on migration). `Reindex` in particular spreads its work across
**many** transactions, each bounded so it never exceeds a backend's per-transaction
limit (§7.8).

---

## 7. Operations (normative semantics)

### 7.1 New and options

`New(keyspace, opts...)` builds a Store from configuration only — no I/O, no
`kv.Database`. More registrations MAY be added afterwards with `Register`, until
the Store is first used (§7.1.1). Options:

- `WithType[T](typeID)` registers `T` under the **stable type id** `typeID`, the
  on-disk namespace for all of `T`'s records (§9). A type must be registered here
  before any index is registered for it.
- `WithField[T](indexID, field)` registers a **global** index under the **stable
  index id** `indexID`, sourced from the exported **scalar** struct field named
  `field`.
- `WithSliceField[T](indexID, field)` registers a **global multi-value** index: the
  same as `WithField`, but `field` is a **slice** of a scalar type and the object is
  indexed under each distinct element (§7.10).
- `WithScopedField[T](indexID, scopeField, orderField)` registers an
  **account-scoped** index under `indexID`: within each `scopeField` value, ordered
  by the **scalar** `orderField`.
- `WithScopedSliceField[T](indexID, scopeField, orderField)` registers a
  **scoped multi-value** index: as `WithScopedField`, but `orderField` is a slice
  and the object is indexed within its scope under each distinct element (§7.10).
  `scopeField` is still scalar.
- `WithIndex[T](name, keep, fields...)` registers a **composite** (and optionally
  partial) index over a tuple of **scalar** fields, addressed by `name` (§7.9).

The slice-ness of an index is fixed by the **option**, not inferred from the field
type: a slice field registered with a scalar option, or a scalar field registered
with a slice option, fails `New` with an error steering to the right option (§7.10).
This keeps the multi-value intent explicit at the registration site.

The stable ids are chosen by the caller and are independent of Go identifiers, so
the persisted layout survives renaming a type or field or moving a package. The Go
field names are used at registration time (resolved by reflection to extract and
encode values) and as the **scan address**: scans name the source field(s), not
the index id (§7.5, §7.6). For that to be unambiguous, `New` allows **at most one
global index per source field** and **at most one scoped index per
`(scopeField, orderField)` pair** — redundant registrations otherwise — so a field
name resolves to exactly one index. A field rename therefore updates the
registration and the scan call sites (source only); the stored layout, keyed by
the stable id, is unchanged.

`New` reflects each registered `T`, validates eagerly, and **returns a non-nil
error** on any configuration error: an empty keyspace, a type/index id that is not
key-safe (§9) or is a duplicate, a type that is not a struct, an index registered
for a type not first registered with `WithType`, an unknown or unexported field
name, a field whose type is not in §5, a slice/scalar mismatch between the field and
the chosen option (§7.10), a slice scope or composite field (§7.10), or a duplicate
index registration (by id, by global source field, or by scoped
`(scopeField, orderField)` pair). On error `New` returns a nil `*Store`. Because misconfiguration is a programmer error surfaced at
startup, callers **SHOULD** treat a `New` error as fatal.

#### 7.1.1 Register and the freeze

`Register(s, opts...)` adds types and indexes to a Store built earlier by `New`.
It takes the same options, so independent packages can each contribute their own
registrations to one shared Store. Its rules are those of `New`: a type
registered by `New` or by an earlier `Register` MAY be given further indexes, and
every configuration error of `New` — including a clash with an earlier
registration — is an error of `Register`. `Register` is **all-or-nothing**: on
error none of its options takes effect.

Registration is confined to the time before the Store is used. The **first
data-plane or maintenance-plane operation** on a Store — `Set`, `Get`, `Delete`,
any scan, `CheckIndexes`, `SyncIndexes`, or `Reindex` — **freezes** its registry
permanently, whether or not that operation succeeds. (A scan freezes when its
iterator is first ranged over, not when the scan function returns it; a `Set`,
`Get`, or `Delete` rejected for an invalid key or a nil value does not freeze.)
A registration on a frozen Store **MUST** fail with `ErrFrozen` and change
nothing; this holds for `Register` and equally for an `Option` applied to the
Store directly.

The freeze is what keeps registration safe. An index registered after objects
were written would be missing those objects, and — there being no build-state
gating (§12) — scans of it would be silently incomplete; `CheckIndexes` run
before the last registration would report the not-yet-registered types as
removed; and a `Reindex` running across a registration would reconcile its later
objects against an outdated index set. Refusing loudly makes all three
unreachable. Indexes that are new relative to the **stored** data — registered in
this build but not present when the data was written — are still handled as
before, by `CheckIndexes` and `Reindex` at startup (§7.7, §7.8).

A Store is safe for concurrent use throughout, including registrations racing
its first use: each such registration either takes effect in full before the
freeze or fails with `ErrFrozen`.

### 7.2 Set — create or overwrite (the core operation)

`Set[T](ctx, s, rw, key, value)` stores `value` under `key` and reconciles every
index registered for `T`, within the caller's `rw`:

1. `T` **MUST** be registered with `WithType` (§3.2); otherwise `Set` fails with
   `ErrUnregisteredType`, no change. `key` is validated (§2); an invalid key fails
   with `ErrInvalidKey`, no change.
2. **Read the manifest** `m/<tid>/<key>`. If present, its entries reconstruct
   (§4 note 3) the index keys the currently-stored object occupies.
3. Compute the **new** index keys from `value` for each registered field.
4. **Remove stale links:** delete every index key in the old manifest not also a
   new key.
5. Write the primary `o/<tid>/<key> = value`.
6. Write each new index key with value `<key>`.
7. Write the manifest `m/<tid>/<key>` = the new entries (the components of the new
   index keys).

`Set` **never reads or decodes the previously-stored object**; the manifest read
in step 2 alone drives stale-link removal. The new value does not reveal the old
value's field values, so the store learns what to delete from what was actually
written — correct even after the registered index set changed (reconciled fully
by `Reindex`, §7.8).

### 7.3 Get

`Get[T](ctx, s, r, key)` returns the object under `key` decoded as `T`, or
`os.ErrNotExist`; an unregistered `T` fails with `ErrUnregisteredType`. Callers
materialize a scan result by calling `Get` for each returned key, under the scan's
`kv.Reader` for a consistent view (§6, item 4).

### 7.4 Delete

`Delete[T](ctx, s, rw, key)` removes the object under `key` and all of its index
links, within the caller's `rw`. An unregistered `T` fails with
`ErrUnregisteredType`.

1. Read the manifest `m/<tid>/<key>`. If absent, `Delete` is a no-op and
   returns nil.
2. Delete every index key the manifest lists.
3. Delete the primary and the manifest.

Like `Set`, it does not decode the stored object. It is generic over `T` because
primaries and manifests are type-namespaced (§3.2).

### 7.5 Global scans — return keys

All scans return object **keys**, not decoded objects: a scan is a single
contiguous range read that never touches the objects, recovering each object key
from the index key itself (§4 note 1). When the reader implements the `kv`
`KeyRanger` optional interface, a scan iterates keys-only and loads no values;
otherwise it falls back to a value-loading range. Callers materialize with `Get`
(§7.3).

- `AscendByField[T, F](ctx, s, r, field, beg, end, errp)` yields keys in
  **ascending** order of the global index whose source field is `field`, over the
  half-open range `[beg, end)` (`*F` bounds; a nil bound is unbounded).
- `DescendByField` is the descending counterpart over `(end, beg]`.
- `ListByField[T, F](ctx, s, r, field, value, errp)` yields the keys whose `field`
  **equals** `value` (a non-unique point lookup) — the degenerate single-value
  range.

Scans address an index by its **source field name**; the store resolves it to the
index (whose on-disk identity is the stable id). This resolution is unambiguous
because `New` allows **at most one global index per source field** (§7.1). Rules:
`field` **MUST** be the source field of a registered global index of `T` and `F`
**MUST** be that field's type, else the iterator yields nothing and sets `*errp`
(`ErrUnknownIndex`); keys tie-break by object key for a deterministic order; any
kv/gob error stops iteration and is reported through `errp` (matching
`kvutil.AscendGob`).

For a **multi-value (slice)** index (§7.10), `F` is the field's **element** type
(e.g. `string` for a `[]string` field). An equality scan (`ListByField`) yields a
given object key **at most once** (its elements are de-duplicated). A range scan
(`AscendByField`/`DescendByField`) yields an object key **once per distinct element
that falls in `[beg, end)`**, so the **same key MAY appear several times** in one
range (ordered by the matching element value) — callers that need unique keys
de-duplicate on their side.

### 7.6 Scoped scans — return keys

The scoped counterparts iterate **within a single scope value**, passed by value
(type `S`). They address the index by its `(scopeField, orderField)` field names,
which name **at most one** scoped index (§7.1), so resolution is unambiguous; that
pair **MUST** name a registered scoped index of `T` and `S`/`F` **MUST** match its
scope- and order-field types (`ErrUnknownIndex` otherwise). Because the range is
confined to the scope's sub-range, a scoped scan **never reads another scope's
index entries** — the tenancy isolation property, enforced by the key range
itself.

- `AscendByScopedField[T, S, F](ctx, s, r, scopeField, orderField, scope, beg, end, errp)`
- `DescendByScopedField[T, S, F](...)`
- `ListByScopedField[T, S, F](ctx, s, r, scopeField, orderField, scope, value, errp)`
  — keys within `scope` whose `orderField` equals `value`.

When the index was registered with `WithScopedSliceField`, `orderField` is a
multi-value field: `F` is its **element** type and, exactly as in §7.5, a range scan
MAY yield an in-scope key once per in-range element while an equality scan yields it
at most once (§7.10).

### 7.7 CheckIndexes / SyncIndexes — evolution detection

The Store persists a per-type `IndexDescriptor` (its registered indexes, keyed by
stable index id, with encoding classes and the source field names as diagnostics)
at `meta/<tid>` so a later build can detect that a type's indexes changed across
an upgrade. Indexes match across versions by their **stable index id**, so a
source-field rename (same id, same encoding class) is **not** a change and needs
no reindex (only an encoding-class change is, §7.7 below).

- `CheckIndexes(ctx, s, db)` reads the stored descriptors, compares them against
  the currently registered indexes, and returns the differences (`[]IndexChange`,
  tagged per `TypeID`; empty means in sync) for **all** types at once. It is
  **read-only**. A type with **no stored descriptor yet** (first run) has its
  indexes reported as `IndexAdded`; nothing is written implicitly.
- `SyncIndexes(ctx, s, db, typeID)` writes the current registered indexes of the
  **single type** named by `typeID` (the stable id carried in
  `IndexChange.TypeID`) as its new baseline descriptor. The application calls it
  **once that type's definitions are accepted**: on first run, or after
  reconciling that type's data with `Reindex` (§7.8). It is non-generic —
  identifying the type by string lets an application drive it directly from
  `CheckIndexes` results without naming Go types.

  Sync is **per-type only** (there is no whole-store variant) and pairs with
  `Reindex`: a descriptor asserts "this type's data matches these definitions," so
  an application **MUST NOT** sync a type whose data it has not reconciled. When
  several types changed but only some were reindexed, call `SyncIndexes` for each
  reconciled `typeID` — a whole-store sync would wrongly record the un-reconciled
  types as in sync, hiding their pending work from the next `CheckIndexes`; the
  per-type-only surface makes that mistake unavailable.

A detected change indicates that indexes were added, removed, or **re-typed**
(same index identity, changed field type ⇒ different encoding ⇒ must be rebuilt).

The field type recorded in the descriptor (`IndexDesc.ScopeType`/`OrderType`) is
the **encoding class**, not the concrete Go type: one of `string`, `int` (any
signed width), `uint` (any unsigned width), or `time`. This is deliberate,
because the encoding (§9.1) widens every signed field to `int64` and every
unsigned field to `uint64` before encoding, so the on-disk bytes are
**width-independent**. Consequently:

- Promoting a field `int32 → int64` (or `uint16 → uint64`, etc.) leaves the
  encoding class unchanged, so `CheckIndexes` reports **no change and no reindex
  is required** — the stored index keys are already exactly what the widened field
  produces.
- Changing the class — signed ↔ unsigned (the sign bias flips), any int ↔ `time`
  (the extracted value changes from the raw integer to `UnixNano`), or anything ↔
  `string` — changes the bytes and is reported as `IndexChanged`, requiring a
  `Reindex`.
- Changing a global/order field between **scalar and slice** (multi-value, §7.10)
  changes the *number and meaning* of entries, so the descriptor records it
  (`IndexDesc.OrderRepeated`) and `CheckIndexes` reports such a flip as
  `IndexChanged`, requiring a `Reindex`.

v1 only *reports* changes; acting on them (backfill/gating) is future work (§12).

### 7.8 Reindex

`Reindex(ctx, s, db, typeID, opts...)` reconciles the index and manifest records
of the **one type** named by `typeID` (the stable id reported in
`IndexChange.TypeID`) with that type's currently registered index set and its
primary data. It enumerates `o/<tid>/` and, for each object, **reconciles it in
place** exactly as `Set` does (§7.2): decoding it via the type's reflected plan
(non-generic, no Go type argument), it writes the object's current index keys,
deletes any its stored manifest lists that are no longer produced (including
de-registered indexes and old encodings of re-typed ones), and rewrites the
manifest. It is **idempotent**.

`Reindex` is per-type because a Store MAY hold several types with independent
index sets (§3.2), and an upgrade typically changes only some of them;
`CheckIndexes` (§7.7) reports its differences per `TypeID`, so an application
feeds those ids straight back to reindex exactly the types that changed. `typeID`
**MUST** name a **registered** type — reconciling to a smaller index set (some of
its indexes de-registered) drops the removed indexes' entries, but a type removed
from the registry entirely has no plan and so cannot be reindexed (whole-type
purge is migration orchestration, out of scope, §1.2.4, §12); `Reindex` returns
an error for an unknown `typeID`. `Reindex` is **per-type only** (there is no
whole-store variant); an application reconciling several types calls it for each,
pairing each with `SyncIndexes` for that type (§7.7).

**`Reindex` spreads its work across many transactions**, each reconciling at most
`WithReindexNumObjectsPerTx` objects (default conservative), so — sized against a
backend's per-transaction mutation/size limit, knowing one object mutates up to
`2*(number of indexes)+1` keys — no single transaction exceeds that limit. A whole
object is always reconciled within one transaction (never split), and because it
reconciles in
place there is **no delete-everything phase** — the index stays continuously
usable and each object is consistent at every moment; an interrupted `Reindex`
leaves already-reconciled objects correct, and a **re-run completes** it (it is
idempotent and rescans from the start).

Because it visits only existing primaries and reconciles each against **its
manifest**, `Reindex` brings every object to the current definitions but does
**not** garbage-collect entries the manifest does not list: records referencing no
primary, or a stale entry left by the §6 concurrent-create caveat (an entry an
object never recorded in its manifest). Atomic `Set`/`Delete` never create either;
sweeping them is deferred orphan/stale GC (§12). It is also **not
resumable across a restart** (it rescans) nor **online-coordinated** with
concurrent writers of a different index set, so it targets bounded collections or
maintenance windows. Resumable/throttled backfills, orphan GC, build-state gating
(so scans never read a partially-built index), and staged online rollout are
future work (§12).

### 7.9 Composite and partial indexes

`WithIndex[T](name, keep, fields...)` registers a **composite index** addressed by
its stable `name`: entries are ordered by the **tuple** of the named fields (0..N
of them, each an indexable type per §5), then by object key. It generalizes the
other kinds — one field is a global index, and pinning the leading field is a
scoped index — and it is **partial** when `keep` is non-nil: an object is indexed
only when `keep(obj)` is true.

- **On-disk:** `<ks>/i/<tid>/<name>/<enc(f1)>+…+<enc(fN)>+<key>` → `<key>`. With
  zero fields it degenerates to `<ks>/i/<tid>/<name>/<key>` — a **membership**
  index (the set of objects where `keep` holds, ordered by key).
- **Maintenance:** a composite index emits (at most) one manifest entry per
  object, gated by `keep`, so overwrite/`Delete`/`Reindex` keep it up to date by
  the same manifest diff as every other index — including an object **entering** or
  **leaving** the index as `keep` flips on overwrite, with no decode of the old
  object.
- **Scans** (§7.9 read side): `AscendByIndex[T](ctx, s, r, name, errp, prefix...)`
  and `DescendByIndex` take a **leading-field equality prefix** of `0..N` values,
  each matching its field's Go type (validated at scan time; `ErrUnknownIndex` on
  a bad arity or type). Providing `k` values pins `f1..fk` and enumerates the
  remaining fields in order; providing `0` scans the whole index, `N` an exact
  tuple. The scan is confined to the pinned prefix's sub-range (the same isolation
  property as scoped scans, §7.6) and needs no value load (the object key is parsed
  from the composite key past the `N-k` remaining encoded components; §4 note 1).
  Composite scans are **prefix-equality + open tail** — they do **not** range the
  first unpinned field; use the typed `AscendByField` (§7.5) for value ranges.

`keep` **MUST** be a pure function of the object's stored fields (no clock or
external state), or the index drifts (a membership decision could change without a
write, which stale removal cannot detect). Because `keep` is compiled Go, it is
**not serializable** and therefore **not coordinated across mixed binary
versions**: a *stable* predicate rolls out like any deploy (both versions make the
same decision, so the index stays consistent), but *changing* a predicate is an
index-definition change — a maintenance-window `Reindex` with reads gated, like a
re-type (§6, §7.8). `CheckIndexes` records a composite index's field encoding
classes and whether it is `Filtered`, so it detects arity/type/filtered changes,
but **not a predicate-logic change** (the logic is opaque); change the field set or
reindex manually when the predicate's meaning changes.

### 7.10 Multi-value (slice) indexes

A **global** index field or a **scoped** index's *order* field **MAY** be a slice
`[]E` of a scalar indexable type `E` (§5), registered with `WithSliceField` or
`WithScopedSliceField` respectively. The object is then indexed under **each
distinct element** of the slice — a *multi-value index* — so a `[]string` "tags"
field lists the object under every one of its tags, and a `[]time.Time` "events"
field lists it at every event time within its scope.

**Registration and the slice/scalar split.** The multi-value intent is carried by
the **option**, not inferred from the field type (which, for `[]byte`, would be
ambiguous anyway — see §5):

- `WithSliceField`/`WithScopedSliceField` **REQUIRE** a slice field; a scalar field
  fails `New` with an error pointing at `WithField`/`WithScopedField`.
- `WithField`/`WithScopedField` **REQUIRE** a scalar field; a slice field fails
  `New` with an error pointing at the slice option.
- A **scope** field **MUST** always be scalar: a slice scope would place one object
  in several scopes, so there is no slice-scope variant.
- A **composite** index (§7.9) field **MUST** be scalar; a slice field (including
  `[]byte`) is rejected — use `WithSliceField` for a multi-value index.

Consequently an index has **at most one** multi-value field (a global index has a
single field; a scoped index's scope is scalar, so only its order field may be a
slice; a composite index admits none), so entries expand **per element**, never as a
cartesian product.

**Element semantics.**

- **De-duplication.** Elements that encode equally (including literal duplicates)
  collapse to **one** entry; the object is listed once per *distinct* element value.
- **Empty slice.** A `nil` or empty slice yields **no** entries — the object is
  **absent** from the index (it is not indexed under any sentinel value).
- **Ordering.** Entries sort by element value like any other index; a scoped
  multi-value index first groups by the (scalar) scope value, then orders by element
  within the scope.

**Maintenance.** A multi-value field emits one manifest entry per distinct element
(§4 note 3). Because stale-link removal is a diff of the object's old manifest
against its new entries (§7.2), adding, removing, or changing elements on overwrite
is reconciled by the **same mechanism** as a scalar field — the elements that
disappeared are deleted, the new ones written — with no decode of the old object.
`Delete` and `Reindex` work identically.

**Scans.** A multi-value index is addressed by its source field name exactly like a
scalar one, and the scan element type `F` is the **element** type `E` (§7.5, §7.6).
An **equality** scan (`ListByField`/`ListByScopedField`) yields each object key **at
most once**. A **range** scan (`Ascend`/`DescendByField`, `Ascend`/
`DescendByScopedField`) yields an object key **once per distinct element in
`[beg, end)`**, so the **same key MAY be yielded several times** in one range,
ordered by the matching element value. This is the one place a scan repeats a key;
callers needing unique keys de-duplicate on their side. The keys-only fast path (§4
note 1) behaves identically — each repeat is a distinct index key.

**`[]byte`.** Registered with a slice option, `[]byte` (= `[]uint8`) is an ordinary
per-byte multi-value index whose element type is `byte`; registered with a scalar
option it is rejected (§5). To index a byte string as **one** value, declare the
field `string`.

**Evolution.** Flipping a field between scalar and slice changes the number and
meaning of its entries; the descriptor records it as `IndexDesc.OrderRepeated` and
`CheckIndexes` reports the flip as `IndexChanged`, requiring a `Reindex` (§7.7).

---

## 8. Go API

```go
package gobdb

import (
	"context"
	"iter"

	"github.com/visvasity/kv"
)

// Store is configuration only (a keyspace + the index registry); it performs no
// I/O and owns no transactions. Its registry is frozen by its first use (§7.1.1).
// Safe for concurrent use.
type Store struct { /* unexported */ }

// Option configures a Store; an invalid option makes New return an error.
type Option func(*Store) error

// New builds a Store under the single keyspace. It returns a non-nil error (and a
// nil *Store) on an empty keyspace or a bad registration (non-struct type, invalid
// or duplicate type/index id, index before WithType, unknown/unexported field,
// unsupported field type, a slice/scalar mismatch with the chosen option, a slice
// scope or composite field, duplicate).
func New(keyspace string, opts ...Option) (*Store, error)

// Register adds types and indexes to an existing Store, with the options and the
// errors of New, all-or-nothing. It returns ErrFrozen once the Store has been
// used by any data-plane or maintenance-plane operation (§7.1.1).
func Register(s *Store, opts ...Option) error

// WithType registers T under the stable, key-safe type id typeID (the on-disk
// namespace), independent of T's Go package path and name. Required before
// indexing T.
func WithType[T any](typeID string) Option

// WithField registers a global index under the stable index id indexID, sourced
// from the exported SCALAR field named field (of type T). The field type MUST be
// string, an int/uint kind, or time.Time. A slice field is rejected (use
// WithSliceField).
func WithField[T any](indexID, field string) Option

// WithSliceField registers a global multi-value index: field MUST be an exported
// SLICE of a scalar indexable type, and the object is indexed under each distinct
// element. Scans take the ELEMENT type as F; a range scan may yield a key more than
// once (§7.10).
func WithSliceField[T any](indexID, field string) Option

// WithScopedField registers an account-scoped index under indexID: within each
// scopeField value of T, objects are ordered by the SCALAR orderField. Both field
// types MUST be as above; a slice orderField is rejected (use WithScopedSliceField).
func WithScopedField[T any](indexID, scopeField, orderField string) Option

// WithScopedSliceField registers a scoped multi-value index: orderField MUST be a
// slice of a scalar indexable type, indexed within each scope under each distinct
// element (§7.10). scopeField MUST be scalar.
func WithScopedSliceField[T any](indexID, scopeField, orderField string) Option

// WithIndex registers a composite index named name, ordered by the tuple of the
// listed fields (0..N), partial when keep is non-nil (keep MUST be a pure function
// of stored fields). Addressed by name via AscendByIndex/DescendByIndex. (§7.9)
func WithIndex[T any](name string, keep func(*T) bool, fields ...string) Option

// ---- Data plane: composed into the caller's transaction ----

func Set[T any](ctx context.Context, s *Store, rw kv.ReadWriter, key string, value *T) error
func Get[T any](ctx context.Context, s *Store, r kv.Reader, key string) (*T, error)
func Delete[T any](ctx context.Context, s *Store, rw kv.ReadWriter, key string) error

// Global scans return object keys; materialize with Get.
func AscendByField[T any, F any](ctx context.Context, s *Store, r kv.Reader, field string, beg, end *F, errp *error) iter.Seq[string]
func DescendByField[T any, F any](ctx context.Context, s *Store, r kv.Reader, field string, beg, end *F, errp *error) iter.Seq[string]
func ListByField[T any, F any](ctx context.Context, s *Store, r kv.Reader, field string, value F, errp *error) iter.Seq[string]

// Scoped scans return object keys within one scope value (scope passed by value).
func AscendByScopedField[T any, S any, F any](ctx context.Context, s *Store, r kv.Reader, scopeField, orderField string, scope S, beg, end *F, errp *error) iter.Seq[string]
func DescendByScopedField[T any, S any, F any](ctx context.Context, s *Store, r kv.Reader, scopeField, orderField string, scope S, beg, end *F, errp *error) iter.Seq[string]
func ListByScopedField[T any, S any, F any](ctx context.Context, s *Store, r kv.Reader, scopeField, orderField string, scope S, value F, errp *error) iter.Seq[string]

// Composite scans return object keys under a leading-field equality prefix
// (0..N values, each matching its field type); errp precedes the variadic prefix.
func AscendByIndex[T any](ctx context.Context, s *Store, r kv.Reader, name string, errp *error, prefix ...any) iter.Seq[string]
func DescendByIndex[T any](ctx context.Context, s *Store, r kv.Reader, name string, errp *error, prefix ...any) iter.Seq[string]

// ---- Maintenance plane: manages its own transactions via db ----

// Reindex reconciles the records of the one type named by the stable typeID (as
// reported in IndexChange.TypeID). Per-type only and non-generic: the type is
// identified by string, so an application can feed CheckIndexes results straight
// back, reindexing each changed type, without naming Go types. It spreads its work
// across transactions of at most WithReindexNumObjectsPerTx objects each.
func Reindex(ctx context.Context, s *Store, db kv.Database, typeID string, opts ...ReindexOption) error

// ReindexOption tunes Reindex. WithReindexNumObjectsPerTx(n) sets how many objects
// Reindex reconciles per transaction (default conservative; n<=0 keeps it). Size n
// against the backend's per-transaction limit: one object mutates up to
// 2*(number of indexes)+1 keys.
type ReindexOption func(*reindexConfig)
func WithReindexNumObjectsPerTx(n int) ReindexOption

// CheckIndexes reports drift for all types at once (tagged per stable TypeID).
func CheckIndexes(ctx context.Context, s *Store, db kv.Database) ([]IndexChange, error)

// SyncIndexes accepts one type's (stable typeID's) definitions as the new
// baseline. Per-type only; sync a type only after reconciling its data.
func SyncIndexes(ctx context.Context, s *Store, db kv.Database, typeID string) error

// IndexDescriptor is the persisted description of a type's registered indexes,
// keyed on disk by the stable type id.
type IndexDescriptor struct {
	Version int          // descriptor format version (starts at 1)
	TypeID  string       // stable type id (the on-disk namespace)
	GoType  string       // current Go type name, non-authoritative diagnostic
	Indexes []IndexDesc  // canonical (sorted by index id) list
}

// IndexDesc describes one registered index; its identity is the stable Index id.
// The *Field names are non-authoritative diagnostics — a source-field rename is
// not a change; only an encoding-class change is.
type IndexDesc struct {
	Index         string // stable index id (identity)
	Scoped        bool
	ScopeField    string // Go source field name, diagnostic ("" for a global index)
	ScopeType     string // encoding class of the scope field: "string"|"int"|"uint"|"time"
	OrderField    string // Go source field name, diagnostic
	OrderType     string // encoding class of the order field (element class if OrderRepeated)
	OrderRepeated bool   // the global/order field is a slice (multi-value, §7.10)

	// Composite indexes (§7.9).
	Composite  bool
	Fields     []string // source field names, in order, diagnostic
	FieldTypes []string // per-field encoding class (drives re-type detection)
	Filtered   bool     // the index carries a keep predicate (partial)
}

// IndexChangeKind classifies a detected index difference.
type IndexChangeKind int

const (
	IndexAdded IndexChangeKind = iota + 1
	IndexRemoved
	IndexChanged // same index id, changed encoding class
)

// IndexChange is one difference between registered and persisted indexes.
type IndexChange struct {
	TypeID string // stable type id (as taken by Reindex/SyncIndexes)
	Kind   IndexChangeKind
	Index  string // stable index id
	Detail string // human-readable description
}

// Sentinel errors (comparable with errors.Is). A missing object is os.ErrNotExist.
var (
	ErrInvalidKey       error // empty key or a key containing NUL
	ErrUnknownIndex     error // scan named an index not registered for T, or F/S mismatched
	ErrUnregisteredType error // Set/Get/Delete named a type not registered with WithType
	ErrFrozen           error // a type or index was registered after the Store's first use
)
```

---

## 9. Encoding

All encodings are internal; the caller passes typed values, never bytes. Keys are
entirely printable ASCII.

### 9.1 Order-preserving base64 (field values)

Field values are encoded with an **order-preserving base64**: a 64-symbol
alphabet in strictly ascending ASCII order, so a bytewise compare of the encoded
text equals a compare of the source value. The alphabet (digit `i` → the `i`-th
character) is:

```
-0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZ_abcdefghijklmnopqrstuvwxyz
```

(that is `-`, `0`–`9`, `A`–`Z`, `_`, `a`–`z` — 64 symbols; **no `/`**, no `.`, no
`+`, no space, no control). Bits are packed big-endian (MSB first) with the final
partial group zero-padded and **no `=` padding**. Per field type:

- **unsigned ints** — widened to `uint64`, 8-byte big-endian, base64 → a fixed
  **11 characters**.
- **signed ints** — widened to `int64`, biased by `2^63` (so negatives sort
  before non-negatives), then encoded as the `uint64` above → **11 characters**.
- **`time.Time`** — `UnixNano` (an `int64`) encoded as the signed case above.
- **`string`** — the raw string bytes (any bytes) base64-encoded → variable
  length; byte order is preserved, so string index order is lexical byte order.

Numeric/time encodings are fixed-width; string encodings are variable-width.

### 9.2 Type and index ids

The type id `<tid>` and index id `<ix>` segments are **caller-assigned stable
strings**, not derived from Go identifiers. Each **MUST** be non-empty and
key-safe: composed of `A`–`Z`, `a`–`z`, `0`–`9`, `_`, `.`, and `-` only. That
alphabet excludes the `/` segment separator and the `+` value separator (and any
binary byte), so ids drop into a key segment verbatim with no encoding and never
collide with structural characters. `New` validates every id and rejects
duplicates (a type id reused across types, or an index id reused within a type).
Because the ids carry no package path or Go name, renaming a type or field or
moving a package leaves every key unchanged. Every stored type must carry a
`WithType` id (§3.2) — there is no id derived from Go identifiers, so the layout
never depends on them.

### 9.3 Separator and ordering

Encoded components and the trailing object key are joined by `+` (0x2B). `+` is
below the base64 alphabet's lowest symbol (`-`, 0x2D) and never occurs inside a
base64 value, so it delimits unambiguously and preserves prefix order (a shorter
value sorts before a longer one that extends it). Fixed-width numeric encodings
would not strictly need a separator, but `+` is used uniformly after every
encoded component for a single, simple rule.

---

## 10. Operational considerations

1. **Write amplification.** Each registered index (global or scoped) adds one
   index write per `Set` and, on overwrite, one delete per stale key. A staff-wide
   sort and a per-customer sort on the *same* field are two distinct indexes (§4)
   and cost two writes; register the global one only if a staff-wide listing on
   that field is actually needed.
2. **Manifest overhead.** Each object carries one extra `m/<tid>/<key>` record
   and one extra read per mutation — the price of correct, definition-independent
   stale-link removal without decoding the object (§7.2). The record stores only
   the variable per-entry components, not full index keys, so it carries none of
   the redundant `<ks>/<class>/<tid>/` prefix or the repeated `+<key>` suffix (§4
   note 3).
3. **A new index needs a backfill.** A newly registered index is empty for
   pre-existing objects until `Reindex` (§7.8) runs; `CheckIndexes` (§7.7)
   surfaces the change so the operator knows to run it.
4. **Composition boundary.** Data-plane mutations are atomic within the caller's
   transaction but nothing more; maintenance operations manage their own
   transactions.
5. **Exclusive keyspace.** It MUST be used by no other component.

---

## 11. Relationship to other modules

- **`kv`** — the sole persistence dependency; `gobdb` uses its transactions,
  snapshots, `Ranger`, and the `kvutil` gob/range helpers.
- **`namedb`, `userdb`** — hand-maintain a fixed, bespoke index with the same
  read-before-write discipline `gobdb` generalizes; like them, `gobdb`
  data-plane operations take a caller `kv.Reader`/`kv.ReadWriter`.
- **Application stores** — build domain collections on `gobdb` by registering
  the fields their sorted/equality listings need (global for staff-wide views,
  scoped for per-tenant views), instead of open-coding index maintenance.
  Authorization, tenancy, and domain rules remain the application's concern.

---

## 12. Deferred / future work

The following are intentionally **out of v1** and slot in behind the current
seams without breaking the API:

1. **Pagination.** Streaming iterators only in v1. Paged variants
   (`AscendPageByField`, `AscendPageByScopedField`, …) with an opaque cursor bound
   to `(type, index, scope, range, direction)` are a future revision; the cursor
   is a raw index-key position, not a held iterator (`iter.Pull2` is an in-process
   convenience, not a serializable cursor).
2. **Build-state gating.** Marking an index `building` vs `ready` (via the
   descriptor) so scans never read a partially-built index.
3. **Resumable / throttled `Reindex`** (v1 bounds each transaction with
   `WithReindexNumObjectsPerTx`, §7.8, but rescans from the start on a re-run and
   does not rate-limit), **orphan garbage collection** (sweeping index/manifest
   records that reference no primary — which atomic `Set`/`Delete` never create),
   and staged online rollout (delete-only → write-only → backfill → public) for
   mixed-version deploys.
4. **Unique indexes** (and a `GetByField` returning a single object), which would
   add an `ErrConflict` and a uniqueness check to `Set`.
