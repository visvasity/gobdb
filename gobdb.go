// Copyright (c) 2026 Visvasity LLC

// This file defines the public configuration surface: the Store, its
// construction via New, later registration via Register, the With… options,
// the sentinel errors, and the persisted-metadata types used by the
// maintenance plane. The reflection-driven index plan lives in plan.go and the
// order-preserving encodings live in encode.go. The package overview is in
// doc.go.

package gobdb

import (
	"errors"
	"fmt"
	"log/slog"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
)

// Sentinel errors, comparable with errors.Is. A missing object is reported as
// os.ErrNotExist by Get (SPEC §8).
var (
	// ErrInvalidKey indicates an empty key or a key containing a NUL byte
	// (SPEC §2, §7.2).
	ErrInvalidKey = errors.New("gobdb: invalid key")
	// ErrUnknownIndex indicates a scan named an index not registered for T, or
	// the scan's F/S type parameters did not match the registered field types
	// (SPEC §7.5, §7.6).
	ErrUnknownIndex = errors.New("gobdb: unknown index")
	// ErrUnregisteredType indicates a data-plane operation named a type that was
	// not registered with WithType (SPEC §3.2, §7.2).
	ErrUnregisteredType = errors.New("gobdb: unregistered type")
	// ErrFrozen indicates a type or index registration on a Store that has already
	// been used. Registering later would leave objects written so far missing from
	// the new index, and scans of it silently incomplete, so it is refused.
	ErrFrozen = errors.New("gobdb: index config is frozen")
)

// Store is configuration only: a single keyspace plus the reflection-derived
// index registry. It performs no I/O and owns no transactions; storage flows in
// per call.
//
// The registry is open to registration — by New and by Register — until the
// Store is first used by a data-plane or maintenance-plane operation; that first
// use freezes it for good. A Store is safe for concurrent use, including
// registrations racing its first use.
type Store struct {
	// keyspace is the exclusive key prefix under which all records live, with any
	// trailing "/" trimmed (SPEC §4).
	keyspace string
	// mu serializes registrations with each other and with the transition to
	// frozen, so no registration can be in flight once frozen is set.
	mu sync.Mutex
	// frozen is set, under mu, by the first operation that reads the registry and
	// is never cleared. Once it is set the maps below are immutable, which is what
	// lets every later operation read them without locking.
	frozen atomic.Bool
	// plans holds the per-type index plan, keyed by the reflect.Type of T. It is
	// written only under mu while the Store is not frozen.
	plans map[reflect.Type]*typePlan
	// byTID indexes the same plans by their stable type id, for lookups by the
	// type id string carried in IndexChange.TypeID and taken by the maintenance
	// plane, and to detect duplicate type ids.
	byTID map[string]*typePlan
}

// Option configures a Store at construction. An Option that reports an error
// makes New return that error (SPEC §7.1, §8).
type Option func(*Store) error

// New builds a Store under the single keyspace (an exclusive key prefix; any
// trailing "/" is ignored). It performs no I/O.
//
// New returns a non-nil error (and a nil *Store) on any configuration error: an
// empty keyspace, an invalid or duplicate type/index id, a non-struct type, an
// index registered for a type not first registered with WithType, an unknown or
// unexported field, a field whose type is not one of the indexable types (SPEC
// §5), or a duplicate index registration (SPEC §7.1). Because misconfiguration is
// a programmer error surfaced at startup, callers should treat a New error as
// fatal.
func New(keyspace string, opts ...Option) (*Store, error) {
	if keyspace == "" {
		return nil, fmt.Errorf("gobdb: keyspace cannot be empty")
	}
	s := &Store{
		keyspace: strings.TrimSuffix(keyspace, "/"),
		plans:    make(map[reflect.Type]*typePlan),
		byTID:    make(map[string]*typePlan),
	}
	for _, o := range opts {
		if err := o(s); err != nil {
			return nil, fmt.Errorf("gobdb: %w", err)
		}
	}
	return s, nil
}

// Register adds types and indexes to a Store built earlier by New, taking the
// same options as New, so that independent packages can each contribute their
// own registrations to one shared Store. A type registered by New or by an
// earlier Register may be given further indexes; everything that is an error in
// New (a duplicate id, an unknown field, …) is an error here too.
//
// Register is all-or-nothing: on error none of opts takes effect. It MUST be
// called before the Store is first used: once any data-plane or maintenance-plane
// operation has run on the Store, Register returns ErrFrozen.
func Register(s *Store, opts ...Option) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.frozen.Load() {
		slog.Warn("gobdb: Register called on a store that is already in use", "keyspace", s.keyspace, "err", ErrFrozen)
		return ErrFrozen
	}
	// Apply the options to a private copy of the registry and adopt it only if
	// every one succeeds, so a failing option cannot leave half a batch behind.
	scratch := &Store{
		keyspace: s.keyspace,
		plans:    make(map[reflect.Type]*typePlan, len(s.plans)),
		byTID:    make(map[string]*typePlan, len(s.byTID)),
	}
	for _, tp := range s.plans {
		c := tp.clone()
		scratch.plans[c.rtype] = c
		scratch.byTID[c.tid] = c
	}
	for _, o := range opts {
		if err := o(scratch); err != nil {
			slog.Warn("gobdb: Register rejected the whole batch because of a bad registration", "keyspace", s.keyspace, "err", err)
			return fmt.Errorf("gobdb: %w", err)
		}
	}
	s.plans, s.byTID = scratch.plans, scratch.byTID
	return nil
}

// configure runs one registration step with the registry locked, or reports
// ErrFrozen if the Store has already been used. Every Option goes through it, so
// an Option applied directly to a Store is checked the same way as one passed to
// New or Register.
func (s *Store) configure(fn func() error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.frozen.Load() {
		slog.Warn("gobdb: registration option applied to a store that is already in use", "keyspace", s.keyspace, "err", ErrFrozen)
		return ErrFrozen
	}
	return fn()
}

// freeze closes the registry to further registration. It is called by every
// operation before it reads the registry. Taking mu waits out a registration in
// flight, so after freeze returns the registry never changes again.
func (s *Store) freeze() {
	if s.frozen.Load() {
		return
	}
	s.mu.Lock()
	s.frozen.Store(true)
	s.mu.Unlock()
}

// WithType registers the Go type T under the stable type id typeID, the on-disk
// namespace for all of T's records (SPEC §4, §9). typeID MUST be non-empty and
// key-safe (see validateID) and unique within the Store; it is chosen by the
// caller and does not derive from T's package path or name, so refactoring those
// never changes the stored layout. A type must be registered with WithType before
// any WithField/WithScopedField for it, and every type stored via
// Set/Get/Delete MUST be registered here — an unregistered type fails those calls
// with ErrUnregisteredType (SPEC §3.2). A registered type with no index fields is
// still fully storable (primary + empty manifest, no indexes).
func WithType[T any](typeID string) Option {
	return func(s *Store) error {
		return s.configure(func() error {
			_, err := s.registerType(reflect.TypeFor[T](), typeID)
			return err
		})
	}
}

// WithField registers a global index (of type T) under the stable index id
// indexID, sourced from the exported struct field named field: objects of T are
// ordered by that field's value across the whole type. indexID MUST be key-safe
// and unique within T; field MUST be an exported SCALAR field whose type is string,
// an int/uint kind, or time.Time (SPEC §5, §7.1). T must already be registered with
// WithType.
//
// field MUST NOT be a slice: a slice field is rejected here and registered instead
// with WithSliceField, which makes the multi-value intent explicit at the call
// site (SPEC §7.10).
func WithField[T any](indexID, field string) Option {
	return withGlobal[T](indexID, field, false)
}

// WithSliceField registers a multi-value global index (of type T): field MUST
// be an exported SLICE whose element type is indexable ([]string, []int64,
// []time.Time, …), and the object is indexed under each deduplicated element (SPEC
// §7.10). A scalar field is rejected here and registered instead with
// WithField.
//
// Scans address the index by field name and take the ELEMENT type as F: a range
// (AscendByField/DescendByField) may yield an object key more than once (once per
// in-range element), while an equality lookup (ListByField) yields it at most once.
func WithSliceField[T any](indexID, field string) Option {
	return withGlobal[T](indexID, field, true)
}

// withGlobal is the shared body of WithField (slice==false) and
// WithSliceField (slice==true).
func withGlobal[T any](indexID, field string, slice bool) Option {
	return func(s *Store) error {
		return s.configure(func() error {
			tp, err := s.registeredPlan(reflect.TypeFor[T]())
			if err != nil {
				return err
			}
			if err := validateID("index", indexID); err != nil {
				return err
			}
			gi, err := tp.resolveGlobal(indexID, field, slice)
			if err != nil {
				return err
			}
			return tp.addGlobal(gi)
		})
	}
}

// WithScopedField registers an account-scoped index (of type T) under the
// stable index id indexID: within each value of scopeField, objects are ordered
// by orderField. indexID MUST be key-safe and unique within T; both fields MUST
// be exported SCALAR fields whose types are indexable (SPEC §5, §7.1). T must
// already be registered with WithType.
//
// orderField MUST NOT be a slice: a multi-value order field is registered instead
// with WithScopedSliceField (SPEC §7.10). scopeField MUST always be scalar — a
// slice scope would place one object in several scopes — so there is no slice-scope
// variant.
//
// A scoped index does not provide a global order, so a global index and a scoped
// index over the same order field are distinct indexes with distinct ids (SPEC
// §3.3).
func WithScopedField[T any](indexID, scopeField, orderField string) Option {
	return withScoped[T](indexID, scopeField, orderField, false)
}

// WithScopedSliceField registers an account-scoped index whose orderField is a
// multi-value (slice) field: within each scopeField value the object is indexed
// under each deduplicated element of orderField, with the same range/duplicate scan
// semantics as WithSliceField (SPEC §7.10). orderField MUST be an exported
// slice of an indexable element type; a scalar order field is registered instead
// with WithScopedField. scopeField MUST still be scalar.
func WithScopedSliceField[T any](indexID, scopeField, orderField string) Option {
	return withScoped[T](indexID, scopeField, orderField, true)
}

// withScoped is the shared body of WithScopedField (orderSlice==false) and
// WithScopedSliceField (orderSlice==true).
func withScoped[T any](indexID, scopeField, orderField string, orderSlice bool) Option {
	return func(s *Store) error {
		return s.configure(func() error {
			tp, err := s.registeredPlan(reflect.TypeFor[T]())
			if err != nil {
				return err
			}
			if err := validateID("index", indexID); err != nil {
				return err
			}
			si, err := tp.resolveScoped(indexID, scopeField, orderField, orderSlice)
			if err != nil {
				return err
			}
			return tp.addScoped(si)
		})
	}
}

// WithIndex registers a composite index (of type T) under the stable name: object
// keys are ordered by the tuple of the named exported fields (0..N of them, each
// of an indexable type per SPEC §5), and — if keep is non-nil — only objects for
// which keep returns true are indexed (a partial index, SPEC §7.9). name MUST be
// key-safe and unique within T. T must already be registered with WithType.
//
// keep MUST be a pure function of the object's stored fields (no time or external
// state), or the index can drift. Because keep is compiled Go, changing it is not
// coordinated across mixed binary versions: a stable predicate rolls out normally,
// but a changed one is a maintenance-window Reindex (SPEC §6, §7.9).
//
// The index is addressed by name with AscendByIndex/DescendByIndex, which pin a
// leading-field prefix and enumerate the ordered tail (SPEC §7.9). Composite index
// fields MUST be scalar — a slice field is rejected (SPEC §7.10); use
// WithSliceField for a multi-value index.
func WithIndex[T any](name string, keep func(*T) bool, fields ...string) Option {
	return func(s *Store) error {
		return s.configure(func() error {
			tp, err := s.registeredPlan(reflect.TypeFor[T]())
			if err != nil {
				return err
			}
			if err := validateID("index", name); err != nil {
				return err
			}
			ci, err := tp.resolveComposite(name, wrapKeep(keep), fields)
			if err != nil {
				return err
			}
			return tp.addComposite(ci)
		})
	}
}

// wrapKeep type-erases a user predicate func(*T) bool into func(reflect.Value)
// bool over an (addressable) struct value; a nil predicate yields nil (full
// index).
func wrapKeep[T any](keep func(*T) bool) func(reflect.Value) bool {
	if keep == nil {
		return nil
	}
	return func(v reflect.Value) bool {
		return keep(v.Addr().Interface().(*T))
	}
}

// IndexDescriptor is the persisted description of a type's registered indexes,
// used to detect index evolution across an upgrade (SPEC §7.7, §8). It is keyed
// on disk by the stable type id.
type IndexDescriptor struct {
	Version int         // descriptor format version (starts at 1)
	TypeID  string      // stable type id (the on-disk namespace)
	GoType  string      // current Go type name, non-authoritative diagnostic
	Indexes []IndexDesc // canonical (sorted by index id) list
}

// IndexDesc describes one registered index (SPEC §8). Its identity is the stable
// Index id. The type fields record the encoding class ("string", "int", "uint",
// or "time"), not the concrete Go type, so a pure width promotion (e.g. int32 ->
// int64) is not seen as a change and needs no reindex (SPEC §7.7). The *Field
// names are non-authoritative diagnostics: renaming a source field (same value,
// same encoding class) is not a change.
type IndexDesc struct {
	Index         string // stable index id (identity)
	Scoped        bool
	ScopeField    string // Go source field name, diagnostic ("" for a global index)
	ScopeType     string // encoding class of the scope field: "string"|"int"|"uint"|"time"
	OrderField    string // Go source field name, diagnostic
	OrderType     string // encoding class of the order field (element class if OrderRepeated)
	OrderRepeated bool   // true: the global/order field is a slice (multi-value, SPEC §7.10)

	// Composite indexes (SPEC §7.9).
	Composite  bool
	Fields     []string // source field names, in order, diagnostic
	FieldTypes []string // per-field encoding class (drives re-type detection)
	Filtered   bool     // true if the index carries a keep predicate (partial)
}

// IndexChangeKind classifies a detected index difference (SPEC §8).
type IndexChangeKind int

const (
	// IndexAdded marks an index registered now but not present in the stored
	// descriptor (including the first run, when nothing is stored yet).
	IndexAdded IndexChangeKind = iota + 1
	// IndexRemoved marks an index present in the stored descriptor but no longer
	// registered.
	IndexRemoved
	// IndexChanged marks an index of the same id whose encoding class changed and
	// must be rebuilt.
	IndexChanged
)

// IndexChange is one difference between the registered and persisted indexes of
// a type (SPEC §7.7, §8).
type IndexChange struct {
	TypeID string // stable type id (as taken by Reindex/SyncIndexes)
	Kind   IndexChangeKind
	Index  string // stable index id
	Detail string // human-readable description
}
