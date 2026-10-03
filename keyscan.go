// Copyright (c) 2026 Visvasity LLC

package gobdb

import (
	"context"
	"fmt"
	"iter"
	"reflect"
	"strings"

	"github.com/visvasity/kv"
	"github.com/visvasity/kv/kvutil"
)

// AscendKeys yields the keys of objects of type T whose keys lie in the half-open
// range [beg, end), in ascending key order; an empty bound is unbounded on that
// side. Unlike the ByField/ByScopedField/ByIndex scans — which order by an indexed
// field — it orders by the object key itself, the ordering a primary key carries
// for free, needing no secondary index. A caller that assigns order-preserving
// keys (e.g. a time prefix) therefore gets that order back directly. Callers
// materialize each object with Get under the same reader for a consistent view
// (SPEC §6 item 4). On an unregistered type it yields nothing and sets *errp to
// ErrUnregisteredType.
func AscendKeys[T any](ctx context.Context, s *Store, r kv.Reader, beg, end string, errp *error) iter.Seq[string] {
	return func(yield func(string) bool) {
		s.scanPrimary(ctx, r, reflect.TypeFor[T](), beg, end, false, yield, errp)
	}
}

// DescendKeys is AscendKeys in descending key order.
func DescendKeys[T any](ctx context.Context, s *Store, r kv.Reader, beg, end string, errp *error) iter.Seq[string] {
	return func(yield func(string) bool) {
		s.scanPrimary(ctx, r, reflect.TypeFor[T](), beg, end, true, yield, errp)
	}
}

// scanPrimary ranges the primary records of type t over the object-key range
// [beg, end) and yields each object key (the primary-record key with the type's
// primary prefix stripped). It prefers the keys-only path (keyRanger) and falls
// back to a value-loading range whose values it ignores — the object key comes
// from the iteration key, not the stored value, in both paths.
func (s *Store) scanPrimary(ctx context.Context, r kv.Reader, t reflect.Type, beg, end string, descend bool, yield func(string) bool, errp *error) {
	tp, err := s.planOf(t)
	if err != nil {
		*errp = err
		return
	}
	prefix := s.primaryPrefix(tp.tid)
	lo, hi := kvutil.PrefixRange(prefix)
	if beg != "" {
		lo = prefix + beg
	}
	if end != "" {
		hi = prefix + end
	}

	if kr, ok := r.(keyRanger); ok {
		seq := kr.AscendKeys(ctx, lo, hi, errp)
		if descend {
			seq = kr.DescendKeys(ctx, lo, hi, errp)
		}
		for full := range seq {
			if !emitObjectKey(full, prefix, yield, errp) {
				return
			}
		}
		return
	}

	seq := r.Ascend(ctx, lo, hi, errp)
	if descend {
		seq = r.Descend(ctx, lo, hi, errp)
	}
	for full := range seq {
		if !emitObjectKey(full, prefix, yield, errp) {
			return
		}
	}
}

// emitObjectKey strips the primary prefix from a primary-record key and yields the
// object key; a key without the prefix is a corruption and stops the scan.
func emitObjectKey(full, prefix string, yield func(string) bool, errp *error) bool {
	objKey, ok := strings.CutPrefix(full, prefix)
	if !ok {
		*errp = fmt.Errorf("gobdb: malformed primary key %q", full)
		return false
	}
	return yield(objKey)
}
