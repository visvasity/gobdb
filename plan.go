// Copyright (c) 2026 Visvasity LLC

package gobdb

import (
	"fmt"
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
	id    string       // stable index id (the on-disk identity)
	field string       // Go source field name (diagnostic / reflection wiring)
	index []int        // reflect field-index path (StructField.Index)
	kind  fieldKind    // how to encode the field value
	ftype reflect.Type // the field's Go type, for scan F-parameter validation
}

// scopedIndex is a resolved account-scoped index: within each scopeField value,
// objects are ordered by orderField, identified on disk by its stable id (SPEC
// §3.3, §7.6).
type scopedIndex struct {
	id         string // stable index id (the on-disk identity)
	scopeField string
	scopeIndex []int
	scopeKind  fieldKind
	scopeType  reflect.Type
	orderField string
	orderIndex []int
	orderKind  fieldKind
	orderType  reflect.Type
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
// stable name and addressed by name (SPEC §7.9). It is built by New and never
// mutated afterward (SPEC §7.1).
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

// registerType registers t under the stable type id typeID (SPEC §7.1). It fails
// if t is not a struct, typeID is not key-safe, t is already registered, or
// typeID is already used by a different type.
func (s *Store) registerType(t reflect.Type, typeID string) (*typePlan, error) {
	if t.Kind() != reflect.Struct {
		return nil, fmt.Errorf("type %s is not a struct", typeString(t))
	}
	if err := validateID("type", typeID); err != nil {
		return nil, err
	}
	if _, ok := s.plans[t]; ok {
		return nil, fmt.Errorf("type %s is already registered", typeString(t))
	}
	if other, ok := s.byTID[typeID]; ok {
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
	s.plans[t] = tp
	s.byTID[typeID] = tp
	return tp, nil
}

// registeredPlan returns the plan for t, or an error if t was not registered with
// WithType (indexes require an explicit stable type id, SPEC §7.1).
func (s *Store) registeredPlan(t reflect.Type) (*typePlan, error) {
	tp, ok := s.plans[t]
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
// predicate, and 0..N source fields, each indexable per SPEC §5). keep may be nil
// for a full (non-partial) composite index.
func (tp *typePlan) resolveComposite(name string, keep func(reflect.Value) bool, fields []string) (*compositeIndex, error) {
	ci := &compositeIndex{name: name, keep: keep}
	for _, f := range fields {
		sf, kind, err := resolveField(tp.rtype, f)
		if err != nil {
			return nil, err
		}
		ci.fields = append(ci.fields, f)
		ci.indices = append(ci.indices, sf.Index)
		ci.kinds = append(ci.kinds, kind)
		ci.ftypes = append(ci.ftypes, sf.Type)
	}
	return ci, nil
}

// resolveGlobal validates and resolves a global index (stable id, source field).
func (tp *typePlan) resolveGlobal(id, field string) (*globalIndex, error) {
	sf, kind, err := resolveField(tp.rtype, field)
	if err != nil {
		return nil, err
	}
	return &globalIndex{id: id, field: field, index: sf.Index, kind: kind, ftype: sf.Type}, nil
}

// resolveScoped validates and resolves a scoped index (stable id, scope field,
// order field).
func (tp *typePlan) resolveScoped(id, scopeField, orderField string) (*scopedIndex, error) {
	sf, sk, err := resolveField(tp.rtype, scopeField)
	if err != nil {
		return nil, err
	}
	of, ok, err := resolveField(tp.rtype, orderField)
	if err != nil {
		return nil, err
	}
	return &scopedIndex{
		id:         id,
		scopeField: scopeField,
		scopeIndex: sf.Index,
		scopeKind:  sk,
		scopeType:  sf.Type,
		orderField: orderField,
		orderIndex: of.Index,
		orderKind:  ok,
		orderType:  of.Type,
	}, nil
}

// resolveField looks up an exported field of a struct type and classifies its
// type as one of the indexable kinds (SPEC §5). It fails if the field is unknown,
// unexported, or of an unsupported type.
func resolveField(t reflect.Type, name string) (reflect.StructField, fieldKind, error) {
	sf, ok := t.FieldByName(name)
	if !ok {
		return reflect.StructField{}, 0, fmt.Errorf("unknown field %q in %s", name, typeString(t))
	}
	if !sf.IsExported() {
		return reflect.StructField{}, 0, fmt.Errorf("field %q in %s is not exported", name, typeString(t))
	}
	kind, ok := kindOf(sf.Type)
	if !ok {
		return reflect.StructField{}, 0, fmt.Errorf("field %q in %s has unsupported type %s", name, typeString(t), sf.Type)
	}
	return sf, kind, nil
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
