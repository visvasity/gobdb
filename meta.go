// Copyright (c) 2026 Visvasity LLC

package kvgobs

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
	panic(fmt.Sprintf("kvgobs: unknown field kind %d", k))
}

// indexIdentity is the stable identity of one index within its type: the order
// field name for a global index, or "scope~order" for a scoped index (SPEC §8,
// IndexChange.Index). Because a scoped identity always contains "~" and a field
// name never can, identities are unique across a type's indexes.
func indexIdentity(d IndexDesc) string {
	if d.Scoped {
		return d.ScopeField + "~" + d.OrderField
	}
	return d.OrderField
}

// descTypes renders an index's encoding class(es) for a human-readable detail.
func descTypes(d IndexDesc) string {
	if d.Scoped {
		return d.ScopeType + "~" + d.OrderType
	}
	return d.OrderType
}

// buildDescriptor builds the canonical IndexDescriptor for a registered type from
// its plan (SPEC §7.7). Indexes are sorted by identity so the descriptor is
// deterministic regardless of registration order.
func (s *Store) buildDescriptor(tp *typePlan) *IndexDescriptor {
	descs := make([]IndexDesc, 0, len(tp.globals)+len(tp.scopeds))
	for _, gi := range tp.globals {
		descs = append(descs, IndexDesc{
			OrderField: gi.field,
			OrderType:  encodingClass(gi.kind),
		})
	}
	for _, si := range tp.scopeds {
		descs = append(descs, IndexDesc{
			Scoped:     true,
			ScopeField: si.scopeField,
			ScopeType:  encodingClass(si.scopeKind),
			OrderField: si.orderField,
			OrderType:  encodingClass(si.orderKind),
		})
	}
	sort.Slice(descs, func(i, j int) bool { return indexIdentity(descs[i]) < indexIdentity(descs[j]) })
	return &IndexDescriptor{Version: descriptorVersion, TypeID: tp.typeName, Indexes: descs}
}

// SyncIndexes writes the current registered indexes of the type identified by
// typeID (the fully-qualified name reported in IndexChange.TypeID) as its new
// baseline descriptor (SPEC §7.7). It manages its own transaction. The
// application calls it once that type's definitions are accepted: on first run,
// or after reconciling its data with Reindex. Accepting a baseline is per-type
// and pairs with Reindex; do not sync a type whose data you have not reconciled.
// typeID MUST name a registered type.
func SyncIndexes(ctx context.Context, s *Store, db kv.Database, typeID string) error {
	tp := s.planByTypeID(typeID)
	if tp == nil {
		return fmt.Errorf("kvgobs: SyncIndexes: unknown type %q", typeID)
	}
	return kvutil.WithReadWriter(ctx, db, func(ctx context.Context, rw kv.ReadWriter) error {
		return s.syncOne(ctx, rw, tp)
	})
}

// planByTypeID returns the plan whose fully-qualified type name equals typeID
// (the value carried in IndexChange.TypeID), or nil if no such type is
// registered.
func (s *Store) planByTypeID(typeID string) *typePlan {
	for _, tp := range s.plans {
		if tp.typeName == typeID {
			return tp
		}
	}
	return nil
}

// SyncIndexesAll writes the baseline descriptor for every registered type in one
// transaction, the whole-store convenience (SPEC §7.7). Prefer per-type
// SyncIndexes when only some types have been reconciled, so an un-reconciled
// type is not wrongly recorded as in sync.
func SyncIndexesAll(ctx context.Context, s *Store, db kv.Database) error {
	return kvutil.WithReadWriter(ctx, db, func(ctx context.Context, rw kv.ReadWriter) error {
		for _, tp := range s.plans {
			if err := s.syncOne(ctx, rw, tp); err != nil {
				return err
			}
		}
		return nil
	})
}

// syncOne writes one type's baseline descriptor.
func (s *Store) syncOne(ctx context.Context, rw kv.ReadWriter, tp *typePlan) error {
	if err := s.putDescriptor(ctx, rw, tp.tid, s.buildDescriptor(tp)); err != nil {
		return fmt.Errorf("kvgobs: sync descriptor for %s: %w", tp.typeName, err)
	}
	return nil
}

// CheckIndexes compares the persisted descriptors against the currently
// registered indexes and returns the differences, most naturally read as the
// work an upgrade must do before the new definitions are safe (SPEC §7.7). It is
// read-only: nothing is written, even for a type seen for the first time. The
// result is empty when everything is in sync, and is sorted deterministically.
func CheckIndexes(ctx context.Context, s *Store, db kv.Database) ([]IndexChange, error) {
	stored, err := s.readDescriptors(ctx, db)
	if err != nil {
		return nil, err
	}

	var changes []IndexChange
	registered := make(map[string]bool, len(s.plans))
	for _, tp := range s.plans {
		registered[tp.tid] = true
		changes = append(changes, diffDescriptors(tp.typeName, stored[tp.tid], s.buildDescriptor(tp))...)
	}
	// Descriptors whose whole type is no longer registered: every index removed.
	for tid, st := range stored {
		if registered[tid] {
			continue
		}
		for _, d := range st.Indexes {
			changes = append(changes, IndexChange{
				TypeID: st.TypeID,
				Kind:   IndexRemoved,
				Index:  indexIdentity(d),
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
// by encoded type id. AscendGob reuses its value, so each descriptor (and its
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
// (SPEC §7.7). A same-identity index whose descriptor differs (only its encoding
// class can) is IndexChanged.
func diffDescriptors(typeName string, stored, reg *IndexDescriptor) []IndexChange {
	var changes []IndexChange
	if stored == nil {
		for _, d := range reg.Indexes {
			changes = append(changes, IndexChange{
				TypeID: typeName,
				Kind:   IndexAdded,
				Index:  indexIdentity(d),
				Detail: "no stored descriptor; index is new",
			})
		}
		return changes
	}

	storedByID := make(map[string]IndexDesc, len(stored.Indexes))
	for _, d := range stored.Indexes {
		storedByID[indexIdentity(d)] = d
	}
	regByID := make(map[string]IndexDesc, len(reg.Indexes))
	for _, d := range reg.Indexes {
		id := indexIdentity(d)
		regByID[id] = d
		sd, ok := storedByID[id]
		switch {
		case !ok:
			changes = append(changes, IndexChange{TypeID: typeName, Kind: IndexAdded, Index: id, Detail: "index added"})
		case sd != d:
			changes = append(changes, IndexChange{
				TypeID: typeName,
				Kind:   IndexChanged,
				Index:  id,
				Detail: fmt.Sprintf("encoding class changed: stored %s, now %s", descTypes(sd), descTypes(d)),
			})
		}
	}
	for _, d := range stored.Indexes {
		id := indexIdentity(d)
		if _, ok := regByID[id]; !ok {
			changes = append(changes, IndexChange{TypeID: typeName, Kind: IndexRemoved, Index: id, Detail: "index no longer registered"})
		}
	}
	return changes
}
