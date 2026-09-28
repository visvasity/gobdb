// Copyright (c) 2026 Visvasity LLC

// Package kvgobs stores gob-encoded objects under string keys in a
// github.com/visvasity/kv database and maintains secondary indexes for
// designated struct fields automatically. See SPEC.md for the normative
// specification.
//
// This file defines the public configuration surface: the Store, its
// construction via New and the WithIndexField/WithScopedIndexField options, the
// sentinel errors, and the persisted-metadata types used by the maintenance
// plane. The reflection-driven index plan lives in plan.go and the
// order-preserving encodings live in encode.go.
package kvgobs

import (
	"errors"
	"fmt"
	"reflect"
	"strings"
)

// Sentinel errors, comparable with errors.Is. A missing object is reported as
// os.ErrNotExist by Get (SPEC §8).
var (
	// ErrInvalidKey indicates an empty key or a key containing a NUL byte
	// (SPEC §2, §7.2).
	ErrInvalidKey = errors.New("kvgobs: invalid key")
	// ErrUnknownIndex indicates a scan named an index not registered for T, or
	// the scan's F/S type parameters did not match the registered field types
	// (SPEC §7.5, §7.6).
	ErrUnknownIndex = errors.New("kvgobs: unknown index")
)

// Store is configuration only: a single keyspace plus the reflection-derived
// index registry. It performs no I/O and owns no transactions; storage flows in
// per call. A Store is safe for concurrent use once constructed (SPEC §2, §8).
type Store struct {
	// keyspace is the exclusive key prefix under which all records live, with any
	// trailing "/" trimmed (SPEC §4).
	keyspace string
	// plans holds the per-type index plan, keyed by the reflect.Type of T. It is
	// populated entirely by New and never mutated afterward.
	plans map[reflect.Type]*typePlan
}

// Option configures a Store at construction. An Option that reports an error
// causes New to panic, because a bad index registration is a programmer error
// (SPEC §7.1, §8).
type Option func(*Store) error

// New builds a Store under the single keyspace (an exclusive key prefix; any
// trailing "/" is ignored). It performs no I/O.
//
// New returns a non-nil error (and a nil *Store) on any configuration error: an
// empty keyspace, a type that is not a struct, an unknown or unexported field, a
// field whose type is not one of the indexable types (SPEC §5), or a duplicate
// index registration (SPEC §7.1). Because misconfiguration is a programmer error
// surfaced at startup, callers should treat a New error as fatal.
func New(keyspace string, opts ...Option) (*Store, error) {
	if keyspace == "" {
		return nil, fmt.Errorf("kvgobs: keyspace cannot be empty")
	}
	s := &Store{
		keyspace: strings.TrimSuffix(keyspace, "/"),
		plans:    make(map[reflect.Type]*typePlan),
	}
	for _, o := range opts {
		if err := o(s); err != nil {
			return nil, fmt.Errorf("kvgobs: %w", err)
		}
	}
	return s, nil
}

// WithIndexField registers a global index on field (of type T): objects of T are
// ordered by field across the whole type. The field MUST be an exported struct
// field whose type is string, an int/uint kind, or time.Time (SPEC §5, §7.1).
func WithIndexField[T any](field string) Option {
	return func(s *Store) error {
		tp, err := s.planFor(reflect.TypeFor[T]())
		if err != nil {
			return err
		}
		gi, err := tp.resolveGlobal(field)
		if err != nil {
			return err
		}
		if _, dup := tp.globals[field]; dup {
			return fmt.Errorf("duplicate global index on %s.%s", tp.typeName, field)
		}
		tp.globals[field] = gi
		return nil
	}
}

// WithScopedIndexField registers an account-scoped index (of type T): within
// each value of scopeField, objects are ordered by orderField. Both fields MUST
// be exported struct fields whose types are indexable (SPEC §5, §7.1).
//
// A scoped index does not provide a global order, so a global index and a scoped
// index over the same order field are distinct indexes (SPEC §3.3).
func WithScopedIndexField[T any](scopeField, orderField string) Option {
	return func(s *Store) error {
		tp, err := s.planFor(reflect.TypeFor[T]())
		if err != nil {
			return err
		}
		si, err := tp.resolveScoped(scopeField, orderField)
		if err != nil {
			return err
		}
		if _, dup := tp.scopeds[si.name]; dup {
			return fmt.Errorf("duplicate scoped index %s on %s", si.name, tp.typeName)
		}
		tp.scopeds[si.name] = si
		return nil
	}
}

// IndexDescriptor is the persisted description of a type's registered indexes,
// used to detect index evolution across an upgrade (SPEC §7.7, §8).
type IndexDescriptor struct {
	Version int         // descriptor format version (starts at 1)
	TypeID  string      // fully-qualified Go type name (PkgPath + "." + Name)
	Indexes []IndexDesc // canonical (sorted) list
}

// IndexDesc describes one registered index (SPEC §8). The type fields record the
// encoding class ("string", "int", "uint", or "time"), not the concrete Go type,
// so a pure width promotion (e.g. int32 -> int64) is not seen as a change and
// needs no reindex (SPEC §7.7).
type IndexDesc struct {
	Scoped     bool
	ScopeField string // "" for a global index
	ScopeType  string // encoding class of the scope field: "string"|"int"|"uint"|"time"
	OrderField string
	OrderType  string // encoding class of the order field: "string"|"int"|"uint"|"time"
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
	// IndexChanged marks an index of the same identity whose field type (and thus
	// encoding) changed and must be rebuilt.
	IndexChanged
)

// IndexChange is one difference between the registered and persisted indexes of
// a type (SPEC §7.7, §8).
type IndexChange struct {
	TypeID string
	Kind   IndexChangeKind
	Index  string // "created" (global) or "AccountID~CreatedAt" (scoped)
	Detail string // human-readable description
}
