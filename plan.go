// Copyright (c) 2026 Visvasity LLC

package gobdb

import (
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"reflect"
	"time"
)

// fieldKind classifies an indexable field by how its value is encoded (SPEC §5,
// §9.1). It selects the order-preserving encoding used for the field's key
// segment.
type fieldKind int

const (
	kindString fieldKind = iota // string: raw bytes, lexical order
	kindInt                     // signed int/int8/.../int64: biased, 11 chars
	kindUint                    // unsigned uint/uint8/.../uint64: 11 chars
	kindTime                    // time.Time: UnixNano encoded as signed
)

// timeType is the reflect.Type of time.Time, matched by identity so a field of
// that exact type is treated chronologically rather than as an ordinary struct.
var timeType = reflect.TypeFor[time.Time]()

// globalIndex is a resolved global index: one field of T, ordered across all
// objects of the type, identified on disk by its stable id (SPEC §3.3, §7.5).
type globalIndex struct {
	id       string       // stable index id (the on-disk identity)
	field    string       // Go source field name (diagnostic / reflection wiring)
	index    []int        // reflect field-index path (StructField.Index)
	kind     fieldKind    // how to encode the (element) value
	ftype    reflect.Type // the (element) Go type, for scan F-parameter validation
	repeated bool         // true: field is a slice; one entry per deduped element (SPEC §7.10)
}

// scopedIndex is a resolved account-scoped index: within each scopeField value,
// objects are ordered by orderField, identified on disk by its stable id (SPEC
// §3.3, §7.6).
type scopedIndex struct {
	id            string // stable index id (the on-disk identity)
	scopeField    string // MUST be scalar (SPEC §7.10)
	scopeIndex    []int
	scopeKind     fieldKind
	scopeType     reflect.Type
	orderField    string
	orderIndex    []int
	orderKind     fieldKind    // (element) kind of the order field
	orderType     reflect.Type // (element) type of the order field
	orderRepeated bool         // true: order field is a slice (SPEC §7.10)
}

// compositeIndex is a resolved composite index (SPEC §7.9): ordered by the tuple
// of its fields (0..N of them), addressed by its stable name, and optionally
// partial (keep != nil restricts membership). It generalizes the global index
// (one field) and the scoped index (pin the leading field).
type compositeIndex struct {
	name    string
	fields  []string                 // source field names, in order (may be empty)
	indices [][]int                  // reflect field-index paths
	kinds   []fieldKind              // per-field encoding kind
	ftypes  []reflect.Type           // per-field Go type, for prefix-value validation
	keep    func(reflect.Value) bool // nil == full index (no predicate)
}

// typePlan holds everything reflected once for a registered type T: its stable
// on-disk id, its Go name (diagnostic), and the resolved indexes. Global and
// scoped indexes are keyed by stable id and also by source field(s) so scans can
// address them by field name (SPEC §7.5, §7.6); composite indexes are keyed by
// stable name and addressed by name. It is built by New or Register and never
// mutated once its registry is in use: Register extends a clone.
type typePlan struct {
	rtype      reflect.Type
	goType     string // Go fully-qualified name (PkgPath + "." + Name), diagnostic
	tid        string // stable, caller-assigned type id (the on-disk namespace)
	globals    map[string]*globalIndex
	scopeds    map[string]*scopedIndex
	composites map[string]*compositeIndex

	// globalByField resolves a global scan's field name to its index; scopedByPair
	// resolves a scoped scan's (scopeField, orderField) to its index. New enforces
	// that these keys are unique, so a field name names exactly one index.
	globalByField map[string]*globalIndex
	scopedByPair  map[[2]string]*scopedIndex
}

// clone returns a copy of tp that can gain indexes without affecting tp. The
// resolved indexes themselves are never modified after they are built, so the
// copy shares them.
func (tp *typePlan) clone() *typePlan {
	c := *tp
	c.globals = maps.Clone(tp.globals)
	c.scopeds = maps.Clone(tp.scopeds)
	c.composites = maps.Clone(tp.composites)
	c.globalByField = maps.Clone(tp.globalByField)
	c.scopedByPair = maps.Clone(tp.scopedByPair)
	return &c
}

// numIndexes returns the number of indexes registered on the type.
func (tp *typePlan) numIndexes() int {
	return len(tp.globals) + len(tp.scopeds) + len(tp.composites)
}

// hasIndexID reports whether id is already used by any index (global, scoped, or
// composite) — index ids share one namespace within a type.
func (tp *typePlan) hasIndexID(id string) bool {
	if _, ok := tp.globals[id]; ok {
		return true
	}
	if _, ok := tp.scopeds[id]; ok {
		return true
	}
	_, ok := tp.composites[id]
	return ok
}

// addGlobal registers a resolved global index, rejecting a duplicate index id or
// a second global index on the same source field (SPEC §7.1, §7.5).
func (tp *typePlan) addGlobal(gi *globalIndex) error {
	if tp.hasIndexID(gi.id) {
		return fmt.Errorf("duplicate index id %q on type %q", gi.id, tp.tid)
	}
	if _, dup := tp.globalByField[gi.field]; dup {
		return fmt.Errorf("field %q of type %q already has a global index", gi.field, tp.tid)
	}
	tp.globals[gi.id] = gi
	tp.globalByField[gi.field] = gi
	return nil
}

// addScoped registers a resolved scoped index, rejecting a duplicate index id or
// a second scoped index on the same (scopeField, orderField) pair (SPEC §7.1,
// §7.6).
func (tp *typePlan) addScoped(si *scopedIndex) error {
	if tp.hasIndexID(si.id) {
		return fmt.Errorf("duplicate index id %q on type %q", si.id, tp.tid)
	}
	pair := [2]string{si.scopeField, si.orderField}
	if _, dup := tp.scopedByPair[pair]; dup {
		return fmt.Errorf("type %q already has a scoped index on (%s, %s)", tp.tid, si.scopeField, si.orderField)
	}
	tp.scopeds[si.id] = si
	tp.scopedByPair[pair] = si
	return nil
}

// validateID checks that a stable type or index id is key-safe (SPEC §9): a
// non-empty string of [A-Za-z0-9_.-], which excludes the "/" segment separator,
// the "+" value separator, and any binary byte, so ids drop into keys verbatim.
func validateID(kind, id string) error {
	if id == "" {
		return fmt.Errorf("%s id cannot be empty", kind)
	}
	for _, r := range id {
		ok := r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '_' || r == '.' || r == '-'
		if !ok {
			return fmt.Errorf("%s id %q contains invalid character %q (allowed: A-Za-z0-9_.-)", kind, id, r)
		}
	}
	return nil
}

// errNotBuilding reports an option applied to a Store directly rather than
// passed to New or Register. Such a Store's registry may already be in use, so it
// must not be changed in place.
var errNotBuilding = errors.New("options take effect only through New or Register")

// registerType registers t under the stable type id typeID (SPEC §7.1). It fails
// if t is not a struct, typeID is not key-safe, t is already registered, or
// typeID is already used by a different type.
func (s *Store) registerType(t reflect.Type, typeID string) (*typePlan, error) {
	r := s.building
	if r == nil {
		slog.Error("gobdb: type registration applied to a store directly", "keyspace", s.keyspace, "type", typeString(t), "err", errNotBuilding)
		return nil, errNotBuilding
	}
	if t.Kind() != reflect.Struct {
		return nil, fmt.Errorf("type %s is not a struct", typeString(t))
	}
	if err := validateID("type", typeID); err != nil {
		return nil, err
	}
	if _, ok := r.plans[t]; ok {
		return nil, fmt.Errorf("type %s is already registered", typeString(t))
	}
	if other, ok := r.byTID[typeID]; ok {
		return nil, fmt.Errorf("type id %q is already used by %s", typeID, other.goType)
	}
	tp := &typePlan{
		rtype:         t,
		goType:        typeName(t),
		tid:           typeID,
		globals:       make(map[string]*globalIndex),
		scopeds:       make(map[string]*scopedIndex),
		composites:    make(map[string]*compositeIndex),
		globalByField: make(map[string]*globalIndex),
		scopedByPair:  make(map[[2]string]*scopedIndex),
	}
	r.plans[t] = tp
	r.byTID[typeID] = tp
	return tp, nil
}

// registeredPlan returns the plan for t, or an error if t was not registered with
// WithType (indexes require an explicit stable type id, SPEC §7.1).
func (s *Store) registeredPlan(t reflect.Type) (*typePlan, error) {
	if s.building == nil {
		slog.Error("gobdb: index registration applied to a store directly", "keyspace", s.keyspace, "type", typeString(t), "err", errNotBuilding)
		return nil, errNotBuilding
	}
	tp, ok := s.building.plans[t]
	if !ok {
		return nil, fmt.Errorf("type %s must be registered with WithType before indexing it", typeString(t))
	}
	return tp, nil
}

// addComposite registers a resolved composite index, rejecting a duplicate index
// id (the id namespace is shared across all index kinds, SPEC §7.1, §7.9).
func (tp *typePlan) addComposite(ci *compositeIndex) error {
	if tp.hasIndexID(ci.name) {
		return fmt.Errorf("duplicate index id %q on type %q", ci.name, tp.tid)
	}
	tp.composites[ci.name] = ci
	return nil
}

// resolveComposite validates and resolves a composite index (stable name, keep
// predicate, and 0..N source fields, each a scalar indexable type per SPEC §5).
// keep may be nil for a full (non-partial) composite index. A composite index may
// NOT use a slice field, []byte included (SPEC §7.10); use WithSliceField for
// a multi-value index.
func (tp *typePlan) resolveComposite(name string, keep func(reflect.Value) bool, fields []string) (*compositeIndex, error) {
	ci := &compositeIndex{name: name, keep: keep}
	for _, f := range fields {
		sf, err := lookupField(tp.rtype, f)
		if err != nil {
			return nil, err
		}
		if sf.Type.Kind() == reflect.Slice {
			return nil, fmt.Errorf("composite index %q cannot use slice field %q (use WithSliceField for a multi-value index)", name, f)
		}
		kind, ok := kindOf(sf.Type)
		if !ok {
			return nil, fmt.Errorf("field %q in %s has unsupported type %s", f, typeString(tp.rtype), sf.Type)
		}
		ci.fields = append(ci.fields, f)
		ci.indices = append(ci.indices, sf.Index)
		ci.kinds = append(ci.kinds, kind)
		ci.ftypes = append(ci.ftypes, sf.Type)
	}
	return ci, nil
}

// resolveGlobal validates and resolves a global index (stable id, source field).
// slice selects the multi-value variant: slice==true requires field to be a slice
// (WithSliceField, SPEC §7.10), slice==false requires it to be scalar
// (WithField).
func (tp *typePlan) resolveGlobal(id, field string, slice bool) (*globalIndex, error) {
	sf, kind, repeated, err := resolveField(tp.rtype, field, slice)
	if err != nil {
		return nil, err
	}
	return &globalIndex{id: id, field: field, index: sf.Index, kind: kind, ftype: effectiveType(sf, repeated), repeated: repeated}, nil
}

// resolveScoped validates and resolves a scoped index (stable id, scope field,
// order field). The scope field MUST always be scalar (a slice scope would place
// one object in several scopes). orderSlice selects the multi-value variant for the
// order field: orderSlice==true requires it to be a slice (WithScopedSliceField),
// orderSlice==false requires it to be scalar (WithScopedField) (SPEC §7.10).
func (tp *typePlan) resolveScoped(id, scopeField, orderField string, orderSlice bool) (*scopedIndex, error) {
	ssf, err := lookupField(tp.rtype, scopeField)
	if err != nil {
		return nil, err
	}
	if ssf.Type.Kind() == reflect.Slice {
		return nil, fmt.Errorf("scope field %q of type %q cannot be a slice", scopeField, tp.tid)
	}
	sk, skOK := kindOf(ssf.Type)
	if !skOK {
		return nil, fmt.Errorf("field %q in %s has unsupported type %s", scopeField, typeString(tp.rtype), ssf.Type)
	}
	of, ok, orep, err := resolveField(tp.rtype, orderField, orderSlice)
	if err != nil {
		return nil, err
	}
	return &scopedIndex{
		id:            id,
		scopeField:    scopeField,
		scopeIndex:    ssf.Index,
		scopeKind:     sk,
		scopeType:     ssf.Type,
		orderField:    orderField,
		orderIndex:    of.Index,
		orderKind:     ok,
		orderType:     effectiveType(of, orep),
		orderRepeated: orep,
	}, nil
}

// lookupField finds an exported field of a struct type by name, without
// classifying its type. It fails if the field is unknown or unexported.
func lookupField(t reflect.Type, name string) (reflect.StructField, error) {
	sf, ok := t.FieldByName(name)
	if !ok {
		return sf, fmt.Errorf("unknown field %q in %s", name, typeString(t))
	}
	if !sf.IsExported() {
		return sf, fmt.Errorf("field %q in %s is not exported", name, typeString(t))
	}
	return sf, nil
}

// resolveField looks up an exported field and classifies it for an index whose
// multi-value-ness is fixed by the registration method: wantSlice is true for the
// slice methods (WithSliceField/WithScopedSliceField) and false for the
// scalar methods. A scalar field is valid only when wantSlice is false (kind set,
// repeated false); a slice field is valid only when wantSlice is true (kind set to
// the element kind, repeated true). A mismatch is a clear error steering to the
// right method.
//
// A []byte/[]uint8 field is treated like any other slice when wantSlice is true (a
// per-byte multi-value index, element kind uint). Under a scalar method it is
// rejected: Go cannot tell []byte from a per-byte slice, and a per-byte scalar is
// not a value — declare the field string to index the bytes as one value, or use a
// slice method for the per-byte index (SPEC §5, §7.10).
func resolveField(t reflect.Type, name string, wantSlice bool) (sf reflect.StructField, kind fieldKind, repeated bool, err error) {
	sf, err = lookupField(t, name)
	if err != nil {
		return sf, 0, false, err
	}
	if sf.Type.Kind() == reflect.Slice {
		if !wantSlice {
			if sf.Type.Elem().Kind() == reflect.Uint8 {
				return sf, 0, false, fmt.Errorf("field %q in %s is []byte/[]uint8, which is not a scalar value (declare it string to index the bytes as one value, or use WithSliceField/WithScopedSliceField for a per-byte multi-value index)", name, typeString(t))
			}
			return sf, 0, false, fmt.Errorf("field %q in %s is a slice; use WithSliceField/WithScopedSliceField for a multi-value index", name, typeString(t))
		}
		ek, ok := kindOf(sf.Type.Elem())
		if !ok {
			return sf, 0, false, fmt.Errorf("field %q in %s has unsupported slice element type %s", name, typeString(t), sf.Type.Elem())
		}
		return sf, ek, true, nil
	}
	if wantSlice {
		return sf, 0, false, fmt.Errorf("field %q in %s is not a slice; use WithField/WithScopedField for a scalar index", name, typeString(t))
	}
	k, ok := kindOf(sf.Type)
	if !ok {
		return sf, 0, false, fmt.Errorf("field %q in %s has unsupported type %s", name, typeString(t), sf.Type)
	}
	return sf, k, false, nil
}

// effectiveType is the scan/validation type for a field: its element type if it
// is a slice, else the field type itself.
func effectiveType(sf reflect.StructField, repeated bool) reflect.Type {
	if repeated {
		return sf.Type.Elem()
	}
	return sf.Type
}

// encodeSliceField encodes each element of the slice field at index, returning the
// order-preserving encodings deduplicated (set semantics, so repeated elements and
// elements that encode equally collapse to one entry). An empty/nil slice yields
// no encodings (the object is absent from the index).
func encodeSliceField(v reflect.Value, index []int, elemKind fieldKind) []string {
	fv := v.FieldByIndex(index)
	n := fv.Len()
	if n == 0 {
		return nil
	}
	seen := make(map[string]struct{}, n)
	out := make([]string, 0, n)
	for i := 0; i < n; i++ {
		e := encodeReflect(elemKind, fv.Index(i))
		if _, dup := seen[e]; dup {
			continue
		}
		seen[e] = struct{}{}
		out = append(out, e)
	}
	return out
}

// kindOf classifies a field type as one of the indexable kinds, reporting false
// for any type not listed in SPEC §5. time.Time is matched before the generic
// struct case because it is itself a struct.
func kindOf(t reflect.Type) (fieldKind, bool) {
	if t == timeType {
		return kindTime, true
	}
	switch t.Kind() {
	case reflect.String:
		return kindString, true
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return kindInt, true
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		return kindUint, true
	}
	return 0, false
}

// encodeFieldValue reads the field at index from struct value v and returns its
// order-preserving encoding for the given kind (SPEC §9.1). v must be a value of
// the plan's type (a struct, not a pointer).
func encodeFieldValue(v reflect.Value, index []int, kind fieldKind) string {
	return encodeReflect(kind, v.FieldByIndex(index))
}

// encodeReflect returns the order-preserving encoding of a standalone value fv,
// interpreted per kind (SPEC §9.1). It underlies both field extraction and scan
// bound encoding; fv's dynamic type must be compatible with kind (guaranteed by
// the caller: registered field kinds, or an F-parameter validated against the
// index's field type).
func encodeReflect(kind fieldKind, fv reflect.Value) string {
	switch kind {
	case kindString:
		return encodeString(fv.String())
	case kindInt:
		return encodeInt64(fv.Int())
	case kindUint:
		return encodeUint64(fv.Uint())
	case kindTime:
		return encodeInt64(fv.Interface().(time.Time).UnixNano())
	}
	panic(fmt.Sprintf("gobdb: unknown field kind %d", kind))
}

// typeString names a type for diagnostics, falling back to a readable form for
// unnamed types (whose PkgPath and Name are empty).
func typeString(t reflect.Type) string {
	if t.Name() == "" {
		return t.String()
	}
	return typeName(t)
}
