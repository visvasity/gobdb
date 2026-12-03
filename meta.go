// Copyright (c) 2026 Visvasity LLC

package gobdb

import (
	"context"
	"fmt"
	"slices"
	"sort"
	"strings"

	"github.com/visvasity/kv"
	"github.com/visvasity/kv/kvutil"
)

// encodingClass maps a field kind to the descriptor's encoding-class string
// (SPEC §7.7). It is deliberately width-independent: every signed width is "int"
// and every unsigned width is "uint", so a pure width promotion (int32 -> int64)
// is not reported as a change and needs no reindex.
func encodingClass(k fieldKind) string {
	switch k {
	case kindString:
		return "string"
	case kindInt:
		return "int"
	case kindUint:
		return "uint"
	case kindTime:
		return "time"
	}
	panic(fmt.Sprintf("gobdb: unknown field kind %d", k))
}

// sameEncoding reports whether two descriptors of the same index id encode
// identically — same scoped-ness and same encoding class(es). It deliberately
// ignores the source field names, so renaming a source field (same value, same
// encoding) is not reported as a change and needs no reindex (SPEC §7.7).
func sameEncoding(a, b IndexDesc) bool {
	if a.Composite != b.Composite {
		return false
	}
	if a.Composite {
		// Field-name changes are diagnostic; a change of arity, encoding class, or
		// filtered-ness is a rebuild. A predicate *logic* change is not visible here
		// (SPEC §7.9) — bump a field or use a manual Reindex.
		return a.Filtered == b.Filtered && slices.Equal(a.FieldTypes, b.FieldTypes)
	}
	return a.Scoped == b.Scoped && a.ScopeType == b.ScopeType &&
		a.OrderType == b.OrderType && a.OrderRepeated == b.OrderRepeated
}

// descTypes renders an index's encoding class(es) for a human-readable detail.
func descTypes(d IndexDesc) string {
	switch {
	case d.Composite:
		s := "(" + strings.Join(d.FieldTypes, ",") + ")"
		if d.Filtered {
			s += " partial"
		}
		return s
	case d.Scoped:
		return d.ScopeType + "/" + orderTypeStr(d)
	default:
		return orderTypeStr(d)
	}
}

// orderTypeStr renders the order/global field's encoding class, marking a slice.
func orderTypeStr(d IndexDesc) string {
	if d.OrderRepeated {
		return "[]" + d.OrderType
	}
	return d.OrderType
}

// buildDescriptor builds the canonical IndexDescriptor for a registered type from
// its plan (SPEC §7.7). Indexes are sorted by stable index id so the descriptor
// is deterministic regardless of registration order. Source field names are
// recorded as non-authoritative diagnostics.
func (s *Store) buildDescriptor(tp *typePlan) *IndexDescriptor {
	descs := make([]IndexDesc, 0, len(tp.globals)+len(tp.scopeds))
	for _, gi := range tp.globals {
		descs = append(descs, IndexDesc{
			Index:         gi.id,
			OrderField:    gi.field,
			OrderType:     encodingClass(gi.kind),
			OrderRepeated: gi.repeated,
		})
	}
	for _, si := range tp.scopeds {
		descs = append(descs, IndexDesc{
			Index:         si.id,
			Scoped:        true,
			ScopeField:    si.scopeField,
			ScopeType:     encodingClass(si.scopeKind),
			OrderField:    si.orderField,
			OrderType:     encodingClass(si.orderKind),
			OrderRepeated: si.orderRepeated,
		})
	}
	for _, ci := range tp.composites {
		fieldTypes := make([]string, len(ci.kinds))
		for i, k := range ci.kinds {
			fieldTypes[i] = encodingClass(k)
		}
		descs = append(descs, IndexDesc{
			Index:      ci.name,
			Composite:  true,
			Fields:     slices.Clone(ci.fields),
			FieldTypes: fieldTypes,
			Filtered:   ci.keep != nil,
		})
	}
	sort.Slice(descs, func(i, j int) bool { return descs[i].Index < descs[j].Index })
	return &IndexDescriptor{Version: descriptorVersion, TypeID: tp.tid, GoType: tp.goType, Indexes: descs}
}

// SyncIndexes writes the current registered indexes of the type identified by
// typeID (the stable type id reported in IndexChange.TypeID) as its new baseline
// descriptor (SPEC §7.7). It manages its own transaction. The application calls
// it once that type's definitions are accepted: on first run, or after
// reconciling its data with Reindex. Accepting a baseline is per-type and pairs
// with Reindex; do not sync a type whose data you have not reconciled. typeID MUST
// name a registered type.
func SyncIndexes(ctx context.Context, s *Store, db kv.Database, typeID string) error {
	tp := s.planByTypeID(typeID)
	if tp == nil {
		return fmt.Errorf("gobdb: SyncIndexes: unknown type id %q", typeID)
	}
	return kvutil.WithReadWriter(ctx, db, func(ctx context.Context, rw kv.ReadWriter) error {
		return s.syncOne(ctx, rw, tp)
	})
}

// planByTypeID returns the plan with the given stable type id, or nil if no such
// type is registered. Like planFor it freezes the Store first; it is how
// SyncIndexes and Reindex resolve their type.
func (s *Store) planByTypeID(typeID string) *typePlan {
	s.freeze()
	return s.byTID[typeID]
}

// syncOne writes one type's baseline descriptor.
func (s *Store) syncOne(ctx context.Context, rw kv.ReadWriter, tp *typePlan) error {
	if err := s.putDescriptor(ctx, rw, tp.tid, s.buildDescriptor(tp)); err != nil {
		return fmt.Errorf("gobdb: sync descriptor for type id %q: %w", tp.tid, err)
	}
	return nil
}

// CheckIndexes compares the persisted descriptors against the currently
// registered indexes and returns the differences, most naturally read as the
// work an upgrade must do before the new definitions are safe (SPEC §7.7). It is
// read-only: nothing is written, even for a type seen for the first time. The
// result is empty when everything is in sync, and is sorted deterministically.
func CheckIndexes(ctx context.Context, s *Store, db kv.Database) ([]IndexChange, error) {
	// The report compares against the whole registry, so the registry must be
	// final: a type registered afterwards would have been reported as removed.
	s.freeze()
	stored, err := s.readDescriptors(ctx, db)
	if err != nil {
		return nil, err
	}

	var changes []IndexChange
	registered := make(map[string]bool, len(s.plans))
	for _, tp := range s.plans {
		registered[tp.tid] = true
		changes = append(changes, diffDescriptors(tp.tid, stored[tp.tid], s.buildDescriptor(tp))...)
	}
	// Descriptors whose whole type is no longer registered: every index removed.
	for tid, st := range stored {
		if registered[tid] {
			continue
		}
		for _, d := range st.Indexes {
			changes = append(changes, IndexChange{
				TypeID: tid,
				Kind:   IndexRemoved,
				Index:  d.Index,
				Detail: "type no longer registered",
			})
		}
	}

	sort.Slice(changes, func(i, j int) bool {
		if changes[i].TypeID != changes[j].TypeID {
			return changes[i].TypeID < changes[j].TypeID
		}
		if changes[i].Index != changes[j].Index {
			return changes[i].Index < changes[j].Index
		}
		return changes[i].Kind < changes[j].Kind
	})
	return changes, nil
}

// readDescriptors reads every persisted descriptor under the meta prefix, keyed
// by stable type id. AscendGob reuses its value, so each descriptor (and its
// Indexes slice) is copied out.
func (s *Store) readDescriptors(ctx context.Context, db kv.Database) (map[string]*IndexDescriptor, error) {
	out := map[string]*IndexDescriptor{}
	metaPrefix := s.keyspace + classMeta
	err := kvutil.WithReader(ctx, db, func(ctx context.Context, r kv.Reader) error {
		var serr error
		beg, end := kvutil.PrefixRange(metaPrefix)
		for k, d := range kvutil.AscendGob[IndexDescriptor](ctx, r, beg, end, &serr) {
			tid := strings.TrimPrefix(k, metaPrefix)
			cp := *d
			cp.Indexes = slices.Clone(d.Indexes)
			out[tid] = &cp
		}
		return serr
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// diffDescriptors computes the changes between a stored descriptor (nil if the
// type has none yet) and the freshly-built registered descriptor for one type
// (SPEC §7.7). Indexes match by stable id; a matched pair whose encoding class
// differs is IndexChanged (a source-field rename alone is not a change).
func diffDescriptors(typeID string, stored, reg *IndexDescriptor) []IndexChange {
	var changes []IndexChange
	if stored == nil {
		for _, d := range reg.Indexes {
			changes = append(changes, IndexChange{
				TypeID: typeID,
				Kind:   IndexAdded,
				Index:  d.Index,
				Detail: "no stored descriptor; index is new",
			})
		}
		return changes
	}

	storedByID := make(map[string]IndexDesc, len(stored.Indexes))
	for _, d := range stored.Indexes {
		storedByID[d.Index] = d
	}
	regByID := make(map[string]IndexDesc, len(reg.Indexes))
	for _, d := range reg.Indexes {
		regByID[d.Index] = d
		sd, ok := storedByID[d.Index]
		switch {
		case !ok:
			changes = append(changes, IndexChange{TypeID: typeID, Kind: IndexAdded, Index: d.Index, Detail: "index added"})
		case !sameEncoding(sd, d):
			changes = append(changes, IndexChange{
				TypeID: typeID,
				Kind:   IndexChanged,
				Index:  d.Index,
				Detail: fmt.Sprintf("encoding class changed: stored %s, now %s", descTypes(sd), descTypes(d)),
			})
		}
	}
	for _, d := range stored.Indexes {
		if _, ok := regByID[d.Index]; !ok {
			changes = append(changes, IndexChange{TypeID: typeID, Kind: IndexRemoved, Index: d.Index, Detail: "index no longer registered"})
		}
	}
	return changes
}
