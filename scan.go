// Copyright (c) 2026 Visvasity LLC

package kvgobs

import (
	"context"
	"fmt"
	"io"
	"iter"
	"reflect"

	"github.com/visvasity/kv"
	"github.com/visvasity/kv/kvutil"
)

// All scans return object keys (SPEC §7.5): the index entry already holds the
// key in its value, so a scan is a single contiguous range read that never
// touches the objects. Callers materialize with Get under the scan's reader for
// a consistent view (SPEC §6 item 4). Scans address an index by its source field
// name(s); the store resolves that to the index (whose on-disk identity is a
// stable id). New guarantees a field name resolves to at most one index (§7.1).

// readKey drains an index-entry value into the object key it holds.
func readKey(vr io.Reader) (string, error) {
	b, err := io.ReadAll(vr)
	if err != nil {
		return "", err
	}
	return string(b), nil
}

// globalIndexForField resolves the global index whose source field is field on
// type t, and checks the scan's element type F matches that field's Go type. It
// reports ErrUnknownIndex (into errp) when the type is unregistered, no global
// index is on field, or F mismatches (SPEC §7.5).
func (s *Store) globalIndexForField(t reflect.Type, field string, ftype reflect.Type, errp *error) (tid string, gi *globalIndex, ok bool) {
	tp := s.plans[t]
	if tp == nil {
		*errp = fmt.Errorf("%w: type %s is not registered", ErrUnknownIndex, typeString(t))
		return "", nil, false
	}
	gi = tp.globalByField[field]
	if gi == nil {
		*errp = fmt.Errorf("%w: no global index on field %q of type %q", ErrUnknownIndex, field, tp.tid)
		return "", nil, false
	}
	if ftype != gi.ftype {
		*errp = fmt.Errorf("%w: global index on %q of type %q is %s, not %s", ErrUnknownIndex, field, tp.tid, gi.ftype, ftype)
		return "", nil, false
	}
	return tp.tid, gi, true
}

// scopedIndexForPair resolves the scoped index whose (scopeField, orderField) is
// (scopeField, orderField) on type t, and checks the scan's scope type S and
// element type F match those fields' Go types. It reports ErrUnknownIndex (into
// errp) when the type is unregistered, no scoped index is on that pair, or S/F
// mismatch (SPEC §7.6).
func (s *Store) scopedIndexForPair(t reflect.Type, scopeField, orderField string, stype, ftype reflect.Type, errp *error) (tid string, si *scopedIndex, ok bool) {
	tp := s.plans[t]
	if tp == nil {
		*errp = fmt.Errorf("%w: type %s is not registered", ErrUnknownIndex, typeString(t))
		return "", nil, false
	}
	si = tp.scopedByPair[[2]string{scopeField, orderField}]
	if si == nil {
		*errp = fmt.Errorf("%w: no scoped index on (%s, %s) of type %q", ErrUnknownIndex, scopeField, orderField, tp.tid)
		return "", nil, false
	}
	if stype != si.scopeType {
		*errp = fmt.Errorf("%w: scope field %q of type %q is %s, not %s", ErrUnknownIndex, scopeField, tp.tid, si.scopeType, stype)
		return "", nil, false
	}
	if ftype != si.orderType {
		*errp = fmt.Errorf("%w: order field %q of type %q is %s, not %s", ErrUnknownIndex, orderField, tp.tid, si.orderType, ftype)
		return "", nil, false
	}
	return tp.tid, si, true
}

// AscendByField yields the keys of objects of type T in ascending order of the
// global index on field, over the half-open value range [beg, end); a nil bound
// is unbounded. On an unregistered index or an F-type mismatch it yields nothing
// and sets *errp to ErrUnknownIndex (SPEC §7.5).
func AscendByField[T any, F any](ctx context.Context, s *Store, r kv.Reader, field string, beg, end *F, errp *error) iter.Seq[string] {
	return func(yield func(string) bool) {
		tid, gi, ok := s.globalIndexForField(reflect.TypeFor[T](), field, reflect.TypeFor[F](), errp)
		if !ok {
			return
		}
		bkey, ekey := globalRange(s, tid, gi, beg, end)
		yieldKeys(r.Ascend(ctx, bkey, ekey, errp), yield, errp)
	}
}

// DescendByField is the descending counterpart of AscendByField over the same
// value interval [beg, end) (equivalently (end, beg] read high-to-low); beg is
// the inclusive low bound and end the exclusive high bound for both (SPEC §7.5).
func DescendByField[T any, F any](ctx context.Context, s *Store, r kv.Reader, field string, beg, end *F, errp *error) iter.Seq[string] {
	return func(yield func(string) bool) {
		tid, gi, ok := s.globalIndexForField(reflect.TypeFor[T](), field, reflect.TypeFor[F](), errp)
		if !ok {
			return
		}
		bkey, ekey := globalRange(s, tid, gi, beg, end)
		yieldKeys(r.Descend(ctx, bkey, ekey, errp), yield, errp)
	}
}

// ListByField yields the keys of objects whose field equals value — a non-unique
// point lookup, the degenerate single-value range (SPEC §7.5). Keys are ordered
// by object key.
func ListByField[T any, F any](ctx context.Context, s *Store, r kv.Reader, field string, value F, errp *error) iter.Seq[string] {
	return func(yield func(string) bool) {
		tid, gi, ok := s.globalIndexForField(reflect.TypeFor[T](), field, reflect.TypeFor[F](), errp)
		if !ok {
			return
		}
		// Exact match: every such entry shares the prefix <index-prefix><enc>+.
		enc := encodeReflect(gi.kind, reflect.ValueOf(value))
		bkey, ekey := kvutil.PrefixRange(s.globalIndexPrefix(tid, gi.id) + enc + sep)
		yieldKeys(r.Ascend(ctx, bkey, ekey, errp), yield, errp)
	}
}

// AscendByScopedField yields the keys of objects of type T within a single scope
// value, in ascending order of orderField over the half-open value range
// [beg, end); a nil bound is unbounded. Because the range is confined to the
// scope's sub-range, it never reads another scope's entries — the tenancy
// isolation property (SPEC §7.6). On an unregistered index or an S/F-type
// mismatch it yields nothing and sets *errp to ErrUnknownIndex.
func AscendByScopedField[T any, S any, F any](ctx context.Context, s *Store, r kv.Reader, scopeField, orderField string, scope S, beg, end *F, errp *error) iter.Seq[string] {
	return func(yield func(string) bool) {
		tid, si, ok := s.scopedIndexForPair(reflect.TypeFor[T](), scopeField, orderField, reflect.TypeFor[S](), reflect.TypeFor[F](), errp)
		if !ok {
			return
		}
		base := s.scopedScopePrefix(tid, si.id, encodeReflect(si.scopeKind, reflect.ValueOf(scope)))
		bkey, ekey := scopedRange(base, si, beg, end)
		yieldKeys(r.Ascend(ctx, bkey, ekey, errp), yield, errp)
	}
}

// DescendByScopedField is the descending counterpart of AscendByScopedField over
// the same in-scope value interval [beg, end), reversed (SPEC §7.6).
func DescendByScopedField[T any, S any, F any](ctx context.Context, s *Store, r kv.Reader, scopeField, orderField string, scope S, beg, end *F, errp *error) iter.Seq[string] {
	return func(yield func(string) bool) {
		tid, si, ok := s.scopedIndexForPair(reflect.TypeFor[T](), scopeField, orderField, reflect.TypeFor[S](), reflect.TypeFor[F](), errp)
		if !ok {
			return
		}
		base := s.scopedScopePrefix(tid, si.id, encodeReflect(si.scopeKind, reflect.ValueOf(scope)))
		bkey, ekey := scopedRange(base, si, beg, end)
		yieldKeys(r.Descend(ctx, bkey, ekey, errp), yield, errp)
	}
}

// ListByScopedField yields the keys of objects within scope whose orderField
// equals value — a non-unique point lookup confined to one scope (SPEC §7.6).
// Keys are ordered by object key.
func ListByScopedField[T any, S any, F any](ctx context.Context, s *Store, r kv.Reader, scopeField, orderField string, scope S, value F, errp *error) iter.Seq[string] {
	return func(yield func(string) bool) {
		tid, si, ok := s.scopedIndexForPair(reflect.TypeFor[T](), scopeField, orderField, reflect.TypeFor[S](), reflect.TypeFor[F](), errp)
		if !ok {
			return
		}
		base := s.scopedScopePrefix(tid, si.id, encodeReflect(si.scopeKind, reflect.ValueOf(scope)))
		enc := encodeReflect(si.orderKind, reflect.ValueOf(value))
		bkey, ekey := kvutil.PrefixRange(base + enc + sep)
		yieldKeys(r.Ascend(ctx, bkey, ekey, errp), yield, errp)
	}
}

// globalRange maps a [beg, end) value range to the kv key range over the index's
// entries (SPEC §4, §7.5). A nil bound falls back to the index's full prefix
// range. Because the encoding is order-preserving and the '+' separator sorts
// below the base64 alphabet, beg (inclusive) is prefix+enc(beg) and end
// (exclusive) is prefix+enc(end): an object with value==end sorts after
// prefix+enc(end) (it appends "+<key>") and is therefore excluded, while one with
// value==beg sorts at or after prefix+enc(beg) and is included.
func globalRange[F any](s *Store, tid string, gi *globalIndex, beg, end *F) (bkey, ekey string) {
	prefix := s.globalIndexPrefix(tid, gi.id)
	bkey, ekey = kvutil.PrefixRange(prefix)
	if beg != nil {
		bkey = prefix + encodeReflect(gi.kind, reflect.ValueOf(*beg))
	}
	if end != nil {
		ekey = prefix + encodeReflect(gi.kind, reflect.ValueOf(*end))
	}
	return bkey, ekey
}

// scopedRange maps an in-scope [beg, end) order-value range to the kv key range,
// starting from base (the scope's prefix, already ending in the separator). A nil
// bound falls back to base's full prefix range, so the scan stays within the
// scope. The inclusive-beg / exclusive-end argument is the same as globalRange.
func scopedRange[F any](base string, si *scopedIndex, beg, end *F) (bkey, ekey string) {
	bkey, ekey = kvutil.PrefixRange(base)
	if beg != nil {
		bkey = base + encodeReflect(si.orderKind, reflect.ValueOf(*beg))
	}
	if end != nil {
		ekey = base + encodeReflect(si.orderKind, reflect.ValueOf(*end))
	}
	return bkey, ekey
}

// yieldKeys drives an index-entry range: it reads each entry's value (the object
// key) and hands it to yield, stopping on a read error (reported via errp) or
// when the caller stops. The underlying range (already bound to the caller's
// context) reports kv errors through errp (matching kvutil.AscendGob).
func yieldKeys(seq iter.Seq2[string, io.Reader], yield func(string) bool, errp *error) {
	for _, vr := range seq {
		key, err := readKey(vr)
		if err != nil {
			*errp = err
			return
		}
		if !yield(key) {
			return
		}
	}
}
