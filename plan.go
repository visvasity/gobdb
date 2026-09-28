// Copyright (c) 2026 Visvasity LLC

package kvgobs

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
// objects of the type (SPEC §3.3, §7.5).
type globalIndex struct {
	field string       // field name as registered
	index []int        // reflect field-index path (StructField.Index)
	kind  fieldKind    // how to encode the field value
	ftype reflect.Type // the field's Go type, for scan F-parameter validation
}

// scopedIndex is a resolved account-scoped index: within each scopeField value,
// objects are ordered by orderField (SPEC §3.3, §7.6).
type scopedIndex struct {
	name       string // identity "scopeField~orderField"
	scopeField string
	scopeIndex []int
	scopeKind  fieldKind
	scopeType  reflect.Type
	orderField string
	orderIndex []int
	orderKind  fieldKind
	orderType  reflect.Type
}

// typePlan holds everything reflected once for a registered type T: its identity
// and the resolved global and scoped indexes. It is built by New and never
// mutated afterward (SPEC §7.1).
type typePlan struct {
	rtype    reflect.Type
	typeName string // fully-qualified name (PkgPath + "." + Name)
	tid      string // encoded, "/"-free key segment (SPEC §9.2)
	globals  map[string]*globalIndex
	scopeds  map[string]*scopedIndex
}

// planFor returns the plan for t, creating an empty one on first use. It fails if
// t is not a struct type (SPEC §7.1).
func (s *Store) planFor(t reflect.Type) (*typePlan, error) {
	if t.Kind() != reflect.Struct {
		return nil, fmt.Errorf("type %s is not a struct", typeString(t))
	}
	if tp, ok := s.plans[t]; ok {
		return tp, nil
	}
	tp := &typePlan{
		rtype:    t,
		typeName: typeName(t),
		tid:      encodeTypeID(t),
		globals:  make(map[string]*globalIndex),
		scopeds:  make(map[string]*scopedIndex),
	}
	s.plans[t] = tp
	return tp, nil
}

// resolveGlobal validates and resolves a global index field of the plan's type.
func (tp *typePlan) resolveGlobal(field string) (*globalIndex, error) {
	sf, kind, err := resolveField(tp.rtype, field)
	if err != nil {
		return nil, err
	}
	return &globalIndex{field: field, index: sf.Index, kind: kind, ftype: sf.Type}, nil
}

// resolveScoped validates and resolves a scoped index (scopeField, orderField)
// of the plan's type.
func (tp *typePlan) resolveScoped(scopeField, orderField string) (*scopedIndex, error) {
	sf, sk, err := resolveField(tp.rtype, scopeField)
	if err != nil {
		return nil, err
	}
	of, ok, err := resolveField(tp.rtype, orderField)
	if err != nil {
		return nil, err
	}
	return &scopedIndex{
		name:       scopeField + "~" + orderField,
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
	panic(fmt.Sprintf("kvgobs: unknown field kind %d", kind))
}

// typeString names a type for diagnostics, falling back to a readable form for
// unnamed types (whose PkgPath and Name are empty).
func typeString(t reflect.Type) string {
	if t.Name() == "" {
		return t.String()
	}
	return typeName(t)
}
